package engine

import (
	"fmt"
	"testing"

	"dfs-eval/internal/infra/store"
)

func i64(v int64) *int64 { return &v }

func compareFixtureA() store.RunSnapshot {
	return store.RunSnapshot{
		Run: store.RunRecord{ID: "A"},
		Trials: []store.TrialRecord{
			{TaskID: "t2", Variant: "zeta", Repeat: 1, Status: StatusFailed, CostNanoUSD: i64(300), DurationMS: 30},
			{TaskID: "t1", Variant: "alpha", Repeat: 1, Status: StatusPassed, CostNanoUSD: i64(100), DurationMS: 10},
			{TaskID: "t1", Variant: "zeta", Repeat: 2, Status: StatusPassed, CostNanoUSD: i64(200), DurationMS: 20},
			{TaskID: "t1", Variant: "zeta", Repeat: 1, Status: StatusInfraError, DurationMS: 5},
			{TaskID: "t3", Variant: "alpha", Repeat: 1, Status: StatusFailed},
		},
		Charges: []store.ChargeRow{
			{TaskID: "t1", Variant: "alpha", Repeat: 1, LocalRequestID: "r1"},
			{TaskID: "t1", Variant: "alpha", Repeat: 1, LocalRequestID: "r2"},
			{TaskID: "t2", Variant: "zeta", Repeat: 1, LocalRequestID: "r3"},
		},
		Rescores: []store.RescoreRecord{{TaskID: "t1", Variant: "alpha", Repeat: 1, ScorerName: "s"}},
	}
}

func TestSummarizeVariantsMetricsAndOrdering(t *testing.T) {
	got := SummarizeVariants(compareFixtureA())
	if len(got) != 2 || got[0].Variant != "alpha" || got[1].Variant != "zeta" {
		t.Fatalf("variants not sorted/complete: %+v", got)
	}
	a, z := got[0], got[1]
	if a.Total != 2 || a.Passed != 1 || a.Failed != 1 || a.Errors != 0 || a.PassRatePct != 50 || a.TotalCostNano != 100 || a.TotalDurationMS != 10 {
		t.Fatalf("alpha metrics wrong: %+v", a)
	}
	if z.Total != 3 || z.Passed != 1 || z.Failed != 1 || z.Errors != 1 || z.PassRatePct != 50 || z.TotalCostNano != 500 || z.TotalDurationMS != 55 {
		t.Fatalf("zeta metrics wrong (infra_error excluded from valid outcome rate): %+v", z)
	}
	if len(SummarizeVariants(store.RunSnapshot{})) != 0 {
		t.Fatal("empty snapshot must summarize to nothing")
	}
}

func TestSummarizeVariantsSeparatesValidFailuresFromInvalidEvidence(t *testing.T) {
	snap := store.RunSnapshot{Trials: []store.TrialRecord{
		{Variant: "D", Status: StatusPassed},
		{Variant: "D", Status: StatusGateBlocked},
		{Variant: "D", Status: StatusTimeout},
		{Variant: "D", Status: StatusBudgetExceeded},
		{Variant: "D", Status: StatusInfraError},
		{Variant: "D", Status: StatusCancelled},
		{Variant: "D", Status: "future_status"},
		{Variant: "D", Status: StatusMissing},
	}}
	got := SummarizeVariants(snap)
	if len(got) != 1 || got[0].Total != 8 || got[0].Passed != 1 || got[0].Failed != 3 || got[0].Errors != 3 || got[0].Missing != 1 || got[0].PassRatePct != 25 {
		t.Fatalf("summary mixed valid outcomes with invalid evidence: %+v", got)
	}
}

func TestCompareOutcomesCostsAndDeterministicPairOrder(t *testing.T) {
	a := compareFixtureA()
	b := store.RunSnapshot{Run: store.RunRecord{ID: "B"}}
	// B flips t1/alpha to fail (win_a), t2/zeta to pass (win_b), keeps t1/zeta#2 pass (tie_pass), t3/alpha fail (tie_fail).
	b.Trials = []store.TrialRecord{
		{TaskID: "t1", Variant: "alpha", Repeat: 1, Status: StatusFailed, CostNanoUSD: i64(150)},
		{TaskID: "t2", Variant: "zeta", Repeat: 1, Status: StatusPassed, CostNanoUSD: i64(250)},
		{TaskID: "t1", Variant: "zeta", Repeat: 2, Status: StatusPassed, CostNanoUSD: i64(200)},
		{TaskID: "t3", Variant: "alpha", Repeat: 1, Status: StatusFailed},
		{TaskID: "t9", Variant: "only-b", Repeat: 1, Status: StatusPassed, CostNanoUSD: i64(7)},
	}
	rep := Compare(a, b)
	if rep.RunA != "A" || rep.RunB != "B" || rep.WinsA != 1 || rep.WinsB != 1 || rep.Ties != 2 {
		t.Fatalf("outcome counts wrong: %+v", rep)
	}
	if rep.TotalCostANano != 600 || rep.TotalCostBNano != 607 {
		t.Fatalf("totals wrong: A=%d B=%d", rep.TotalCostANano, rep.TotalCostBNano)
	}
	if rep.FailureCountsA[StatusFailed] != 2 || rep.FailureCountsA[StatusInfraError] != 1 || rep.FailureCountsB[StatusFailed] != 2 {
		t.Fatalf("failure counts wrong: A=%v B=%v", rep.FailureCountsA, rep.FailureCountsB)
	}
	var order []string
	for _, p := range rep.Pairs {
		order = append(order, fmt.Sprintf("%s/%s/%d:%s:%d", p.TaskID, p.Variant, p.Repeat, p.Outcome, p.CostDeltaNano))
	}
	want := []string{"t1/alpha/1:win_a:50", "t1/zeta/2:tie_pass:0", "t2/zeta/1:win_b:-50", "t3/alpha/1:tie_fail:0"}
	// t2/zeta: A cost 300 (failed) vs B 250 => delta -50.
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("pairs = %v, want sorted by task/variant/repeat %v", order, want)
	}
	for i := 0; i < 50; i++ { // map iteration order must never leak
		if fmt.Sprint(pairKeys(Compare(a, b))) != fmt.Sprint(pairKeys(rep)) {
			t.Fatal("Compare pair order is non-deterministic")
		}
	}
}

