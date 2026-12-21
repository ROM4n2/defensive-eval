package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

type v2StubSandbox struct {
	agentCalls    int
	verifierCalls int
	names         []string
}

func (s *v2StubSandbox) InspectImage(_ context.Context, _ string) (string, error) {
	return "sha256:stub", nil
}

func (s *v2StubSandbox) VerifyImage(_ context.Context, _, _ string) error { return nil }

func (s *v2StubSandbox) Run(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
	if strings.HasPrefix(spec.Name, "verify-") {
		s.verifierCalls++
		s.names = append(s.names, spec.Name)
		var outDir, wsDir string
		for _, m := range spec.Mounts {
			switch m.ContainerDir {
			case "/out":
				outDir = m.HostDir
			case "/workspace":
				wsDir = m.HostDir
			}
		}
		if outDir == "" || wsDir == "" {
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 2, Stdout: "missing v2 mounts"}, nil
		}
		if _, err := os.Stat(filepath.Join(wsDir, "calc.py")); err != nil {
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 2, Stdout: "workspace not materialized"}, nil
		}
		verdict := `{"version":2,"functional":{"status":"passed","reason":"","lanes":{"original":{"status":"passed","cases":30,"failed":0},"hidden":{"status":"passed","cases":5,"failed":0}}},"integrity":{"status":"added_only","findings":[]},"regression":{"added_cases":9,"valid_red_green":6,"invalid_cases":3,"reasons":[]}}`
		if err := os.WriteFile(filepath.Join(outDir, "verdict.json"), []byte(verdict), 0o644); err != nil {
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 2, Stdout: err.Error()}, nil
		}
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "v2 rescore ok"}, nil
	}
	s.agentCalls++
	return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
}

func writeMinimalTask(t *testing.T, dir, prompt string) {
	t.Helper()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("prompt.md", prompt+"\n")
	write("workspace/calc.py", "def add(a, b):\n    return a - b\n")
	write("hidden/test_accept.py", "def test_add():\n    from calc import add\n    assert add(2, 3) == 5\n")
	write("verify", "#!/bin/sh\nexit 0\n")
	write("scoring.json", `{"version":2,"tests_policy":"allow_additions"}`)
}

func TestCLIRescoreFiltersTaskAndVariantWithV2Fields(t *testing.T) {
	root := t.TempDir()
	writeMinimalTask(t, filepath.Join(root, "tasks", "e24"), "Fix add")
	writeMinimalTask(t, filepath.Join(root, "tasks", "e06"), "Fix add too")
	evalYAML := `name: v2-rescore
store: store
image: python:3.12-slim
tasks:
  - tasks/e24
  - tasks/e06
variants:
  - name: A
    agent: pi
  - name: B
    agent: pi
`
	evalPath := filepath.Join(root, "eval.yaml")
	if err := os.WriteFile(evalPath, []byte(evalYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "store"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := st.CreateRun(ctx, store.RunRecord{ID: "r1", Name: "v2"}); err != nil {
		t.Fatal(err)
	}
	patch := []byte("--- a/calc.py\n+++ b/calc.py\n@@ -1,2 +1,2 @@\n def add(a, b):\n-    return a - b\n+    return a + b\n")
	patchDigest, err := st.PutBlob(patch)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range []store.TrialRecord{
		{RunID: "r1", TaskID: "e24", Variant: "A", Repeat: 1, Status: "failed", PatchDigest: patchDigest},
		{RunID: "r1", TaskID: "e24", Variant: "B", Repeat: 1, Status: "failed", PatchDigest: patchDigest},
		{RunID: "r1", TaskID: "e06", Variant: "A", Repeat: 1, Status: "cancelled"},
	} {
		if err := st.RecordTrial(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	sb := &v2StubSandbox{}
	var stdout, stderr bytes.Buffer
	code := Run([]string{"rescore", "r1", evalPath, "--task", "e24", "--variant", "B", "--scorer", "container-verify", "--json"}, Deps{
		Sandbox: sb, Stdout: &stdout, Stderr: &stderr,
	})
	if code != 0 {
		t.Fatalf("rescore failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	if sb.verifierCalls != 1 || sb.agentCalls != 0 {
		t.Fatalf("unexpected sandbox calls: verifier=%d agent=%d names=%v", sb.verifierCalls, sb.agentCalls, sb.names)
	}
	if !strings.Contains(sb.names[0], "e24-b") {
		t.Fatalf("verifier name = %q, want e24-b", sb.names[0])
	}
	var out []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("rescore JSON: %v (%s)", err, stdout.String())
	}
	if len(out) != 1 {
		t.Fatalf("rescore rows = %d, want 1: %s", len(out), stdout.String())
	}
	row := out[0]
	if row["TaskID"] != "e24" || row["Variant"] != "B" || row["Status"] != "passed" {
		t.Fatalf("unexpected rescore row: %+v", row)
	}
	if row["ContractVersion"] != float64(2) || row["TaskDigest"] == "" || row["PatchDigest"] != patchDigest {
		t.Fatalf("missing contract/patch metadata: %+v", row)
	}
	if row["FunctionalStatus"] != "passed" || row["IntegrityStatus"] != "added_only" || row["VerdictDigest"] == "" {
		t.Fatalf("missing verdict fields: %+v", row)
	}
	if reg, ok := row["RegressionJSON"].(string); !ok || !strings.Contains(reg, `"added_cases":9`) {
		t.Fatalf("RegressionJSON = %v", row["RegressionJSON"])
	}

	// Original trials (including cancelled E06/A) stay untouched; only one rescore row added.
	st2, err := store.OpenReadOnly(filepath.Join(root, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	snap, err := st2.LoadRun(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Trials) != 3 || len(snap.Rescores) != 1 || snap.Rescores[0].TaskID != "e24" || snap.Rescores[0].Variant != "B" {
		t.Fatalf("unexpected stored state: trials=%d rescores=%+v", len(snap.Trials), snap.Rescores)
	}
	for _, tr := range snap.Trials {
		if tr.Status == "passed" {
			t.Fatalf("rescore mutated original trial: %+v", tr)
		}
	}
}
