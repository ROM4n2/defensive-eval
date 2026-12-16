package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/report"
)

type cliDeps struct {
	preflightAdapter preflight.Adapter
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	return runWithDeps(args, stdout, stderr, cliDeps{
		preflightAdapter: preflight.UnconfiguredAdapter{},
	})
}

func runWithDeps(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		return errors.New("usage: dfs-eval <plan|preflight|report> ...")
	}
	switch args[0] {
	case "plan":
		if len(args) != 2 {
			return errors.New("usage: dfs-eval plan <manifest.json>")
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
		m, err := manifest.ParseManifest(data)
		if err != nil {
			return err
		}
		trials, err := manifest.Compile(m)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(trials)
	case "preflight":
		if len(args) != 2 {
			return errors.New("usage: dfs-eval preflight <manifest.json>")
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
		m, err := manifest.ParseManifest(data)
		if err != nil {
			return err
		}
		trials, err := manifest.Compile(m)
		if err != nil {
			return err
		}
		rep, runErr := preflight.Run(context.Background(), m, trials, deps.preflightAdapter, preflight.Options{})
		if rep.SchemaVersion != "" {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if encErr := enc.Encode(rep); encErr != nil {
				return encErr
			}
		}
		return runErr
	case "report":
		if len(args) != 2 {
			return errors.New("usage: dfs-eval report <experiment-dir>")
		}
		r, err := report.GenerateExperimentDir(args[1])
		if err != nil {
			return err
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}
