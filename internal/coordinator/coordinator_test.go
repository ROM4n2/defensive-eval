package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/store"
)

type stubBackend struct {
	mu    sync.Mutex
	calls int
	exec  func(context.Context, AttemptRequest) (ExecutionResult, error)
}

func (b *stubBackend) Execute(ctx context.Context, req AttemptRequest) (ExecutionResult, error) {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	return b.exec(ctx, req)
}

func (b *stubBackend) Cleanup(context.Context, AttemptRequest) error { return nil }

type stubReconciler struct {
	fn func(context.Context, store.AttemptSnapshot) (ReconcileReport, error)
}

func (r stubReconciler) Reconcile(ctx context.Context, snap store.AttemptSnapshot) (ReconcileReport, error) {
	return r.fn(ctx, snap)
}

func TestReconcileSendCleanAndExecuted(t *testing.T) {
	plan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"order"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:worker","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"100","price":"p1"}}]}`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("reconcile_clean_not_sent_dispatches_once", func(t *testing.T) {
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-clean", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordActionIntent(t.Context(), l, "execute", "execute", "", nil); err != nil {
			t.Fatal(err)
		}
		be := &stubBackend{exec: func(_ context.Context, req AttemptRequest) (ExecutionResult, error) {
			dur, cost := int64(5), int64(20)
			in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
			in.Observation.Attempt = req.AttemptToken
			in.Observation.Rule = req.Cell.AssessmentID
			in.Observation.Ref = "proof.json"
			in.Observation.Expected = "ok"
			in.Observation.Actual = "ok"
			return ExecutionResult{
				Signal: "completed", Duration: &dur,
				Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
				Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
				AssessmentInput: in,
			}, nil
		}}
		c := New(s, be, Options{
			Jobs: 1,
			Reconciler: stubReconciler{fn: func(context.Context, store.AttemptSnapshot) (ReconcileReport, error) {
				return ReconcileReport{Decision: ReconcileCleanNotSent, CleanupOK: true, KeyRevoked: true, Reason: "not dispatched"}, nil
			}},
		})
		prog, err := c.Resume(t.Context(), "run-clean")
		if err != nil || prog.Done != 1 || prog.SettledNanoUSD != 20 || be.calls != 1 {
			t.Fatalf("unexpected clean reconcile: prog=%+v err=%v calls=%d", prog, err, be.calls)
		}
	})

	t.Run("reconcile_executed_completes_without_redispatch", func(t *testing.T) {
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-exec", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordActionIntent(t.Context(), l, "execute", "execute", "", nil); err != nil {
			t.Fatal(err)
		}
		be := &stubBackend{exec: func(context.Context, AttemptRequest) (ExecutionResult, error) {
			return ExecutionResult{}, errors.New("must not re-execute")
		}}
		c := New(s, be, Options{
			Jobs: 1,
			Reconciler: stubReconciler{fn: func(_ context.Context, snap store.AttemptSnapshot) (ReconcileReport, error) {
				dur, cost := int64(7), int64(22)
				in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
				in.Observation.Attempt = snap.Token
				in.Observation.Rule = snap.Cell.AssessmentID
				in.Observation.Ref = "proof.json"
				in.Observation.Expected = "ok"
				in.Observation.Actual = "ok"
				return ReconcileReport{
					Decision:   ReconcileExecuted,
					CleanupOK:  true,
					KeyRevoked: true,
					Charges:    []core.Charge{{Request: "r1", Cost: &cost}},
					Result: &ExecutionResult{
						Signal: "completed", Duration: &dur,
						Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
						Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
						AssessmentInput: in,
					},
				}, nil
			}},
		})
		prog, err := c.Resume(t.Context(), "run-exec")
		if err != nil || prog.Done != 1 || prog.SettledNanoUSD != 22 || be.calls != 0 {
			t.Fatalf("unexpected executed reconcile: prog=%+v err=%v calls=%d", prog, err, be.calls)
		}
	})

	t.Run("frozen_account_blocks_second_trial_on_same_account", func(t *testing.T) {
		twoPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"100","price":"p1"}},
			{"task":{"domain":"state/1","input":"q2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"100","price":"p1"}}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		be := &stubBackend{exec: func(_ context.Context, req AttemptRequest) (ExecutionResult, error) {
			if err := req.RecordIntent(t.Context(), "r1", "proxy"); err != nil {
				return ExecutionResult{}, err
			}
			// Simulate unknown billing (cost=nil) -> freezes account m1!
			return ExecutionResult{Signal: "completed"}, nil
		}}
		c := New(s, be, Options{Jobs: 1})
		runID, err := c.Start(t.Context(), twoPlan)
		if !errors.Is(err, store.ErrAccountFrozen) {
			t.Fatalf("expected ErrAccountFrozen blocking 2nd trial, got %v", err)
		}
		prog, err := c.Status(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if prog.PendingVerify != 1 || prog.Ready != 1 || prog.ReservedNanoUSD != 100 || be.calls != 1 {
			t.Fatalf("expected 1 pending_verify + 1 ready + 1 call, got %+v calls=%d", prog, be.calls)
		}
	})

	t.Run("resume_without_key_issuer_fails_closed_on_unrevoked_key", func(t *testing.T) {
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-unrevoked", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordActionIntent(t.Context(), l, "key-issue", "key_issue", "", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateActionState(t.Context(), l, "key-issue", "confirmed", "key-123", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordActionIntent(t.Context(), l, "execute", "execute", "", nil); err != nil {
			t.Fatal(err)
		}
		dur, cost := int64(5), int64(15)
		if err := s.ReconcileCharge(t.Context(), store.ChargeRecord{AttemptToken: l.Token, LocalRequestID: "r1", Cost: &cost, Source: "execution"}); err != nil {
			t.Fatal(err)
		}
		in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
		in.Observation.Attempt = l.Token
		in.Observation.Rule = plan.Cells[0].AssessmentID
		in.Observation.Ref = "proof.json"
		in.Observation.Expected = "ok"
		in.Observation.Actual = "ok"
		rawRes, _ := json.Marshal(ExecutionResult{
			Signal: "completed", Duration: &dur,
			Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
			Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
			AssessmentInput: in,
		})
		if err := s.UpdateActionState(t.Context(), l, "execute", "confirmed", "cand-1", rawRes); err != nil {
			t.Fatal(err)
		}
		// Resume WITHOUT KeyIssuer while key-123 was never revoked -> MUST stay pending_verify!
		c := New(s, &stubBackend{}, Options{Jobs: 1})
		prog, resErr := c.Resume(t.Context(), "run-unrevoked")
		if !errors.Is(resErr, ErrPendingVerification) || prog.PendingVerify != 1 || prog.Done != 0 || prog.ReservedNanoUSD != 100 {
			t.Fatalf("unrevoked key bypassed without KeyIssuer: prog=%+v err=%v", prog, resErr)
		}
	})

	t.Run("reconcile_executed_settles_result_charges_and_blocks_bad_charges", func(t *testing.T) {
		// Case A: ReconcileReport.Charges is nil, cost is only in Result.Charges -> must settle 50, NOT 0!
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-res-chg", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordActionIntent(t.Context(), l, "execute", "execute", "", nil); err != nil {
			t.Fatal(err)
		}
		c := New(s, &stubBackend{}, Options{
			Jobs: 1,
			Reconciler: stubReconciler{fn: func(_ context.Context, snap store.AttemptSnapshot) (ReconcileReport, error) {
				dur, cost := int64(7), int64(50)
				in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
				in.Observation.Attempt = snap.Token
				in.Observation.Rule = snap.Cell.AssessmentID
				in.Observation.Ref = "proof.json"
				in.Observation.Expected = "ok"
				in.Observation.Actual = "ok"
				return ReconcileReport{
					Decision:   ReconcileExecuted,
					CleanupOK:  true,
					KeyRevoked: true,
					Result: &ExecutionResult{
						Signal: "completed", Duration: &dur,
						Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
						Artifacts:       map[string][]byte{"proof.json": []byte("ok")},
						AssessmentInput: in,
					},
				}, nil
			}},
		})
		prog, err := c.Resume(t.Context(), "run-res-chg")
		if err != nil || prog.Done != 1 || prog.SettledNanoUSD != 50 || len(prog.Decisions) != 1 || *prog.Decisions[0].Cost != 50 {
			t.Fatalf("expected 50 settled cost from Result.Charges, got prog=%+v err=%v", prog, err)
		}

		// Case B: Conflicting charge in Result.Charges vs Report.Charges -> must quarantine & freeze pending_verify!
		s2, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		r2, err := s2.CreateRunWithPolicy(t.Context(), plan, "run-chg-conflict", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		l2, err := s2.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r2.ID, TrialID: r2.Trials[0].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s2.RecordActionIntent(t.Context(), l2, "execute", "execute", "", nil); err != nil {
			t.Fatal(err)
		}
		c2 := New(s2, &stubBackend{}, Options{
			Jobs: 1,
			Reconciler: stubReconciler{fn: func(_ context.Context, snap store.AttemptSnapshot) (ReconcileReport, error) {
				dur, cA, cB := int64(7), int64(50), int64(80)
				return ReconcileReport{
					Decision:   ReconcileExecuted,
					CleanupOK:  true,
					KeyRevoked: true,
					Charges:    []core.Charge{{Request: "r1", Cost: &cA}},
					Result: &ExecutionResult{
						Signal: "completed", Duration: &dur,
						Charges: []core.Charge{{Request: "r1", Cost: &cB}},
					},
				}, nil
			}},
		})
		prog2, err2 := c2.Resume(t.Context(), "run-chg-conflict")
		if !errors.Is(err2, ErrPendingVerification) || prog2.PendingVerify != 1 || prog2.QuarantinedConflicts != 1 || prog2.Done != 0 {
			t.Fatalf("conflicting ReconcileExecuted charges must freeze pending_verify: prog=%+v err=%v", prog2, err2)
		}
	})

	t.Run("cancelled_run_recovery_never_rewinds_to_ready", func(t *testing.T) {
		twoPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"100","price":"p1"}},
			{"task":{"domain":"state/1","input":"q2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"100","price":"p1"}}
		]}`))
		if err != nil {
			t.Fatal(err)
		}

		// Case 1: Mid-trial cancel on trial 1 after retryable infra_error result -> trial 2 cancelled;
		// Resume must finalize trial 1 as INFRA_ERROR (cost 25), NOT MarkRetryReady -> "run is not active"!
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		ctx, cancel := context.WithCancel(t.Context())
		be := &stubBackend{exec: func(_ context.Context, _ AttemptRequest) (ExecutionResult, error) {
			cancel()
			dur, cost := int64(5), int64(25)
			return ExecutionResult{
				Signal: "infra_error", RetryableInfraErr: true, Duration: &dur,
				Charges:   []core.Charge{{Request: "r1", Cost: &cost}},
				Artifacts: map[string][]byte{"err.log": []byte("503")},
				Reason:    "503",
			}, nil
		}}
		c := New(s, be, Options{Jobs: 1, MaxInfraRetries: 2})
		runID, runErr := c.Start(ctx, twoPlan)
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", runErr)
		}
		prog, err := c.Resume(t.Context(), runID)
		if err != nil {
			t.Fatalf("resume on cancelled run failed: %v", err)
		}
		if prog.Done != 1 || prog.InfraErrors != 1 || prog.Cancelled != 1 || prog.Ready != 0 || prog.SettledNanoUSD != 25 || be.calls != 1 {
			t.Fatalf("unexpected cancelled-run resume state: %+v calls=%d", prog, be.calls)
		}

		// Case 2 & 3: Cancelled run with unstarted claim (trial 1) and ReconcileCleanNotSent (trial 2).
		s2, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		r2, err := s2.CreateRunWithPolicy(t.Context(), twoPlan, "run-cancel-reconcile", store.RunPolicy{Jobs: 1, AccountLimit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s2.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r2.ID, TrialID: r2.Trials[0].ID}, "m1"); err != nil {
			t.Fatal(err)
		}
		l2, err := s2.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r2.ID, TrialID: r2.Trials[1].ID}, "m1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s2.RecordActionIntent(t.Context(), l2, "execute", "execute", "", nil); err != nil {
			t.Fatal(err)
		}
		if err := s2.CancelRun(t.Context(), r2.ID, "operator cancel"); err != nil {
			t.Fatal(err)
		}
		c2 := New(s2, &stubBackend{}, Options{
			Jobs: 1,
			Reconciler: stubReconciler{fn: func(context.Context, store.AttemptSnapshot) (ReconcileReport, error) {
				return ReconcileReport{Decision: ReconcileCleanNotSent, CleanupOK: true, KeyRevoked: true, Reason: "not sent"}, nil
			}},
		})
		prog2, err2 := c2.Resume(t.Context(), r2.ID)
		if err2 != nil {
			t.Fatalf("resume cancelled run with unstarted/clean attempts failed: %v", err2)
		}
		if prog2.Cancelled != 2 || prog2.Ready != 0 || prog2.Active != 0 || prog2.ReservedNanoUSD != 0 {
			t.Fatalf("expected both trials cancelled with 0 reserved: %+v", prog2)
		}
	})
}

