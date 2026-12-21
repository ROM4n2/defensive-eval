package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
)

func TestTrialEvidence(t *testing.T) {
	const pass = `[DFS-PI] {"status":"pass"}`
	for _, tc := range []struct {
		name, stderr, served, want string
		unknown, halt              bool
	}{
		{"valid", pass, "m-budget", StatusPassed, false, false},
		{"blocked", `[DFS-PI] {"status":"blocked","reason":"stop"}`, "m-budget", "gate_blocked", false, false},
		{"unavailable", `[DFS-PI] {"status":"unavailable"}`, "m-budget", StatusInfraError, false, true},
		{"absent", "", "m-budget", StatusInfraError, false, true},
		{"duplicate", pass + "\n" + pass, "m-budget", StatusInfraError, false, true},
		{"duplicate key", `[DFS-PI] {"status":"blocked","status":"pass"}`, "m-budget", StatusInfraError, false, true},
		{"invalid", pass + "oops", "m-budget", StatusInfraError, false, true},
		{"drift", pass, "unpriced-alternate", StatusInfraError, true, true},
		{"no identity", pass, "", StatusInfraError, true, true},
		{"no calls", pass, "none", StatusInfraError, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"up","model":%q,"usage":{"prompt_tokens":1000,"completion_tokens":0}}`, tc.served)
			}))
			defer up.Close()
			spec := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", up.URL, "k"))
			spec.Variants[0].RequireModelMatch = true
			spec.Variants[0].RequirePiStop = true
			spec.MaxRetries = 2
			sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
				if tc.served != "none" && callProxy(s) != 200 {
					t.Error("agent request failed")
				}
				return sandbox.ContainerResult{ContainerName: s.Name, Stderr: tc.stderr}, nil
			}}
			st := r4Store(t)
			rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
			if (err != nil) != tc.halt || len(rep.Trials) == 0 {
				t.Fatalf("err=%v rows=%d", err, len(rep.Trials))
			}
			if tc.halt && (sb.agentCalls != 1 || rep.Run.Status != "incomplete") {
				t.Fatalf("calls=%d run=%s", sb.agentCalls, rep.Run.Status)
			}
			for _, tr := range rep.Trials {
				if tr.Status != tc.want || tr.CostUnknown != tc.unknown {
					t.Fatalf("status=%s unknown=%v reason=%q", tr.Status, tr.CostUnknown, tr.FailureReason)
				}
				if tc.name == "blocked" && !strings.Contains(tr.FailureReason, "GATE_BLOCKED") {
					t.Fatal(tr.FailureReason)
				}
			}
			snap, err := st.LoadRun(t.Context(), spec.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.served != "none" && (len(snap.Charges) != sb.agentCalls || (snap.Charges[0].CostNanoUSD == nil) != tc.unknown) {
				t.Fatalf("charges=%+v", snap.Charges)
			}
			if tc.halt {
				spec.Resume = true
				_, err = NewRunner(st, sb).Run(t.Context(), spec, nil)
				if !errors.Is(err, errEvidence) || sb.agentCalls != 1 {
					t.Errorf("resume: calls=%d err=%v", sb.agentCalls, err)
				}
			}
		})
	}
}

func TestChargeStorageFailureStopsDispatch(t *testing.T) {
	st := r4Store(t)
	db, err := sql.Open("sqlite", filepath.Join(st.Root(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TRIGGER reject_charge BEFORE INSERT ON charges BEGIN SELECT RAISE(ABORT,'fixture rejection'); END"); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	up := r4Upstream(t, &hits)
	spec := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", up.URL, "k"))
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		if callProxy(s) == 200 {
			t.Error("request must be refused when intent persistence fails")
		}
		return sandbox.ContainerResult{ContainerName: s.Name}, nil
	}}
	rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
	if !errors.Is(err, errEvidence) || !strings.Contains(err.Error(), "fixture rejection") || len(rep.Trials) != 1 || sb.agentCalls != 1 || rep.Trials[0].Status != StatusInfraError || !rep.Trials[0].CostUnknown || hits.Load() != 0 {
		t.Fatalf("err=%v trials=%+v hits=%d", err, rep.Trials, hits.Load())
	}
}

func TestChargeSettlementStorageFailureMarksEvidenceUnknownAndStopsDispatch(t *testing.T) {
	st := r4Store(t)
	db, err := sql.Open("sqlite", filepath.Join(st.Root(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TRIGGER reject_settlement BEFORE INSERT ON charges WHEN NEW.status_code != 0 BEGIN SELECT RAISE(ABORT,'settlement fixture rejection'); END"); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	up := r4Upstream(t, &hits)
	spec := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.Variants[0].RequireModelMatch = true
	var agentCalls atomic.Int32
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		agentCalls.Add(1)
		if code := callProxy(s); code != http.StatusOK {
			t.Errorf("mocked request returned status %d, want 200", code)
		}
		return sandbox.ContainerResult{ContainerName: s.Name}, nil
	}}
	rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
	if !errors.Is(err, errEvidence) || !strings.Contains(err.Error(), "settlement fixture rejection") {
		t.Fatalf("Run error = %v, want settlement evidence error", err)
	}
	if hits.Load() != 1 || agentCalls.Load() != 1 {
		t.Fatalf("upstream requests=%d agent calls=%d, want one each and no next trial", hits.Load(), agentCalls.Load())
	}
	if len(rep.Trials) != 1 || rep.Trials[0].Status != StatusInfraError || !rep.Trials[0].CostUnknown || rep.Run.Status != "incomplete" {
		t.Fatalf("trial/report failed to preserve unresolved billing evidence: trials=%+v run=%q", rep.Trials, rep.Run.Status)
	}
	snap, err := st.LoadRun(t.Context(), spec.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Charges) != 1 || snap.Charges[0].StatusCode != 0 || snap.Charges[0].CostNanoUSD != nil {
		t.Fatalf("rejected settlement was represented as settled: %+v", snap.Charges)
	}
}
