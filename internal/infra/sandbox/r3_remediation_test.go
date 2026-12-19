package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---------- Option A: --internal network + relay ----------

func argsHave(args []string, want ...string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		if slices.Equal(args[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

func proxyOnlySpec() ContainerSpec {
	return ContainerSpec{
		Name:            "dfs-agent-1",
		Image:           "python:3.12-slim",
		Command:         []string{"sh", "-c", "true"},
		Network:         NetworkProxyOnly,
		ProxyTargetHost: "host.docker.internal",
		ProxyTargetPort: 54321,
		Timeout:         5 * time.Second,
	}
}

func TestProxyOnlyBuildsInternalNetworkRelayAndDetachedCleanup(t *testing.T) {
	if ProxyRelayAlias != "dfs-proxy" || ProxyRelayPort != 18080 {
		t.Fatalf("relay constants = %q:%d", ProxyRelayAlias, ProxyRelayPort)
	}
	const net, relay, agent = "dfs-net-dfs-agent-1", "dfs-agent-1-relay", "dfs-agent-1"

	for _, mode := range []string{"normal", "cancelled-mid-run"} {
		fr := &fakeCmdRunner{}
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		fr.fn = func(ctx context.Context, _ string, args []string) (CmdResult, error) {
			if len(args) > 0 && args[0] == "run" && mode == "cancelled-mid-run" {
				cancel()
				<-ctx.Done()
				return CmdResult{ExitCode: -1}, ctx.Err()
			}
			return CmdResult{}, nil
		}
		dr := NewDockerRunner("docker", fr, 2*time.Second)
		_, _ = dr.Run(parent, proxyOnlySpec())

		idx := func(pred func(c recordedCall) bool) int {
			for i, c := range fr.calls {
				if pred(c) {
					return i
				}
			}
			return -1
		}
		iNet := idx(func(c recordedCall) bool { return argsHave(c.args, "network", "create", "--internal", net) })
		iCreate := idx(func(c recordedCall) bool {
			return len(c.args) > 0 && c.args[0] == "create" && argsHave(c.args, "--name", relay)
		})
		iConn := idx(func(c recordedCall) bool { return argsHave(c.args, "network", "connect", "bridge", relay) })
		iStart := idx(func(c recordedCall) bool { return argsHave(c.args, "start", relay) })
		iRun := idx(func(c recordedCall) bool { return len(c.args) > 0 && c.args[0] == "run" })
		iRmAgent := idx(func(c recordedCall) bool { return argsHave(c.args, "rm", "-f", agent) })
		iRmRelay := idx(func(c recordedCall) bool { return argsHave(c.args, "rm", "-f", relay) })
		iNetRm := idx(func(c recordedCall) bool { return argsHave(c.args, "network", "rm", net) })
		iNetLs := idx(func(c recordedCall) bool { return argsHave(c.args, "network", "ls") })
		order := []int{iNet, iCreate, iConn, iStart, iRun, iRmAgent, iRmRelay, iNetRm, iNetLs}
		for i, v := range order {
			if v < 0 || (i > 0 && v <= order[i-1]) {
				t.Fatalf("%s: wrong/missing docker call order %v; calls=%+v", mode, order, fr.calls)
			}
		}

		rc := fr.calls[iCreate].args
		for _, want := range [][]string{
			{"--network=" + net}, {"--network-alias=" + ProxyRelayAlias},
			{"--add-host=host.docker.internal:host-gateway"}, {"--cap-drop=ALL"},
			{"-e", "DFS_RELAY_TARGET_HOST=host.docker.internal"}, {"-e", "DFS_RELAY_TARGET_PORT=54321"},
			{"-e", "DFS_RELAY_LISTEN_PORT=18080"}, {"python:3.12-slim"},
		} {
			if !argsHave(rc, want...) {
				t.Fatalf("%s: relay create missing %v: %v", mode, want, rc)
			}
		}

		ra := fr.calls[iRun].args
		if !slices.Contains(ra, "--network="+net) {
			t.Fatalf("%s: agent not on internal network: %v", mode, ra)
		}
		for _, a := range ra {
			if strings.HasPrefix(a, "--add-host") || strings.Contains(a, "bridge") || a == "--network=host" {
				t.Fatalf("%s: agent has public route arg %q: %v", mode, a, ra)
			}
		}
		for _, i := range []int{iRmAgent, iRmRelay, iNetRm, iNetLs} {
			if fr.calls[i].ctxErr != nil {
				t.Fatalf("%s: cleanup call %v used cancelled ctx: %v", mode, fr.calls[i].args, fr.calls[i].ctxErr)
			}
		}
	}
}

func TestProxyOnlyFailsClosedWithoutProxyTarget(t *testing.T) {
	cases := map[string]func(*ContainerSpec){
		"missing host": func(s *ContainerSpec) { s.ProxyTargetHost = "" },
		"missing port": func(s *ContainerSpec) { s.ProxyTargetPort = 0 },
		"port range":   func(s *ContainerSpec) { s.ProxyTargetPort = 70000 },
		"hostile host": func(s *ContainerSpec) { s.ProxyTargetHost = "a;b" },
	}
	for name, mut := range cases {
		spec := proxyOnlySpec()
		mut(&spec)
		fr := &fakeCmdRunner{}
		_, err := NewDockerRunner("docker", fr, time.Second).Run(t.Context(), spec)
		if !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: err=%v, want ErrInvalidSpec", name, err)
		}
		if len(fr.calls) != 0 {
			t.Errorf("%s: docker invoked despite invalid spec: %+v", name, fr.calls)
		}
		if _, err := BuildRunArgs(spec); !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: BuildRunArgs err=%v, want ErrInvalidSpec", name, err)
		}
	}
}

// ---------- forceRemove semantics ----------

func TestForceRemoveKeepsRunErrWhenContainerNeverExisted(t *testing.T) {
	runErr := errors.New("docker run: pull access denied")
	rmErr := errors.New("Error: No such container")
	mk := func(psOut string) *DockerRunner {
		return NewDockerRunner("docker", &fakeCmdRunner{fn: func(_ context.Context, _ string, args []string) (CmdResult, error) {
			switch args[0] {
			case "run":
				return CmdResult{ExitCode: 125}, runErr
			case "rm":
				return CmdResult{ExitCode: 1}, rmErr
			case "ps":
				return CmdResult{Stdout: psOut}, nil
			}
			return CmdResult{}, nil
		}}, time.Second)
	}
	spec := ContainerSpec{Name: "dfs-x", Image: "alpine:3.20", Command: []string{"true"}}

	// Never created: rm fails but ps is empty => already absent, runErr must survive untouched.
	_, err := mk("").Run(t.Context(), spec)
	if !errors.Is(err, runErr) || errors.Is(err, ErrCleanupFailed) {
		t.Fatalf("never-created: err=%v, want runErr without ErrCleanupFailed", err)
	}
	// True cleanup failure: container still listed => both errors preserved.
	_, err = mk("abc123\n").Run(t.Context(), spec)
	if !errors.Is(err, runErr) || !errors.Is(err, ErrCleanupFailed) {
		t.Fatalf("stuck container: err=%v, want Join(runErr, ErrCleanupFailed)", err)
	}
}

// ---------- patch correctness ----------

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDiffPatchApplyPatchRoundTripEdgeCases(t *testing.T) {
	cases := []struct {
		name       string
		base, work map[string]string
	}{
		{"deleted line starting with dashes", map[string]string{"a.txt": "keep\n-- sql comment\nend\n"}, map[string]string{"a.txt": "keep\nend\n"}},
		{"added line starting with plus", map[string]string{"a.txt": "keep\nend\n"}, map[string]string{"a.txt": "keep\n++ x\n+++ y\nend\n"}},
		{"created empty file", map[string]string{"x.txt": "x\n"}, map[string]string{"x.txt": "x\n", "pkg/__init__.py": ""}},
		{"deleted empty file", map[string]string{"x.txt": "x\n", "pkg/__init__.py": ""}, map[string]string{"x.txt": "x\n"}},
		{"modified prefix of file without EOF newline", map[string]string{"a.txt": "x\ny\nz"}, map[string]string{"a.txt": "X\ny\nz"}},
		{"untouched tail without EOF newline", map[string]string{"a.txt": "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten"}, map[string]string{"a.txt": "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten"}},
		{"EOF newline removed", map[string]string{"a.txt": "a\nb\n"}, map[string]string{"a.txt": "a\nb"}},
		{"EOF newline added", map[string]string{"a.txt": "a\nb"}, map[string]string{"a.txt": "a\nb\n"}},
		{"appended line after no-newline tail", map[string]string{"a.txt": "a\nb"}, map[string]string{"a.txt": "a\nb\nc"}},
		{"CRLF preserved", map[string]string{"a.txt": "a\r\nb\r\n"}, map[string]string{"a.txt": "a\r\nB\r\n"}},
		{"empty to non-empty", map[string]string{"a.txt": ""}, map[string]string{"a.txt": "hi\n"}},
	}
	for _, tc := range cases {
		base, work, target := t.TempDir(), t.TempDir(), t.TempDir()
		writeTree(t, base, tc.base)
		writeTree(t, work, tc.work)
		patch, err := DiffPatch(base, work)
		if err != nil {
			t.Fatalf("%s: DiffPatch: %v", tc.name, err)
		}
		if err := CopyDir(base, target); err != nil {
			t.Fatalf("%s: CopyDir: %v", tc.name, err)
		}
		if err := ApplyPatch(target, patch); err != nil {
			t.Fatalf("%s: ApplyPatch: %v\n%s", tc.name, err, patch)
		}
		got, want := readTree(t, target), readTree(t, work)
		if len(want) == 0 {
			t.Fatalf("%s: vacuous fixture", tc.name)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: tree mismatch got=%q want=%q\npatch:\n%s", tc.name, got, want, patch)
		}
		for k, v := range want {
			if g, ok := got[k]; !ok || g != v {
				t.Fatalf("%s: %s = %q (present=%v), want %q\npatch:\n%s", tc.name, k, g, ok, v, patch)
			}
		}
	}
}

func TestApplyPatchPureInsertionHunk(t *testing.T) {
	target := t.TempDir()
	writeTree(t, target, map[string]string{"f.txt": "1\n2\n3\n4\n5\n6\n"})
	patch := []byte("--- a/f.txt\n+++ b/f.txt\n@@ -5,0 +6,1 @@\n+five-and-half\n")
	if err := ApplyPatch(target, patch); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	if got := readTree(t, target)["f.txt"]; got != "1\n2\n3\n4\n5\nfive-and-half\n6\n" {
		t.Fatalf("insertion landed wrong: %q", got)
	}
}

func TestExecutableModeIsCarriedByPatch(t *testing.T) {
	// Platform-independent: the patch format carries the mode and the parser honours it.
	raw := []byte("new file mode 100755\n--- /dev/null\n+++ b/run.sh\n@@ -0,0 +1,1 @@\n+echo hi\n")
	fps, err := parseUnifiedPatch(raw)
	if err != nil || len(fps) != 1 || fps[0].mode != 0o755 {
		t.Fatalf("parse mode: %+v err=%v", fps, err)
	}
	target := t.TempDir()
	if err := ApplyPatch(target, raw); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // Windows has no exec bit to observe; parse-level assertion above is the contract here.
	}
	st, err := os.Stat(filepath.Join(target, "run.sh"))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("applied mode = %v err=%v, want 0755", st.Mode().Perm(), err)
	}
	// Round trip through DiffPatch: new executable + chmod-only change + plain file stays 0644.
	base, work, tgt := t.TempDir(), t.TempDir(), t.TempDir()
	writeTree(t, base, map[string]string{"tool.sh": "echo a\n"})
	writeTree(t, work, map[string]string{"tool.sh": "echo a\n", "new.sh": "echo n\n", "plain.txt": "p\n"})
	_ = os.Chmod(filepath.Join(work, "tool.sh"), 0o755)
	_ = os.Chmod(filepath.Join(work, "new.sh"), 0o755)
	patch, err := DiffPatch(base, work)
	if err != nil {
		t.Fatal(err)
	}
	if err := CopyDir(base, tgt); err != nil {
		t.Fatal(err)
	}
	if err := ApplyPatch(tgt, patch); err != nil {
		t.Fatalf("ApplyPatch: %v\n%s", err, patch)
	}
	for rel, want := range map[string]os.FileMode{"tool.sh": 0o755, "new.sh": 0o755, "plain.txt": 0o644} {
		st, err := os.Stat(filepath.Join(tgt, rel))
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s mode=%v err=%v want %v\n%s", rel, st.Mode().Perm(), err, want, patch)
		}
	}
}

