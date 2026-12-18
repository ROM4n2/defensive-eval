package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

// VariantSpec defines one experimental arm (agent + optional frozen overlay + optional prompt prefix).
type VariantSpec struct {
	Name         string
	Agent        AgentSpec
	Overlay      *Overlay
	PromptPrefix string
	Model        string
	EnvAudit     EnvAuditRule
}

// RunSpec configures an evaluation matrix execution.
type RunSpec struct {
	RunID               string
	Name                string
	ConfigDigest        string
	ConfigYAML          []byte
	Tasks               []Task
	Variants            []VariantSpec
	Image               string
	ExpectedImageDigest string
	Repeats             int
	Jobs                int
	MaxRetries          int
	TrialTimeout        time.Duration
	VerifyTimeout       time.Duration
	MemoryMB            int
	CPUs                string
	MaxTrialNanoUSD     int64
	MaxTotalNanoUSD     int64
	Catalog             *meter.PriceCatalog
	Upstream            meter.UpstreamProvider
	GatewayHost         string
	Resume              bool
	AllowUnpriced       bool
}

// Event reports live trial lifecycle updates to CLI renderers.
type Event struct {
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"` // "preflight" | "trial_start" | "trial_done" | "budget_stop"
	TaskID      string    `json:"task_id,omitempty"`
	Variant     string    `json:"variant,omitempty"`
	Repeat      int       `json:"repeat,omitempty"`
	Status      string    `json:"status,omitempty"`
	Message     string    `json:"message,omitempty"`
	CostNanoUSD int64     `json:"cost_nano_usd,omitempty"`
}

// RunReport summarizes a completed or interrupted run derived from deduplicated SQLite rows.
type RunReport struct {
	Run               store.RunRecord
	Trials            []store.TrialRecord
	Rescores          []store.RescoreRecord
	TotalTrials       int
	PassedTrials      int
	FailedTrials      int
	ErrorTrials       int
	TotalCostNanoUSD  int64
	UnknownCostTrials int
	BudgetStopped     bool
	ImageDigest       string
}

type trialKey struct {
	taskID  string
	variant string
	repeat  int
}

type trialJob struct {
	task    Task
	variant VariantSpec
	repeat  int
}

// Runner orchestrates preflight validation, bounded concurrency, metering,
// adversarial isolation, and absolute-progress SQLite persistence.
type Runner struct {
	Store   *store.Store
	Sandbox sandbox.Runner
}

// NewRunner constructs a Runner wired to L1 store and sandbox implementations.
func NewRunner(st *store.Store, sb sandbox.Runner) *Runner {
	return &Runner{Store: st, Sandbox: sb}
}

