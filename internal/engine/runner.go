package engine

import (
	"context"
	"errors"
	"fmt"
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
	MissingTrials     int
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
						Status:        StatusMissing,
						FailureReason: "run cancelled before trial start: " + ctx.Err().Error(),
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
						Status:        StatusMissing,
						FailureReason: "run-wide max budget reached before trial start",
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
		case StatusFailed, StatusTimeout, StatusBudgetExceeded, StatusGateBlocked:
			rep.FailedTrials++
		case StatusMissing:
			rep.MissingTrials++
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
