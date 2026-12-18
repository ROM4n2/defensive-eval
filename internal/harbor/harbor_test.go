package harbor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dfs-eval/internal/core"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/runner"
)

type noopRunner struct{}

func (noopRunner) Run(context.Context, string, []string, string, ...string) (preflight.CommandResult, error) {
	return preflight.CommandResult{}, nil
}

func TestHarborVerifyAdmissionRejectsDriftAndOracle(t *testing.T) {
	plan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"q"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a"},"binding":{"timeout_ms":1000,"environment":"box:1","max_nano_usd":"0"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	h := New(Config{CmdRunner: noopRunner{}, AgentImportPath: "oracle"})
	if _, err := h.Probe(t.Context(), plan); !errors.Is(err, ErrOracleForbidden) {
		t.Fatalf("expected ErrOracleForbidden, got %v", err)
	}

	adm := Admission{
		SchemaVersion:    AdmissionSchemaVersion,
		PlanID:           plan.ID,
		HarborVersion:    "0.28.0",
		ProtocolVersion:  ProtocolVersion,
		EvidenceVersion:  EvidenceVersion,
		EvidenceSource:   string(preflight.EvidenceLive),
		ImageDigests:     map[string]string{"box:1": "sha256:abc"},
		Capabilities:     map[string]runner.Capabilities{plan.Cells[0].SubjectID: {Protocol: ProtocolVersion, Inputs: []string{"state/1"}, Outputs: []string{"state/1.out"}}},
		SeparateVerifier: true,
		NoOracleChannel:  true,
		ZeroCostEndpoint: true,
		Isolated:         true,
		TimeoutVerified:  true,
		M1M3Verified:     true,
		Admitted:         true,
	}
	digest, err := computeAdmissionDigest(adm)
	if err != nil {
		t.Fatal(err)
	}
	adm.AdmissionDigest = digest
	if err := VerifyAdmission(plan, adm); err != nil {
		t.Fatalf("valid admission rejected: %v", err)
	}

	for _, mutate := range []func(*Admission){
		func(a *Admission) { a.EvidenceSource = string(preflight.EvidenceSimulated) },
		func(a *Admission) { a.ImageDigests = map[string]string{"box:1": "sha256:drifted"} },
		func(a *Admission) { a.HarborVersion = "" },
		func(a *Admission) {
			a.Capabilities[plan.Cells[0].SubjectID] = runner.Capabilities{Protocol: ProtocolVersion, Inputs: []string{"other/1"}}
		},
	} {
		bad := adm
		bad.Capabilities = map[string]runner.Capabilities{plan.Cells[0].SubjectID: adm.Capabilities[plan.Cells[0].SubjectID]}
		mutate(&bad)
		if err := VerifyAdmission(plan, bad); err == nil {
			t.Fatal("mutated admission accepted")
		}
	}

	if got := sanitizeTrialName("dfs-eval-exec-ABCXYZ123"); got != "dfs-eval-exec-abcxyz123" {
		t.Fatalf("expected lowercase container trial name, got %q", got)
	}

	paidPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"q"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"gpt-4o"},"binding":{"timeout_ms":1000,"environment":"box:1","max_nano_usd":"100","price":"p1"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	hZero := New(Config{CmdRunner: noopRunner{}, ZeroCostOnly: true, LiveAuthorized: true})
	if _, err := hZero.Probe(t.Context(), paidPlan); !errors.Is(err, ErrPaidCellRejected) {
		t.Fatalf("ZeroCostOnly probe must reject model-bound paid cell, got %v", err)
	}

	script := buildSeparateVerifierScript("e30=")
	for _, want := range []string{"dfs_observer.py", "pytest", "git", "is_protected", "candidate-diff"} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildSeparateVerifierScript missing %q", want)
		}
	}
}
