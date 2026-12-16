package runner_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
)

func baseTrialSpec(grp manifest.Group) manifest.TrialSpec {
	spec := manifest.TrialSpec{
		ExperimentDigest: "sha256:exp1",
		TaskDigest:       "sha256:task1",
		TaskID:           "t1",
		Group:            grp,
		Repeat:           1,
		TrialKey:         "sha256:trial-" + string(grp),
		BaselineSHA:      "abc123",
		PromptDigest:     "sha256:prompt1",
		Model: manifest.ModelSpec{
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			ReasoningEffort: "high",
			PiVersion:       "1.10.0",
			HarborVersion:   "0.9.0",
		},
		Environment: manifest.EnvironmentSpec{
			BaseImageDigest:    "sha256:base",
			InstructionsDigest: "sha256:instr",
			Tools:              []string{"bash", "read", "edit"},
			Permissions:        []string{"workspace-write"},
		},
		Budget: manifest.Budget{
			TimeoutSeconds: 5,
			MaxCostNanoUSD: 1_000_000_000,
		},
		Verifier: manifest.VerifierSpec{
			Version: "v1",
			Digest:  "sha256:ver",
		},
	}
	if grp == manifest.GroupB || grp == manifest.GroupC {
		snap := manifest.DFSSnapshot{
			SkillsVersion: "4.1.0",
			SkillsDigest:  "sha256:e7ee1a4",
			CLIVersion:    "4.2.3",
			CLIDigest:     "sha256:cli",
			HooksDigest:   "sha256:hooks",
		}
		spec.DFSEnabled = true
		spec.DFSSnapshot = &snap
	}
	if grp == manifest.GroupC {
		spec.EntrySkill = "dfs-debug"
	}
	return spec
}

func matchingObservation(spec manifest.TrialSpec) runner.Observation {
	obs := runner.Observation{
		Provider:           spec.Model.Provider,
		ModelID:            spec.Model.ModelID,
		ReasoningEffort:    spec.Model.ReasoningEffort,
		PiVersion:          spec.Model.PiVersion,
		HarborVersion:      spec.Model.HarborVersion,
		BaseImageDigest:    spec.Environment.BaseImageDigest,
		InstructionsDigest: spec.Environment.InstructionsDigest,
		Tools:              append([]string(nil), spec.Environment.Tools...),
		Permissions:        append([]string(nil), spec.Environment.Permissions...),
	}
	if spec.DFSEnabled && spec.DFSSnapshot != nil {
		obs.DFSAvailable = true
		obs.DFSSkillsVersion = spec.DFSSnapshot.SkillsVersion
		obs.DFSSkillsDigest = spec.DFSSnapshot.SkillsDigest
		obs.DFSCLIVersion = spec.DFSSnapshot.CLIVersion
		obs.DFSCLIDigest = spec.DFSSnapshot.CLIDigest
		obs.DFSHooksDigest = spec.DFSSnapshot.HooksDigest
		obs.SkillsLoaded = []string{"dfs-debug", "dfs-plan", "dfs-exec"}
		obs.EntrySkillInjected = spec.EntrySkill
	}
	return obs
}

type fakeHandle struct {
	waitFn    func(ctx context.Context) (runner.ProcessResult, error)
	cleanupFn func(ctx context.Context) error
}

func (f *fakeHandle) Wait(ctx context.Context) (runner.ProcessResult, error) {
	return f.waitFn(ctx)
}

func (f *fakeHandle) Cleanup(ctx context.Context) error {
	if f.cleanupFn != nil {
		return f.cleanupFn(ctx)
	}
	return nil
}

type fakeExecutor struct {
	obs     runner.Observation
	startFn func(ctx context.Context, spec manifest.TrialSpec) (runner.ProcessHandle, error)
	started bool
}

func (f *fakeExecutor) Probe(ctx context.Context, spec manifest.TrialSpec) (runner.Observation, error) {
	return f.obs, nil
}

func (f *fakeExecutor) Start(ctx context.Context, spec manifest.TrialSpec) (runner.ProcessHandle, error) {
	f.started = true
	return f.startFn(ctx, spec)
}