// Run executes (or resumes) the evaluation matrix silently performing preflight checks first.
func (r *Runner) Run(ctx context.Context, spec RunSpec, onEvent func(Event)) (RunReport, error) {
	if err := r.validateSpec(&spec); err != nil {
		return RunReport{}, err
	}
	emit := func(ev Event) {
		if onEvent != nil {
			ev.Time = time.Now().UTC()
			onEvent(ev)
		}
	}

	// Silent automatic preflight: inspect image digest & fail closed on drift.
	var imgDigest string
	var err error
	if spec.ExpectedImageDigest != "" {
		if err = r.Sandbox.VerifyImage(ctx, spec.Image, spec.ExpectedImageDigest); err != nil {
			return RunReport{}, Permanent(err)
		}
		imgDigest = spec.ExpectedImageDigest
	} else {
		imgDigest, err = r.Sandbox.InspectImage(ctx, spec.Image)
		if err != nil {
			return RunReport{}, Permanent(err)
		}
	}

	// Fail closed before starting paid runs if any variant's model lacks pricing.
	if spec.Catalog != nil && !spec.AllowUnpriced {
		for _, v := range spec.Variants {
			m := effectiveModel(v)
			if m != "" {
				if _, pErr := spec.Catalog.MustLookup(ctx, m); pErr != nil {
					return RunReport{}, Permanent(pErr)
				}
			}
		}
	}

	var maxTotalPtr *int64
	if spec.MaxTotalNanoUSD > 0 {
		v := spec.MaxTotalNanoUSD
		maxTotalPtr = &v
	}
	if err := r.Store.CreateRun(ctx, store.RunRecord{
		ID:              spec.RunID,
		Name:            spec.Name,
		ConfigDigest:    spec.ConfigDigest,
		ConfigYAML:      spec.ConfigYAML,
		MaxTotalNanoUSD: maxTotalPtr,
		Status:          "running",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		return RunReport{}, err
	}
	emit(Event{Kind: "preflight", Message: fmt.Sprintf("image=%s digest=%s", spec.Image, shortDigest(imgDigest))})

	// Absolute progress semantics: load already-terminal trials from SQLite.
	existing := map[trialKey]store.TrialRecord{}
	var spent atomic.Int64
	if snap, loadErr := r.Store.LoadRun(ctx, spec.RunID); loadErr == nil {
		for _, tr := range snap.Trials {
			if tr.CostNanoUSD != nil {
				spent.Add(*tr.CostNanoUSD)
			}
			if isTerminalStatus(tr.Status) {
				existing[trialKey{tr.TaskID, tr.Variant, tr.Repeat}] = tr
			}
		}
	}

	var jobs []trialJob
	for _, task := range spec.Tasks {
		for _, variant := range spec.Variants {
			for rep := 1; rep <= spec.Repeats; rep++ {
				if spec.Resume {
					if _, done := existing[trialKey{task.ID, variant.Name, rep}]; done {
						continue
					}
				}
				jobs = append(jobs, trialJob{task: task, variant: variant, repeat: rep})
			}
		}
	}

	var budgetStopped atomic.Bool
	jobCh := make(chan trialJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var wg sync.WaitGroup
	var firstErrMu sync.Mutex
	var firstErr error
	recordErr := func(e error) {
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		firstErrMu.Unlock()
	}

	workers := min(spec.Jobs, max(1, len(jobs)))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if ctx.Err() != nil {
					tr := store.TrialRecord{
						RunID:         spec.RunID,
						TaskID:        job.task.ID,
						Variant:       job.variant.Name,
						Repeat:        job.repeat,
						Status:        StatusCancelled,
						FailureReason: ctx.Err().Error(),
						FinishedAt:    time.Now().UTC(),
					}
					_ = r.recordTrialDetached(tr)
					continue
				}
				if spec.MaxTotalNanoUSD > 0 && spent.Load() >= spec.MaxTotalNanoUSD {
					budgetStopped.Store(true)
					tr := store.TrialRecord{
						RunID:         spec.RunID,
						TaskID:        job.task.ID,
						Variant:       job.variant.Name,
						Repeat:        job.repeat,
						Status:        StatusBudgetExceeded,
						FailureReason: "run-wide max budget reached",
						FinishedAt:    time.Now().UTC(),
					}
					_ = r.recordTrialDetached(tr)
					emit(Event{Kind: "budget_stop", TaskID: job.task.ID, Variant: job.variant.Name, Repeat: job.repeat, Status: StatusBudgetExceeded})
					continue
				}
				emit(Event{Kind: "trial_start", TaskID: job.task.ID, Variant: job.variant.Name, Repeat: job.repeat})
				tr, err := r.executeTrialWithRetries(ctx, spec, job)
				if err != nil {
					recordErr(err)
				}
				if tr.CostNanoUSD != nil {
					newTotal := spent.Add(*tr.CostNanoUSD)
					if spec.MaxTotalNanoUSD > 0 && newTotal >= spec.MaxTotalNanoUSD {
						budgetStopped.Store(true)
					}
				}
				if recErr := r.recordTrialDetached(tr); recErr != nil {
					recordErr(recErr)
				}
				costVal := int64(0)
				if tr.CostNanoUSD != nil {
					costVal = *tr.CostNanoUSD
				}
				emit(Event{
					Kind:        "trial_done",
					TaskID:      job.task.ID,
					Variant:     job.variant.Name,
					Repeat:      job.repeat,
					Status:      tr.Status,
					Message:     tr.FailureReason,
					CostNanoUSD: costVal,
				})
			}
		}()
	}
	wg.Wait()

	finalStatus := "done"
	if ctx.Err() != nil {
		finalStatus = "cancelled"
	} else if budgetStopped.Load() {
		finalStatus = "budget_stopped"
	}
	detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = r.Store.UpdateRunStatus(detCtx, spec.RunID, finalStatus)
	cancel()

	snap, loadErr := r.Store.LoadRun(context.Background(), spec.RunID)
	if loadErr != nil {
		return RunReport{}, errors.Join(firstErr, loadErr)
	}
	report := buildRunReport(snap, imgDigest, budgetStopped.Load())
	return report, firstErr
}

