package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"dfs-eval/internal/engine"
	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

// Deps supplies injectable boundaries so CLI tests run without live Docker or network access.
type Deps struct {
	Sandbox  sandbox.Runner
	Upstream meter.UpstreamProvider
	Stdout   io.Writer
	Stderr   io.Writer
}

func (d Deps) withDefaults() Deps {
	if d.Sandbox == nil {
		d.Sandbox = sandbox.NewDockerRunner("docker", nil, 15*time.Second)
	}
	if d.Stdout == nil {
		d.Stdout = os.Stdout
	}
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	return d
}

// Main is the process entry point called by the thin root main.go.
func Main(args []string) int {
	return Run(args, Deps{})
}

// Run dispatches the evaluation CLI.
func Run(args []string, deps Deps) int {
	deps = deps.withDefaults()
	if len(args) == 0 {
		printUsage(deps.Stderr)
		return 1
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "load-benchmarks":
		err = cmdLoadBenchmarks(rest, deps)
	case "init":
		err = cmdInit(rest, deps)
	case "run":
		err = cmdRun(rest, deps)
	case "compare":
		err = cmdCompare(rest, deps)
	case "inspect":
		err = cmdInspect(rest, deps)
	case "rescore":
		err = cmdRescore(rest, deps)
	case "verify-task":
		err = cmdVerifyTask(rest, deps)
	case "-h", "--help", "help":
		printUsage(deps.Stdout)
		return 0
	default:
		fmt.Fprintf(deps.Stderr, "unknown command %q\n", cmd)
		printUsage(deps.Stderr)
		return 1
	}
	if err != nil {
		fmt.Fprintf(deps.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: dfs-eval <command> [options]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "commands:")
	fmt.Fprintln(w, "  load-benchmarks <source> <new-dir> Check and copy pinned benchmark data offline")
	fmt.Fprintln(w, "  init [dir]                         Create starter eval.yaml and sample task")
	fmt.Fprintln(w, "  run [eval.yaml] [--resume ID]      Run evaluation matrix with live progress")
	fmt.Fprintln(w, "  compare <run-a> [run-b]            Show variant matrix or paired run comparison")
	fmt.Fprintln(w, "  inspect <run-id>[/<task>/<var>]    Inspect patch diff, verify log, and fees")
	fmt.Fprintln(w, "  rescore <run-id> [eval.yaml]       Re-score archived patches offline ($0.00)")
	fmt.Fprintln(w, "  verify-task <task-dir>             Prove baseline fails and gold.patch passes")
}

// reorderFlags allows flags after positional args (e.g. `run eval.yaml --json`).
func reorderFlags(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func cmdInit(args []string, deps Deps) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(deps.Stderr)
	force := fs.Bool("force", false, "overwrite existing starter files")
	fs.Usage = func() {
		fmt.Fprintln(deps.Stdout, "usage: dfs-eval init [--force] [dir]")
		fmt.Fprintln(deps.Stdout, "  --force  overwrite existing starter files")
	}
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	dir := "."
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	taskDir := filepath.Join(absDir, "tasks", "sample-add")
	files := map[string]string{
		filepath.Join(absDir, "eval.yaml"): `# Build the sandbox image first:
#   docker build -f docker/Dockerfile.sandbox -t dfs-eval-sandbox:latest .
name: sample-eval
image: dfs-eval-sandbox:latest
tasks:
  - tasks/sample-add
variants:
  - name: baseline
    agent: pi
timeout: 5m
budget: "$0.50"
max_total_budget: "$2.00"
repeats: 1
jobs: 1
`,
		filepath.Join(taskDir, "prompt.md"):                "Fix the add(a, b) bug in calc.py so it returns a + b.\n",
		filepath.Join(taskDir, "workspace", "calc.py"):     "def add(a, b):\n    return a - b\n",
		filepath.Join(taskDir, "hidden", "test_hidden.py"): "from calc import add\n\ndef test_add():\n    assert add(2, 3) == 5\n",
		filepath.Join(taskDir, "verify"):                   "#!/bin/sh\npython3 -c \"import test_hidden; test_hidden.test_add()\"\n",
		filepath.Join(taskDir, "gold.patch"):               "--- a/calc.py\n+++ b/calc.py\n@@ -1,2 +1,2 @@\n def add(a, b):\n-    return a - b\n+    return a + b\n",
	}
	if !*force {
		for p := range files {
			if _, statErr := os.Stat(p); statErr == nil {
				return fmt.Errorf("refusing to overwrite existing file %s (re-run with --force)", p)
			}
		}
	}
	for p, content := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if filepath.Base(p) == "verify" {
			mode = 0o755
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			return err
		}
	}
	hintTask := filepath.Join(dir, "tasks", "sample-add")
	hintEval := filepath.Join(dir, "eval.yaml")
	if dir == "." {
		hintTask = filepath.Join("tasks", "sample-add")
		hintEval = "eval.yaml"
	}
	fmt.Fprintf(deps.Stdout, "Initialized %s\nNext: dfs-eval verify-task %s && dfs-eval run %s\n", absDir, hintTask, hintEval)
	return nil
}

