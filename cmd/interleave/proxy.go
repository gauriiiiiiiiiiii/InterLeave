package main

import (
	"log/slog"
	"net"
	"os"

	"github.com/spf13/cobra"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/proxy"
)

func proxyCommand() *cobra.Command {
	var listen, upstream string
	cmd := &cobra.Command{
		Use:   "proxy",
		Short: "Forward Postgres traffic and log its statements and transactions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
			ln, err := net.Listen("tcp", listen)
			if err != nil {
				return err
			}
			srv := proxy.New(proxy.Config{Upstream: upstream, Logger: logger, OnEvent: logEvent(logger)})
			logger.Info("proxy listening", "addr", ln.Addr().String(), "upstream", upstream)
			err = srv.Serve(cmd.Context(), ln)
			stats := srv.Stats()
			logger.Info("proxy stopped", "connections", stats.Connections,
				"dropped_messages", stats.DroppedMessages, "decoder_failures", stats.DecoderFailures)
			return err
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "localhost:6433", "address to accept clients on")
	cmd.Flags().StringVar(&upstream, "upstream", "localhost:5432", "address of Postgres")
	return cmd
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
