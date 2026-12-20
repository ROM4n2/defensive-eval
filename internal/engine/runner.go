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
	RequireModelMatch bool
	RequirePiStop     bool
	Name              string
	Agent             AgentSpec
	Overlay           *Overlay
	PromptPrefix      string
	Model             string
	EnvAudit          EnvAuditRule
	Upstream          meter.UpstreamProvider // optional per-variant override of RunSpec.Upstream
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
	Guard               *meter.RequestGuard
	Catalog             *meter.PriceCatalog
	Upstream            meter.UpstreamProvider
	GatewayHost         string
	Resume              bool
	AllowUnpriced       bool
	Schedule            []TrialSlot
}

// TrialSlot freezes one cell in an explicitly preregistered run order.
type TrialSlot struct {
	TaskID     string `json:"task_id" yaml:"task_id"`
	TaskDigest string `json:"task_digest" yaml:"task_digest"`
	Variant    string `json:"variant" yaml:"variant"`
	Repeat     int    `json:"repeat" yaml:"repeat"`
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
	Slot        int       `json:"slot,omitempty"`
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
	slot    int
}

func buildTrialJobs(spec RunSpec, existing map[trialKey]struct{}) ([]trialJob, error) {
	tasks := make(map[string]Task, len(spec.Tasks))
	for _, task := range spec.Tasks {
		tasks[task.ID] = task
	}
	variants := make(map[string]VariantSpec, len(spec.Variants))
	for _, variant := range spec.Variants {
		variants[variant.Name] = variant
	}
	var jobs []trialJob
	if len(spec.Schedule) == 0 {
		for _, task := range spec.Tasks {
			for _, variant := range spec.Variants {
				for repeat := 1; repeat <= spec.Repeats; repeat++ {
					key := trialKey{task.ID, variant.Name, repeat}
					if !spec.Resume || !hasTrialKey(existing, key) {
						jobs = append(jobs, trialJob{task: task, variant: variant, repeat: repeat})
					}
				}
			}
		}
		return jobs, nil
	}
	if spec.Jobs != 1 {
		return nil, fmt.Errorf("frozen schedule requires jobs=1")
	}
	want := len(spec.Tasks) * len(spec.Variants) * spec.Repeats
	if len(spec.Schedule) != want {
		return nil, fmt.Errorf("frozen schedule has %d slots, want %d", len(spec.Schedule), want)
	}
	seen := make(map[trialKey]struct{}, want)
	for i, slot := range spec.Schedule {
		task, ok := tasks[slot.TaskID]
		if !ok {
			return nil, fmt.Errorf("frozen schedule slot %d references unknown task %q", i+1, slot.TaskID)
		}
		if task.Digest != slot.TaskDigest {
			return nil, fmt.Errorf("frozen schedule slot %d task digest mismatch for %q", i+1, slot.TaskID)
		}
		variant, ok := variants[slot.Variant]
		if !ok {
			return nil, fmt.Errorf("frozen schedule slot %d references unknown variant %q", i+1, slot.Variant)
		}
		if slot.Repeat < 1 || slot.Repeat > spec.Repeats {
			return nil, fmt.Errorf("frozen schedule slot %d has invalid repeat %d", i+1, slot.Repeat)
		}
		key := trialKey{slot.TaskID, slot.Variant, slot.Repeat}
		if _, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("frozen schedule duplicates %s/%s/r%d", key.taskID, key.variant, key.repeat)
		}
		seen[key] = struct{}{}
		if !spec.Resume || !hasTrialKey(existing, key) {
			jobs = append(jobs, trialJob{task: task, variant: variant, repeat: slot.Repeat, slot: i + 1})
		}
	}
	return jobs, nil
}

