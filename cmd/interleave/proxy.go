package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/gate"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/proxy"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

type proxyOptions struct {
	listen, upstream, events, control string
	quiet                             bool
}

func proxyCommand() *cobra.Command {
	var opts proxyOptions
	cmd := &cobra.Command{
		Use:   "proxy",
		Short: "Forward Postgres traffic and record its statements and transactions",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runProxy(cmd.Context(), opts) },
	}
	f := cmd.Flags()
	f.StringVar(&opts.listen, "listen", "localhost:6433", "address to accept clients on")
	f.StringVar(&opts.upstream, "upstream", "localhost:5432", "address of Postgres")
	f.StringVar(&opts.events, "events", "", "record events for interleave analyze in this file, replacing its contents")
	f.StringVar(&opts.control, "control", "", "address of the control API that interleave confirm needs, e.g. localhost:6434")
	f.BoolVar(&opts.quiet, "quiet", false, "don't log every statement")
	return cmd
}

func runProxy(ctx context.Context, opts proxyOptions) error {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	cfg := proxy.Config{Upstream: opts.upstream, Logger: logger}

	ln, err := net.Listen("tcp", opts.listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	if opts.control != "" {
		cfg.Gate = gate.New()
		stop, err := serveControl(opts.control, cfg.Gate, logger)
		if err != nil {
			return err
		}
		defer stop()
	}
	// The events file is opened last, because that deletes the old recording.
	var sinks []func(uint64, protocol.Event)
	if !opts.quiet {
		sinks = append(sinks, logEvent(logger))
	}
	var events *trace.Writer
	if opts.events != "" {
		// Events contain parameter values, so only the owner may read them.
		file, err := os.OpenFile(opts.events, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer file.Close()
		events = trace.NewWriter(file)
		sinks = append(sinks, events.Write)
	}
	cfg.OnEvent = func(conn uint64, e protocol.Event) {
		for _, sink := range sinks {
			sink(conn, e)
		}
	}

	logger.Info("proxy listening", "addr", ln.Addr().String(), "upstream", opts.upstream)
	srv := proxy.New(cfg)
	err = srv.Serve(ctx, ln)
	stats := srv.Stats()
	logger.Info("proxy stopped", "connections", stats.Connections,
		"dropped_messages", stats.DroppedMessages, "decoder_failures", stats.DecoderFailures)
	if events != nil {
		err = errors.Join(err, events.Err())
	}
	return err
}

func serveControl(addr string, g *gate.Gate, logger *slog.Logger) (stop func(), err error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: g.Handler()}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			logger.Error("control API failed", "err", err)
		}
	}()
	logger.Info("control API listening", "addr", ln.Addr().String())
	return func() { srv.Close() }, nil
}

func logEvent(logger *slog.Logger) func(uint64, protocol.Event) {
	return func(connID uint64, e protocol.Event) {
		attrs := []any{"conn", connID, "pid", e.BackendPID, "txn", e.Txn}
		switch {
		case e.Kind == protocol.KindTxnEnd:
			attrs = append(attrs, "outcome", e.Outcome)
		case e.ErrorCode != "":
			attrs = append(attrs, "error", e.ErrorCode, "message", e.ErrorMessage, "sql", e.SQL)
		case e.Kind == protocol.KindStatement:
			attrs = append(attrs, "tag", e.Tag, "rows", e.Rows, "duration", e.Duration, "sql", e.SQL)
		}
		logger.Info(string(e.Kind), attrs...)
	}
}
