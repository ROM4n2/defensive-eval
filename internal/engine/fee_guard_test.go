package engine

import (
	"context"
	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type badRevoke struct{ meter.UpstreamProvider }

func (badRevoke) RevokeKey(context.Context, string) error { return errors.New("revoke failed") }

func TestFeeEvidenceStopsDispatch(t *testing.T) {
	for _, mode := range []string{"revoke", "missing", "partial", "empty"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				usage := map[string]string{"missing": "null", "partial": `{"prompt_tokens":100}`, "empty": "{}", "revoke": `{"prompt_tokens":100,"completion_tokens":1}`}[mode]
				fmt.Fprintf(w, `{"id":"id","model":"m-budget","usage":%s}`, usage)
			}))
			defer srv.Close()
			spec := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("mock", srv.URL, "fake"))
			spec.Variants[0].RequireModelMatch = true
			if mode == "revoke" {
				spec.Upstream = badRevoke{spec.Upstream}
			}
			sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
				callProxy(s)
				if mode != "revoke" {
					callProxy(s)
				}
				return sandbox.ContainerResult{}, nil
			}}
			rep, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
			if !errors.Is(err, errEvidence) || hits.Load() != 1 || len(rep.Trials) != 1 || rep.PassedTrials != 0 || rep.Run.Status != "incomplete" {
				t.Fatalf("calls=%d trials=%d passed=%d err=%v", hits.Load(), len(rep.Trials), rep.PassedTrials, err)
			}
		})
	}
}

func TestStrictPaidRunNeedsGuard(t *testing.T) {
	var hits atomic.Int64
	up := r4Upstream(t, &hits)
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("local", up.URL, "test"))
	spec.MaxTrialNanoUSD = 250000000
	spec.MaxTotalNanoUSD = 8000000000
	spec.Variants[0].RequireModelMatch = true
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		callProxy(s)
		return sandbox.ContainerResult{}, nil
	}}
	_, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
	if err == nil || hits.Load() != 0 {
		t.Fatalf("unbounded calls=%d err=%v", hits.Load(), err)
	}
}

func TestGuardTrialStopsAtRequestLimitAndPersistsIntents(t *testing.T) {
	var hits atomic.Int64
	up := r4Upstream(t, &hits)
	st := r4Store(t)
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("local", up.URL, "test"))
	spec.MaxTrialNanoUSD = 250000000
	spec.MaxTotalNanoUSD = 8000000000
	spec.Variants[0].RequireModelMatch = true
	spec.Guard = &meter.RequestGuard{MaxRequests: 2, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.05"}
	var calls atomic.Int32
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		for i := 0; i < 3; i++ {
			if code := callProxy(s); code != http.StatusOK && code != http.StatusPaymentRequired {
				t.Errorf("unexpected proxy status %d", code)
			}
			calls.Add(1)
		}
		return sandbox.ContainerResult{}, nil
	}}
	rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 || calls.Load() != 3 {
		t.Fatalf("hits=%d calls=%d, want exactly 2 upstream deliveries", hits.Load(), calls.Load())
	}
	if rep.Trials[0].Status != StatusBudgetExceeded || !strings.Contains(rep.Trials[0].FailureReason, "request count limit reached") || rep.Run.Status != "budget_stopped" {
		t.Fatalf("trial=%+v run=%q", rep.Trials[0], rep.Run.Status)
	}
	snap, err := st.LoadRun(t.Context(), spec.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Charges) != 2 {
		t.Fatalf("want 2 persisted request rows, got %d", len(snap.Charges))
	}
	for _, c := range snap.Charges {
		if c.StatusCode != 200 || c.CostNanoUSD == nil {
			t.Fatalf("intent row not settled: %+v", c)
		}
	}
}

func TestGuardRejectsUnprovablePriceBeforeDispatch(t *testing.T) {
	var hits atomic.Int64
	var agentCalls atomic.Int32
	up := r4Upstream(t, &hits)
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("local", up.URL, "test"))
	spec.MaxTrialNanoUSD = 250000000
	spec.MaxTotalNanoUSD = 8000000000
	spec.Variants[0].RequireModelMatch = true
	spec.Guard = &meter.RequestGuard{MaxRequests: 2, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.05"}
	cat, err := meter.NewPriceCatalog(nil, nil) // no frozen override price for m-budget
	if err != nil {
		t.Fatal(err)
	}
	spec.Catalog = cat
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		agentCalls.Add(1)
		callProxy(s)
		return sandbox.ContainerResult{}, nil
	}}
	_, err = NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
	if err == nil || hits.Load() != 0 || agentCalls.Load() != 0 {
		t.Fatalf("err=%v hits=%d agentCalls=%d", err, hits.Load(), agentCalls.Load())
	}
}

func TestGuardRequiresZeroRetriesAndSerialJobs(t *testing.T) {
	up := r4Upstream(t, nil)
	for name, mutate := range map[string]func(*RunSpec){
		"retries": func(s *RunSpec) { s.MaxRetries = 1 },
		"jobs":    func(s *RunSpec) { s.Jobs = 2 },
	} {
		spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("local", up.URL, "test"))
		spec.MaxTrialNanoUSD = 250000000
		spec.MaxTotalNanoUSD = 8000000000
		spec.Variants[0].RequireModelMatch = true
		spec.Guard = &meter.RequestGuard{MaxRequests: 2, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.05"}
		mutate(&spec)
		var agentCalls atomic.Int32
		sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			agentCalls.Add(1)
			return sandbox.ContainerResult{}, nil
		}}
		if _, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil); err == nil || agentCalls.Load() != 0 {
			t.Fatalf("%s: err=%v agentCalls=%d", name, err, agentCalls.Load())
		}
	}
}

func TestGuardBlocksResumedUnresolvedIntent(t *testing.T) {
	var hits atomic.Int64
	var agentCalls atomic.Int32
	st := r4Store(t)
	up := r4Upstream(t, &hits)
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("local", up.URL, "test"))
	spec.RunID = "run-guard-resume"
	spec.MaxTrialNanoUSD = 250000000
	spec.MaxTotalNanoUSD = 8000000000
	spec.Variants[0].RequireModelMatch = true
	spec.Guard = &meter.RequestGuard{MaxRequests: 10, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.05"}
	if err := st.CreateRun(t.Context(), store.RunRecord{ID: spec.RunID, Name: spec.RunID}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendCharge(t.Context(), store.ChargeRow{
		RunID: spec.RunID, TaskID: spec.Tasks[0].ID, Variant: "v1", Repeat: 1, LocalRequestID: "crashed-a0-req-0001",
	}); err != nil {
		t.Fatal(err)
	}
	spec.Resume = true
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		agentCalls.Add(1)
		callProxy(s)
		return sandbox.ContainerResult{}, nil
	}}
	rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
	if !errors.Is(err, errEvidence) || hits.Load() != 0 || agentCalls.Load() != 0 {
		t.Fatalf("err=%v hits=%d agentCalls=%d", err, hits.Load(), agentCalls.Load())
	}
	if len(rep.Trials) != 1 || rep.Trials[0].Status != StatusInfraError || !rep.Trials[0].CostUnknown || rep.Run.Status != "incomplete" {
		t.Fatalf("trials=%+v run=%q", rep.Trials, rep.Run.Status)
	}
}
