package experiment

import (
	"dfs-eval/internal/manifest"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFrozenBundleAdmission(t *testing.T) {
	m := formalTestManifest(t)
	issuer := &failingKeyIssuer{err: errors.New("unexpected issuance")}
	_, err := Run(t.Context(), m, admittedReportFor(t, m), NewHarborLiveBackend(LiveBackendConfig{TasksDir: t.TempDir()}), Options{OutDir: t.TempDir(), KeyIssuer: issuer})
	if err == nil || issuer.calls != 0 {
		t.Fatalf("missing pins: expected zero external actions, issued %d", issuer.calls)
	}
}
func TestFrozenBundleSnapshot(t *testing.T) {
	root := t.TempDir()
	m := formalTestManifest(t)
	spec := m.Tasks[0]
	dir := filepath.Join(root, spec.ID)
	if err := os.MkdirAll(filepath.Join(dir, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, stringData string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(stringData), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tb := TaskBundle{TaskID: spec.ID, RepoDir: "repo", Prompt: "fix", ExistingTestCmd: "pytest", HiddenVerifySh: "pytest secret.py", AgentImage: "agent", VerifierImage: "verifier"}
	spec.PromptDigest = assetHash([]byte(tb.Prompt))
	spec.HiddenVerifierHash = assetHash([]byte(tb.HiddenVerifySh))
	save := func(b TaskBundle) {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		write("task_bundle.json", string(raw))
	}
	save(tb)
	write("repo/a.py", "original")
	source := BundleSource{TasksDir: root, BaseImage: "default"}
	f, err := FreezeBundle(spec, source)
	if err != nil {
		t.Fatal(err)
	}
	pin := f.Pin()
	if err := VerifyFrozen(f, pin); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*TaskBundle){
		func(b *TaskBundle) { b.Prompt += "x" }, func(b *TaskBundle) { b.HiddenVerifySh += "x" }, func(b *TaskBundle) { b.ExistingTestCmd += "x" }, func(b *TaskBundle) { b.AgentImage += "x" }, func(b *TaskBundle) { b.VerifierImage += "x" }, func(b *TaskBundle) { b.RepoDir = "../repo" },
	} {
		bad := tb
		mutate(&bad)
		save(bad)
		if altered, e := FreezeBundle(spec, source); e == nil && VerifyFrozen(altered, pin) == nil {
			t.Fatalf("accepted changed bundle %+v", bad)
		}
	}
	save(tb)
	write("repo/a.py", "changed")
	if altered, e := FreezeBundle(spec, source); e != nil || VerifyFrozen(altered, pin) == nil {
		t.Fatalf("baseline drift: %v", e)
	}
	if e := VerifyFrozen(f, pin); e != nil || string(f.Files["a.py"].Data) != "original" {
		t.Fatalf("snapshot changed: %v", e)
	}
	original := f.Files["a.py"]
	altered := original
	altered.Executable = !original.Executable
	f.Files["a.py"] = altered
	if VerifyFrozen(f, pin) == nil {
		t.Fatal("executable flag not pinned")
	}
	f.Files["a.py"] = original
	f.Files["a.py"].Data[0] = 'X'
	if VerifyFrozen(f, pin) == nil {
		t.Fatal("modified snapshot accepted")
	}
}
func TestFrozenSelection(t *testing.T) {
	root := t.TempDir()
	m := formalTestManifest(t)
	pins := map[string]BundlePin{}
	cli, skills := t.TempDir(), t.TempDir()
	files := []string{filepath.Join(cli, "dfs_cli", "main.py"), filepath.Join(skills, "dfs-debug", "SKILL.md")}
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("approved"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range m.Tasks {
		s := &m.Tasks[i]
		s.PromptDigest = assetHash([]byte("fix"))
		s.HiddenVerifierHash = assetHash([]byte("pytest hidden"))
		dir := filepath.Join(root, s.ID)
		if err := os.MkdirAll(filepath.Join(dir, "repo"), 0700); err != nil {
			t.Fatal(err)
		}
		tb := TaskBundle{TaskID: s.ID, RepoDir: "repo", Prompt: "fix", ExistingTestCmd: "pytest", HiddenVerifySh: "pytest hidden"}
		raw, err := json.Marshal(tb)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task_bundle.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "repo", "a"), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := FreezeBundle(*s, BundleSource{root, "agent", cli, skills})
		if err != nil {
			t.Fatal(err)
		}
		pins[s.ID] = f.Pin()
	}
	a := admittedReportFor(t, m)
	a.BundlePins = map[string]string{}
	for id, p := range pins {
		a.BundlePins[id] = string(p)
	}
	b := NewHarborLiveBackend(LiveBackendConfig{TasksDir: root, BaseImage: "agent", TrustedPins: pins, DFSCLISrcDir: cli, DFSSkillsDir: skills})
	frozen, err := b.admit(m, a)
	if err != nil {
		t.Fatal(err)
	}
	trials, err := manifest.Compile(m)
	if err != nil || trials[0].ExperimentDigest != a.ExperimentDigest {
		t.Fatalf("legacy identity changed %v", err)
	}
	last := m.Tasks[len(m.Tasks)-1].ID
	reject := func() {
		t.Helper()
		issuer := &failingKeyIssuer{err: errors.New("unexpected issue")}
		_, e := Run(t.Context(), m, a, b, Options{OutDir: t.TempDir(), KeyIssuer: issuer})
		if e == nil || issuer.calls != 0 {
			t.Fatalf("drift accepted: %v calls=%d", e, issuer.calls)
		}
	}
	for _, file := range files {
		if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	staged := t.TempDir()
	for _, trial := range trials {
		if trial.Group != manifest.GroupB {
			continue
		}
		snap, err := frozen.verified(trial.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if err := frozen.writeLiveTrialTask(staged, snap, trial, "agent", "local", "test"); err != nil {
			t.Fatal(err)
		}
		break
	}
	for _, rel := range []string{"dfs_cli/main.py", "dfs_skills/dfs-debug/SKILL.md"} {
		data, err := os.ReadFile(filepath.Join(staged, "environment", rel))
		if err != nil || string(data) != "approved" {
			t.Fatalf("mutable DFS asset %s: %q %v", rel, data, err)
		}
	}
	reject()
	for _, file := range files {
		if err := os.WriteFile(file, []byte("approved"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a.BundlePins[last] = "obsolete"
	reject()
	a.BundlePins[last] = string(pins[last])
	if err := os.WriteFile(filepath.Join(root, last, "repo", "a"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	snapshot, err := frozen.verified(last)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := snapshot.stage(dst); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dst, "a"))
	if err != nil || string(data) != "old" {
		t.Fatalf("executed mutable source: %s %v", data, err)
	}
}
func TestFrozenPathGuards(t *testing.T) {
	seen := map[string]bool{}
	if err := checkFrozenPath("tests/A.py", 0, seen); err != nil {
		t.Fatal(err)
	}
	if checkFrozenPath("tests/a.py", 0, seen) == nil || checkFrozenPath("linked", os.ModeSymlink, seen) == nil {
		t.Fatal("collision or symlink accepted")
	}
}
