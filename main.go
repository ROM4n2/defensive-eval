package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"dfs-eval/internal/experiment"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/report"
)

type cliDeps struct {
	preflightAdapter preflight.Adapter
	newLiveAdapter   func(preflight.LiveConfig) (preflight.Adapter, io.Closer, error)
	trialBackend     experiment.TrialBackend
	keyIssuer        experiment.GatewayKeyIssuer
}

func defaultLiveAdapterFactory(cfg preflight.LiveConfig) (preflight.Adapter, io.Closer, error) {
	a := preflight.NewHarborLiveAdapter(cfg)
	return a, a, nil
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
		newLiveAdapter:   defaultLiveAdapterFactory,
		trialBackend:     experiment.UnconfiguredBackend{},
	})
}

func runWithDeps(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		return errors.New("usage: dfs-eval <plan|preflight|run|report> ...")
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
		return runPreflightCLI(args[1:], stdout, stderr, deps)
	case "run":
		return runExperimentCLI(args[1:], stdout, stderr, deps)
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

func runPreflightCLI(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	fs.SetOutput(stderr)
	live := fs.Bool("live", false, "run live Harbor/Docker/Pi preflight probes (zero-cost local endpoint)")
	baseImage := fs.String("base-image", "", "sandbox Docker base image tag")
	dfsCLISrc := fs.String("dfs-cli-src", os.Getenv("DFS_EVAL_DFS_CLI_SRC"), "parent directory containing pure-Python dfs_cli package")
	dfsSkillsDir := fs.String("dfs-skills-dir", os.Getenv("DFS_EVAL_DFS_SKILLS_DIR"), "directory containing frozen dfs-* skill directories")
	outPath := fs.String("out", "", "optional path to write JSON preflight admission report")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: dfs-eval preflight [--live] [--base-image IMG] [--dfs-cli-src DIR] [--dfs-skills-dir DIR] [--out FILE] <manifest.json>")
	}

	data, err := os.ReadFile(fs.Arg(0))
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

	adapter := deps.preflightAdapter
	var closer io.Closer
	if *live {
		factory := deps.newLiveAdapter
		if factory == nil {
			factory = defaultLiveAdapterFactory
		}
		skillsDir := strings.TrimSpace(*dfsSkillsDir)
		liveAdapter, liveCloser, err := factory(preflight.LiveConfig{
			BaseImage:    strings.TrimSpace(*baseImage),
			DFSCLISrcDir: strings.TrimSpace(*dfsCLISrc),
			DFSSkillsDir: skillsDir,
		})
		if err != nil {
			return fmt.Errorf("initialize live preflight adapter: %w", err)
		}
		adapter = liveAdapter
		closer = liveCloser
	}
	if closer != nil {
		defer closer.Close()
	}

	rep, runErr := preflight.Run(context.Background(), m, trials, adapter, preflight.Options{})
	if rep.SchemaVersion != "" {
		raw, mErr := json.MarshalIndent(rep, "", "  ")
		if mErr != nil {
			return mErr
		}
		raw = append(raw, '\n')
		if _, wErr := stdout.Write(raw); wErr != nil {
			return wErr
		}
		if strings.TrimSpace(*outPath) != "" {
			if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
				return fmt.Errorf("create report output directory: %w", err)
			}
			if err := os.WriteFile(*outPath, raw, 0o600); err != nil {
				return fmt.Errorf("write preflight report: %w", err)
			}
		}
	}
	return runErr
}

func runExperimentCLI(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	live := fs.Bool("live", false, "execute live Harbor/Pi/Magpie trials (requires admitted preflight and --tasks-dir)")
	preflightPath := fs.String("preflight", "", "path to admitted live M6 preflight report JSON")
	outDir := fs.String("out", "", "experiment output directory")
	tasksDir := fs.String("tasks-dir", "", "directory containing frozen <task-id>/task_bundle.json packages")
	magpieURL := fs.String("magpie-url", "http://127.0.0.1:3425", "local Magpie gateway base URL")
	baseImage := fs.String("base-image", "", "sandbox Docker base image tag")
	dfsCLISrc := fs.String("dfs-cli-src", os.Getenv("DFS_EVAL_DFS_CLI_SRC"), "parent directory containing pure-Python dfs_cli package")
	dfsSkillsDir := fs.String("dfs-skills-dir", os.Getenv("DFS_EVAL_DFS_SKILLS_DIR"), "directory containing frozen dfs-* skill directories")
	maxInfraRetries := fs.Int("max-infra-retries", 0, "bounded retry limit for pre-declared retryable infra errors only")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || strings.TrimSpace(*preflightPath) == "" || strings.TrimSpace(*outDir) == "" {
		return errors.New("usage: dfs-eval run [--live --tasks-dir DIR ...] --preflight <preflight-report.json> --out <experiment-dir> [--max-infra-retries N] <manifest.json>")
	}

	mData, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	m, err := manifest.ParseManifest(mData)
	if err != nil {
		return err
	}

	pData, err := os.ReadFile(*preflightPath)
	if err != nil {
		return fmt.Errorf("read preflight report: %w", err)
	}
	var admission preflight.Report
	if err := json.Unmarshal(pData, &admission); err != nil {
		return fmt.Errorf("parse preflight report: %w", err)
	}

	backend := deps.trialBackend
	keyIssuer := deps.keyIssuer
	if *live {
		if strings.TrimSpace(*tasksDir) == "" {
			return errors.New("dfs-eval run --live requires --tasks-dir <dir>")
		}
		cmdRunner := experiment.DefaultCommandRunner()
		magpieIssuer := experiment.NewMagpieKeyIssuer("magpie", cmdRunner)
		keyIssuer = magpieIssuer
		backend = experiment.NewHarborLiveBackend(experiment.LiveBackendConfig{
			MagpieURL:    strings.TrimSpace(*magpieURL),
			BaseImage:    strings.TrimSpace(*baseImage),
			TasksDir:     strings.TrimSpace(*tasksDir),
			ArtifactsDir: filepath.Join(strings.TrimSpace(*outDir), "artifacts"),
			DFSCLISrcDir: strings.TrimSpace(*dfsCLISrc),
			DFSSkillsDir: strings.TrimSpace(*dfsSkillsDir),
			KeyIssuer:    magpieIssuer,
			CmdRunner:    cmdRunner,
		})
	}
	if backend == nil {
		backend = experiment.UnconfiguredBackend{}
	}
	summary, err := experiment.Run(context.Background(), m, admission, backend, experiment.Options{
		OutDir:          strings.TrimSpace(*outDir),
		MaxInfraRetries: *maxInfraRetries,
		KeyIssuer:       keyIssuer,
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(summary)
}
