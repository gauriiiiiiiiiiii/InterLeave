// Command interleave finds race conditions in Postgres-backed applications.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cobra.Command{
		Use:          "interleave",
		Short:        "Find race conditions in your Postgres app, then prove them",
		SilenceUsage: true,
	}
	root.AddCommand(proxyCommand(), analyzeCommand(), confirmCommand(), reportCommand())
	if root.ExecuteContext(ctx) != nil { // cobra has printed the error
		os.Exit(1)
	}
}