func cmdRun(args []string, deps Deps) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(deps.Stderr)
	resumeID := fs.String("resume", "", "resume an existing run ID")
	jsonOut := fs.Bool("json", false, "output JSON report")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"resume": true})); err != nil {
		return err
	}
	cfgPath := "eval.yaml"
	if fs.NArg() > 0 {
		cfgPath = fs.Arg(0)
	}
	cfg, err := LoadEvalConfig(cfgPath)
	if err != nil {
		return err
	}
	trialDur, verifyDur, err := cfg.parseDurations()
	if err != nil {
		return err
	}
	trialBudget, totalBudget, err := cfg.parseBudgets()
	if err != nil {
		return err
	}
	overrides, err := cfg.parsePriceOverrides()
	if err != nil {
		return err
	}
	tasks, err := loadTasks(cfg)
	if err != nil {
		return err
	}
	variants, _, err := loadVariants(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	upstream := deps.Upstream
	if upstream == nil {
		variants, err = resolveVariantUpstreams(ctx, cfg, variants)
		if err != nil {
			return err
		}
		if len(variants) > 0 {
			upstream = variants[0].Upstream
		}
	}
	cat, err := meter.NewPriceCatalog(overrides, upstream)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.resolvePath(cfg.Store))
	if err != nil {
		return err
	}
	defer st.Close()

	runID := strings.TrimSpace(*resumeID)
	if runID == "" {
		runID = fmt.Sprintf("run-%s", time.Now().UTC().Format("20060102-150405"))
	}
	cfgSum := sha256.Sum256(cfg.RawYAML)
	var onEvent func(engine.Event)
	if !*jsonOut {
		onEvent = func(ev engine.Event) {
			switch ev.Kind {
			case "preflight":
				fmt.Fprintf(deps.Stderr, "[preflight] %s\n", ev.Message)
			case "trial_done":
				if ev.Status != engine.StatusPassed && ev.Message != "" {
					fmt.Fprintf(deps.Stderr, "[%s] %s / %s (r%d) $%s — %s\n", ev.Status, ev.TaskID, ev.Variant, ev.Repeat, meter.FormatNanoUSD(ev.CostNanoUSD), ev.Message)
				} else {
					fmt.Fprintf(deps.Stderr, "[%s] %s / %s (r%d) $%s\n", ev.Status, ev.TaskID, ev.Variant, ev.Repeat, meter.FormatNanoUSD(ev.CostNanoUSD))
				}
			case "budget_stop":
				fmt.Fprintf(deps.Stderr, "[budget_stop] %s / %s (r%d)\n", ev.TaskID, ev.Variant, ev.Repeat)
			}
		}
	}

	runner := engine.NewRunner(st, deps.Sandbox)
	report, runErr := runner.Run(ctx, engine.RunSpec{
		RunID:               runID,
		Name:                cfg.Name,
		ConfigDigest:        hex.EncodeToString(cfgSum[:]),
		ConfigYAML:          cfg.RawYAML,
		Tasks:               tasks,
		Variants:            variants,
		Schedule:            cfg.Schedule,
		Image:               cfg.Image,
		ExpectedImageDigest: cfg.ImageDigest,
		Repeats:             cfg.Repeats,
		Jobs:                cfg.Jobs,
		MaxRetries:          cfg.Retries,
		TrialTimeout:        trialDur,
		VerifyTimeout:       verifyDur,
		MemoryMB:            cfg.MemoryMB,
		CPUs:                cfg.CPUs,
		MaxTrialNanoUSD:     trialBudget,
		MaxTotalNanoUSD:     totalBudget,
		Guard:               cfg.RequestGuard,
		Catalog:             cat,
		Upstream:            upstream,
		GatewayHost:         cfg.GatewayHost,
		Resume:              strings.TrimSpace(*resumeID) != "",
		AllowUnpriced:       cfg.AllowUnpriced,
	}, onEvent)
	if runErr != nil {
		return runErr
	}
	if *jsonOut {
		return writeJSON(deps.Stdout, map[string]any{
			"run_id":              report.Run.ID,
			"status":              report.Run.Status,
			"total_trials":        report.TotalTrials,
			"passed_trials":       report.PassedTrials,
			"failed_trials":       report.FailedTrials,
			"error_trials":        report.ErrorTrials,
			"missing_trials":      report.MissingTrials,
			"total_cost_usd":      meter.FormatNanoUSD(report.TotalCostNanoUSD),
			"unknown_cost_trials": report.UnknownCostTrials,
			"budget_stopped":      report.BudgetStopped,
			"image_digest":        report.ImageDigest,
		})
	}
	snap, err := st.LoadRun(context.Background(), report.Run.ID)
	if err != nil {
		return err
	}
	costSuffix := ""
	if report.UnknownCostTrials > 0 {
		costSuffix = fmt.Sprintf(" (unknown cost trials: %d)", report.UnknownCostTrials)
	}
	fmt.Fprintf(deps.Stdout, "Run: %s (%s)  Cost: $%s%s\n\n", report.Run.ID, report.Run.Status, meter.FormatNanoUSD(report.TotalCostNanoUSD), costSuffix)
	printVariantTable(deps.Stdout, engine.SummarizeVariants(snap))
	return nil
}

