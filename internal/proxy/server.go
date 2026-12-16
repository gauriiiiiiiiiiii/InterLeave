// Package proxy forwards Postgres connections byte for byte and hands a copy of
// the traffic to a decoder.
package proxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/gate"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
)

const (
	startupTimeout   = 30 * time.Second
	dialTimeout      = 10 * time.Second
	acceptRetryDelay = 100 * time.Millisecond
	relayBufferSize  = 32 << 10
	defaultTapBuffer = 4096
)

type Config struct {
	Upstream string // host:port of Postgres
	// OnEvent receives decoded events. Events of one connection arrive in
	// order; different connections call it concurrently.
	OnEvent func(connID uint64, e protocol.Event)
	// TapBuffer is how many messages per connection may wait for decoding.
	TapBuffer int
	// Gate, if set, may hold back client messages. Forwarding then works
	// message by message and waits for the gate.
	Gate   *gate.Gate
	Logger *slog.Logger
}

// Stats counts what happened since the server started.
type Stats struct {
	Connections     uint64
	DroppedMessages uint64
	DecoderFailures uint64 // connections whose decoding was given up
}

type counters struct {
	connections, dropped, failures atomic.Uint64
}

// Server opens one Postgres connection per client connection. It does not pool,
// so session state and backend PIDs stay the client's own.
type Server struct {
	cfg      Config
	counters counters
	wg       sync.WaitGroup
}

func New(cfg Config) *Server {
	if cfg.OnEvent == nil {
		cfg.OnEvent = func(uint64, protocol.Event) {}
	}
	if cfg.TapBuffer == 0 {
		cfg.TapBuffer = defaultTapBuffer
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Server{cfg: cfg}
}

func (s *Server) Stats() Stats {
	return Stats{
		Connections:     s.counters.connections.Load(),
		DroppedMessages: s.counters.dropped.Load(),
		DecoderFailures: s.counters.failures.Load(),
	}
}

// Serve accepts connections until ctx is cancelled, then closes the open ones
// and waits for them to finish.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer s.wg.Wait()
	defer cancel()
	context.AfterFunc(ctx, func() { ln.Close() })
	for {
		client, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
				// Giving up would also cut the connections that work.
				s.cfg.Logger.Warn("too many open files, trying again", "err", err)
				time.Sleep(acceptRetryDelay)
				continue
			}
			return err
		}
		id := s.counters.connections.Add(1)
		s.wg.Go(func() {
			if err := s.handle(ctx, id, client); err != nil && ctx.Err() == nil {
				s.cfg.Logger.Warn("connection failed", "conn", id, "err", err)
			}
		})
	}
}

func (s *Server) handle(ctx context.Context, id uint64, client net.Conn) error {
	defer client.Close()
	defer context.AfterFunc(ctx, func() { client.Close() })()

	client.SetReadDeadline(time.Now().Add(startupTimeout))
	startup, isCancel, err := readStartup(client)
	if errors.Is(err, io.EOF) {
		return nil // a port check, not a client
	}
	if err != nil {
		return err
	}
	client.SetReadDeadline(time.Time{})

	dialer := net.Dialer{Timeout: dialTimeout}
	upstream, err := dialer.DialContext(ctx, "tcp", s.cfg.Upstream)
	if err != nil {
		sendUnreachable(client, err)
		return err
	}
	defer upstream.Close()
	defer context.AfterFunc(ctx, func() { upstream.Close() })()

	if _, err := upstream.Write(startup); err != nil {
		return err
	}
	if isCancel {
		return finishCancel(upstream)
	}
	s.relayBoth(id, client, upstream)
	return nil
}

// finishCancel waits for Postgres to close the connection, which is its only
// reply. Clients rely on that to know that the request was processed.
func finishCancel(upstream net.Conn) error {
	closeWrite(upstream)
	_, err := io.Copy(io.Discard, upstream)
	return err
}

// relayBoth forwards both directions until Postgres closes its side. Errors
// are normal here: either peer may disconnect at any time.
func (s *Server) relayBoth(id uint64, client, upstream net.Conn) {
	t := newTap(id, s.cfg.TapBuffer, s.cfg.OnEvent, &s.counters)
	go t.decode()

	observeClient := func(p []byte) { t.observe(clientToServer, p) }
	observeServer := func(p []byte) { t.observe(serverToClient, p) }
	forwardClient := func() { relay(upstream, client, observeClient) }
	done := make(chan struct{})
	if s.cfg.Gate != nil {
		g := s.cfg.Gate.NewConn(done)
		forwardClient = func() { relayMessages(upstream, client, g.Client, observeClient) }
		framer := protocol.NewFramer(maxBody, skipForGate, g.Server)
		observeServer = func(p []byte) {
			t.observe(serverToClient, p)
			framer.Write(p)
		}
	}

	var fromClient sync.WaitGroup
	fromClient.Go(func() {
		forwardClient()
		// Postgres sees the end of input, finishes up and closes, which ends
		// the other direction.
		closeWrite(upstream)
	})
	relay(client, upstream, observeServer)
	close(done)
	client.Close()
	upstream.Close()
	fromClient.Wait()
	t.close()
}

// skipForGate keeps only BackendKeyData and ReadyForQuery.
func skipForGate(typ byte) bool { return typ != 'K' && typ != 'Z' }

// relay copies src to dst. It calls observe before writing, so a query is
// always queued for decoding before its response can exist.
func relay(dst io.Writer, src io.Reader, observe func([]byte)) {
	buf := make([]byte, relayBufferSize)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			observe(buf[:n])
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

// relayMessages copies whole messages from src to dst and calls gate before
// each one, which may block. It is slower than relay and only used while
// confirming races.
func relayMessages(dst io.Writer, src io.Reader, gate func(protocol.Message), observe func([]byte)) {
	in := bufio.NewReaderSize(src, relayBufferSize)
	for {
		message, err := readMessage(in)
		if err != nil {
			return
		}
		gate(protocol.Message{Type: message[0], Body: message[5:]})
		observe(message)
		if _, err := dst.Write(message); err != nil {
			return
		}
	}
}

func readMessage(in *bufio.Reader) ([]byte, error) {
	header, err := in.Peek(5)
	if err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[1:])
	if length < 4 || length > 1<<30 {
		return nil, fmt.Errorf("invalid message length %d", length)
	}
	message := make([]byte, 1+int(length))
	_, err = io.ReadFull(in, message)
	return message, err
}

func closeWrite(conn net.Conn) {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		c.CloseWrite()
	}
}