func hasTrialKey(keys map[trialKey]struct{}, key trialKey) bool { _, ok := keys[key]; return ok }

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
	if len(spec.Schedule) > 0 {
		if _, err := buildTrialJobs(spec, nil); err != nil {
			return RunReport{}, Permanent(err)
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

	// Absolute progress semantics: load already-terminal trials and prior charge accounting from SQLite.
	existing := map[trialKey]struct{}{}
	priors := map[trialKey]trialPrior{}
	var spent atomic.Int64
	if snap, loadErr := r.Store.LoadRun(ctx, spec.RunID); loadErr != nil {
		return RunReport{}, loadErr
	} else {
		priors = computeTrialPriors(snap)
		for _, p := range priors {
			spent.Add(p.costNano)
		}
		for _, tr := range snap.Trials {
			if strings.HasPrefix(tr.FailureReason, errEvidence.Error()+": ") {
				return RunReport{}, fmt.Errorf("%w: unresolved %s/%s/%d; review before starting a new run", errEvidence, tr.TaskID, tr.Variant, tr.Repeat)
			}
			if isTerminalStatus(tr.Status) {
				existing[trialKey{tr.TaskID, tr.Variant, tr.Repeat}] = struct{}{}
			}
		}
	}

	jobs, err := buildTrialJobs(spec, existing)
	if err != nil {
		return RunReport{}, Permanent(err)
	}

	var budgetStopped atomic.Bool
	budgetCtx, cancelBudget := context.WithCancel(ctx)
	defer cancelBudget()

	jobCh := make(chan trialJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var wg sync.WaitGroup
	var firstErrMu sync.Mutex
	var firstErr error
	var evidenceHalt atomic.Bool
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
				if evidenceHalt.Load() {
					return
				}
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
					if recErr := r.recordTrialDetached(tr); recErr != nil {
						recordErr(recErr)
					}
					continue
				}
				if budgetStopped.Load() || (spec.MaxTotalNanoUSD > 0 && spent.Load() >= spec.MaxTotalNanoUSD) {
					budgetStopped.Store(true)
					cancelBudget()
					prior := priors[trialKey{job.task.ID, job.variant.Name, job.repeat}]
					var costPtr *int64
					if prior.costNano > 0 {
						c := prior.costNano
						costPtr = &c
					}
					tr := store.TrialRecord{
						RunID:         spec.RunID,
						TaskID:        job.task.ID,
						Variant:       job.variant.Name,
						Repeat:        job.repeat,
						Status:        StatusBudgetExceeded,
						FailureReason: "run-wide max budget reached",
						CostNanoUSD:   costPtr,
						CostUnknown:   prior.costUnknown,
						FinishedAt:    time.Now().UTC(),
					}
					if recErr := r.recordTrialDetached(tr); recErr != nil {
						recordErr(recErr)
					}
					emit(Event{Kind: "budget_stop", TaskID: job.task.ID, Variant: job.variant.Name, Repeat: job.repeat, Status: StatusBudgetExceeded})
					continue
				}
				emit(Event{Kind: "trial_start", TaskID: job.task.ID, Variant: job.variant.Name, Repeat: job.repeat, Slot: job.slot})
				prior := priors[trialKey{job.task.ID, job.variant.Name, job.repeat}]
				if spec.Guard != nil && prior.costUnknown {
					ev := fmt.Errorf("%w: unresolved prior billing evidence for %s/%s/r%d", errEvidence, job.task.ID, job.variant.Name, job.repeat)
					var costPtr *int64
					if prior.costNano > 0 {
						c := prior.costNano
						costPtr = &c
					}
					tr := store.TrialRecord{
						RunID:         spec.RunID,
						TaskID:        job.task.ID,
						Variant:       job.variant.Name,
						Repeat:        job.repeat,
						Status:        StatusInfraError,
						FailureReason: ev.Error(),
						CostNanoUSD:   costPtr,
						CostUnknown:   true,
						FinishedAt:    time.Now().UTC(),
					}
					evidenceHalt.Store(true)
					recordErr(ev)
					if recErr := r.recordTrialDetached(tr); recErr != nil {
						recordErr(recErr)
					}
					continue
				}
				tr, err := r.executeTrialWithRetries(budgetCtx, ctx, spec, job, prior, &spent, &budgetStopped, cancelBudget)
				if err != nil {
					evidenceHalt.Store(true)
					recordErr(err)
				}
				if recErr := r.recordTrialDetached(tr); recErr != nil {
					evidenceHalt.Store(true)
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

	detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	finalStatus := "done"
	if evidenceHalt.Load() {
		finalStatus = "incomplete"
	} else if ctx.Err() != nil {
		finalStatus = "cancelled"
	} else if budgetStopped.Load() {
		finalStatus = "budget_stopped"
	} else if preSnap, sErr := r.Store.LoadRun(detCtx, spec.RunID); sErr == nil {
		finalStatus = incompleteMatrixStatus(spec, preSnap)
	}
	if err := r.Store.UpdateRunStatus(detCtx, spec.RunID, finalStatus); err != nil {
		recordErr(err)
	}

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
	if spec.MaxRetries < 0 {
		return Permanent(fmt.Errorf("%w: max_retries must be >= 0, got %d", ErrAgentInvalid, spec.MaxRetries))
	}
	if spec.Repeats < 0 {
		return Permanent(fmt.Errorf("%w: repeats must be >= 0, got %d", ErrAgentInvalid, spec.Repeats))
	}
	if spec.Jobs < 0 {
		return Permanent(fmt.Errorf("%w: jobs must be >= 0, got %d", ErrAgentInvalid, spec.Jobs))
	}
	if spec.MemoryMB < 0 {
		return Permanent(fmt.Errorf("%w: memory_mb must be >= 0, got %d", sandbox.ErrInvalidSpec, spec.MemoryMB))
	}
	seenTasks := map[string]bool{}
	for _, t := range spec.Tasks {
		id := strings.TrimSpace(t.ID)
		if id == "" {
			return Permanent(fmt.Errorf("%w: task missing id", ErrTaskInvalid))
		}
		if seenTasks[id] {
			return Permanent(fmt.Errorf("%w: duplicate task id %q", ErrTaskInvalid, id))
		}
		seenTasks[id] = true
	}
	seenVariants := map[string]bool{}
	for _, v := range spec.Variants {
		name := strings.TrimSpace(v.Name)
		if name == "" {
			return Permanent(fmt.Errorf("%w: variant missing name", ErrAgentInvalid))
		}
		if seenVariants[name] {
			return Permanent(fmt.Errorf("%w: duplicate variant name %q", ErrAgentInvalid, name))
		}
		seenVariants[name] = true
		if v.RequireModelMatch && (effectiveModel(v) == "" || spec.Catalog == nil || spec.AllowUnpriced) {
			return Permanent(fmt.Errorf("%w: model matching requires a priced model", ErrAgentInvalid))
		}
		if v.RequireModelMatch && (spec.MaxTrialNanoUSD > 0 || spec.MaxTotalNanoUSD > 0) && spec.Guard == nil {
			return Permanent(fmt.Errorf("%w: strict paid run requires a request guard", ErrAgentInvalid))
		}
		if spec.Guard != nil && !v.RequireModelMatch {
			return Permanent(fmt.Errorf("%w: request guard requires require_model_match", ErrAgentInvalid))
		}
		if err := ValidateAgentSpec(v.Agent); err != nil {
			return err
		}
		if err := validateEnvAuditRule(v.EnvAudit); err != nil {
			return err
		}
		if effectiveUpstream(*spec, v) == nil {
			return Permanent(fmt.Errorf("%w: upstream provider is required for variant %q", meter.ErrInvalidConfig, name))
		}
	}
	if spec.Repeats == 0 {
		spec.Repeats = 1
	}
	if spec.Jobs == 0 {
		spec.Jobs = 1
	}
	if spec.Guard != nil {
		if spec.Catalog == nil || spec.AllowUnpriced {
			return Permanent(fmt.Errorf("%w: request guard requires a frozen price catalog", meter.ErrInvalidConfig))
		}
		if spec.MaxRetries != 0 {
			return Permanent(fmt.Errorf("%w: request guard requires max_retries=0", ErrAgentInvalid))
		}
		if spec.Jobs != 1 {
			return Permanent(fmt.Errorf("%w: request guard requires serial jobs=1", ErrAgentInvalid))
		}
		limit := minPositive(spec.MaxTrialNanoUSD, spec.MaxTotalNanoUSD)
		for _, v := range spec.Variants {
			if err := spec.Catalog.ValidateGuard(effectiveModel(v), *spec.Guard, limit); err != nil {
				return Permanent(fmt.Errorf("%w: %v", meter.ErrInvalidConfig, err))
			}
		}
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

func (r *Runner) executeTrialWithRetries(budgetCtx, parentCtx context.Context, spec RunSpec, job trialJob, prior trialPrior, spent *atomic.Int64, budgetStopped *atomic.Bool, cancelBudget context.CancelFunc) (store.TrialRecord, error) {
	var last store.TrialRecord
	totalCost := prior.costNano
	var totalDur int64
	anyUnknown := prior.costUnknown
	for attempt := 0; attempt <= spec.MaxRetries; attempt++ {
		tr, err := r.executeSingleTrial(budgetCtx, parentCtx, spec, job, prior, prior.nextAttempt+attempt, spent, budgetStopped, cancelBudget)
		if tr.CostNanoUSD != nil {
			totalCost += *tr.CostNanoUSD
		}
		totalDur += tr.DurationMS
		if tr.CostUnknown {
			anyUnknown = true
		}
		last = tr
		costCopy := totalCost
		last.CostNanoUSD = &costCopy
		last.CostUnknown = anyUnknown
		last.DurationMS = max(int64(1), totalDur)
		if errors.Is(err, errEvidence) {
			return last, err
		}

		if err == nil || tr.Status == StatusPassed || tr.Status == StatusFailed || tr.Status == StatusTimeout || tr.Status == StatusBudgetExceeded || tr.Status == StatusCancelled || IsPermanent(err) {
			return last, nil
		}
		if attempt == spec.MaxRetries {
			return last, nil
		}
	}
	return last, nil
}

func (r *Runner) executeSingleTrial(budgetCtx, parentCtx context.Context, spec RunSpec, job trialJob, prior trialPrior, attempt int, spent *atomic.Int64, budgetStopped *atomic.Bool, cancelBudget context.CancelFunc) (tr store.TrialRecord, retErr error) {
	started := time.Now()
	tr = store.TrialRecord{
		RunID:      spec.RunID,
		TaskID:     job.task.ID,
		Variant:    job.variant.Name,
		Repeat:     job.repeat,
		Status:     StatusInfraError,
		FinishedAt: time.Now().UTC(),
	}
	up := effectiveUpstream(spec, job.variant)
	model := effectiveModel(job.variant)
	ttlSec := max(int64(60), int64(spec.TrialTimeout.Seconds())+60)

	var remaining int64
	if spec.MaxTotalNanoUSD > 0 {
		rem := spec.MaxTotalNanoUSD - spent.Load()
		if rem <= 0 {
			budgetStopped.Store(true)
			cancelBudget()
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "run-wide max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		remaining = rem
	}
	var trialRemaining int64
	if spec.MaxTrialNanoUSD > 0 {
		trialRemaining = spec.MaxTrialNanoUSD - prior.costNano
		if trialRemaining <= 0 {
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "trial max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
	}
	maxProxyNano := minPositive(trialRemaining, remaining)

	ephemKey, err := up.IssueKey(budgetCtx, model, maxProxyNano, ttlSec)
	if err != nil {
		if parentCtx.Err() != nil {
			tr.Status = StatusCancelled
			tr.FailureReason = "run cancelled"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if budgetCtx.Err() != nil {
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "run-wide max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		tr.FailureReason = "issue upstream key: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, err
	}
	defer func() {
		detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if rErr := up.RevokeKey(detCtx, ephemKey.ID); rErr != nil {
			retErr = errors.Join(retErr, evidenceFailure(&tr, fmt.Errorf("revoke upstream key: %w", rErr)))
		}
	}()

	var intents atomic.Int64
	priorRequests := 0
	if spec.Guard != nil {
		priorRequests = prior.requests
	}
	proxy, err := meter.StartProxy(meter.ProxyConfig{
		ListenAddr:        "0.0.0.0:0",
		UpstreamBase:      up.BaseURL(),
		UpstreamKey:       ephemKey.Secret,
		DefaultModel:      model,
		RequireModelMatch: job.variant.RequireModelMatch,
		AttemptToken:      fmt.Sprintf("%s-%s-%s-r%d-a%d", spec.RunID, sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt),
		Catalog:           spec.Catalog,
		AllowUnpriced:     spec.AllowUnpriced,
		MaxNanoUSD:        maxProxyNano,
		Guard:             spec.Guard,
		PriorRequests:     priorRequests,
		OnIntent: func(_ context.Context, localReqID, source string) error {
			detCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.Store.AppendCharge(detCtx, store.ChargeRow{
				RunID:          tr.RunID,
				TaskID:         tr.TaskID,
				Variant:        tr.Variant,
				Repeat:         tr.Repeat,
				LocalRequestID: localReqID,
				Protocol:       strings.TrimPrefix(source, "meter:"),
				CreatedAt:      time.Now().UTC(),
			}); err != nil {
				return err
			}
			intents.Add(1)
			return nil
		},
		OnCharge: func(_ context.Context, rec meter.ChargeRecord) error {
			if rec.CostNanoUSD != nil && *rec.CostNanoUSD > 0 {
				newTotal := spent.Add(*rec.CostNanoUSD)
				if spec.MaxTotalNanoUSD > 0 && newTotal >= spec.MaxTotalNanoUSD {
					budgetStopped.Store(true)
					cancelBudget()
				}
			}
			return nil
		},
	})
	if err != nil {
		tr.FailureReason = "start metering proxy: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, err
	}

	agentStarted := false
	defer func() {
		if issue := r.settleCharges(proxy, &tr, model, job.variant.RequireModelMatch, agentStarted, &intents); issue != nil {
			retErr = errors.Join(retErr, evidenceFailure(&tr, issue))
		}
	}()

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
	proxyBase := fmt.Sprintf("http://%s:%d%s", sandbox.ProxyRelayAlias, sandbox.ProxyRelayPort, job.variant.Agent.BaseURLSuffix)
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
		if err := os.WriteFile(hostCfgFile, content, 0o644); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		if err := os.Chmod(hostCfgFile, 0o644); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		mounts = append(mounts, sandbox.Mount{HostDir: hostCfgFile, ContainerDir: contPath, ReadOnly: true})
	}

	// Pre-run EnvAudit (fail-closed permanent INFRA_ERROR on contamination or missing overlay).
	auditRule := MergeEnvAudit(job.variant.Agent.Audit, job.variant.EnvAudit)
	if auditRule.HasChecks() {
		auditRes, aErr := runEnvAudit(budgetCtx, r.Sandbox, fmt.Sprintf("audit-%s-%s-r%d-a%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt), spec.Image, mounts, env, auditRule, 30*time.Second)
		if b, mErr := json.Marshal(auditRes); mErr == nil {
			tr.EnvAuditJSON = string(b)
		}
		if errors.Is(aErr, sandbox.ErrTimeout) {
			tr.Status = StatusTimeout
			tr.FailureReason = "env audit timed out"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if parentCtx.Err() != nil {
			tr.Status = StatusCancelled
			tr.FailureReason = "run cancelled"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if budgetCtx.Err() != nil {
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "run-wide max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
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

	// Run Agent container (2-hop direct Docker with Option A --internal network relay).
	agentName := fmt.Sprintf("agent-%s-%s-r%d-a%d-%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt, time.Now().UnixNano())
	agentStarted = true
	agentRes, runErr := r.Sandbox.Run(budgetCtx, sandbox.ContainerSpec{
		Name:            agentName,
		Image:           spec.Image,
		WorkDir:         "/workspace",
		Command:         cmd,
		Env:             env,
		Mounts:          mounts,
		Network:         sandbox.NetworkProxyOnly,
		ProxyTargetHost: spec.GatewayHost,
		ProxyTargetPort: proxy.Port(),
		MemoryMB:        spec.MemoryMB,
		CPUs:            spec.CPUs,
		Timeout:         spec.TrialTimeout,
	})
	tr.AgentContainer = agentRes.ContainerName

	if errors.Is(runErr, sandbox.ErrTimeout) || agentRes.TimedOut {
		tr.Status = StatusTimeout
		tr.FailureReason = "agent timed out"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if parentCtx.Err() != nil {
		tr.Status = StatusCancelled
		tr.FailureReason = "run cancelled"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if budgetCtx.Err() != nil || proxy.BudgetExceeded() {
		tr.Status = StatusBudgetExceeded
		tr.FailureReason = "trial hard budget cutoff triggered"
		if reason := proxy.LimitReason(); reason != "" {
			tr.FailureReason = reason
		}
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if errors.Is(runErr, sandbox.ErrInvalidSpec) || errors.Is(runErr, sandbox.ErrImageDrift) || errors.Is(runErr, sandbox.ErrCleanupFailed) ||
		agentRes.ExitCode == 126 || agentRes.ExitCode == 127 {
		tr.Status = StatusInfraError
		if runErr != nil {
			tr.FailureReason = runErr.Error()
		} else {
			tr.FailureReason = fmt.Sprintf("agent container exit code %d", agentRes.ExitCode)
		}
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		if runErr == nil {
			runErr = errors.New(tr.FailureReason)
		}
		return tr, Permanent(runErr)
	}
	if agentRes.ExitCode < 0 || agentRes.ExitCode == 125 || (runErr != nil && agentRes.ExitCode == 0) {
		tr.Status = StatusInfraError
		if runErr != nil {
			tr.FailureReason = runErr.Error()
		} else {
			tr.FailureReason = fmt.Sprintf("agent container exit code %d", agentRes.ExitCode)
		}
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		if runErr == nil {
			runErr = errors.New(tr.FailureReason)
		}
		return tr, runErr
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

	// Score candidate.patch in a completely fresh --network=none Verifier container.
	scorer := ContainerScorer{Sandbox: r.Sandbox, Label: "container-verify"}
	scoreRes, sErr := scorer.Score(budgetCtx, ScoreRequest{
		Task:           job.task,
		CandidatePatch: patch,
		Image:          spec.Image,
		Timeout:        spec.VerifyTimeout,
		MemoryMB:       spec.MemoryMB,
		CPUs:           spec.CPUs,
		Name:           fmt.Sprintf("verify-%s-%s-r%d-a%d-%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt, time.Now().UnixNano()),
	})
	tr.VerifierContainer = scoreRes.VerifierContainer
	outDigest, archiveErr := r.Store.PutBlob([]byte(scoreRes.Output))
	tr.VerifierOutputDigest = outDigest
	tr.Status = scoreRes.Status
	if parentCtx.Err() != nil {
		tr.Status = StatusCancelled
		tr.FailureReason = "run cancelled"
		sErr = nil
	} else if budgetCtx.Err() != nil {
		tr.Status = StatusBudgetExceeded
		tr.FailureReason = "run-wide max budget reached"
		sErr = nil
	} else if sErr != nil && tr.Status == StatusPassed {
		sErr = evidenceFailure(&tr, sErr)
	} else if sErr != nil {
		tr.FailureReason = sErr.Error()
	} else if job.variant.RequirePiStop && (tr.Status == StatusPassed || tr.Status == StatusFailed) {
		sErr = applyPiStop(&tr, agentRes.Stderr)
		if tr.Status == StatusFailed && tr.FailureReason == "" {
			tr.FailureReason = firstLine(scoreRes.Output)
		}
	} else if scoreRes.Status != StatusPassed {
		tr.FailureReason = firstLine(scoreRes.Output)
	}
	if archiveErr != nil {
		sErr = errors.Join(sErr, evidenceFailure(&tr, fmt.Errorf("archive verifier output: %w", archiveErr)))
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

type trialPrior struct {
	nextAttempt int
	costNano    int64
	costUnknown bool
	requests    int
}

func computeTrialPriors(snap store.RunSnapshot) map[trialKey]trialPrior {
	priors := map[trialKey]trialPrior{}
	seenCharges := map[trialKey]bool{}
	for _, c := range snap.Charges {
		k := trialKey{c.TaskID, c.Variant, c.Repeat}
		seenCharges[k] = true
		p := priors[k]
		p.requests++
		if c.CostNanoUSD != nil {
			p.costNano += *c.CostNanoUSD
		} else if c.StatusCode == 0 || c.StatusCode == 200 {
			p.costUnknown = true
		}
		if a, ok := parseAttemptFromReqID(c.LocalRequestID); ok && a+1 > p.nextAttempt {
			p.nextAttempt = a + 1
		}
		priors[k] = p
	}
	for _, tr := range snap.Trials {
		k := trialKey{tr.TaskID, tr.Variant, tr.Repeat}
		if !seenCharges[k] {
			p := priors[k]
			if tr.CostNanoUSD != nil {
				p.costNano += *tr.CostNanoUSD
			}
			p.costUnknown = p.costUnknown || tr.CostUnknown
			priors[k] = p
		}
	}
	return priors
}

func parseAttemptFromReqID(id string) (int, bool) {
	idx := strings.LastIndex(id, "-req-")
	if idx < 0 {
		return 0, false
	}
	head := id[:idx]
	aIdx := strings.LastIndex(head, "-a")
	if aIdx < 0 {
		return 0, false
	}
	digits := head[aIdx+2:]
	if digits == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
		n = n*10 + int(digits[i]-'0')
	}
	return n, true
}

func effectiveUpstream(spec RunSpec, v VariantSpec) meter.UpstreamProvider {
	if v.Upstream != nil {
		return v.Upstream
	}
	return spec.Upstream
}

func minPositive(a, b int64) int64 {
	switch {
	case a > 0 && b > 0:
		return min(a, b)
	case a > 0:
		return a
	case b > 0:
		return b
	default:
		return 0
	}
}

func incompleteMatrixStatus(spec RunSpec, snap store.RunSnapshot) string {
	doneSet := map[trialKey]bool{}
	hasBudget, hasCancel := false, false
	for _, tr := range snap.Trials {
		switch tr.Status {
		case StatusBudgetExceeded:
			hasBudget = true
		case StatusCancelled:
			hasCancel = true
		default:
			if isTerminalStatus(tr.Status) {
				doneSet[trialKey{tr.TaskID, tr.Variant, tr.Repeat}] = true
			}
		}
	}
	total := len(spec.Tasks) * len(spec.Variants) * spec.Repeats
	done := 0
	for _, t := range spec.Tasks {
		for _, v := range spec.Variants {
			for rep := 1; rep <= spec.Repeats; rep++ {
				if doneSet[trialKey{t.ID, v.Name, rep}] {
					done++
				}
			}
		}
	}
	if done >= total {
		return "done"
	}
	if hasCancel {
		return "cancelled"
	}
	if hasBudget {
		return "budget_stopped"
	}
	return "incomplete"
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
