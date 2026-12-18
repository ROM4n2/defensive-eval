package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/store"
)

// TestCoordinatorSubprocessHelper is an isolated controlled child process
// invoked by TestCLIResumeNoDoubleDispatch to prove real process execution
// and exact dispatch counts across interruptions.
func TestCoordinatorSubprocessHelper(t *testing.T) {
	if os.Getenv("DFS_EVAL_SUBPROCESS_HELPER") != "1" {
		return
	}
	counterFile := os.Getenv("DFS_EVAL_COUNTER_FILE")
	mode := os.Getenv("DFS_EVAL_HELPER_MODE")
	dir := os.Getenv("DFS_EVAL_OUTPUT_DIR")
	attempt := os.Getenv("DFS_EVAL_ATTEMPT")
	if counterFile != "" {
		raw, _ := os.ReadFile(counterFile)
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		n++
		if err := os.WriteFile(counterFile, []byte(strconv.Itoa(n)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if dir != "" {
		_ = os.MkdirAll(dir, 0o700)
		res := map[string]any{
			"protocol": "eval-process/1",
			"attempt":  attempt,
			"outcome":  "completed",
			"artifacts": []map[string]string{
				{"type": "example.actions/1", "path": "actions.json"},
			},
		}
		if mode == "task_failed" {
			res["outcome"] = "failed"
		}
		b, _ := json.Marshal(res)
		_ = os.WriteFile(filepath.Join(dir, "result.json"), b, 0o600)
		_ = os.WriteFile(filepath.Join(dir, "actions.json"), []byte(`["done"]`), 0o600)
	}
	if mode == "crash_process" {
		os.Exit(2)
	}
}

type simSubprocessBackend struct {
	t           *testing.T
	counterFile string
	mu          sync.Mutex
	calls       int
	onExecute   func(ctx context.Context, call int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error)
	onCleanup   func(ctx context.Context, req coordinator.AttemptRequest) error
}

func (b *simSubprocessBackend) invokeHelper(ctx context.Context, attempt, mode, outDir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCoordinatorSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"DFS_EVAL_SUBPROCESS_HELPER=1",
		"DFS_EVAL_COUNTER_FILE="+b.counterFile,
		"DFS_EVAL_HELPER_MODE="+mode,
		"DFS_EVAL_OUTPUT_DIR="+outDir,
		"DFS_EVAL_ATTEMPT="+attempt,
	)
	return cmd.Run()
}

func (b *simSubprocessBackend) diskCalls() int {
	raw, err := os.ReadFile(b.counterFile)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return n
}

func (b *simSubprocessBackend) Execute(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
	b.mu.Lock()
	b.calls++
	call := b.calls
	b.mu.Unlock()
	if b.onExecute != nil {
		return b.onExecute(ctx, call, req)
	}
	outDir := b.t.TempDir()
	if err := b.invokeHelper(ctx, req.AttemptToken, "ok", outDir); err != nil {
		return coordinator.ExecutionResult{Signal: "infra_error", Reason: err.Error()}, err
	}
	dur := int64(12)
	cost := int64(30)
	return coordinator.ExecutionResult{
		Signal:          "completed",
		Duration:        &dur,
		Charges:         []core.Charge{{Request: "req-1", Cost: &cost}},
		CandidateDigest: "cand-ok",
		Artifacts:       map[string][]byte{"proof.json": []byte(`{"ok":true}`)},
		AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
	}, nil
}

func (b *simSubprocessBackend) Cleanup(ctx context.Context, req coordinator.AttemptRequest) error {
	if b.onCleanup != nil {
		return b.onCleanup(ctx, req)
	}
	return nil
}

type simKeyIssuer struct {
	mu        sync.Mutex
	issued    int
	revoked   int
	failIssue error
	failRev   error
}

func (k *simKeyIssuer) Issue(_ context.Context, _, attemptToken, _ string, _ int64, _ int64) (coordinator.IssuedKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failIssue != nil {
		return coordinator.IssuedKey{}, k.failIssue
	}
	k.issued++
	return coordinator.IssuedKey{KeyID: "key-" + attemptToken, Secret: "secret-" + attemptToken}, nil
}

func (k *simKeyIssuer) Revoke(_ context.Context, _ string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failRev != nil {
		return k.failRev
	}
	k.revoked++
	return nil
}

func makeAssessmentInput(req coordinator.AttemptRequest, expected, actual, ref string, dur int64) *domain.AssessmentInput {
	in := &domain.AssessmentInput{
		Trial:   req.TrialID,
		Attempt: req.AttemptToken,
		Task:    req.Cell.TaskID,
		System:  req.Cell.SubjectID,
		Rule:    req.Cell.AssessmentID,
		Kind:    "state",
		Signal:  "completed",
		Timeout: req.Cell.Spec.Binding.TimeoutMS,
		Duration: &dur,
	}
	in.Observation.Attempt = req.AttemptToken
	in.Observation.Rule = req.Cell.AssessmentID
	in.Observation.Ref = ref
	in.Observation.Expected = expected
	in.Observation.Actual = actual
	return in
}

func TestCLIResumeNoDoubleDispatch(t *testing.T) {
	planRaw := `{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"order-1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:helper","model":"m1"},"binding":{"timeout_ms":5000,"environment":"local","max_nano_usd":"100","price":"p1"}}]}`
	plan, err := core.Parse([]byte(planRaw))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("fail_closed_and_jobs_validation", func(t *testing.T) {
		dir := t.TempDir()
		planPath := filepath.Join(dir, "plan.json")
		if err := os.WriteFile(planPath, []byte(planRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		storeDir := filepath.Join(dir, "store")
		if err := run([]string{"run", "--store", storeDir, planPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatal("default CLI run without backend must fail closed")
		}
		if err := runWithDeps([]string{"run", "--store", storeDir, "--jobs", "2", planPath}, &bytes.Buffer{}, &bytes.Buffer{}, cliDeps{
			coordinatorBackend: &simSubprocessBackend{t: t, counterFile: filepath.Join(dir, "cnt")},
		}); err == nil {
			t.Fatal("jobs=2 must be rejected in M11")
		}
	})

	t.Run("interrupt_after_claim_before_intent", func(t *testing.T) {
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store")
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-claim", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "m1"); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		cntFile := filepath.Join(dir, "cnt")
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cntFile,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				if err := (&simSubprocessBackend{t: t, counterFile: cntFile}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir()); err != nil {
					return coordinator.ExecutionResult{}, err
				}
				dur, cost := int64(20), int64(40)
				return coordinator.ExecutionResult{
					Signal:          "completed",
					Duration:        &dur,
					Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
					Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		var out bytes.Buffer
		if err := runWithDeps([]string{"resume", "--store", storeDir, "run-claim"}, &out, &bytes.Buffer{}, cliDeps{
			coordinatorBackend: be,
		}); err != nil {
			t.Fatalf("resume after claim failed: %v", err)
		}
		if be.diskCalls() != 1 {
			t.Fatalf("expected 1 subprocess dispatch, got %d", be.diskCalls())
		}
		var prog coordinator.Progress
		if err := json.Unmarshal(out.Bytes(), &prog); err != nil {
			t.Fatal(err)
		}
		if prog.Done != 1 || prog.Ready != 0 || prog.ReservedNanoUSD != 0 || prog.SettledNanoUSD != 40 {
			t.Fatalf("unexpected progress: %+v", prog)
		}
	})

	t.Run("interrupt_around_send_unknown_never_redispatch", func(t *testing.T) {
		// Case A: Interrupted after intent recorded -> unknown billing -> pending_verify, frozen reservation, NEVER auto-redispatch.
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store-unknown")
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-send-unknown", store.RunPolicy{Jobs: 1, MaxInfraRetries: 2})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordActionIntent(t.Context(), l, "execute", "execute", "job-1", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordChargeIntent(t.Context(), l, "req-1", "proxy"); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		cntFile := filepath.Join(dir, "cnt-unknown")
		be := &simSubprocessBackend{t: t, counterFile: cntFile}
		for i := range 2 {
			var out bytes.Buffer
			err := runWithDeps([]string{"resume", "--store", storeDir, "run-send-unknown"}, &out, &bytes.Buffer{}, cliDeps{
				coordinatorBackend: be,
			})
			if err == nil {
				t.Fatalf("iter %d: expected pending verification error, got nil", i)
			}
			if be.diskCalls() != 0 || be.calls != 0 {
				t.Fatalf("iter %d: unknown billing caused re-dispatch! disk=%d calls=%d", i, be.diskCalls(), be.calls)
			}
		}
		var stOut bytes.Buffer
		if err := run([]string{"status", "--store", storeDir, "run-send-unknown"}, &stOut, &bytes.Buffer{}); err != nil {
			t.Fatalf("status failed: %v", err)
		}
		var stProg coordinator.Progress
		if err := json.Unmarshal(stOut.Bytes(), &stProg); err != nil {
			t.Fatal(err)
		}
		if stProg.PendingVerify != 1 || stProg.ReservedNanoUSD != 100 || stProg.Done != 0 {
			t.Fatalf("expected pending_verify=1 reserved=100, got %+v", stProg)
		}
	})

	t.Run("interrupt_after_result_and_commit_no_double_dispatch", func(t *testing.T) {
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store-result")
		planPath := filepath.Join(dir, "plan.json")
		if err := os.WriteFile(planPath, []byte(planRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		cntFile := filepath.Join(dir, "cnt-result")

		ctx, cancel := context.WithCancel(t.Context())
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cntFile,
			onExecute: func(execCtx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				if err := (&simSubprocessBackend{t: t, counterFile: cntFile}).invokeHelper(execCtx, req.AttemptToken, "ok", t.TempDir()); err != nil {
					return coordinator.ExecutionResult{}, err
				}
				// Cancel coordinator context AFTER subprocess finished and returned result!
				cancel()
				dur, cost := int64(15), int64(55)
				return coordinator.ExecutionResult{
					Signal:          "completed",
					Duration:        &dur,
					Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
					Artifacts:       map[string][]byte{"proof.json": []byte("result-proof")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		c := coordinator.New(s, be, coordinator.Options{Jobs: 1, CleanupTimeout: 2 * time.Second})
		runID, runErr := c.Start(ctx, plan)
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("expected context.Canceled after result checkpoint, got %v", runErr)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if be.diskCalls() != 1 {
			t.Fatalf("expected 1 subprocess call before interrupt, got %d", be.diskCalls())
		}

		// Resume via CLI: must complete assessment & commit WITHOUT calling backend again!
		var resOut bytes.Buffer
		if err := runWithDeps([]string{"resume", "--store", storeDir, string(runID)}, &resOut, &bytes.Buffer{}, cliDeps{
			coordinatorBackend: be,
		}); err != nil {
			t.Fatalf("resume after result failed: %v", err)
		}
		if be.diskCalls() != 1 || be.calls != 1 {
			t.Fatalf("double dispatch detected after result! disk=%d calls=%d", be.diskCalls(), be.calls)
		}
		var prog coordinator.Progress
		if err := json.Unmarshal(resOut.Bytes(), &prog); err != nil {
			t.Fatal(err)
		}
		if prog.Done != 1 || prog.SettledNanoUSD != 55 || prog.ReservedNanoUSD != 0 {
			t.Fatalf("unexpected progress after resume: %+v", prog)
		}

		// Second resume (simulating missed commit receipt): zero new execution, progress preserved!
		var res2 bytes.Buffer
		if err := runWithDeps([]string{"resume", "--store", storeDir, string(runID)}, &res2, &bytes.Buffer{}, cliDeps{
			coordinatorBackend: be,
		}); err != nil {
			t.Fatalf("second resume failed: %v", err)
		}
		var prog2 coordinator.Progress
		if err := json.Unmarshal(res2.Bytes(), &prog2); err != nil {
			t.Fatal(err)
		}
		if prog2.Done != 1 || prog2.ExecutedThisRun != 0 || prog2.SettledNanoUSD != 55 || be.diskCalls() != 1 {
			t.Fatalf("missed-receipt resume mutated state: %+v disk=%d", prog2, be.diskCalls())
		}
	})

	t.Run("revoke_failure_and_unreclaimed_cleanup_never_redispatch", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			revErr  error
			clnErr  error
			unknown bool
		}{
			{name: "revoke_failed", revErr: errors.New("magpie timeout")},
			{name: "cleanup_unreclaimed", clnErr: errors.New("container still running")},
			{name: "unknown_billing", unknown: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				storeDir := filepath.Join(dir, "store")
				cntFile := filepath.Join(dir, "cnt")
				ki := &simKeyIssuer{failRev: tc.revErr}
				be := &simSubprocessBackend{
					t:           t,
					counterFile: cntFile,
					onCleanup: func(context.Context, coordinator.AttemptRequest) error {
						return tc.clnErr
					},
					onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
						_ = (&simSubprocessBackend{t: t, counterFile: cntFile}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
						dur := int64(10)
						var charges []core.Charge
						if tc.unknown {
							charges = []core.Charge{{Request: "r1", Cost: nil}}
						} else {
							c := int64(15)
							charges = []core.Charge{{Request: "r1", Cost: &c}}
						}
						return coordinator.ExecutionResult{
							Signal:            "infra_error",
							RetryableInfraErr: true,
							Duration:          &dur,
							Charges:           charges,
							Artifacts:         map[string][]byte{"err.log": []byte("oops")},
							Reason:            "transient",
						}, nil
					},
				}
				s, err := store.OpenStore(t.Context(), storeDir)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				c := coordinator.New(s, be, coordinator.Options{Jobs: 1, MaxInfraRetries: 2, KeyIssuer: ki})
				runID, err := c.Start(t.Context(), plan)
				if err == nil {
					t.Fatalf("%s: expected error blocking auto-retry, got nil", tc.name)
				}
				prog, pErr := c.Status(t.Context(), runID)
				if pErr != nil {
					t.Fatal(pErr)
				}
				if prog.PendingVerify != 1 || prog.ReservedNanoUSD != 100 || be.diskCalls() != 1 {
					t.Fatalf("%s: must freeze and not retry: prog=%+v disk=%d", tc.name, prog, be.diskCalls())
				}
				if _, resErr := c.Resume(t.Context(), runID); resErr == nil || be.diskCalls() != 1 {
					t.Fatalf("%s: resume must not auto-redispatch: err=%v disk=%d", tc.name, resErr, be.diskCalls())
				}
			})
		}
	})

	t.Run("bounded_retryable_infra_error_preserves_failed_cost", func(t *testing.T) {
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store")
		cntFile := filepath.Join(dir, "cnt")
		ki := &simKeyIssuer{}
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cntFile,
			onExecute: func(ctx context.Context, call int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cntFile}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
				dur := int64(10)
				if call == 1 {
					c := int64(25)
					return coordinator.ExecutionResult{
						Signal:            "infra_error",
						RetryableInfraErr: true,
						Duration:          &dur,
						Charges:           []core.Charge{{Request: fmt.Sprintf("r-%d", call), Cost: &c}},
						Reason:            "503 upstream",
					}, nil
				}
				c := int64(30)
				return coordinator.ExecutionResult{
					Signal:          "completed",
					Duration:        &dur,
					Charges:         []core.Charge{{Request: fmt.Sprintf("r-%d", call), Cost: &c}},
					Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		c := coordinator.New(s, be, coordinator.Options{Jobs: 1, MaxInfraRetries: 1, KeyIssuer: ki})
		runID, err := c.Start(t.Context(), plan)
		if err != nil {
			t.Fatalf("bounded retry failed: %v", err)
		}
		prog, err := c.Status(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if be.diskCalls() != 2 || prog.Done != 1 || prog.Valid != 1 || prog.SettledNanoUSD != 55 {
			t.Fatalf("expected 2 attempts and 55 settled cost (25+30), got calls=%d prog=%+v", be.diskCalls(), prog)
		}
	})

	t.Run("bounded_retry_stops_at_max_limit", func(t *testing.T) {
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store")
		cntFile := filepath.Join(dir, "cnt")
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cntFile,
			onExecute: func(ctx context.Context, call int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cntFile}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
				dur := int64(10)
				c := int64(20)
				return coordinator.ExecutionResult{
					Signal:            "infra_error",
					RetryableInfraErr: true,
					Duration:          &dur,
					Charges:           []core.Charge{{Request: fmt.Sprintf("r-%d", call), Cost: &c}},
					Artifacts:         map[string][]byte{"err.log": []byte("down")},
					Reason:            "503",
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		c := coordinator.New(s, be, coordinator.Options{Jobs: 1, MaxInfraRetries: 1})
		runID, err := c.Start(t.Context(), plan)
		if err != nil {
			t.Fatalf("exhausted retry should finalize INFRA_ERROR cleanly, got %v", err)
		}
		prog, err := c.Status(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if be.diskCalls() != 2 || prog.Done != 1 || prog.InfraErrors != 1 || prog.SettledNanoUSD != 40 {
			t.Fatalf("expected exactly 2 calls, INFRA_ERROR, cost 40, got calls=%d prog=%+v", be.diskCalls(), prog)
		}
	})

	t.Run("soft_budget_overrun_and_failed_cost_and_late_charge_conflict", func(t *testing.T) {
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store")
		cntFile := filepath.Join(dir, "cnt")
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cntFile,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cntFile}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
				dur := int64(10)
				c1, c2 := int64(60), int64(70) // 60 < 100 allowed, final request 70 -> 130 total overrun!
				return coordinator.ExecutionResult{
					Signal:          "completed",
					Duration:        &dur,
					Charges:         []core.Charge{{Request: "r1", Cost: &c1}, {Request: "r2", Cost: &c2}},
					Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		c := coordinator.New(s, be, coordinator.Options{Jobs: 1})
		runID, err := c.Start(t.Context(), plan)
		if err != nil {
			t.Fatalf("soft budget overrun run failed: %v", err)
		}
		prog, err := c.Status(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if prog.Done != 1 || prog.SettledNanoUSD != 130 || len(prog.Decisions) != 1 || prog.Decisions[0].Status != "BUDGET_EXCEEDED" || *prog.Decisions[0].Cost != 130 {
			t.Fatalf("soft budget overrun must record full 130 cost and BUDGET_EXCEEDED: %+v", prog)
		}

		// Idempotent late backfill for r1=60 -> no change.
		tok := prog.Decisions[0].Attempt
		same := int64(60)
		if err := s.ReconcileCharge(t.Context(), store.ChargeRecord{AttemptToken: tok, LocalRequestID: "r1", Cost: &same, Source: "late-bill"}); err != nil {
			t.Fatalf("idempotent backfill rejected: %v", err)
		}
		// Conflicting late backfill for r1=999 -> quarantined/isolated, settled cost stays 130!
		diff := int64(999)
		if err := s.ReconcileCharge(t.Context(), store.ChargeRecord{AttemptToken: tok, LocalRequestID: "r1", Cost: &diff, Source: "late-bill"}); !errors.Is(err, store.ErrChargeConflicted) {
			t.Fatalf("conflicting late charge must return ErrChargeConflicted, got %v", err)
		}
		progAfter, err := c.Status(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if progAfter.SettledNanoUSD != 130 || progAfter.QuarantinedConflicts != 1 {
			t.Fatalf("conflict must be isolated without mutating 130 cost: %+v", progAfter)
		}
	})

	t.Run("failed_trial_cost_not_zeroed_and_late_backfill_settles_unknown", func(t *testing.T) {
		// Part 1: TASK_FAILED preserves full cost 45.
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store-fail")
		planPath := filepath.Join(dir, "plan.json")
		if err := os.WriteFile(planPath, []byte(planRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		cntFail := filepath.Join(dir, "cnt-fail")
		beFail := &simSubprocessBackend{
			t:           t,
			counterFile: cntFail,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cntFail}).invokeHelper(ctx, req.AttemptToken, "task_failed", t.TempDir())
				dur, c := int64(15), int64(45)
				return coordinator.ExecutionResult{
					Signal:          "failed",
					Duration:        &dur,
					Charges:         []core.Charge{{Request: "r1", Cost: &c}},
					Artifacts:       map[string][]byte{"proof.json": []byte("fail")},
					AssessmentInput: makeAssessmentInput(req, "ok", "bad", "proof.json", dur),
				}, nil
			},
		}
		var out bytes.Buffer
		if err := runWithDeps([]string{"run", "--store", storeDir, planPath}, &out, &bytes.Buffer{}, cliDeps{coordinatorBackend: beFail}); err != nil {
			t.Fatalf("CLI run failed task: %v", err)
		}
		var prog coordinator.Progress
		if err := json.Unmarshal(out.Bytes(), &prog); err != nil {
			t.Fatal(err)
		}
		if prog.Done != 1 || prog.SettledNanoUSD != 45 || len(prog.Decisions) != 1 || prog.Decisions[0].Status != "TASK_FAILED" || *prog.Decisions[0].Cost != 45 {
			t.Fatalf("failed trial cost was zeroed or wrong: %+v", prog)
		}

		// Part 2: unknown billing freezes pending_verify, then late backfill settles -> Resume finalizes with 0 extra dispatch!
		storeUnk := filepath.Join(dir, "store-unk")
		cntUnk := filepath.Join(dir, "cnt-unk")
		beUnk := &simSubprocessBackend{
			t:           t,
			counterFile: cntUnk,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cntUnk}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
				dur := int64(15)
				return coordinator.ExecutionResult{
					Signal:          "completed",
					Duration:        &dur,
					Charges:         []core.Charge{{Request: "r-unk", Cost: nil}},
					Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeUnk)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		coord := coordinator.New(s, beUnk, coordinator.Options{Jobs: 1})
		runID, err := coord.Start(t.Context(), plan)
		if !errors.Is(err, coordinator.ErrPendingVerification) {
			t.Fatalf("expected ErrPendingVerification, got %v", err)
		}
		rec, err := s.LoadRun(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		settled := int64(33)
		if err := s.ReconcileCharge(t.Context(), store.ChargeRecord{
			AttemptToken: rec.Trials[0].Attempt.Token, LocalRequestID: "r-unk", Cost: &settled, Source: "gateway-backfill",
		}); err != nil {
			t.Fatal(err)
		}
		resProg, err := coord.Resume(t.Context(), runID)
		if err != nil {
			t.Fatalf("resume after backfill failed: %v", err)
		}
		if resProg.Done != 1 || resProg.PendingVerify != 0 || resProg.SettledNanoUSD != 33 || beUnk.diskCalls() != 1 {
			t.Fatalf("backfill resume mismatch: prog=%+v calls=%d", resProg, beUnk.diskCalls())
		}
	})

	t.Run("two_runs_same_plan_and_readonly_status", func(t *testing.T) {
		dir := t.TempDir()
		planPath := filepath.Join(dir, "plan.json")
		if err := os.WriteFile(planPath, []byte(planRaw), 0o600); err != nil {
			t.Fatal(err)
		}

		// Two runs from same plan via CLI run + read-only status checks (epoch unchanged).
		storeDir := filepath.Join(dir, "store-multi")
		cntMulti := filepath.Join(dir, "cnt-multi")
		beMulti := &simSubprocessBackend{
			t:           t,
			counterFile: cntMulti,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cntMulti}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
				dur, c := int64(10), int64(12)
				return coordinator.ExecutionResult{
					Signal: "completed", Duration: &dur,
					Charges: []core.Charge{{Request: "r1", Cost: &c}},
					Artifacts: map[string][]byte{"proof.json": []byte("ok")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		var out1, out2 bytes.Buffer
		if err := runWithDeps([]string{"run", "--store", storeDir, planPath}, &out1, &bytes.Buffer{}, cliDeps{coordinatorBackend: beMulti}); err != nil {
			t.Fatal(err)
		}
		if err := runWithDeps([]string{"run", "--store", storeDir, planPath}, &out2, &bytes.Buffer{}, cliDeps{coordinatorBackend: beMulti}); err != nil {
			t.Fatal(err)
		}
		var p1, p2 coordinator.Progress
		_ = json.Unmarshal(out1.Bytes(), &p1)
		_ = json.Unmarshal(out2.Bytes(), &p2)
		if p1.RunID == "" || p2.RunID == "" || p1.RunID == p2.RunID || p1.Done != 1 || p2.Done != 1 || p1.ExecutedThisRun != 1 || p2.ExecutedThisRun != 1 {
			t.Fatalf("expected two distinct runs with executed_this_run=1: p1=%+v p2=%+v", p1, p2)
		}

		// Check status does NOT increment store epoch.
		var st1, st2, st3 bytes.Buffer
		if err := run([]string{"store", "status", storeDir}, &st1, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if err := run([]string{"status", "--store", storeDir, string(p1.RunID)}, &st2, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if err := run([]string{"store", "status", storeDir}, &st3, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if st1.String() != st3.String() {
			t.Fatalf("read-only status mutated store state: %s vs %s", st1.String(), st3.String())
		}
	})

	t.Run("run_budget_exhausted_keeps_unclaimed_ready", func(t *testing.T) {
		twoCellRaw := `{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"local","max_nano_usd":"100","price":"p1"}},
			{"task":{"domain":"state/1","input":"q2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"local","max_nano_usd":"100","price":"p1"}}
		]}`
		twoPlan, err := core.Parse([]byte(twoCellRaw))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store-budget")
		cnt := filepath.Join(dir, "cnt")
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cnt,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				_ = (&simSubprocessBackend{t: t, counterFile: cnt}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir())
				dur, c := int64(10), int64(60)
				return coordinator.ExecutionResult{
					Signal: "completed", Duration: &dur,
					Charges: []core.Charge{{Request: "r1", Cost: &c}},
					Artifacts: map[string][]byte{"proof.json": []byte("ok")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		capBudget := int64(150) // 1st trial settles 60, 2nd needs 100 reservation -> 60+100=160 > 150!
		coord := coordinator.New(s, be, coordinator.Options{Jobs: 1, MaxTotalNanoUSD: &capBudget})
		runID, err := coord.Start(t.Context(), twoPlan)
		if !errors.Is(err, store.ErrRunBudgetExhausted) {
			t.Fatalf("expected ErrRunBudgetExhausted, got %v", err)
		}
		prog, err := coord.Status(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if prog.Done != 1 || prog.Ready != 1 || prog.SettledNanoUSD != 60 || be.diskCalls() != 1 {
			t.Fatalf("unclaimed trial must remain ready (not failed): %+v calls=%d", prog, be.diskCalls())
		}
	})

	t.Run("interrupt_before_sqlite_commit_and_verify", func(t *testing.T) {
		dir := t.TempDir()
		storeDir := filepath.Join(dir, "store-commit")
		cnt := filepath.Join(dir, "cnt")
		be := &simSubprocessBackend{
			t:           t,
			counterFile: cnt,
			onExecute: func(ctx context.Context, _ int, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				if err := (&simSubprocessBackend{t: t, counterFile: cnt}).invokeHelper(ctx, req.AttemptToken, "ok", t.TempDir()); err != nil {
					return coordinator.ExecutionResult{}, err
				}
				dur, c := int64(12), int64(55)
				return coordinator.ExecutionResult{
					Signal: "completed", Duration: &dur,
					Charges:         []core.Charge{{Request: "r1", Cost: &c}},
					Artifacts:       map[string][]byte{"proof.json": []byte("commit-proof")},
					AssessmentInput: makeAssessmentInput(req, "ok", "ok", "proof.json", dur),
				}, nil
			},
		}
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		rawDB, err := sql.Open("sqlite", filepath.Join(storeDir, "store.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec("CREATE TRIGGER fail_commit BEFORE INSERT ON commits BEGIN SELECT RAISE(ABORT,'simulated commit interrupt'); END"); err != nil {
			rawDB.Close()
			t.Fatal(err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}

		s, err = store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		c := coordinator.New(s, be, coordinator.Options{Jobs: 1})
		runID, runErr := c.Start(t.Context(), plan)
		if runErr == nil || !strings.Contains(runErr.Error(), "simulated commit interrupt") {
			s.Close()
			t.Fatalf("expected simulated commit interrupt, got %v", runErr)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		rawDB, err = sql.Open("sqlite", filepath.Join(storeDir, "store.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec("DROP TRIGGER fail_commit"); err != nil {
			rawDB.Close()
			t.Fatal(err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}

		// Resume via CLI: must complete commit WITHOUT re-running subprocess!
		var out bytes.Buffer
		if err := runWithDeps([]string{"resume", "--store", storeDir, string(runID)}, &out, &bytes.Buffer{}, cliDeps{coordinatorBackend: be}); err != nil {
			t.Fatalf("resume after commit interrupt failed: %v", err)
		}
		var prog coordinator.Progress
		if err := json.Unmarshal(out.Bytes(), &prog); err != nil {
			t.Fatal(err)
		}
		if prog.Done != 1 || prog.SettledNanoUSD != 55 || be.diskCalls() != 1 {
			t.Fatalf("expected 1 dispatch and 55 settled after commit resume: prog=%+v calls=%d", prog, be.diskCalls())
		}
		if err := run([]string{"store", "verify", storeDir}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("store verify failed after resume: %v", err)
		}
	})
}
