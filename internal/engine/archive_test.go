package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
)

func TestVerifierArchiveFailureCannotPass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stop   bool
		stderr string
	}{
		{"plain", false, ""}, {"missing stop", true, ""}, {"passing stop", true, `[DFS-PI] {"status":"pass"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := r4Store(t)
			db, err := sql.Open("sqlite", filepath.Join(st.Root(), "store.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.Exec("CREATE TRIGGER reject_blob BEFORE INSERT ON blobs BEGIN SELECT RAISE(ABORT,'archive rejected'); END"); err != nil {
				t.Fatal(err)
			}
			up := r4Upstream(t, nil)
			spec := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", up.URL, "k"))
			spec.MaxRetries = 2
			spec.Variants[0].RequirePiStop = tc.stop
			sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
				return sandbox.ContainerResult{ContainerName: s.Name, Stderr: tc.stderr}, nil
			}}
			rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
			if !errors.Is(err, errEvidence) || !strings.Contains(err.Error(), "archive rejected") || len(rep.Trials) != 1 || rep.Trials[0].Status != StatusInfraError || rep.PassedTrials != 0 || sb.verifierCalls != 1 {
				t.Fatalf("err=%v passed=%d verified=%d", err, rep.PassedTrials, sb.verifierCalls)
			}
		})
	}
}

func TestTimeoutBeforeFirstRequestPreservesTimeout(t *testing.T) {
	up := r4Upstream(t, nil)
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.Variants[0].RequireModelMatch = true
	sb := &fakeSandbox{agentFn: func(context.Context, sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{TimedOut: true}, sandbox.ErrTimeout
	}}
	rep, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
	if err != nil || len(rep.Trials) != 1 || rep.Trials[0].Status != StatusTimeout || rep.Trials[0].CostUnknown || rep.Trials[0].FailureReason != "agent timed out" {
		t.Fatalf("err=%v trials=%+v", err, rep.Trials)
	}
}

func TestCancelBeforeFirstRequestAllowsResume(t *testing.T) {
	st := r4Store(t)
	up := r4Upstream(t, nil)
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.Variants[0].RequireModelMatch = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sb := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		cancel()
		return sandbox.ContainerResult{ContainerName: s.Name}, context.Canceled
	}}
	rep, err := NewRunner(st, sb).Run(ctx, spec, nil)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(rep.Trials) != 1 || rep.Trials[0].Status != StatusCancelled || rep.Trials[0].CostUnknown {
		t.Fatalf("cancelled: %+v", rep.Trials)
	}
	spec.Resume = true
	sb.agentFn = func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		if callProxy(s) != 200 {
			t.Error("request failed")
		}
		return sandbox.ContainerResult{ContainerName: s.Name}, nil
	}
	rep, err = NewRunner(st, sb).Run(t.Context(), spec, nil)
	if err != nil || sb.agentCalls != 2 || rep.PassedTrials != 1 {
		t.Fatalf("resume: calls=%d passed=%d err=%v", sb.agentCalls, rep.PassedTrials, err)
	}
}
