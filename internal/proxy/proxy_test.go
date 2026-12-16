package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
)

const testTimeout = 5 * time.Second

// fakePostgres accepts connections and passes each one to handle.
func fakePostgres(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				handle(conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// answerQueries speaks enough protocol to answer every simple query.
func answerQueries(conn net.Conn) {
	be := pgproto3.NewBackend(conn, conn)
	if _, err := be.ReceiveStartupMessage(); err != nil {
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for be.Flush() == nil {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.Query); ok {
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("UPDATE 1")})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		}
	}
}

// startProxy runs a proxy until the test ends and returns it with a client connection.
func startProxy(t *testing.T, cfg Config) (*Server, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := New(cfg)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(testTimeout))
	t.Cleanup(func() {
		defer conn.Close() // after the shutdown, which must not depend on it
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(testTimeout):
			t.Error("proxy did not shut down")
		}
	})
	return srv, conn
}

func startupPacket(code uint32, body string) []byte {
	b := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(b, uint32(8+len(body)))
	binary.BigEndian.PutUint32(b[4:], code)
	return append(b, body...)
}

var plainStartup = startupPacket(pgproto3.ProtocolVersionNumber, "user\x00shop\x00\x00")

// runQuery sends one simple query and waits for its ReadyForQuery.
func runQuery(fe *pgproto3.Frontend, sql string) error {
	fe.Send(&pgproto3.Query{String: sql})
	if err := fe.Flush(); err != nil {
		return err
	}
	return waitReady(fe)
}

func waitReady(fe *pgproto3.Frontend) error {
	for {
		msg, err := fe.Receive()
		if err != nil {
			return err
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			return nil
		}
	}
}

func connect(t *testing.T, conn net.Conn) *pgproto3.Frontend {
	t.Helper()
	if _, err := conn.Write(plainStartup); err != nil {
		t.Fatal(err)
	}
	fe := pgproto3.NewFrontend(conn, conn)
	if err := waitReady(fe); err != nil {
		t.Fatal(err)
	}
	return fe
}

func TestEncryptionRequestsAreRefused(t *testing.T) {
	received := make(chan []byte, 1)
	addr := fakePostgres(t, func(c net.Conn) {
		got := make([]byte, len(plainStartup))
		io.ReadFull(c, got)
		received <- got
	})
	_, conn := startProxy(t, Config{Upstream: addr})

	for _, code := range []uint32{gssEncRequestCode, sslRequestCode} {
		conn.Write(startupPacket(code, ""))
		answer := make([]byte, 1)
		if _, err := io.ReadFull(conn, answer); err != nil || answer[0] != 'N' {
			t.Fatalf("code %d: got %q, %v; want N", code, answer, err)
		}
	}
	conn.Write(plainStartup)
	if got := <-received; !bytes.Equal(got, plainStartup) {
		t.Errorf("upstream got %q, want the startup message unchanged", got)
	}
}

func TestCancelRequestIsForwarded(t *testing.T) {
	received := make(chan []byte, 1)
	addr := fakePostgres(t, func(c net.Conn) {
		got, _ := io.ReadAll(c)
		received <- got
	})
	_, conn := startProxy(t, Config{Upstream: addr})
	cancel := startupPacket(cancelRequestCode, "\x00\x00\x00\x07\x01\x02\x03\x04")
	conn.Write(cancel)
	if got := <-received; !bytes.Equal(got, cancel) {
		t.Errorf("upstream got %q, want %q", got, cancel)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("client connection: got %v, want EOF", err)
	}
}

func TestInvalidStartupIsRejected(t *testing.T) {
	addr := fakePostgres(t, func(net.Conn) { t.Error("upstream should not be contacted") })
	_, conn := startProxy(t, Config{Upstream: addr})
	conn.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Error("connection stayed open")
	}
}

func TestUnreachableUpstreamIsReportedToTheClient(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, conn := startProxy(t, Config{Upstream: addr})
	conn.Write(plainStartup)
	msg, err := pgproto3.NewFrontend(conn, conn).Receive()
	resp, ok := msg.(*pgproto3.ErrorResponse)
	if err != nil || !ok || resp.Code != "08006" {
		t.Errorf("got %#v, %v; want ErrorResponse 08006", msg, err)
	}
}

func TestBytesAreForwardedUnchanged(t *testing.T) {
	addr := fakePostgres(t, func(c net.Conn) { io.Copy(c, c) })
	// The payload is not valid Postgres traffic; it must get through anyway.
	payload := append([]byte{}, plainStartup...)
	for i := range 300_000 {
		payload = append(payload, byte(i*7))
	}
	_, conn := startProxy(t, Config{Upstream: addr})
	go func() {
		conn.Write(payload)
		conn.(*net.TCPConn).CloseWrite()
	}()
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(got, payload) {
		t.Errorf("echo differs: got %d bytes, want %d, err %v", len(got), len(payload), err)
	}
}

