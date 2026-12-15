package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/confirm"
)

func confirmCommand() *cobra.Command {
	var in input
	var out output
	var config string
	var runs int
	var failOnRace bool
	cmd := &cobra.Command{
		Use:   "confirm",
		Short: "Prove races by replaying two requests with forced timing",
		Long: `Prove races by replaying two requests with forced timing.

This resets the database with the seed script from the config before every run
and sends real requests to the app. Only use it with a test database.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := out.check(); err != nil {
				return err
			}
			cfg, err := confirm.Load(config)
			if err != nil {
				return err
			}
			if runs > 0 {
				cfg.Runs = runs
			}
			if in.databaseURL == "" && in.schemaFile == "" {
				in.databaseURL = cfg.DatabaseURL
			}
			r, err := in.analyze(cmd.Context())
			if err != nil {
				return err
			}
			progress := func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) }
			if err := confirm.Run(cmd.Context(), cfg, &r, progress); err != nil {
				return err
			}
			if err := out.write(cmd.OutOrStdout(), r); err != nil || !failOnRace {
				return err
			}
			return raceError(r)
		},
	}
	cmd.Flags().StringVar(&config, "config", "interleave.yaml", "scenarios to replay")
	cmd.Flags().IntVar(&runs, "runs", 0, "runs per scenario (default: from the config)")
	cmd.Flags().BoolVar(&failOnRace, "fail-on-race", false, "exit with an error if a race is confirmed, for CI")
	in.addFlags(cmd)
	out.addFlags(cmd)
	return cmd
}

// raceError returns an error if a race was proved, which makes a CI job fail.
func raceError(r analyze.Report) error {
	confirmed := 0
	for _, f := range r.Findings {
		if f.Status == analyze.Confirmed {
			confirmed++
		}
	}
	for _, c := range r.Checks {
		if c.Status == analyze.Confirmed {
			confirmed++
		}
	}
	if confirmed == 0 {
		return nil
	}
	return fmt.Errorf("races confirmed: %d", confirmed)
}
