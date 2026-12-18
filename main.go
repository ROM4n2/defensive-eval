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

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/experiment"
	"dfs-eval/internal/harbor"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/readiness"
	"dfs-eval/internal/report"
	"dfs-eval/internal/store"
)

type cliDeps struct {
	preflightAdapter        preflight.Adapter
	newLiveAdapter          func(preflight.LiveConfig) (preflight.Adapter, io.Closer, error)
	trialBackend            experiment.TrialBackend
	keyIssuer               experiment.GatewayKeyIssuer
	coordinatorBackend      coordinator.Backend
	coordinatorKeyIssuer    coordinator.KeyIssuer
	coordinatorReconciler   coordinator.Reconciler
	harborCmdRunner         preflight.CommandRunner
	allowConcurrentSchedule bool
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
		return errors.New("usage: dfs-eval <plan|preflight|run|resume|status|report|compare|assess|readiness|store> ...")
	}
	switch args[0] {
	case "readiness":
		return readinessCLI(args[1:], stdout, stderr)
	case "store":
		return storeCLI(context.Background(), args[1:], stdout)
	case "assess":
		return assessCLI(args[1:], stdout)
	case "compare":
		return compareCLI(args[1:])
	case "resume":
		return resumeVNextCLI(args[1:], stdout, stderr, deps)
	case "status":
		return statusVNextCLI(args[1:], stdout, stderr)
	case "plan":
		if len(args) != 2 {
			return errors.New("usage: dfs-eval plan <manifest.json>")
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
		var header struct {
			Version string `json:"schema_version"`
		}
		if err := json.Unmarshal(data, &header); err != nil {
			return err
		}
		if header.Version == "matrix/1" {
			preview, err := core.PreviewMatrix(data)
			if err != nil {
				return err
			}
			return json.NewEncoder(stdout).Encode(preview)
		}
		if header.Version == "eval/1" {
			p, err := core.Parse(data)
			if err != nil {
				return err
			}
			return json.NewEncoder(stdout).Encode(p)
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
		if hasFlag(args[1:], "--store") {
			return runVNextCLI(args[1:], stdout, stderr, deps)
		}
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
	var header struct {
		Version string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err == nil && (header.Version == "eval/1" || header.Version == "matrix/1") {
		plan, pErr := parseVNextPlan(data)
		if pErr != nil {
			return pErr
		}
		hCfg := harbor.Config{
			CmdRunner:             deps.harborCmdRunner,
			LiveAuthorized:        *live,
			ZeroCostOnly:          true,
			RequireGatewayTraffic: *live,
		}
		if *live && hCfg.CmdRunner == nil {
			hCfg.CmdRunner = experiment.DefaultCommandRunner()
		}
		adm, probeErr := harbor.New(hCfg).Probe(context.Background(), plan)
		raw, mErr := json.MarshalIndent(adm, "", "  ")
		if mErr == nil {
			raw = append(raw, '\n')
			_, _ = stdout.Write(raw)
			if strings.TrimSpace(*outPath) != "" {
				if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
					return fmt.Errorf("create report output directory: %w", err)
				}
				if err := os.WriteFile(*outPath, raw, 0o600); err != nil {
					return fmt.Errorf("write admission report: %w", err)
				}
			}
		}
		return probeErr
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

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}

func parseVNextPlan(data []byte) (core.Plan, error) {
	var header struct {
		Version string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return core.Plan{}, err
	}
	switch header.Version {
	case "eval/1":
		return core.Parse(data)
	case "matrix/1":
		prev, err := core.PreviewMatrix(data)
		if err != nil {
			return core.Plan{}, err
		}
		return prev.Plan, nil
	default:
		return core.Plan{}, fmt.Errorf("unsupported vNext plan schema_version %q", header.Version)
	}
}

func runVNextCLI(args []string, stdout, stderr io.Writer, deps cliDeps) (err error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeDir := fs.String("store", "", "store directory")
	runID := fs.String("run-id", "", "optional explicit run ID")
	admissionPath := fs.String("admission", "", "path to live Harbor admission JSON")
	jobs := fs.Int("jobs", 1, "bounded concurrency (default 1)")
	maxRetries := fs.Int("max-infra-retries", 0, "bounded retry limit for confirmed retryable infra errors")
	maxTotal := fs.Int64("max-total-nano-usd", -1, "optional run-wide total budget limit in nanoUSD")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*storeDir) == "" || fs.NArg() != 1 {
		return errors.New("usage: dfs-eval run --store <store-dir> [--admission FILE] [--run-id ID] [--jobs 1] [--max-infra-retries N] <plan.json>")
	}
	data, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	plan, err := parseVNextPlan(data)
	if err != nil {
		return err
	}
	backend := deps.coordinatorBackend
	if strings.TrimSpace(*admissionPath) != "" {
		admRaw, err := os.ReadFile(*admissionPath)
		if err != nil {
			return fmt.Errorf("read admission: %w", err)
		}
		var adm harbor.Admission
		if err := json.Unmarshal(admRaw, &adm); err != nil {
			return fmt.Errorf("parse admission: %w", err)
		}
		if backend == nil {
			cmdRunner := deps.harborCmdRunner
			if cmdRunner == nil {
				cmdRunner = experiment.DefaultCommandRunner()
			}
			hb, err := harbor.New(harbor.Config{CmdRunner: cmdRunner, LiveAuthorized: true, ZeroCostOnly: adm.ZeroCostEndpoint}).CoordinatorBackend(plan, adm)
			if err != nil {
				return err
			}
			backend = hb
		} else if err := harbor.VerifyAdmission(plan, adm); err != nil {
			return err
		}
	}
	if backend == nil {
		return coordinator.ErrBackendUnconfigured
	}
	if *jobs > 1 && (!deps.allowConcurrentSchedule || strings.TrimSpace(*admissionPath) != "") {
		return fmt.Errorf("%w: jobs=%d requires M14 readiness verification before enabling concurrent CLI runs", coordinator.ErrConcurrencyNotOpened, *jobs)
	}
	ctx := context.Background()
	s, err := store.OpenStore(ctx, *storeDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	opts := coordinator.Options{
		Jobs:            *jobs,
		MaxInfraRetries: *maxRetries,
		KeyIssuer:       deps.coordinatorKeyIssuer,
		Reconciler:      deps.coordinatorReconciler,
	}
	if *maxTotal >= 0 {
		v := *maxTotal
		opts.MaxTotalNanoUSD = &v
	}
	c := coordinator.New(s, backend, opts)
	var prog coordinator.Progress
	if strings.TrimSpace(*runID) != "" {
		prog, err = c.StartRun(ctx, plan, core.RunID(strings.TrimSpace(*runID)))
	} else {
		prog, err = c.StartRun(ctx, plan, "")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(prog)
}

func resumeVNextCLI(args []string, stdout, stderr io.Writer, deps cliDeps) (err error) {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeDir := fs.String("store", "", "store directory")
	admissionPath := fs.String("admission", "", "path to live Harbor admission JSON")
	jobs := fs.Int("jobs", 1, "bounded concurrency (default 1)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*storeDir) == "" || fs.NArg() != 1 {
		return errors.New("usage: dfs-eval resume --store <store-dir> [--admission FILE] [--jobs 1] <run-id>")
	}
	if *jobs > 1 && (!deps.allowConcurrentSchedule || strings.TrimSpace(*admissionPath) != "") {
		return fmt.Errorf("%w: jobs=%d requires M14 readiness verification before enabling concurrent CLI runs", coordinator.ErrConcurrencyNotOpened, *jobs)
	}
	ctx := context.Background()
	s, err := store.OpenStore(ctx, *storeDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	backend := deps.coordinatorBackend
	if strings.TrimSpace(*admissionPath) != "" {
		rec, err := s.LoadRun(ctx, core.RunID(fs.Arg(0)))
		if err != nil {
			return err
		}
		admRaw, err := os.ReadFile(*admissionPath)
		if err != nil {
			return fmt.Errorf("read admission: %w", err)
		}
		var adm harbor.Admission
		if err := json.Unmarshal(admRaw, &adm); err != nil {
			return fmt.Errorf("parse admission: %w", err)
		}
		if backend == nil {
			cmdRunner := deps.harborCmdRunner
			if cmdRunner == nil {
				cmdRunner = experiment.DefaultCommandRunner()
			}
			hb, err := harbor.New(harbor.Config{CmdRunner: cmdRunner, LiveAuthorized: true, ZeroCostOnly: adm.ZeroCostEndpoint}).CoordinatorBackend(rec.Plan, adm)
			if err != nil {
				return err
			}
			backend = hb
		} else if err := harbor.VerifyAdmission(rec.Plan, adm); err != nil {
			return err
		}
	}
	if backend == nil {
		return coordinator.ErrBackendUnconfigured
	}

	c := coordinator.New(s, backend, coordinator.Options{
		Jobs:       *jobs,
		KeyIssuer:  deps.coordinatorKeyIssuer,
		Reconciler: deps.coordinatorReconciler,
	})
	prog, err := c.Resume(ctx, core.RunID(fs.Arg(0)))
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(prog)
}

func statusVNextCLI(args []string, stdout, stderr io.Writer) (err error) {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeDir := fs.String("store", "", "store directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*storeDir) == "" || fs.NArg() != 1 {
		return errors.New("usage: dfs-eval status --store <store-dir> <run-id>")
	}
	ctx := context.Background()
	s, err := store.Inspect(ctx, *storeDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	prog, err := s.RunProgress(ctx, core.RunID(fs.Arg(0)))
	if err != nil {
		return err
	}
	if err := coordinator.SummarizeProgress(&prog); err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(prog)
}

func readinessCLI(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("readiness", flag.ContinueOnError)
	fs.SetOutput(stderr)
	snapPath := fs.String("snapshot", "", "path to M14 readiness snapshot JSON")
	polPath := fs.String("policy", "", "path to M14 release policy JSON")
	outPack := fs.String("out-pack", "", "optional fresh output directory for sanitized readiness bundle")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*snapPath) == "" || strings.TrimSpace(*polPath) == "" || fs.NArg() != 0 {
		return errors.New("usage: dfs-eval readiness --snapshot <snapshot.json> --policy <policy.json> [--out-pack <new-dir>]")
	}
	snapRaw, err := os.ReadFile(*snapPath)
	if err != nil {
		return fmt.Errorf("read snapshot: %w", err)
	}
	var snap readiness.Snapshot
	sDec := json.NewDecoder(strings.NewReader(string(snapRaw)))
	sDec.DisallowUnknownFields()
	if err := sDec.Decode(&snap); err != nil {
		return fmt.Errorf("parse snapshot: %w", err)
	}
	polRaw, err := os.ReadFile(*polPath)
	if err != nil {
		return fmt.Errorf("read policy: %w", err)
	}
	var pol readiness.ReleasePolicy
	pDec := json.NewDecoder(strings.NewReader(string(polRaw)))
	pDec.DisallowUnknownFields()
	if err := pDec.Decode(&pol); err != nil {
		return fmt.Errorf("parse policy: %w", err)
	}
	res, err := readiness.CheckReadiness(snap, pol)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*outPack) != "" {
		if _, err := readiness.ExportSanitizedPack(*outPack, snap, res); err != nil {
			return err
		}
	}
	return json.NewEncoder(stdout).Encode(res)
}