func TestEventsReachTheSink(t *testing.T) {
	events := make(chan protocol.Event, 10)
	_, conn := startProxy(t, Config{Upstream: fakePostgres(t, answerQueries),
		OnEvent: func(connID uint64, e protocol.Event) {
			if connID != 1 {
				t.Errorf("connID = %d, want 1", connID)
			}
			events <- e
		}})
	if err := runQuery(connect(t, conn), "update t"); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-events:
		if e.SQL != "update t" || e.Rows != 1 || e.Start.IsZero() {
			t.Errorf("got %+v", e)
		}
	case <-time.After(testTimeout):
		t.Fatal("no event")
	}
}

// The core promise: the application never waits for decoding.
func TestBlockedSinkDoesNotBlockTraffic(t *testing.T) {
	unblock := make(chan struct{})
	var mu sync.Mutex
	var seen []protocol.Event
	srv, conn := startProxy(t, Config{Upstream: fakePostgres(t, answerQueries), TapBuffer: 4,
		OnEvent: func(_ uint64, e protocol.Event) {
			<-unblock
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, e)
		}})
	fe := connect(t, conn)
	for i := range 200 {
		if err := runQuery(fe, fmt.Sprintf("q%d", i)); err != nil {
			t.Fatalf("query %d: %v", i, err)
		}
	}
	if srv.Stats().DroppedMessages == 0 {
		t.Error("no drops counted although the decoder was blocked")
	}
	close(unblock)

	// Decoding must recover once the sink keeps up again.
	deadline := time.Now().Add(testTimeout)
	for i := 0; time.Now().Before(deadline); i++ {
		if err := runQuery(fe, "after"); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		seen := slices.Clone(seen)
		mu.Unlock()
		last := seen[max(0, len(seen)-1):]
		if len(last) == 1 && last[0].SQL == "after" {
			if !slices.ContainsFunc(seen, func(e protocol.Event) bool { return e.Kind == protocol.KindGap }) {
				t.Error("the lost messages were not reported as a gap")
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Error("decoder never recovered from the gap")
}

func TestPanickingSinkDoesNotBreakTraffic(t *testing.T) {
	srv, conn := startProxy(t, Config{Upstream: fakePostgres(t, answerQueries), TapBuffer: 4,
		OnEvent: func(uint64, protocol.Event) { panic("decoder bug") }})
	fe := connect(t, conn)
	for range 50 {
		if err := runQuery(fe, "q"); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(testTimeout)
	for srv.Stats().DecoderFailures == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := srv.Stats().DecoderFailures; got != 1 {
		t.Errorf("DecoderFailures = %d, want 1", got)
	}
}

func TestPasswordsAreNeverDecoded(t *testing.T) {
	tp := newTap(1, 16, nil, &counters{})
	password, _ := (&pgproto3.PasswordMessage{Password: "hunter2"}).Encode(nil)
	tp.observe(clientToServer, password)
	select {
	case it := <-tp.items:
		t.Errorf("password message was queued: %+v", it)
	default:
	}
}

// startProxy's cleanup fails the test if Serve does not return in time.
func TestShutdownWithASilentClient(t *testing.T) {
	srv, _ := startProxy(t, Config{Upstream: "127.0.0.1:1"})
	for srv.Stats().Connections == 0 {
		time.Sleep(time.Millisecond)
	}
}

func TestOnlyTheFirstRowOfEachResultIsDecoded(t *testing.T) {
	tp := newTap(1, 16, nil, &counters{})
	row, _ := (&pgproto3.DataRow{Values: [][]byte{[]byte("x")}}).Encode(nil)
	done, _ := (&pgproto3.CommandComplete{CommandTag: []byte("SELECT 3")}).Encode(nil)
	for range 2 {
		tp.observe(serverToClient, slices.Concat(row, row, row, done))
	}
	close(tp.items)
	var types string
	for it := range tp.items {
		types += string(it.msg.Type)
	}
	if types != "DCDC" {
		t.Errorf("decoded messages %s, want DCDC", types)
	}
}

// busyListener fails once in the way Accept does when the process has no file
// descriptors left.
type busyListener struct {
	net.Listener
	failed bool
}

func (l *busyListener) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, &net.OpError{Op: "accept", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

// Open connections must survive a moment without free file descriptors.
func TestTooManyOpenFilesDoesNotStopTheProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- New(Config{Upstream: fakePostgres(t, answerQueries)}).Serve(ctx, &busyListener{Listener: ln})
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(testTimeout))
	if err := runQuery(connect(t, conn), "q"); err != nil {
		t.Error(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve: %v", err)
	}
}

func TestNoGoroutinesLeak(t *testing.T) {
	addr := fakePostgres(t, answerQueries)
	before := runtime.NumGoroutine()
	t.Run("traffic", func(t *testing.T) {
		_, conn := startProxy(t, Config{Upstream: addr, OnEvent: func(uint64, protocol.Event) {}})
		if err := runQuery(connect(t, conn), "q"); err != nil {
			t.Fatal(err)
		}
		// The connection is still open here, so shutdown has to close it.
	})
	for deadline := time.Now().Add(testTimeout); runtime.NumGoroutine() > before; {
		if time.Now().After(deadline) {
			var buf strings.Builder
			stack := make([]byte, 1<<16)
			buf.Write(stack[:runtime.Stack(stack, true)])
			t.Fatalf("goroutines: %d before, %d after\n%s", before, runtime.NumGoroutine(), buf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