func cmdCompare(args []string, deps Deps) error {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	fs.SetOutput(deps.Stderr)
	storeDir := fs.String("store", ".dfs-eval-store", "store directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"store": true})); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("compare requires <run-a> [run-b]")
	}
	st, err := store.OpenReadOnly(*storeDir)
	if err != nil {
		return err
	}
	defer st.Close()

	snapA, err := st.LoadRun(context.Background(), fs.Arg(0))
	if err != nil {
		return err
	}
	if fs.NArg() == 1 {
		summary := engine.SummarizeVariants(snapA)
		if *jsonOut {
			return writeJSON(deps.Stdout, summary)
		}
		printVariantTable(deps.Stdout, summary)
		return nil
	}
	snapB, err := st.LoadRun(context.Background(), fs.Arg(1))
	if err != nil {
		return err
	}
	cmp := engine.Compare(snapA, snapB)
	if *jsonOut {
		return writeJSON(deps.Stdout, cmp)
	}
	fmt.Fprintf(deps.Stdout, "Compare %s vs %s\n", cmp.RunA, cmp.RunB)
	fmt.Fprintf(deps.Stdout, "Wins A: %d | Wins B: %d | Ties: %d | Cost A: $%s | Cost B: $%s\n",
		cmp.WinsA, cmp.WinsB, cmp.Ties, meter.FormatNanoUSD(cmp.TotalCostANano), meter.FormatNanoUSD(cmp.TotalCostBNano))
	return nil
}

