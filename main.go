package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/report"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: dfs-eval <plan|report> ...")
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