func TestBoundedScheduleEdgeCases(t *testing.T) {
	plan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":3,"repeats":1,"cells":[
		{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"50","price":"p1"}},
		{"task":{"domain":"state/1","input":"q2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m2"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"50","price":"p1"}},
		{"task":{"domain":"state/1","input":"q3"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m3"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"50","price":"p1"}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("backend_limit_and_infra_plus_unrun_budget_rate_exclusion", func(t *testing.T) {
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		// Budget allows 2 trials (100 = 20 + 50, then 3rd needs 50 -> >100): q1 hits INFRA_ERROR (cost 20), q2 SUCCESS (cost 30), q3 stays ready!
		budget := int64(90)
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-edge-1", store.RunPolicy{Jobs: 3, AccountLimit: 3, MaxTotalNanoUSD: &budget})
		if err != nil {
			t.Fatal(err)
		}
		be := &stubBackend{exec: func(_ context.Context, req AttemptRequest) (ExecutionResult, error) {
			dur, c20, c30 := int64(5), int64(20), int64(30)
			if req.Cell.Spec.Task.Input == "q1" {
				return ExecutionResult{Signal: "infra_error", Duration: &dur, Charges: []core.Charge{{Request: "r1", Cost: &c20}}, RetryableInfraErr: false, Reason: "perm infra"}, nil
			}
			in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
			in.Observation.Attempt = req.AttemptToken
			in.Observation.Rule = req.Cell.AssessmentID
			in.Observation.Ref = "proof.json"
			in.Observation.Expected = req.Cell.Spec.Task.Input
			in.Observation.Actual = req.Cell.Spec.Task.Input
			return ExecutionResult{Signal: "completed", Duration: &dur, Charges: []core.Charge{{Request: "r1", Cost: &c30}}, CandidateDigest: "d", Artifacts: map[string][]byte{"proof.json": []byte("ok")}, AssessmentInput: in}, nil
		}}
		c := New(s, be, Options{Jobs: 3, AccountLimit: 3})
		if _, err := c.Schedule(t.Context(), r.ID, Limits{Jobs: -1}); err == nil {
			t.Fatal("expected negative Jobs rejection")
		}
		prog, err := c.Schedule(t.Context(), r.ID, Limits{Jobs: 3, BackendLimit: 1, AccountLimit: 3})
		if !errors.Is(err, store.ErrRunBudgetExhausted) {
			t.Fatalf("expected ErrRunBudgetExhausted, got %v prog=%+v", err, prog)
		}
		if prog.MaxConcurrentObserved != 1 || prog.WaitReasons["backend_busy"] == 0 {
			t.Fatalf("expected BackendLimit=1 cap with backend_busy wait reason: %+v", prog)
		}
		if prog.Done != 2 || prog.Valid != 1 || prog.InfraErrors != 1 || prog.Ready != 1 || prog.SuccessCount != 1 {
			t.Fatalf("unexpected counts: %+v", prog)
		}
		if prog.SuccessRate == nil || *prog.SuccessRate != 1.0 {
			t.Fatalf("expected SuccessRate=1.0 excluding INFRA_ERROR and unrun ready trial: %+v", prog.SuccessRate)
		}
	})

	t.Run("pending_verify_freezes_its_block_while_other_block_finishes", func(t *testing.T) {
		twoPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"50","price":"p1"}},
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:b","model":"m2"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"50","price":"p1"}},
			{"task":{"domain":"state/1","input":"q2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"m3"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"50","price":"p1"}}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), twoPlan, "run-pv-block", store.RunPolicy{Jobs: 2, AccountLimit: 2})
		if err != nil {
			t.Fatal(err)
		}
		var q1FirstFailed atomic.Bool
		be := &stubBackend{exec: func(_ context.Context, req AttemptRequest) (ExecutionResult, error) {
			if req.Cell.Spec.Task.Input == "q1" && q1FirstFailed.CompareAndSwap(false, true) {
				return ExecutionResult{}, errors.New("unverified crash")
			}
			dur, c10 := int64(5), int64(10)
			in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
			in.Observation.Attempt = req.AttemptToken
			in.Observation.Rule = req.Cell.AssessmentID
			in.Observation.Ref = "proof.json"
			in.Observation.Expected = req.Cell.Spec.Task.Input
			in.Observation.Actual = req.Cell.Spec.Task.Input
			return ExecutionResult{Signal: "completed", Duration: &dur, Charges: []core.Charge{{Request: "r1", Cost: &c10}}, CandidateDigest: "d", Artifacts: map[string][]byte{"proof.json": []byte("ok")}, AssessmentInput: in}, nil
		}}
		c := New(s, be, Options{Jobs: 2, AccountLimit: 2})
		prog, err := c.Schedule(t.Context(), r.ID, Limits{Jobs: 2, AccountLimit: 2})
		if !errors.Is(err, ErrPendingVerification) {
			t.Fatalf("expected ErrPendingVerification, got err=%v prog=%+v", err, prog)
		}
		// q1 cli:a -> pending_verify freezes q1 cli:b (ready), while independent block q2 finishes (Done=1)!
		if prog.PendingVerify != 1 || prog.Ready != 1 || prog.Done != 1 || prog.SuccessCount != 1 {
			t.Fatalf("expected block 1 frozen (1 pv, 1 ready) and block 2 done: %+v", prog)
		}
	})

	t.Run("non_ctx_worker_error_drains_without_cancelling_unrun_trials", func(t *testing.T) {
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-nonctx-err", store.RunPolicy{Jobs: 2, AccountLimit: 3})
		if err != nil {
			t.Fatal(err)
		}
		var entered atomic.Int32
		rel := make(chan struct{})
		be := &stubBackend{exec: func(_ context.Context, req AttemptRequest) (ExecutionResult, error) {
			if req.Cell.Spec.Task.Input == "q1" || req.Cell.Spec.Task.Input == "q2" {
				if entered.Add(1) == 2 {
					close(rel)
				} else {
					<-rel
				}
			}
			dur, c10 := int64(5), int64(10)
			kind := "state"
			if req.Cell.Spec.Task.Input == "q1" {
				// Provokes domain.Assess error (wd.runErr != nil) with ctx uncancelled!
				kind = "unsupported-domain"
			}
			in := &domain.AssessmentInput{Kind: kind, Signal: "completed", Timeout: 5000, Duration: &dur}
			in.Observation.Attempt = req.AttemptToken
			in.Observation.Rule = req.Cell.AssessmentID
			in.Observation.Ref = "proof.json"
			in.Observation.Expected = req.Cell.Spec.Task.Input
			in.Observation.Actual = req.Cell.Spec.Task.Input
			return ExecutionResult{Signal: "completed", Duration: &dur, Charges: []core.Charge{{Request: "r1", Cost: &c10}}, CandidateDigest: "d", Artifacts: map[string][]byte{"proof.json": []byte("ok")}, AssessmentInput: in}, nil
		}}
		c := New(s, be, Options{Jobs: 2, AccountLimit: 3})
		prog, err := c.Schedule(t.Context(), r.ID, Limits{Jobs: 2, AccountLimit: 3})
		if err == nil {
			t.Fatal("expected unsupported domain worker error")
		}
		if prog.Status != "active" || prog.Cancelled != 0 || prog.PendingVerify != 1 || prog.Done != 1 || prog.Ready != 1 {
			t.Fatalf("non-ctx worker error must drain q2 without cancelling run or unrun q3: prog=%+v err=%v", prog, err)
		}
	})
}