func (r *Runner) validateSpec(spec *RunSpec) error {
	if r.Store == nil || r.Sandbox == nil {
		return Permanent(errors.New("runner requires non-nil store and sandbox"))
	}
	if strings.TrimSpace(spec.RunID) == "" {
		spec.RunID = fmt.Sprintf("run-%s", time.Now().UTC().Format("20060102-150405"))
	}
	if strings.TrimSpace(spec.Name) == "" {
		spec.Name = spec.RunID
	}
	if len(spec.Tasks) == 0 {
		return Permanent(fmt.Errorf("%w: no tasks configured", ErrTaskInvalid))
	}
	if len(spec.Variants) == 0 {
		return Permanent(fmt.Errorf("%w: no variants configured", ErrAgentInvalid))
	}
	if strings.TrimSpace(spec.Image) == "" {
		return Permanent(fmt.Errorf("%w: container image is required", sandbox.ErrInvalidSpec))
	}
	if spec.Upstream == nil {
		return Permanent(fmt.Errorf("%w: upstream provider is required", meter.ErrInvalidConfig))
	}
	for _, v := range spec.Variants {
		if strings.TrimSpace(v.Name) == "" {
			return Permanent(fmt.Errorf("%w: variant missing name", ErrAgentInvalid))
		}
		if err := ValidateAgentSpec(v.Agent); err != nil {
			return err
		}
	}
	if spec.Repeats <= 0 {
		spec.Repeats = 1
	}
	if spec.Jobs <= 0 {
		spec.Jobs = 1
	}
	if spec.TrialTimeout <= 0 {
		spec.TrialTimeout = 5 * time.Minute
	}
	if spec.VerifyTimeout <= 0 {
		spec.VerifyTimeout = 3 * time.Minute
	}
	if strings.TrimSpace(spec.GatewayHost) == "" {
		spec.GatewayHost = "host.docker.internal"
	}
	return nil
}

func (r *Runner) executeTrialWithRetries(ctx context.Context, spec RunSpec, job trialJob) (store.TrialRecord, error) {
	var last store.TrialRecord
	for attempt := 0; attempt <= spec.MaxRetries; attempt++ {
		tr, err := r.executeSingleTrial(ctx, spec, job)
		last = tr
		if err == nil || tr.Status == StatusPassed || tr.Status == StatusFailed || tr.Status == StatusTimeout || tr.Status == StatusBudgetExceeded || tr.Status == StatusCancelled || IsPermanent(err) {
			return tr, nil
		}
		if attempt == spec.MaxRetries {
			return tr, nil
		}
	}
	return last, nil
}