func TestCompareExcludesInvalidEvidenceFromPairOutcomes(t *testing.T) {
	a := store.RunSnapshot{Run: store.RunRecord{ID: "A"}, Trials: []store.TrialRecord{
		{TaskID: "infra", Variant: "D", Repeat: 1, Status: StatusInfraError},
		{TaskID: "cancelled", Variant: "D", Repeat: 1, Status: StatusCancelled},
		{TaskID: "unknown", Variant: "D", Repeat: 1, Status: "future_status"},
		{TaskID: "missing", Variant: "D", Repeat: 1, Status: StatusMissing},
	}}
	b := store.RunSnapshot{Run: store.RunRecord{ID: "B"}, Trials: []store.TrialRecord{
		{TaskID: "infra", Variant: "D", Repeat: 1, Status: StatusPassed},
		{TaskID: "cancelled", Variant: "D", Repeat: 1, Status: StatusFailed},
		{TaskID: "unknown", Variant: "D", Repeat: 1, Status: StatusPassed},
		{TaskID: "missing", Variant: "D", Repeat: 1, Status: StatusPassed},
	}}
	rep := Compare(a, b)
	if rep.WinsA != 0 || rep.WinsB != 0 || rep.Ties != 0 {
		t.Fatalf("invalid evidence affected comparison counts: %+v", rep)
	}
	if len(rep.Pairs) != 4 {
		t.Fatalf("want four visible paired cells, got %+v", rep.Pairs)
	}
	for _, pair := range rep.Pairs {
		if pair.Outcome != "excluded" {
			t.Errorf("invalid pair %s outcome = %q, want excluded", pair.TaskID, pair.Outcome)
		}
	}
}

func TestCompareIncludesGateBudgetAndTimeoutOutcomes(t *testing.T) {
	a := store.RunSnapshot{Run: store.RunRecord{ID: "A"}, Trials: []store.TrialRecord{
		{TaskID: "gate", Variant: "D", Repeat: 1, Status: StatusGateBlocked},
		{TaskID: "timeout", Variant: "D", Repeat: 1, Status: StatusTimeout},
		{TaskID: "budget", Variant: "D", Repeat: 1, Status: StatusBudgetExceeded},
	}}
	b := store.RunSnapshot{Run: store.RunRecord{ID: "B"}, Trials: []store.TrialRecord{
		{TaskID: "gate", Variant: "D", Repeat: 1, Status: StatusPassed},
		{TaskID: "timeout", Variant: "D", Repeat: 1, Status: StatusFailed},
		{TaskID: "budget", Variant: "D", Repeat: 1, Status: StatusGateBlocked},
	}}
	rep := Compare(a, b)
	if rep.WinsA != 0 || rep.WinsB != 1 || rep.Ties != 2 {
		t.Fatalf("valid terminal outcomes were not compared: %+v", rep)
	}
}

func TestGateBlockedIsTerminalStatus(t *testing.T) {
	if !isTerminalStatus(StatusGateBlocked) {
		t.Fatalf("%q must remain terminal for resume/settlement", StatusGateBlocked)
	}
}

func pairKeys(r CompareReport) []string {
	var out []string
	for _, p := range r.Pairs {
		out = append(out, fmt.Sprintf("%s/%s/%d", p.TaskID, p.Variant, p.Repeat))
	}
	return out
}

func TestInspectFiltersAndAttachesChargesAndRescores(t *testing.T) {
	snap := compareFixtureA()
	all := Inspect(snap, "", "")
	if len(all) != len(snap.Trials) {
		t.Fatalf("unfiltered Inspect = %d items, want %d", len(all), len(snap.Trials))
	}
	one := Inspect(snap, "t1", "alpha")
	if len(one) != 1 || len(one[0].Charges) != 2 || len(one[0].Rescores) != 1 || one[0].Trial.Status != StatusPassed {
		t.Fatalf("t1/alpha inspect wrong: %+v", one)
	}
	if got := Inspect(snap, "", "zeta"); len(got) != 3 {
		t.Fatalf("variant filter: %d, want 3", len(got))
	}
	if got := Inspect(snap, "t1", "zeta"); len(got) != 2 {
		t.Fatalf("task+variant filter: %+v", got)
	}
	if got := Inspect(snap, "nope", ""); len(got) != 0 {
		t.Fatalf("unknown task must match nothing: %+v", got)
	}
	if one := Inspect(snap, "t2", "zeta"); len(one[0].Charges) != 1 || len(one[0].Rescores) != 0 {
		t.Fatalf("charges must only attach to their own trial: %+v", one)
	}
}