func TestAttestRejectionsAndAllowedUnexecutedB(t *testing.T) {
	// A inheriting DFS must fail.
	specA := baseTrialSpec(manifest.GroupA)
	obsA := matchingObservation(specA)
	obsA.DFSAvailable = true
	if err := runner.Attest(specA, obsA); err == nil || !strings.Contains(err.Error(), "group A") {
		t.Fatalf("expected group A DFS leak error, got %v", err)
	}

	// B missing DFS installation must fail.
	specB := baseTrialSpec(manifest.GroupB)
	obsB := matchingObservation(specB)
	obsB.DFSAvailable = false
	obsB.SkillsLoaded = nil
	if err := runner.Attest(specB, obsB); err == nil || !strings.Contains(err.Error(), "DFS") {
		t.Fatalf("expected group B missing DFS error, got %v", err)
	}

	// B available and loaded, but NOT executed, must PASS attestation.
	obsBValid := matchingObservation(specB)
	obsBValid.SkillsExecuted = nil
	if err := runner.Attest(specB, obsBValid); err != nil {
		t.Fatalf("group B with available+loaded DFS and 0 executed skills must pass, got %v", err)
	}

	// C without injected entry skill must fail.
	specC := baseTrialSpec(manifest.GroupC)
	obsC := matchingObservation(specC)
	obsC.EntrySkillInjected = ""
	if err := runner.Attest(specC, obsC); err == nil || !strings.Contains(err.Error(), "entry skill") {
		t.Fatalf("expected group C missing entry skill error, got %v", err)
	}

	// Model drift must fail.
	obsDrift := matchingObservation(specB)
	obsDrift.ModelID = "different-model"
	if err := runner.Attest(specB, obsDrift); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("expected model drift error, got %v", err)
	}
}

func TestRunnerBlocksPromptDeliveryWhenAttestationFails(t *testing.T) {
	specA := baseTrialSpec(manifest.GroupA)
	badObs := matchingObservation(specA)
	badObs.DFSAvailable = true
	exec := &fakeExecutor{
		obs: badObs,
		startFn: func(ctx context.Context, spec manifest.TrialSpec) (runner.ProcessHandle, error) {
			t.Fatal("Start must never be called when attestation fails")
			return nil, nil
		},
	}
	r := &runner.Runner{Executor: exec, CleanupTimeout: time.Second, Attempt: 1}
	rec, err := r.Run(context.Background(), specA)
	if err == nil {
		t.Fatalf("expected error on failed attestation")
	}
	if exec.started || rec.PromptDelivered || rec.AttestationPassed {
		t.Fatalf("prompt must not be delivered on failed attestation: %+v", rec)
	}
	if rec.Outcome != runner.OutcomeInfraError || !rec.TerminalRecorded {
		t.Fatalf("expected INFRA_ERROR terminal state, got %+v", rec)
	}
}

