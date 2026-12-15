// Command interleave finds race conditions in Postgres-backed applications.
package main

import (
	"context"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/spf13/cobra"
)

// version is set by the release build.
var version string

// versionName falls back to what Go knows about a build by go install.
func versionName() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cobra.Command{
		Use:          "interleave",
		Short:        "Find race conditions in your Postgres app, then prove them",
		Version:      versionName(),
		SilenceUsage: true,
	}
	root.AddCommand(proxyCommand(), analyzeCommand(), confirmCommand(), reportCommand())
	if root.ExecuteContext(ctx) != nil { // cobra has printed the error
		os.Exit(1)
	}
}
