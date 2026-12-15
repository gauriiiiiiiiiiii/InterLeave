package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/catalog"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/report"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

// input holds the flags that say what to analyze.
type input struct {
	events, databaseURL, schemaFile, saveSchema, saveTraces, minConfidence string
}

func (in *input) addFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&in.events, "events", "events.jsonl", "events recorded by interleave proxy --events")
	f.StringVar(&in.databaseURL, "database-url", "", "read the schema from this database")
	f.StringVar(&in.schemaFile, "schema", "", "read the schema from this file instead")
	f.StringVar(&in.saveSchema, "save-schema", "", "save the schema, to analyze without a database later")
	f.StringVar(&in.saveTraces, "save-traces", "", "save what each request did as JSON")
	f.StringVar(&in.minConfidence, "min-confidence", "low", "leave out findings below this: high, medium or low")
	cmd.MarkFlagsMutuallyExclusive("database-url", "schema")
}

func (in *input) analyze(ctx context.Context) (analyze.Report, error) {
	var none analyze.Report
	file, err := os.Open(in.events)
	if err != nil {
		return none, err
	}
	defer file.Close()
	records, err := trace.Read(file)
	if err != nil {
		return none, fmt.Errorf("%s: %w", in.events, err)
	}
	schema, err := in.schema(ctx)
	if err != nil {
		return none, fmt.Errorf("reading the schema: %w", err)
	}
	if in.saveSchema != "" {
		if err := schema.WriteFile(in.saveSchema); err != nil {
			return none, err
		}
	}
	built := trace.Build(records)
	if in.saveTraces != "" {
		if err := writeJSONFile(in.saveTraces, built.Traces); err != nil {
			return none, err
		}
	}
	r := analyze.Analyze(built, schema)
	return r, r.DropBelow(analyze.Confidence(in.minConfidence))
}

func (in *input) schema(ctx context.Context) (catalog.Schema, error) {
	switch {
	case in.schemaFile != "":
		return catalog.ReadFile(in.schemaFile)
	case in.databaseURL != "":
		return catalog.Load(ctx, in.databaseURL)
	}
	return nil, nil
}

func writeJSONFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// output holds the flags that say where the report goes.
type output struct{ format, file string }

func (out *output) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&out.format, "format", "", "text, json or html (default: from the --output file name, or text)")
	cmd.Flags().StringVarP(&out.file, "output", "o", "", "write the report to this file")
}

// check finds mistakes before the work starts, without touching an old report.
func (out *output) check() error {
	if out.format != "" && !slices.Contains(report.Formats, out.format) {
		return fmt.Errorf("unknown format %q, want one of %s", out.format, strings.Join(report.Formats, ", "))
	}
	if out.file == "" {
		return nil
	}
	file, err := os.OpenFile(out.file, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	return file.Close()
}

func (out *output) write(stdout io.Writer, r analyze.Report) error {
	format := cmp.Or(out.format, formatOf(out.file), "text")
	if out.file == "" {
		return report.Write(stdout, r, format)
	}
	file, err := os.Create(out.file)
	if err != nil {
		return err
	}
	if err := report.Write(file, r, format); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func formatOf(file string) string {
	for _, format := range []string{"json", "html"} {
		if strings.HasSuffix(file, "."+format) {
			return format
		}
	}
	return ""
}

func analyzeCommand() *cobra.Command {
	var in input
	var out output
	cmd := &cobra.Command{
		Use:   "analyze",
		Short: "Find possible races in recorded traffic",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := out.check(); err != nil {
				return err
			}
			r, err := in.analyze(cmd.Context())
			if err != nil {
				return err
			}
			return out.write(cmd.OutOrStdout(), r)
		},
	}
	in.addFlags(cmd)
	out.addFlags(cmd)
	return cmd
}

func reportCommand() *cobra.Command {
	var out output
	cmd := &cobra.Command{
		Use:   "report REPORT.json",
		Short: "Render a saved JSON report as text or HTML",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			file, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer file.Close()
			r, err := report.ReadJSON(file)
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			return out.write(cmd.OutOrStdout(), r)
		},
	}
	out.addFlags(cmd)
	return cmd
}