func cmdInspect(args []string, deps Deps) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(deps.Stderr)
	storeDir := fs.String("store", ".dfs-eval-store", "store directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"store": true})); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("inspect requires <run-id>[/<task>/<variant>]")
	}
	parts := strings.Split(fs.Arg(0), "/")
	runID := parts[0]
	var taskID, variant string
	if len(parts) >= 2 {
		taskID = parts[1]
	}
	if len(parts) >= 3 {
		variant = parts[2]
	}
	st, err := store.OpenReadOnly(*storeDir)
	if err != nil {
		return err
	}
	defer st.Close()
	snap, err := st.LoadRun(context.Background(), runID)
	if err != nil {
		return err
	}
	items := engine.Inspect(snap, taskID, variant)
	if *jsonOut {
		return writeJSON(deps.Stdout, items)
	}
	for _, it := range items {
		costStr := "$0"
		if it.Trial.CostNanoUSD != nil {
			costStr = "$" + meter.FormatNanoUSD(*it.Trial.CostNanoUSD)
		}
		fmt.Fprintf(deps.Stdout, "=== %s / %s (r%d) [%s] %s ===\n", it.Trial.TaskID, it.Trial.Variant, it.Trial.Repeat, it.Trial.Status, costStr)
		if it.Trial.FailureReason != "" {
			fmt.Fprintf(deps.Stdout, "Reason: %s\n", it.Trial.FailureReason)
		}
		if it.Trial.EnvAuditJSON != "" {
			fmt.Fprintf(deps.Stdout, "EnvAudit: %s\n", it.Trial.EnvAuditJSON)
		}
		if it.Trial.PatchDigest != "" {
			if patch, err := st.GetBlob(it.Trial.PatchDigest); err == nil {
				fmt.Fprintf(deps.Stdout, "--- candidate.patch ---\n%s\n", string(patch))
			}
		}
		if it.Trial.VerifierOutputDigest != "" {
			if out, err := st.GetBlob(it.Trial.VerifierOutputDigest); err == nil {
				fmt.Fprintf(deps.Stdout, "--- verifier output ---\n%s\n", string(out))
			}
		}
		if len(it.Charges) > 0 {
			fmt.Fprintf(deps.Stdout, "Requests: %d\n", len(it.Charges))
			for _, c := range it.Charges {
				cStr := "unknown"
				if c.CostNanoUSD != nil {
					cStr = "$" + meter.FormatNanoUSD(*c.CostNanoUSD)
				}
				extra := ""
				if c.StatusCode != 200 {
					extra += fmt.Sprintf(" status=%d", c.StatusCode)
				}
				if c.Error != "" {
					extra += fmt.Sprintf(" err=%s", c.Error)
				}
				fmt.Fprintf(deps.Stdout, "  - %s [%s] %s in=%d out=%d cost=%s%s\n", c.LocalRequestID, c.Protocol, c.ServedModel, c.InputTokens, c.OutputTokens, cStr, extra)
			}
		}
		for _, rc := range it.Rescores {
			fmt.Fprintf(deps.Stdout, "Rescore [%s]: %s (%s)\n", rc.ScorerName, rc.Status, rc.FailureReason)
		}
	}
	return nil
}

func cmdRescore(args []string, deps Deps) error {
	fs := flag.NewFlagSet("rescore", flag.ContinueOnError)
	fs.SetOutput(deps.Stderr)
	scorerName := fs.String("scorer", "rescore", "scorer label")
	storeDir := fs.String("store", "", "override store directory")
	taskFilter := fs.String("task", "", "only rescore this task id")
	variant := fs.String("variant", "", "only rescore this variant")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"scorer": true, "store": true, "task": true, "variant": true})); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("rescore requires <run-id> [eval.yaml]")
	}
	runID := fs.Arg(0)
	cfgPath := "eval.yaml"
	if fs.NArg() >= 2 {
		cfgPath = fs.Arg(1)
	}
	cfg, err := LoadEvalConfig(cfgPath)
	if err != nil {
		return err
	}
	_, verifyDur, err := cfg.parseDurations()
	if err != nil {
		return err
	}
	tasks, err := loadTasks(cfg)
	if err != nil {
		return err
	}
	taskMap := make(map[string]engine.Task, len(tasks))
	for _, t := range tasks {
		taskMap[t.ID] = t
	}
	sPath := cfg.resolvePath(cfg.Store)
	if strings.TrimSpace(*storeDir) != "" {
		sPath = *storeDir
	}
	st, err := store.Open(sPath)
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rescores, err := engine.Rescore(ctx, st, deps.Sandbox, taskMap, runID, engine.RescoreOptions{
		ScorerName: *scorerName,
		Image:      cfg.Image,
		Timeout:    verifyDur,
		TaskFilter: *taskFilter,
		Variant:    *variant,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(deps.Stdout, rescores)
	}
	fmt.Fprintf(deps.Stdout, "Rescored %d trials offline ($0.00 LLM spend)\n", len(rescores))
	for _, r := range rescores {
		fmt.Fprintf(deps.Stdout, "  %s / %s (r%d) -> %s\n", r.TaskID, r.Variant, r.Repeat, r.Status)
	}
	return nil
}

