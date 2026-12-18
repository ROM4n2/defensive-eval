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
	"dfs-eval/internal/gateway"
	"dfs-eval/internal/harbor"
	"dfs-eval/internal/readiness"
	"dfs-eval/internal/store"
)

type cliDeps struct {
	coordinatorBackend      coordinator.Backend
	coordinatorKeyIssuer    coordinator.KeyIssuer
	coordinatorReconciler   coordinator.Reconciler
	harborCmdRunner         gateway.CommandRunner
	allowConcurrentSchedule bool
}

type magpieKeyAdapter struct {
	issuer *gateway.MagpieKeyIssuer
}

func (a magpieKeyAdapter) Issue(ctx context.Context, trialID, attemptToken, modelID string, maxNanoUSD, ttlSeconds int64) (coordinator.IssuedKey, error) {
	k, err := a.issuer.Issue(ctx, trialID, attemptToken, modelID, maxNanoUSD, ttlSeconds)
	if err != nil {
		return coordinator.IssuedKey{}, err
	}
	return coordinator.IssuedKey{KeyID: k.KeyID, Secret: k.Secret}, nil
}

func (a magpieKeyAdapter) Revoke(ctx context.Context, keyID string) error {
	return a.issuer.Revoke(ctx, keyID)
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	return runWithDeps(args, stdout, stderr, cliDeps{})
}

func runWithDeps(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		return errors.New("usage: dfs-eval <plan|preflight|run|resume|status|assess|readiness|store> ...")
	}
	switch args[0] {
	case "plan":
		return planCLI(args[1:], stdout)
	case "preflight":
		return preflightCLI(args[1:], stdout, stderr, deps)
	case "run":
		return runCLI(args[1:], stdout, stderr, deps)
	case "resume":
		return resumeCLI(args[1:], stdout, stderr, deps)
	case "status":
		return statusCLI(args[1:], stdout, stderr)
	case "assess":
		return assessCLI(args[1:], stdout)
	case "readiness":
		return readinessCLI(args[1:], stdout, stderr)
	case "store":
		return storeCLI(context.Background(), args[1:], stdout)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func planCLI(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: dfs-eval plan <plan.json>")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	var header struct {
		Version string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}
	switch header.Version {
	case "matrix/1":
		preview, err := core.PreviewMatrix(data)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(preview)
	case "eval/1":
		p, err := core.Parse(data)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(p)
	default:
		return fmt.Errorf("unsupported plan schema_version %q (expected eval/1 or matrix/1)", header.Version)
	}
}

func parsePlan(data []byte) (core.Plan, error) {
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
		return core.Plan{}, fmt.Errorf("unsupported plan schema_version %q", header.Version)
	}
}

func preflightCLI(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	fs.SetOutput(stderr)
	live := fs.Bool("live", false, "run live Harbor admission probe (zero-cost local endpoint)")
	allowPaid := fs.Bool("allow-paid", false, "admit plan with model-bound cells (probe itself remains zero-cost)")
	outPath := fs.String("out", "", "optional path to write JSON admission report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: dfs-eval preflight [--live] [--allow-paid] [--out FILE] <plan.json>")
	}
	data, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	plan, err := parsePlan(data)
	if err != nil {
		return err
	}
	cmdRunner := deps.harborCmdRunner
	if *live && cmdRunner == nil {
		cmdRunner = gateway.DefaultCommandRunner()
	}
	adm, probeErr := harbor.New(harbor.Config{
		CmdRunner:             cmdRunner,
		LiveAuthorized:        *live,
		ZeroCostOnly:          !*allowPaid,
		RequireGatewayTraffic: *live,
	}).Probe(context.Background(), plan)
	if raw, mErr := json.MarshalIndent(adm, "", "  "); mErr == nil {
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

func loadPriceTable(path string) (gateway.PriceTable, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read price table: %w", err)
	}
	var pt gateway.PriceTable
	if err := json.Unmarshal(raw, &pt); err != nil {
		return nil, fmt.Errorf("parse price table: %w", err)
	}
	return pt, nil
}

