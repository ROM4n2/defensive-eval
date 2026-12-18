package experiment

import (
	"context"
	"dfs-eval/internal/manifest"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveRepeatRetryIsolation(t *testing.T) {
	m := formalTestManifest(t)
	m.Mode = manifest.ModeSample
	m.Tasks = m.Tasks[:1]
	m.Repeats = 2
	a := admittedReportFor(t, m)
	out := t.TempDir()
	b := NewHarborLiveBackend(LiveBackendConfig{ArtifactsDir: filepath.Join(out, "artifacts")})
	src := t.TempDir()
	for _, name := range []string{"agent/trial_agent_result.json", "verifier/verifier_result.json"} {
		path := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	backend := &fakeBackend{}
	backend.trialFn = func(ctx context.Context, s manifest.TrialSpec, n int, k EphemeralKey) (TrialExecution, error) {
		result, err := (&fakeBackend{}).ExecuteTrial(ctx, s, n, k)
		if err != nil || s.Group != manifest.GroupA {
			return result, err
		}
		_, err = ArchiveAttempt(src, AttemptKey{b.cfg.ArtifactsDir, s.TrialKey, n}, EvidencePolicy{Agent: true, Verifier: true})
		if err != nil {
			t.Fatal(err)
		}
		if s.Repeat == 1 && n == 1 {
			result.RetryableInfraErr = true
			return result, errors.New("transient failure with usage")
		}
		return result, nil
	}
	summary, err := Run(t.Context(), m, a, backend, Options{OutDir: out, MaxInfraRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	if summary.TotalAttempts != 7 || summary.Report.Groups[manifest.GroupA].TotalAgentCostNanoUSD != 18000000 {
		t.Fatalf("retry not accounted: %+v", summary)
	}
	n := 0
	if err := filepath.WalkDir(b.cfg.ArtifactsDir, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Name() == "trial_agent_result.json" {
			n++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("expected 3 independent attempts, got %d", n)
	}
	if summary.Report.Groups[manifest.GroupA].ValidCount != 2 {
		t.Fatalf("expected two logical outcomes: %+v", summary)
	}
}
func TestArchivePublication(t *testing.T) {
	src := t.TempDir()
	key := AttemptKey{t.TempDir(), "trial", 1}
	policy := EvidencePolicy{Agent: true}
	if _, err := ArchiveAttempt(src, key, policy); err == nil {
		t.Fatal("missing required evidence published")
	}
	canceled, err := ArchiveAttempt(src, key, EvidencePolicy{})
	if err != nil || len(canceled.Missing) != 6 {
		t.Fatalf("cancel: %+v %v", canceled, err)
	}
	key.Attempt++
	file := filepath.Join(src, "agent", "trial_agent_result.json")
	if err := os.Mkdir(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("original")
	first, err := ArchiveAttempt(src, key, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ArchiveAttempt(src, key, policy); err != nil {
		t.Fatal(err)
	}
	write("conflict")
	if _, err := ArchiveAttempt(src, key, policy); err == nil {
		t.Fatal("overwrote prior evidence")
	}
	data, err := os.ReadFile(filepath.Join(first.Dir, "trial_agent_result.json"))
	if err != nil || string(data) != "original" {
		t.Fatalf("corrupt original: %s %v", data, err)
	}
	key.Root = file
	if _, err := ArchiveAttempt(src, key, policy); err == nil {
		t.Fatal("write failure ignored")
	}
}
