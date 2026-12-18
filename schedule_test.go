package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/harbor"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/store"
	_ "modernc.org/sqlite"
)

func makeSchedulingPlan(t *testing.T, tasks []string, systems []string, repeats int, maxNanoUSD string, seed int64) core.Plan {
	t.Helper()
	type cellRaw struct {
		Task       core.Task       `json:"task"`
		Assessment core.Assessment `json:"assessment"`
		Subject    core.Subject    `json:"subject"`
		Binding    core.Binding    `json:"binding"`
	}
	var cells []cellRaw
	for _, task := range tasks {
		for _, sys := range systems {
			cells = append(cells, cellRaw{
				Task:       core.Task{Domain: "state/1", Input: task},
				Assessment: core.Assessment{Rule: "state/1"},
				Subject:    core.Subject{Adapter: sys, Model: "m-" + sys},
				Binding:    core.Binding{TimeoutMS: 5000, Environment: "box", MaxNanoUSD: maxNanoUSD, Price: "p1"},
			})
		}
	}
	raw, err := json.Marshal(core.Definition{
		Version: "eval/1",
		SuiteID: "m13-sched-suite",
		Seed:    seed,
		Repeats: repeats,
		Cells:   func() []core.Cell {
			out := make([]core.Cell, len(cells))
			for i, c := range cells {
				out[i] = core.Cell{Task: c.Task, Assessment: c.Assessment, Subject: c.Subject, Binding: c.Binding}
			}
			return out
		}(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := core.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func stateAssessment(req coordinator.AttemptRequest, dur, cost int64, pass bool) coordinator.ExecutionResult {
	actual := req.Cell.Spec.Task.Input
	if !pass {
		actual = "wrong-" + actual
	}
	in := &domain.AssessmentInput{
		Kind:     "state",
		Signal:   "completed",
		Timeout:  5000,
		Duration: &dur,
	}
	in.Observation.Attempt = req.AttemptToken
	in.Observation.Rule = req.Cell.AssessmentID
	in.Observation.Ref = "proof.json"
	in.Observation.Expected = req.Cell.Spec.Task.Input
	in.Observation.Actual = actual
	c := cost
	return coordinator.ExecutionResult{
		Signal:          "completed",
		Duration:        &dur,
		Charges:         []core.Charge{{Request: "r-1", Cost: &c}},
		CandidateDigest: "sha256:cand-" + req.AttemptToken,
		Artifacts:       map[string][]byte{"proof.json": []byte(actual)},
		AssessmentInput: in,
	}
}

type barrierBackend struct {
	mu      sync.Mutex
	execFn  func(context.Context, coordinator.AttemptRequest) (coordinator.ExecutionResult, error)
	cleanFn func(context.Context, coordinator.AttemptRequest) error
	cleaned []string
}

func (b *barrierBackend) Execute(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
	return b.execFn(ctx, req)
}

func (b *barrierBackend) Cleanup(ctx context.Context, req coordinator.AttemptRequest) error {
	b.mu.Lock()
	b.cleaned = append(b.cleaned, req.TrialID)
	b.mu.Unlock()
	if b.cleanFn != nil {
		return b.cleanFn(ctx, req)
	}
	return nil
}

func TestCLIBoundedScheduling(t *testing.T) {
	t.Run("jobs1_serial_baseline_and_legacy_plus_live_harbor_reject_concurrency", func(t *testing.T) {
		plan := makeSchedulingPlan(t, []string{"t1", "t2"}, []string{"sys-a", "sys-b"}, 2, "50", 7)
		dir := t.TempDir()
		planPath := filepath.Join(dir, "plan.json")
		rawDef, _ := json.Marshal(plan.Definition)
		if err := os.WriteFile(planPath, rawDef, 0o600); err != nil {
			t.Fatal(err)
		}

		// Legacy preflight/experiment CLI MUST refuse concurrency flags!
		if err := run([]string{"run", "--jobs", "2", "--preflight", planPath, "--out", filepath.Join(dir, "legacy-out"), planPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatal("legacy experiment run must reject --jobs")
		}

		// Default vNext CLI run without M14 readiness authorization MUST reject --jobs 2!
		be := &barrierBackend{execFn: func(_ context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			return stateAssessment(req, 10, 20, true), nil
		}}
		if err := runWithDeps([]string{"run", "--store", filepath.Join(dir, "cli-deny"), "--jobs", "2", planPath}, &bytes.Buffer{}, &bytes.Buffer{}, cliDeps{coordinatorBackend: be}); err == nil {
			t.Fatal("vNext CLI run must reject --jobs 2 before M14 concurrency readiness")
		}

		// Live Harbor backend must fail closed on concurrent Schedule (before M14)!
		sH, err := store.OpenStore(t.Context(), filepath.Join(dir, "harbor-guard"))
		if err != nil {
			t.Fatal(err)
		}
		defer sH.Close()
		hPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","suite_id":"m13-sched-suite","seed":1,"repeats":1,"cells":[
			{"task":{"domain":"state/1","input":"t1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"sys-a"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"0"}},
			{"task":{"domain":"state/1","input":"t2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"sys-a"},"binding":{"timeout_ms":5000,"environment":"box","max_nano_usd":"0"}}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		hb, adm, pErr := probeWithStub(t, hPlan)
		if pErr != nil {
			t.Fatal(pErr)
		}
		hBe, err := hb.CoordinatorBackend(hPlan, adm)
		if err != nil {
			t.Fatal(err)
		}
		runH, err := sH.CreateRunWithPolicy(t.Context(), hPlan, "run-harbor-conc", store.RunPolicy{Jobs: 2, AccountLimit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := coordinator.New(sH, hBe, coordinator.Options{Jobs: 2}).Schedule(t.Context(), runH.ID, coordinator.Limits{Jobs: 2}); !errors.Is(err, coordinator.ErrConcurrencyNotOpened) {
			t.Fatalf("Schedule must refuse jobs=2 against live Harbor backend before M14 readiness, got %v", err)
		}

		// Serial jobs=1 via CLI matches M11 frozen repeat->cell baseline order and produces complete summary!
		var active int32
		var maxSeen int32
		beSerial := &barrierBackend{execFn: func(_ context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			cur := atomic.AddInt32(&active, 1)
			defer atomic.AddInt32(&active, -1)
			for {
				prev := atomic.LoadInt32(&maxSeen)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxSeen, prev, cur) {
					break
				}
			}
			return stateAssessment(req, 5, 10, req.Cell.Spec.Subject.Adapter == "sys-a"), nil
		}}
		storeSerial := filepath.Join(dir, "serial-store")
		var out bytes.Buffer
		if err := runWithDeps([]string{"run", "--store", storeSerial, "--run-id", "run-serial-1", "--jobs", "1", planPath}, &out, &bytes.Buffer{}, cliDeps{coordinatorBackend: beSerial}); err != nil {
			t.Fatalf("serial CLI run failed: %v", err)
		}
		var prog coordinator.Progress
		if err := json.Unmarshal(out.Bytes(), &prog); err != nil {
			t.Fatal(err)
		}
		if prog.Done != 8 || prog.Valid != 8 || prog.MaxConcurrentObserved != 1 || prog.Jobs != 1 {
			t.Fatalf("unexpected serial progress: %+v", prog)
		}
		if atomic.LoadInt32(&maxSeen) != 1 {
			t.Fatalf("serial run exceeded concurrency 1: maxSeen=%d", maxSeen)
		}
		if prog.EvidenceCoverage == nil || *prog.EvidenceCoverage != 1.0 {
			t.Fatalf("expected full evidence coverage 1.0, got %+v", prog.EvidenceCoverage)
		}
		if len(prog.DispatchOrder) != 8 {
			t.Fatalf("expected 8 dispatched trials in DispatchOrder, got %v", prog.DispatchOrder)
		}
		// Must match repeat 1..2 -> cell 0..3 exact serial order!
		runCheck, err := core.NewRun(plan, "run-serial-1")
		if err != nil {
			t.Fatal(err)
		}
		for i, tr := range runCheck.Trials {
			if prog.DispatchOrder[i] != tr.ID {
				t.Fatalf("serial order mismatch at %d: got %s want %s", i, prog.DispatchOrder[i], tr.ID)
			}
		}

		// Mismatching frozen run jobs=1 with Limits{Jobs:2} must fail closed!
		sS, err := store.OpenStore(t.Context(), storeSerial)
		if err != nil {
			t.Fatal(err)
		}
		defer sS.Close()
		if _, err := coordinator.New(sS, beSerial, coordinator.Options{}).Schedule(t.Context(), "run-serial-1", coordinator.Limits{Jobs: 2}); !errors.Is(err, coordinator.ErrPolicyMismatch) {
			t.Fatalf("Schedule must refuse overriding frozen jobs=1 run with Jobs=2, got %v", err)
		}
	})

	t.Run("jobs2_barrier_overlap_within_limit_and_intra_block_serialization", func(t *testing.T) {
		plan := makeSchedulingPlan(t, []string{"t1", "t2", "t3"}, []string{"sys-a", "sys-b"}, 2, "50", 99)
		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-b2", store.RunPolicy{Jobs: 2, AccountLimit: 4})
		if err != nil {
			t.Fatal(err)
		}

		var globalActive int32
		var globalMax int32
		blockActive := map[string]int{}
		var mu sync.Mutex

		// Deterministic rendezvous barrier on the first two concurrent dispatches (no sleep!).
		barrierReady := make(chan struct{}, 2)
		barrierRelease := make(chan struct{})
		var barrierOnce sync.Once
		var firstTwo int32

		be := &barrierBackend{execFn: func(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			cur := atomic.AddInt32(&globalActive, 1)
			defer atomic.AddInt32(&globalActive, -1)
			for {
				prev := atomic.LoadInt32(&globalMax)
				if cur <= prev || atomic.CompareAndSwapInt32(&globalMax, prev, cur) {
					break
				}
			}

			// Check intra-block serialization: only 1 system per (TaskID, Repeat) at a time!
			var repeat int
			for _, ts := range r.Trials {
				if ts.ID == req.TrialID {
					repeat = ts.Repeat
					break
				}
			}
			bKey := req.Cell.TaskID + "#" + string(rune('0'+repeat))
			mu.Lock()
			blockActive[bKey]++
			inBlock := blockActive[bKey]
			mu.Unlock()
			defer func() {
				mu.Lock()
				blockActive[bKey]--
				mu.Unlock()
			}()
			if inBlock > 1 {
				return coordinator.ExecutionResult{}, errors.New("intra-block concurrent overlap detected")
			}

			if atomic.AddInt32(&firstTwo, 1) <= 2 {
				barrierReady <- struct{}{}
				select {
				case <-barrierRelease:
				case <-ctx.Done():
					return coordinator.ExecutionResult{}, ctx.Err()
				}
			}
			return stateAssessment(req, 8, 15, true), nil
		}}

		go func() {
			<-barrierReady
			<-barrierReady
			barrierOnce.Do(func() { close(barrierRelease) })
		}()

		c := coordinator.New(s, be, coordinator.Options{
			Jobs:         2,
			AccountLimit: 4,
			// Different accounts per system so account cap doesn't mask Jobs=2 block overlap!
			Accounts: map[string]string{"sys-a": "acct-a", "sys-b": "acct-b"},
		})
		prog, err := c.Schedule(t.Context(), r.ID, coordinator.Limits{Jobs: 2, AccountLimit: 4})
		if err != nil {
			t.Fatalf("Schedule jobs=2 failed: %v", err)
		}
		if prog.Done != 12 || prog.Valid != 12 || prog.WallClockMS < 1 {
			t.Fatalf("unexpected jobs=2 progress: %+v", prog)
		}
		if atomic.LoadInt32(&globalMax) != 2 || prog.MaxConcurrentObserved != 2 {
			t.Fatalf("expected bounded concurrency maxObserved==2, got atomic=%d prog=%d", globalMax, prog.MaxConcurrentObserved)
		}
		if len(prog.DispatchOrder) != 12 {
			t.Fatalf("expected 12 dispatches, got %d", len(prog.DispatchOrder))
		}
	})

	t.Run("shared_account_pool_serializes_while_distinct_accounts_overlap", func(t *testing.T) {
		plan := makeSchedulingPlan(t, []string{"t1", "t2"}, []string{"sys-a"}, 1, "50", 3)
		sShared, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer sShared.Close()
		rShared, err := sShared.CreateRunWithPolicy(t.Context(), plan, "run-shared", store.RunPolicy{Jobs: 2, AccountLimit: 1})
		if err != nil {
			t.Fatal(err)
		}
		var acctActive, acctMax int32
		beShared := &barrierBackend{execFn: func(_ context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			cur := atomic.AddInt32(&acctActive, 1)
			defer atomic.AddInt32(&acctActive, -1)
			for {
				prev := atomic.LoadInt32(&acctMax)
				if cur <= prev || atomic.CompareAndSwapInt32(&acctMax, prev, cur) {
					break
				}
			}
			return stateAssessment(req, 5, 10, true), nil
		}}
		cShared := coordinator.New(sShared, beShared, coordinator.Options{Jobs: 2, Account: "shared-acct", AccountLimit: 1})
		prog, err := cShared.Schedule(t.Context(), rShared.ID, coordinator.Limits{Jobs: 2, AccountLimit: 1})
		if err != nil {
			t.Fatalf("shared account Schedule failed: %v", err)
		}
		if prog.Done != 2 || atomic.LoadInt32(&acctMax) != 1 || prog.MaxConcurrentObserved != 1 {
			t.Fatalf("shared account exceeded limit 1: acctMax=%d prog=%+v", acctMax, prog)
		}
	})

	t.Run("insufficient_budget_and_transient_reservation_contention", func(t *testing.T) {
		// Budget=100, 2 independent blocks each reserving MaxNanoUSD=60, settled actual cost=40:
		// While trial 1 holds 60, trial 2 sees budget_exhausted; once trial 1 settles 40, trial 2 runs and settles 40!
		plan := makeSchedulingPlan(t, []string{"t1", "t2"}, []string{"sys-a"}, 1, "60", 11)
		s1, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s1.Close()
		cap100 := int64(100)
		r1, err := s1.CreateRunWithPolicy(t.Context(), plan, "run-transient-budget", store.RunPolicy{Jobs: 2, AccountLimit: 2, MaxTotalNanoUSD: &cap100})
		if err != nil {
			t.Fatal(err)
		}
		be1 := &barrierBackend{execFn: func(_ context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			return stateAssessment(req, 5, 40, true), nil
		}}
		c1 := coordinator.New(s1, be1, coordinator.Options{Jobs: 2, AccountLimit: 2, Account: "pool-1"})
		prog1, err := c1.Schedule(t.Context(), r1.ID, coordinator.Limits{Jobs: 2, AccountLimit: 2})
		if err != nil || prog1.Done != 2 || prog1.SettledNanoUSD != 80 {
			t.Fatalf("expected both trials to settle 80 after transient reservation contention: prog=%+v err=%v", prog1, err)
		}
		if prog1.WaitReasons["budget_exhausted"] == 0 {
			t.Fatalf("expected wait_reasons[budget_exhausted] > 0, got %+v", prog1.WaitReasons)
		}

		// Hard budget limit=70, each trial reserving 60 and settling 50 -> trial 2 never runs, stays ready, never marked failed!
		s2, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		cap70 := int64(70)
		r2, err := s2.CreateRunWithPolicy(t.Context(), plan, "run-hard-budget", store.RunPolicy{Jobs: 2, AccountLimit: 2, MaxTotalNanoUSD: &cap70})
		if err != nil {
			t.Fatal(err)
		}
		be2 := &barrierBackend{execFn: func(_ context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			return stateAssessment(req, 5, 50, true), nil
		}}
		c2 := coordinator.New(s2, be2, coordinator.Options{Jobs: 2, AccountLimit: 2, Account: "pool-1"})
		prog2, err := c2.Schedule(t.Context(), r2.ID, coordinator.Limits{Jobs: 2, AccountLimit: 2})
		if !errors.Is(err, store.ErrRunBudgetExhausted) {
			t.Fatalf("expected ErrRunBudgetExhausted, got err=%v prog=%+v", err, prog2)
		}
		if prog2.Done != 1 || prog2.Valid != 1 || prog2.Ready != 1 || prog2.InfraErrors != 0 {
			t.Fatalf("unrun trial must stay ready without capability failure: %+v", prog2)
		}
		if prog2.SuccessRate == nil || *prog2.SuccessRate != 1.0 {
			t.Fatalf("expected SuccessRate=1.0 counting unique terminals only, got %+v", prog2.SuccessRate)
		}
	})

	t.Run("concurrent_cancellation_and_zero_exec_resume_no_inflation", func(t *testing.T) {
		plan := makeSchedulingPlan(t, []string{"t1", "t2", "t3", "t4"}, []string{"sys-a"}, 1, "50", 5)
		storeDir := t.TempDir()
		s, err := store.OpenStore(t.Context(), storeDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-cancel-2", store.RunPolicy{Jobs: 2, AccountLimit: 2})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		entered := make(chan struct{}, 2)
		be := &barrierBackend{execFn: func(cctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			entered <- struct{}{}
			<-cctx.Done()
			return coordinator.ExecutionResult{Signal: "cancelled"}, cctx.Err()
		}}
		go func() {
			<-entered
			<-entered
			cancel()
		}()
		c := coordinator.New(s, be, coordinator.Options{Jobs: 2, AccountLimit: 2})
		prog, err := c.Schedule(ctx, r.ID, coordinator.Limits{Jobs: 2, AccountLimit: 2})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got err=%v prog=%+v", err, prog)
		}
		if prog.Cancelled != 4 || prog.Active != 0 || prog.Ready != 0 || len(be.cleaned) != 2 {
			t.Fatalf("expected 4 cancelled, 0 active/ready, 2 cleanups: prog=%+v cleaned=%d", prog, len(be.cleaned))
		}

		// Zero-execution resume on completed/cancelled run must NOT add events or inflate metrics!
		eventsBefore := countSQLiteEvents(t, storeDir, string(r.ID))
		prog2, err := c.Schedule(t.Context(), r.ID, coordinator.Limits{Jobs: 2, AccountLimit: 2})
		if err != nil {
			t.Fatalf("unexpected error on zero-exec cancelled resume: %v", err)
		}
		eventsAfter := countSQLiteEvents(t, storeDir, string(r.ID))
		if prog2.Status != "cancelled" || prog2.ExecutedThisRun != 0 || prog2.WallClockMS != 0 || eventsBefore != eventsAfter || !slices.Equal(prog2.DispatchOrder, prog.DispatchOrder) {
			t.Fatalf("zero-exec resume mutated counts/events: before=%d after=%d prog=%+v prog2=%+v", eventsBefore, eventsAfter, prog, prog2)
		}
	})

	t.Run("cli_bounded_concurrency_and_seeded_intra_block_order_reproducible", func(t *testing.T) {
		plan := makeSchedulingPlan(t, []string{"t1", "t2"}, []string{"sys-a", "sys-b", "sys-c"}, 1, "50", 42)
		dir := t.TempDir()
		planPath := filepath.Join(dir, "plan.json")
		rawDef, _ := json.Marshal(plan.Definition)
		if err := os.WriteFile(planPath, rawDef, 0o600); err != nil {
			t.Fatal(err)
		}
		runViaCLI := func(storeDir string) coordinator.Progress {
			ready := make(chan struct{}, 2)
			rel := make(chan struct{})
			var once sync.Once
			var firstTwo atomic.Int32
			be := &barrierBackend{execFn: func(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
				if firstTwo.Add(1) <= 2 {
					ready <- struct{}{}
					<-rel
				}
				// Duplicate charge request inside result must be deduplicated cleanly by DecideAttempt!
				cost := int64(15)
				dur := int64(6)
				res := stateAssessment(req, dur, cost, true)
				res.Charges = []core.Charge{{Request: "dup-r1", Cost: &cost}, {Request: "dup-r1", Cost: &cost}}
				return res, nil
			}}
			go func() {
				<-ready
				<-ready
				once.Do(func() { close(rel) })
			}()
			var out bytes.Buffer
			if err := runWithDeps([]string{"run", "--store", storeDir, "--run-id", "run-fixed", "--jobs", "2", planPath}, &out, &bytes.Buffer{}, cliDeps{
				coordinatorBackend:      be,
				allowConcurrentSchedule: true,
			}); err != nil {
				t.Fatalf("cli bounded run failed: %v", err)
			}
			var prog coordinator.Progress
			if err := json.Unmarshal(out.Bytes(), &prog); err != nil {
				t.Fatal(err)
			}
			return prog
		}
		p1 := runViaCLI(filepath.Join(dir, "s1"))
		p2 := runViaCLI(filepath.Join(dir, "s2"))
		if p1.Done != 6 || p1.SettledNanoUSD != 90 || p1.MaxConcurrentObserved != 2 || p1.SuccessRate == nil || *p1.SuccessRate != 1.0 {
			t.Fatalf("unexpected concurrent CLI progress: %+v", p1)
		}
		if len(p1.DispatchOrder) != 6 || len(p2.DispatchOrder) != 6 {
			t.Fatalf("expected 6 dispatches, got %d and %d", len(p1.DispatchOrder), len(p2.DispatchOrder))
		}
		// Seeded intra-block permutation must produce identical order per (Task, Repeat) across runs!
		trialCell := map[string]string{}
		rMap, _ := core.NewRun(plan, "run-fixed")
		for _, tr := range rMap.Trials {
			for _, c := range plan.Cells {
				if c.ID == tr.CellID {
					trialCell[tr.ID] = c.TaskID
				}
			}
		}
		filterByTask := func(order []string, taskID string) []string {
			var out []string
			for _, tid := range order {
				if trialCell[tid] == taskID {
					out = append(out, tid)
				}
			}
			return out
		}
		if !slices.Equal(filterByTask(p1.DispatchOrder, plan.Cells[0].TaskID), filterByTask(p2.DispatchOrder, plan.Cells[0].TaskID)) {
			t.Fatalf("seeded intra-block order drifted between identical runs: p1=%v p2=%v", p1.DispatchOrder, p2.DispatchOrder)
		}
		// status --store reports persisted DispatchOrder, SuccessRate, EvidenceCoverage!
		var stOut bytes.Buffer
		if err := run([]string{"status", "--store", filepath.Join(dir, "s1"), "run-fixed"}, &stOut, &bytes.Buffer{}); err != nil {
			t.Fatalf("status --store failed: %v", err)
		}
		var stProg coordinator.Progress
		if err := json.Unmarshal(stOut.Bytes(), &stProg); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(stProg.DispatchOrder, p1.DispatchOrder) || stProg.EvidenceCoverage == nil || *stProg.EvidenceCoverage != 1.0 || stProg.SuccessRate == nil || *stProg.SuccessRate != 1.0 {
			t.Fatalf("status --store missing unified summary: %+v", stProg)
		}
	})
}

type fakeHarborCLIStub struct {
	emitTimeout atomic.Bool
}

func (f *fakeHarborCLIStub) Run(_ context.Context, _ string, _ []string, name string, args ...string) (preflight.CommandResult, error) {
	if name == "harbor" && len(args) > 0 && args[0] == "--version" {
		return preflight.CommandResult{Stdout: "0.28.0\n"}, nil
	}
	if name == "docker" && len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		return preflight.CommandResult{Stdout: "sha256:img\n"}, nil
	}
	if name == "docker" && len(args) > 0 && (args[0] == "rm" || args[0] == "ps") {
		return preflight.CommandResult{}, nil
	}
	if name == "harbor" && len(args) >= 2 && args[0] == "trial" && args[1] == "start" {
		var trialsDir, taskDir string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--trials-dir" {
				trialsDir = args[i+1]
			}
			if args[i] == "--path" {
				taskDir = args[i+1]
			}
		}
		if len(taskDir) > 0 && filepath.Base(taskDir) == "task-timeout" {
			trialOut := filepath.Join(trialsDir, "trial-timeout")
			_ = os.MkdirAll(trialOut, 0o755)
			_ = os.WriteFile(filepath.Join(trialOut, "result.json"), []byte(`{"exception_info":{"exception_type":"AgentTimeoutError"}}`), 0o600)
			return preflight.CommandResult{ExitCode: 0}, nil
		}
		if gwRaw, err := os.ReadFile(filepath.Join(taskDir, "agent_input", "probe_env.json")); err == nil {
			var gwCfg struct {
				GatewayURL string `json:"gateway_url"`
				APIKey     string `json:"api_key"`
			}
			if json.Unmarshal(gwRaw, &gwCfg) == nil && gwCfg.GatewayURL != "" {
				req, _ := http.NewRequest(http.MethodPost, gwCfg.GatewayURL+"/chat/completions", bytes.NewBufferString(`{"model":"m1","messages":[{"role":"user","content":"probe"}]}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+gwCfg.APIKey)
				if resp, gErr := http.DefaultClient.Do(req); gErr == nil {
					resp.Body.Close()
				}
			}
		}
		trialOut := filepath.Join(trialsDir, "trial-1")
		_ = os.MkdirAll(filepath.Join(trialOut, "agent", "out"), 0o755)
		_ = os.MkdirAll(filepath.Join(trialOut, "verifier"), 0o755)
		capsB, _ := json.Marshal(runner.Capabilities{Protocol: "eval-process/1", Inputs: []string{"state/1"}, Outputs: []string{"state/1.out"}})
		_ = os.WriteFile(filepath.Join(trialOut, "agent", "describe.json"), capsB, 0o600)
		reqBytes, _ := os.ReadFile(filepath.Join(taskDir, "agent_input", "request.json"))
		var req runner.Request
		_ = json.Unmarshal(reqBytes, &req)
		resB, _ := json.Marshal(map[string]any{
			"protocol": "eval-process/1", "attempt": req.Attempt, "outcome": "completed",
			"artifacts": []map[string]string{{"type": "state/1.out", "path": "state.txt"}},
		})
		_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "result.json"), resB, 0o600)
		actual := "t1"
		for _, cand := range []string{"t1", "t2"} {
			if bytes.Contains(reqBytes, []byte(cand)) {
				actual = cand
			}
		}
		taskRaw, _ := os.ReadFile(filepath.Join(taskDir, "agent_input", "task.json"))
		var taskObj core.Task
		_ = json.Unmarshal(taskRaw, &taskObj)
		if taskObj.Input != "" {
			actual = taskObj.Input
		}
		if filepath.Base(taskDir) == "task-probe-bad" {
			actual = "wrong"
		}
		_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "state.txt"), []byte(actual), 0o600)
		_ = os.WriteFile(filepath.Join(trialOut, "agent", "agent_container_id.txt"), []byte("agent-1\n"), 0o600)
		hSum := sha256.New()
		hSum.Write([]byte("state.txt"))
		hSum.Write([]byte{0})
		hSum.Write([]byte(actual))
		hSum.Write([]byte{0})
		verB, _ := json.Marshal(map[string]any{
			"verifier_container_id": "ver-1",
			"observed_digest":       fmt.Sprintf("sha256:%x", hSum.Sum(nil)),
			"expected":              taskObj.Input,
			"actual":                actual,
		})
		_ = os.WriteFile(filepath.Join(trialOut, "verifier", "verifier_result.json"), verB, 0o600)
		return preflight.CommandResult{Stdout: "ok"}, nil
	}
	return preflight.CommandResult{}, nil
}

func probeWithStub(t *testing.T, p core.Plan) (*harbor.Harbor, harbor.Admission, error) {
	t.Helper()
	fr := &fakeHarborCLIStub{}
	hb := harbor.New(harbor.Config{CmdRunner: fr, GatewayHost: "127.0.0.1", LiveAuthorized: true, ZeroCostOnly: true, RequireGatewayTraffic: true})
	adm, err := hb.Probe(t.Context(), p)
	return hb, adm, err
}

func countSQLiteEvents(t *testing.T, storeDir, runID string) int {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(storeDir, "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM events WHERE run=?`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