func TestRunnerPreservesHumanGateAbnormalAndTimeoutWithoutAutoAnswer(t *testing.T) {
	cases := []struct {
		name        string
		specTimeout int64
		waitFn      func(ctx context.Context) (runner.ProcessResult, error)
		wantOutcome runner.RunOutcome
		wantReason  string
	}{
		{
			name:        "human approval required",
			specTimeout: 5,
			waitFn: func(ctx context.Context) (runner.ProcessResult, error) {
				return runner.ProcessResult{
					Outcome:   runner.OutcomeHumanRequired,
					RawReason: "asked user: proceed with migration?",
					ExitCode:  2,
				}, nil
			},
			wantOutcome: runner.OutcomeHumanRequired,
			wantReason:  "asked user: proceed with migration?",
		},
		{
			name:        "gate blocked",
			specTimeout: 5,
			waitFn: func(ctx context.Context) (runner.ProcessResult, error) {
				return runner.ProcessResult{
					Outcome:   runner.OutcomeGateBlocked,
					RawReason: "[BLOCK] stop gate halted after 3 failures",
					ExitCode:  1,
				}, nil
			},
			wantOutcome: runner.OutcomeGateBlocked,
			wantReason:  "[BLOCK] stop gate halted after 3 failures",
		},
		{
			name:        "abnormal exit",
			specTimeout: 5,
			waitFn: func(ctx context.Context) (runner.ProcessResult, error) {
				return runner.ProcessResult{
					Outcome:   runner.OutcomeAbnormalExit,
					RawReason: "SIGSEGV in pi worker",
					ExitCode:  139,
				}, errors.New("process crashed")
			},
			wantOutcome: runner.OutcomeAbnormalExit,
			wantReason:  "SIGSEGV in pi worker",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseTrialSpec(manifest.GroupB)
			spec.Budget.TimeoutSeconds = tc.specTimeout
			exec := &fakeExecutor{
				obs: matchingObservation(spec),
				startFn: func(ctx context.Context, s manifest.TrialSpec) (runner.ProcessHandle, error) {
					return &fakeHandle{waitFn: tc.waitFn}, nil
				},
			}
			r := &runner.Runner{Executor: exec, CleanupTimeout: time.Second, Attempt: 1}
			rec, err := r.Run(context.Background(), spec)
			if err != nil {
				t.Fatalf("unexpected Run error: %v", err)
			}
			if rec.Outcome != tc.wantOutcome || rec.RawReason != tc.wantReason || !rec.TerminalRecorded {
				t.Fatalf("unexpected record: got outcome=%s reason=%q terminal=%v", rec.Outcome, rec.RawReason, rec.TerminalRecorded)
			}
			if !rec.SkillLifecycle.Available || len(rec.SkillLifecycle.Loaded) == 0 {
				t.Fatalf("expected skill availability and loading recorded: %+v", rec.SkillLifecycle)
			}
		})
	}
}