func cmdVerifyTask(args []string, deps Deps) error {
	fs := flag.NewFlagSet("verify-task", flag.ContinueOnError)
	fs.SetOutput(deps.Stderr)
	image := fs.String("image", "python:3.12-slim", "container image")
	timeout := fs.Duration("timeout", 3*time.Minute, "verification timeout")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"image": true, "timeout": true})); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("verify-task requires <task-dir>")
	}
	task, err := engine.LoadTask(fs.Arg(0))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := engine.VerifyTask(ctx, deps.Sandbox, task, *image, *timeout)
	if *jsonOut {
		_ = writeJSON(deps.Stdout, rep)
		return err
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(deps.Stdout, "PASS verify-task %s (baseline=%s, gold=%s)\n", rep.TaskID, rep.BaselineStatus, rep.GoldStatus)
	return nil
}

func loadTasks(cfg EvalConfig) ([]engine.Task, error) {
	if len(cfg.Tasks) == 0 {
		return nil, errors.New("eval.yaml has no tasks")
	}
	out := make([]engine.Task, 0, len(cfg.Tasks))
	for _, rel := range cfg.Tasks {
		t, err := engine.LoadTask(cfg.resolvePath(rel))
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func loadVariants(cfg EvalConfig) ([]engine.VariantSpec, string, error) {
	if len(cfg.Variants) == 0 {
		return nil, "", errors.New("eval.yaml has no variants")
	}
	out := make([]engine.VariantSpec, 0, len(cfg.Variants))
	firstProto := ""
	for _, vc := range cfg.Variants {
		agent, err := loadAgent(vc.Agent, cfg.BaseDir, vc)
		if err != nil {
			return nil, "", err
		}
		if firstProto == "" {
			firstProto = agent.Protocol
		}
		var ov *engine.Overlay
		if strings.TrimSpace(vc.Overlay) != "" {
			loaded, oErr := engine.LoadOverlay(vc.Name, cfg.resolvePath(vc.Overlay))
			if oErr != nil {
				return nil, "", oErr
			}
			ov = &loaded
		}
		model := strings.TrimSpace(vc.Model)
		if model == "" {
			model = strings.TrimSpace(cfg.Model)
		}
		out = append(out, engine.VariantSpec{
			RequireModelMatch: vc.RequireModelMatch,
			RequirePiStop:     vc.RequirePiStop,
			Name:              vc.Name,
			Agent:             agent,
			Overlay:           ov,
			PromptPrefix:      vc.PromptPrefix,
			Model:             model,
			EnvAudit:          vc.EnvAudit,
		})
	}
	return out, firstProto, nil
}

func printVariantTable(w io.Writer, rows []engine.VariantSummary) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "VARIANT\tPASS\tFAIL\tERR\tMISS\tRATE\tCOST")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d%%\t$%s\n",
			r.Variant, r.Passed, r.Failed, r.Errors, r.Missing, r.PassRatePct, meter.FormatNanoUSD(r.TotalCostNano))
	}
	_ = tw.Flush()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