func runCLI(args []string, stdout, stderr io.Writer, deps cliDeps) (err error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeDir := fs.String("store", "", "store directory")
	runID := fs.String("run-id", "", "optional explicit run ID")
	admissionPath := fs.String("admission", "", "path to live Harbor admission JSON")
	gatewayURL := fs.String("gateway-url", "", "upstream gateway base URL for paid runs (e.g. http://127.0.0.1:3425)")
	priceTablePath := fs.String("price-table", "", "optional path to JSON price table for paid runs")
	jobs := fs.Int("jobs", 1, "bounded concurrency (default 1)")
	maxRetries := fs.Int("max-infra-retries", 0, "bounded retry limit for confirmed retryable infra errors")
	maxTotal := fs.Int64("max-total-nano-usd", -1, "optional run-wide total budget limit in nanoUSD")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*storeDir) == "" || fs.NArg() != 1 {
		return errors.New("usage: dfs-eval run --store <store-dir> [--admission FILE] [--gateway-url URL] [--price-table FILE] [--run-id ID] [--jobs 1] [--max-infra-retries N] [--max-total-nano-usd N] <plan.json>")
	}
	data, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	plan, err := parsePlan(data)
	if err != nil {
		return err
	}
	pt, err := loadPriceTable(*priceTablePath)
	if err != nil {
		return err
	}

	backend := deps.coordinatorBackend
	keyIssuer := deps.coordinatorKeyIssuer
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
				cmdRunner = gateway.DefaultCommandRunner()
			}
			hb, err := harbor.New(harbor.Config{
				CmdRunner:      cmdRunner,
				GatewayURL:     strings.TrimSpace(*gatewayURL),
				PriceTable:     pt,
				LiveAuthorized: true,
				ZeroCostOnly:   adm.ZeroCostEndpoint,
			}).CoordinatorBackend(plan, adm)
			if err != nil {
				return err
			}
			backend = hb
			if !adm.ZeroCostEndpoint && keyIssuer == nil && strings.TrimSpace(*gatewayURL) != "" {
				keyIssuer = magpieKeyAdapter{issuer: gateway.NewMagpieKeyIssuer("magpie", cmdRunner)}
			}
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
		KeyIssuer:       keyIssuer,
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

func resumeCLI(args []string, stdout, stderr io.Writer, deps cliDeps) (err error) {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeDir := fs.String("store", "", "store directory")
	admissionPath := fs.String("admission", "", "path to live Harbor admission JSON")
	gatewayURL := fs.String("gateway-url", "", "upstream gateway base URL for paid runs")
	priceTablePath := fs.String("price-table", "", "optional path to JSON price table for paid runs")
	jobs := fs.Int("jobs", 1, "bounded concurrency (default 1)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*storeDir) == "" || fs.NArg() != 1 {
		return errors.New("usage: dfs-eval resume --store <store-dir> [--admission FILE] [--gateway-url URL] [--price-table FILE] [--jobs 1] <run-id>")
	}
	if *jobs > 1 && (!deps.allowConcurrentSchedule || strings.TrimSpace(*admissionPath) != "") {
		return fmt.Errorf("%w: jobs=%d requires M14 readiness verification before enabling concurrent CLI runs", coordinator.ErrConcurrencyNotOpened, *jobs)
	}
	pt, err := loadPriceTable(*priceTablePath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	s, err := store.OpenStore(ctx, *storeDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	backend := deps.coordinatorBackend
	keyIssuer := deps.coordinatorKeyIssuer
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
				cmdRunner = gateway.DefaultCommandRunner()
			}
			hb, err := harbor.New(harbor.Config{
				CmdRunner:      cmdRunner,
				GatewayURL:     strings.TrimSpace(*gatewayURL),
				PriceTable:     pt,
				LiveAuthorized: true,
				ZeroCostOnly:   adm.ZeroCostEndpoint,
			}).CoordinatorBackend(rec.Plan, adm)
			if err != nil {
				return err
			}
			backend = hb
			if !adm.ZeroCostEndpoint && keyIssuer == nil && strings.TrimSpace(*gatewayURL) != "" {
				keyIssuer = magpieKeyAdapter{issuer: gateway.NewMagpieKeyIssuer("magpie", cmdRunner)}
			}
		} else if err := harbor.VerifyAdmission(rec.Plan, adm); err != nil {
			return err
		}
	}
	if backend == nil {
		return coordinator.ErrBackendUnconfigured
	}

	c := coordinator.New(s, backend, coordinator.Options{
		Jobs:       *jobs,
		KeyIssuer:  keyIssuer,
		Reconciler: deps.coordinatorReconciler,
	})
	prog, err := c.Resume(ctx, core.RunID(fs.Arg(0)))
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(prog)
}

func statusCLI(args []string, stdout, stderr io.Writer) (err error) {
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
