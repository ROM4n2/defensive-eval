package report

import (
	"testing"

	"dfs-eval/internal/core"
)

func TestAnalyzeRatesStabilityAndDuplicates(t *testing.T) {
	c1, c2, d1, d2 := int64(100), int64(200), int64(50), int64(70)
	rows := []core.Decision{
		{Trial: "t1", Attempt: "a1", Task: "task1", System: "sysA", Rule: "r1", Status: "SUCCESS", Cost: &c1, Duration: &d1, Evidence: []string{"ev1"}},
		{Trial: "t2", Attempt: "a2", Task: "task1", System: "sysA", Rule: "r1", Status: "SUCCESS", Cost: &c2, Duration: &d2, Evidence: []string{"ev2"}},
		{Trial: "t3", Attempt: "a3", Task: "task1", System: "sysB", Rule: "r1", Status: "TASK_FAILED", Cost: &c1, Duration: &d1, Evidence: []string{"ev3"}},
		{Trial: "t4", Attempt: "a4", Task: "task1", System: "sysB", Rule: "r1", Status: "INFRA_ERROR", Cost: &c1, Duration: &d1},
	}
	a, err := Analyze(rows)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	sysA := a.Systems["sysA"]
	if sysA.Success != 2 || sysA.Valid != 2 || *sysA.Cost != 300 || *sysA.DurationMS != 120 || sysA.Rate == nil || *sysA.Rate != 1.0 || sysA.Stability == nil || *sysA.Stability != 1.0 {
		t.Fatalf("unexpected sysA summary: %+v", sysA)
	}
	sysB := a.Systems["sysB"]
	if sysB.Success != 0 || sysB.Valid != 1 || sysB.Infra != 1 || sysB.Rate == nil || *sysB.Rate != 0.0 || sysB.Stability != nil {
		t.Fatalf("unexpected sysB summary: %+v", sysB)
	}
	if a.Rate == nil || *a.Rate != 0.5 {
		t.Fatalf("unexpected overall rate: %v", a.Rate)
	}
	if _, err := Analyze([]core.Decision{rows[0], rows[0]}); err == nil {
		t.Fatal("duplicate terminal accepted")
	}
}