func TestRunnerCancelUsesDetachedBoundedCleanupAndSingleTerminal(t *testing.T) {
	spec := baseTrialSpec(manifest.GroupB)
	cleanupSawLiveCtx := false
	cleanupHadDeadline := false
	exec := &fakeExecutor{
		obs: matchingObservation(spec),
		startFn: func(ctx context.Context, s manifest.TrialSpec) (runner.ProcessHandle, error) {
			return &fakeHandle{
				waitFn: func(wctx context.Context) (runner.ProcessResult, error) {
					<-wctx.Done()
					return runner.ProcessResult{}, wctx.Err()
				},
				cleanupFn: func(cctx context.Context) error {
					cleanupSawLiveCtx = cctx.Err() == nil
					_, cleanupHadDeadline = cctx.Deadline()
					return nil
				},
			}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	r := &runner.Runner{Executor: exec, CleanupTimeout: 2 * time.Second, Attempt: 1}
	rec, err := r.Run(ctx, spec)
	if err != nil {
		t.Fatalf("Run should record terminal cancelled state without failing record return, got err=%v", err)
	}
	if !cleanupSawLiveCtx || !cleanupHadDeadline {
		t.Fatalf("cleanup must use a detached context with deadline: live=%v deadline=%v", cleanupSawLiveCtx, cleanupHadDeadline)
	}
	if !rec.CleanupPerformed || rec.Outcome != runner.OutcomeCancelled || !rec.TerminalRecorded {
		t.Fatalf("expected single CANCELLED terminal state with cleanup performed, got %+v", rec)
	}
}

func TestRunnerTimeoutUsesDetachedCleanupAndPreservesReason(t *testing.T) {
	spec := baseTrialSpec(manifest.GroupC)
	spec.Budget.TimeoutSeconds = 1
	cleanupCalled := false
	exec := &fakeExecutor{
		obs: matchingObservation(spec),
		startFn: func(ctx context.Context, s manifest.TrialSpec) (runner.ProcessHandle, error) {
			return &fakeHandle{
				waitFn: func(wctx context.Context) (runner.ProcessResult, error) {
					<-wctx.Done()
					return runner.ProcessResult{RawReason: "sandbox exceeded 1s budget"}, wctx.Err()
				},
				cleanupFn: func(cctx context.Context) error {
					cleanupCalled = cctx.Err() == nil
					return nil
				},
			}, nil
		},
	}

	r := &runner.Runner{Executor: exec, CleanupTimeout: time.Second, Attempt: 1}
	rec, err := r.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("expected nil return on timeout record, got %v", err)
	}
	if !cleanupCalled || !rec.CleanupPerformed {
		t.Fatalf("expected cleanup on timeout")
	}
	if rec.Outcome != runner.OutcomeTimeout || rec.RawReason != "sandbox exceeded 1s budget" {
		t.Fatalf("unexpected timeout record: %+v", rec)
	}
}

func TestRunnerDuplicateEventsDoNotIncreaseProgress(t *testing.T) {
	spec := baseTrialSpec(manifest.GroupB)
	now := time.Now().UTC()
	exec := &fakeExecutor{
		obs: matchingObservation(spec),
		startFn: func(ctx context.Context, s manifest.TrialSpec) (runner.ProcessHandle, error) {
			return &fakeHandle{
				waitFn: func(wctx context.Context) (runner.ProcessResult, error) {
					return runner.ProcessResult{
						Outcome: runner.OutcomeCompleted,
						Events: []runner.RunEvent{
							{EventID: "ev-1", Kind: "step", Detail: "read file", Timestamp: now},
							{EventID: "ev-1", Kind: "step", Detail: "read file", Timestamp: now},
							{EventID: "ev-2", Kind: "exit", Detail: "done", Terminal: true, Timestamp: now},
							{EventID: "ev-3", Kind: "exit", Detail: "duplicate terminal", Terminal: true, Timestamp: now},
						},
					}, nil
				},
			}, nil
		},
	}

	r := &runner.Runner{Executor: exec, CleanupTimeout: time.Second, Attempt: 1}
	rec, err := r.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rec.ProgressCount != 2 {
		t.Fatalf("expected ProgressCount=2 (1 step + 1 terminal), got %d (events=%d)", rec.ProgressCount, len(rec.Events))
	}
	// Re-applying the exact same events must remain idempotent.
	rec.DeduplicateEvents(rec.Events)
	if rec.ProgressCount != 2 {
		t.Fatalf("re-applying events inflated progress to %d", rec.ProgressCount)
	}
}

func TestSimExecutorOfflineRunAndCancelCleanup(t *testing.T) {
	spec := baseTrialSpec(manifest.GroupB)
	sim := &runner.SimExecutor{
		Behaviors: map[string]runner.SimBehavior{
			spec.TrialKey: {
				Result: runner.ProcessResult{
					Outcome:         runner.OutcomeCompleted,
					CandidateDigest: "sha256:sim-cand",
					SkillsExecuted:  []string{"dfs-debug"},
				},
			},
		},
	}
	r := &runner.Runner{Executor: sim, CleanupTimeout: time.Second, Attempt: 1}
	rec, err := r.Run(context.Background(), spec)
	if err != nil || rec.Outcome != runner.OutcomeCompleted || rec.CandidateDigest != "sha256:sim-cand" {
		t.Fatalf("unexpected SimExecutor run: rec=%+v err=%v", rec, err)
	}

	// TimeoutSeconds > MaxInt64/1e9 must not wrap time.Duration negative and clamp to 1s.
	longSpec := baseTrialSpec(manifest.GroupB)
	longSpec.Budget.TimeoutSeconds = math.MaxInt64/int64(time.Second) + 100
	var seenHasDeadline bool
	var remaining time.Duration
	exec := &fakeExecutor{
		obs: matchingObservation(longSpec),
		startFn: func(ctx context.Context, s manifest.TrialSpec) (runner.ProcessHandle, error) {
			dl, ok := ctx.Deadline()
			seenHasDeadline = ok
			remaining = time.Until(dl)
			return &fakeHandle{
				waitFn: func(wctx context.Context) (runner.ProcessResult, error) {
					return runner.ProcessResult{Outcome: runner.OutcomeCompleted}, nil
				},
			}, nil
		},
	}
	rLong := &runner.Runner{Executor: exec, CleanupTimeout: time.Second, Attempt: 1}
	recLong, err := rLong.Run(context.Background(), longSpec)
	if err != nil || recLong.Outcome != runner.OutcomeCompleted || !seenHasDeadline || remaining <= time.Hour {
		t.Fatalf("large TimeoutSeconds wrapped negative: rec=%+v err=%v hasDeadline=%v remaining=%v", recLong, err, seenHasDeadline, remaining)
	}
}