func (r *Runner) executeSingleTrial(ctx context.Context, spec RunSpec, job trialJob) (tr store.TrialRecord, retErr error) {
	started := time.Now()
	tr = store.TrialRecord{
		RunID:      spec.RunID,
		TaskID:     job.task.ID,
		Variant:    job.variant.Name,
		Repeat:     job.repeat,
		Status:     StatusInfraError,
		FinishedAt: time.Now().UTC(),
	}
	model := effectiveModel(job.variant)
	ttlSec := max(int64(60), int64(spec.TrialTimeout.Seconds())+60)
	maxTrialNano := spec.MaxTrialNanoUSD
	if maxTrialNano <= 0 && spec.MaxTotalNanoUSD > 0 {
		maxTrialNano = spec.MaxTotalNanoUSD
	}

	ephemKey, err := spec.Upstream.IssueKey(ctx, model, maxTrialNano, ttlSec)
	if err != nil {
		tr.FailureReason = "issue upstream key: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, err
	}
	defer func() {
		detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = spec.Upstream.RevokeKey(detCtx, ephemKey.ID)
	}()

	proxy, err := meter.StartProxy(meter.ProxyConfig{
		ListenAddr:    "0.0.0.0:0",
		UpstreamBase:  spec.Upstream.BaseURL(),
		UpstreamKey:   ephemKey.Secret,
		DefaultModel:  model,
		AttemptToken:  fmt.Sprintf("%s-%s-%s-r%d", spec.RunID, sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat),
		Catalog:       spec.Catalog,
		AllowUnpriced: spec.AllowUnpriced,
		MaxNanoUSD:    spec.MaxTrialNanoUSD,
	})
	if err != nil {
		tr.FailureReason = "start metering proxy: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, err
	}

	// Ensure proxy drains and charges are persisted using detached context on exit.
	flushProxy := func() {
		detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = proxy.Close(detCtx)
		charges := proxy.Charges()
		var total int64
		hasUnknown := false
		for _, c := range charges {
			if c.CostNanoUSD != nil {
				total += *c.CostNanoUSD
			} else if c.StatusCode == 200 {
				hasUnknown = true
			}
			_ = r.Store.AppendCharge(detCtx, store.ChargeRow{
				RunID:            spec.RunID,
				TaskID:           job.task.ID,
				Variant:          job.variant.Name,
				Repeat:           job.repeat,
				LocalRequestID:   c.LocalRequestID,
				Protocol:         c.Protocol,
				UpstreamID:       c.UpstreamID,
				RequestedModel:   c.RequestedModel,
				ServedModel:      c.ServedModel,
				InputTokens:      c.Usage.InputTokens,
				OutputTokens:     c.Usage.OutputTokens,
				CacheReadTokens:  c.Usage.CacheReadTokens,
				CacheWriteTokens: c.Usage.CacheWriteTokens,
				CostNanoUSD:      c.CostNanoUSD,
				StatusCode:       c.StatusCode,
				DurationMS:       c.DurationMS,
				Error:            c.Error,
				CreatedAt:        time.Now().UTC(),
			})
		}
		if len(charges) > 0 || total > 0 {
			costCopy := total
			tr.CostNanoUSD = &costCopy
			tr.CostUnknown = hasUnknown
		} else {
			zero := int64(0)
			tr.CostNanoUSD = &zero
		}
	}
	defer flushProxy()

	// Stage clean workspace copy & pristine baseline snapshot (never contains hidden/ or verify).
	tmpRoot, err := os.MkdirTemp("", "dfs-trial-*")
	if err != nil {
		tr.FailureReason = err.Error()
		return tr, err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	baseCopy := filepath.Join(tmpRoot, "baseline")
	workDir := filepath.Join(tmpRoot, "workspace")
	if err := job.task.MaterializeWorkspace(baseCopy); err != nil {
		tr.FailureReason = err.Error()
		return tr, Permanent(err)
	}
	if err := sandbox.CopyDir(baseCopy, workDir); err != nil {
		tr.FailureReason = err.Error()
		return tr, Permanent(err)
	}

	mounts := []sandbox.Mount{{HostDir: workDir, ContainerDir: "/workspace", ReadOnly: false}}
	overlayContDir := ""
	if job.variant.Overlay != nil {
		overlayDir := filepath.Join(tmpRoot, "overlay")
		if err := job.variant.Overlay.Materialize(overlayDir); err != nil {
			tr.FailureReason = err.Error()
			return tr, Permanent(err)
		}
		overlayContDir = "/overlay"
		mounts = append(mounts, sandbox.Mount{HostDir: overlayDir, ContainerDir: overlayContDir, ReadOnly: true})
	}

	prompt := job.task.Prompt
	prefix := firstNonEmpty(job.variant.PromptPrefix, job.variant.Agent.PromptPrefix)
	if prefix != "" {
		prompt = prefix + "\n\n" + prompt
	}
	proxyBase := proxy.ContainerBaseURL(spec.GatewayHost) + job.variant.Agent.BaseURLSuffix
	cmd, env, cfgContents, err := RenderAgentExecution(job.variant.Agent, TemplateVars{
		BaseURL:    proxyBase,
		APIKey:     proxy.ProxyToken(),
		Model:      model,
		Prompt:     prompt,
		Workspace:  "/workspace",
		OverlayDir: overlayContDir,
	})
	if err != nil {
		tr.FailureReason = err.Error()
		return tr, Permanent(err)
	}
	cfgIdx := 0
	for contPath, content := range cfgContents {
		cfgIdx++
		hostCfgDir := filepath.Join(tmpRoot, fmt.Sprintf("cfg-%d", cfgIdx))
		if err := os.MkdirAll(hostCfgDir, 0o755); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		hostCfgFile := filepath.Join(hostCfgDir, filepath.Base(contPath))
		if err := os.WriteFile(hostCfgFile, content, 0o600); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		mounts = append(mounts, sandbox.Mount{HostDir: hostCfgFile, ContainerDir: contPath, ReadOnly: true})
	}

	// Pre-run EnvAudit (fail-closed permanent INFRA_ERROR on contamination or missing overlay).
	auditRule := MergeEnvAudit(job.variant.Agent.Audit, job.variant.EnvAudit)
	if auditRule.HasChecks() {
		auditRes, aErr := runEnvAudit(ctx, r.Sandbox, fmt.Sprintf("audit-%s-%s-r%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat), spec.Image, mounts, env, auditRule, 30*time.Second)
		if b, mErr := json.Marshal(auditRes); mErr == nil {
			tr.EnvAuditJSON = string(b)
		}
		if aErr != nil || !auditRes.Passed {
			tr.Status = StatusInfraError
			tr.FailureReason = ErrEnvAuditFailed.Error()
			if auditRes.RawOutput != "" {
				tr.FailureReason += ": " + firstLine(auditRes.RawOutput)
			}
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, Permanent(ErrEnvAuditFailed)
		}
	}

	// Run Agent container (2-hop direct Docker).
	agentName := fmt.Sprintf("agent-%s-%s-r%d-%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, time.Now().UnixNano())
	agentRes, runErr := r.Sandbox.Run(ctx, sandbox.ContainerSpec{
		Name:      agentName,
		Image:     spec.Image,
		WorkDir:   "/workspace",
		Command:   cmd,
		Env:       env,
		Mounts:    mounts,
		Network:   sandbox.NetworkProxyOnly,
		MemoryMB:  spec.MemoryMB,
		CPUs:      spec.CPUs,
		Timeout:   spec.TrialTimeout,
	})
	tr.AgentContainer = agentRes.ContainerName

	if errors.Is(runErr, sandbox.ErrTimeout) || agentRes.TimedOut {
		tr.Status = StatusTimeout
		tr.FailureReason = "agent timed out"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		tr.Status = StatusCancelled
		tr.FailureReason = "run cancelled"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if errors.Is(runErr, sandbox.ErrInvalidSpec) || errors.Is(runErr, sandbox.ErrImageDrift) || errors.Is(runErr, sandbox.ErrCleanupFailed) {
		tr.Status = StatusInfraError
		tr.FailureReason = runErr.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, Permanent(runErr)
	}

	// Extract clean deterministic candidate.patch (ignoring .git and cache artifacts).
	patch, err := sandbox.DiffPatch(baseCopy, workDir)
	if err != nil {
		tr.Status = StatusInfraError
		tr.FailureReason = "extract candidate.patch: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, Permanent(err)
	}
	if len(patch) > 0 {
		pDigest, pErr := r.Store.PutBlob(patch)
		if pErr != nil {
			tr.FailureReason = "archive candidate.patch: " + pErr.Error()
			return tr, pErr
		}
		tr.PatchDigest = pDigest
	}

	if proxy.BudgetExceeded() {
		tr.Status = StatusBudgetExceeded
		tr.FailureReason = "trial hard budget cutoff triggered"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}

	// Score candidate.patch in a completely fresh --network=none Verifier container.
	scorer := ContainerScorer{Sandbox: r.Sandbox, Label: "container-verify"}
	scoreRes, sErr := scorer.Score(ctx, ScoreRequest{
		Task:           job.task,
		CandidatePatch: patch,
		Image:          spec.Image,
		Timeout:        spec.VerifyTimeout,
		MemoryMB:       spec.MemoryMB,
		CPUs:           spec.CPUs,
		Name:           fmt.Sprintf("verify-%s-%s-r%d-%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, time.Now().UnixNano()),
	})
	tr.VerifierContainer = scoreRes.VerifierContainer
	if outDigest, dErr := r.Store.PutBlob([]byte(scoreRes.Output)); dErr == nil {
		tr.VerifierOutputDigest = outDigest
	}
	tr.Status = scoreRes.Status
	if sErr != nil {
		tr.FailureReason = sErr.Error()
	} else if scoreRes.Status != StatusPassed {
		tr.FailureReason = firstLine(scoreRes.Output)
	}
	tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
	tr.FinishedAt = time.Now().UTC()
	return tr, sErr
}

func (r *Runner) recordTrialDetached(tr store.TrialRecord) error {
	detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.Store.RecordTrial(detCtx, tr)
}

func buildRunReport(snap store.RunSnapshot, imageDigest string, budgetStopped bool) RunReport {
	rep := RunReport{
		Run:           snap.Run,
		Trials:        snap.Trials,
		Rescores:      snap.Rescores,
		TotalTrials:   len(snap.Trials),
		BudgetStopped: budgetStopped || snap.Run.Status == "budget_stopped",
		ImageDigest:   imageDigest,
	}
	for _, tr := range snap.Trials {
		switch tr.Status {
		case StatusPassed:
			rep.PassedTrials++
		case StatusFailed:
			rep.FailedTrials++
		default:
			rep.ErrorTrials++
		}
		if tr.CostNanoUSD != nil {
			rep.TotalCostNanoUSD += *tr.CostNanoUSD
		}
		if tr.CostUnknown {
			rep.UnknownCostTrials++
		}
	}
	return rep
}

func effectiveModel(v VariantSpec) string {
	return firstNonEmpty(v.Model, v.Agent.DefaultModel)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "x"
	}
	if len(out) > 24 {
		return out[:24]
	}
	return out
}

func shortDigest(d string) string {
	if len(d) > 19 {
		return d[:19]
	}
	return d
}
