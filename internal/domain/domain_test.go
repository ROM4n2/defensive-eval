package domain

import (
	"dfs-eval/internal/experiment"
	"encoding/json"
	"testing"
)

func TestEngineeringProof(t *testing.T) {
	raw := `{"verifier_container_id":"verifier","observed_digest":"candidate","existing":{"exit":0,"collected":["a.py::test_a"],"reports":{"a.py::test_a":"passed"}},"hidden":{"exit":0,"collected":["b.py::test_b"],"reports":{"b.py::test_b":"passed"}}}`
	in := AssessmentInput{Kind: "engineering", Attempt: "a", Rule: "r", Agent: "agent", Candidate: "candidate", Selectors: []string{"a.py"}}
	o := &in.Observation
	o.Ref = "proof"
	o.Attempt = in.Attempt
	o.Rule = in.Rule
	if err := json.Unmarshal([]byte(raw), &o.Verifier); err != nil {
		t.Fatal(err)
	}
	for _, wrapper := range []string{"tool", "team"} {
		in.System = wrapper
		f, err := (Domain{}).Assess(t.Context(), in)
		if err != nil || !f.Target || !f.RegressionFree || !f.Constraints || len(f.Evidence) != 1 {
			t.Fatalf("%s: %+v %v", wrapper, f, err)
		}
	}
	o.Verifier.Hidden = experiment.PhaseObservation{}
	if f, err := (Domain{}).Assess(t.Context(), in); err != nil || len(f.Evidence) != 0 {
		t.Fatal("empty hidden stage accepted")
	}
	in.Kind = "state"
	in.Constraints = []string{"unobserved"}
	o.Expected = "ok"
	o.Actual = "ok"
	if f, err := (Domain{}).Assess(t.Context(), in); err != nil || len(f.Evidence) != 0 {
		t.Fatal("missing measurement classified as violation")
	}
}
