package core

import "testing"

func TestDecisionIntegrity(t *testing.T) {
	cost, duration := int64(10), int64(5)
	p := Policy{10, 5}
	f := Facts{Trial: "t", Task: "q", Rule: "r", System: "s", Attempt: "a", Signal: "completed", Duration: &duration, Charges: []Charge{{"x", &cost}}, Findings: Findings{Attempt: "a", Rule: "r", Evidence: []string{"ref"}, Target: true, RegressionFree: true, Constraints: true}}
	for _, tc := range []struct{ signal, want string }{{"completed", "SUCCESS"}, {"failed", "TASK_FAILED"}, {"timeout", "BUDGET_EXCEEDED"}, {"gate_blocked", "GATE_BLOCKED"}, {"human_required", "HUMAN_REQUIRED"}} {
		f.Signal = tc.signal
		d, err := DecideAttempt(f, p)
		if err != nil || d.Status != tc.want || !d.AcceptancePassed || d.Delivery != (tc.want == "SUCCESS") {
			t.Fatalf("%s: %+v %v", tc.signal, d, err)
		}
	}
	f.Signal = "completed"
	f.Findings.Attempt = "stale"
	if d, err := DecideAttempt(f, p); err != nil || d.Status != "INFRA_ERROR" {
		t.Fatal("cross-attempt evidence")
	}
	f.Findings.Attempt = "a"
	cost++
	if d, err := DecideAttempt(f, p); err != nil || d.Status != "BUDGET_EXCEEDED" || *d.Cost != 11 {
		t.Fatal("lost overrun")
	}
	f.Charges = append(f.Charges, Charge{"x", &duration})
	if _, err := DecideAttempt(f, p); err == nil {
		t.Fatal("conflicting usage accepted")
	}
	f.Charges = nil
	if d, err := DecideAttempt(f, p); err != nil || d.Cost != nil || d.Status != "INFRA_ERROR" {
		t.Fatal("missing usage counted as zero")
	}
}