// makeDirLink creates a real directory symlink, or a junction on Windows when symlinks are unprivileged.
func makeDirLink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err == nil {
			return
		} else {
			t.Fatalf("cannot create symlink or junction: %v: %s", err, out)
		}
	}
	t.Fatalf("cannot create directory symlink %s -> %s", link, target)
}

func TestApplyPatchRejectsParentSymlinkEscapeAndBinary(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	makeDirLink(t, filepath.Join(target, "sub"), outside)

	create := []byte("--- /dev/null\n+++ b/sub/pwn.txt\n@@ -0,0 +1,1 @@\n+pwn\n")
	if err := ApplyPatch(target, create); !errors.Is(err, ErrSymlinkEscape) {
		t.Fatalf("create through linked parent: err=%v, want ErrSymlinkEscape", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); err == nil {
		t.Fatal("file was written outside the sandbox through the link")
	}
	modify := []byte("--- a/sub/secret.txt\n+++ b/sub/secret.txt\n@@ -1,1 +1,1 @@\n-old\n+new\n")
	if err := ApplyPatch(target, modify); !errors.Is(err, ErrSymlinkEscape) {
		t.Fatalf("modify through linked parent: err=%v, want ErrSymlinkEscape", err)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "secret.txt")); string(b) != "old\n" {
		t.Fatalf("outside file mutated: %q", b)
	}

	// Binary (NUL) sources are rejected rather than silently corrupted.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "b.dat"), []byte("a\x00b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ApplyPatch(bin, []byte("--- a/b.dat\n+++ b/b.dat\n@@ -1,1 +1,1 @@\n-a\x00b\n+c\n")); !errors.Is(err, ErrPatchFailed) {
		t.Fatalf("binary patch: err=%v, want ErrPatchFailed", err)
	}
	base, work := t.TempDir(), t.TempDir()
	writeTree(t, base, map[string]string{"b.dat": "a\n"})
	writeTree(t, work, map[string]string{"b.dat": "a\x00b\n"})
	if _, err := DiffPatch(base, work); !errors.Is(err, ErrPatchFailed) {
		t.Fatalf("DiffPatch of NUL file: err=%v, want ErrPatchFailed", err)
	}
}
