package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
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
		iExec := idx(func(c recordedCall) bool { return argsHave(c.args, "exec", relay) })
		iRun := idx(func(c recordedCall) bool { return len(c.args) > 0 && c.args[0] == "run" })
		iRmAgent := idx(func(c recordedCall) bool { return argsHave(c.args, "rm", "-f", agent) })
		iRmRelay := idx(func(c recordedCall) bool { return argsHave(c.args, "rm", "-f", relay) })
		iNetRm := idx(func(c recordedCall) bool { return argsHave(c.args, "network", "rm", net) })
		iNetLs := idx(func(c recordedCall) bool { return argsHave(c.args, "network", "ls") })
		order := []int{iNet, iCreate, iConn, iStart, iExec, iRun, iRmAgent, iRmRelay, iNetRm, iNetLs}
		for i, v := range order {
			if v < 0 || (i > 0 && v <= order[i-1]) {
				t.Fatalf("%s: wrong/missing docker call order %v; calls=%+v", mode, order, fr.calls)
			}
		}

		rc := fr.calls[iCreate].args
		for _, want := range [][]string{
			{"--network=" + net}, {"--network-alias=" + ProxyRelayAlias},
			{"--entrypoint=sh"}, {"--memory=128m"},
			{"--add-host=host.docker.internal:host-gateway"}, {"--cap-drop=ALL"},
			{"-e", "DFS_RELAY_TARGET_HOST=host.docker.internal"}, {"-e", "DFS_RELAY_TARGET_PORT=54321"},
			{"-e", "DFS_RELAY_LISTEN_PORT=18080"}, {"python:3.12-slim", "-c", relayLauncher},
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

// ---------- Round-2 Red Card regressions: relay failure, readiness, filter escaping, half-close ----------

func TestSetupRelayFailureReturnsNegativeExitAndTearsDown(t *testing.T) {
	spec := proxyOnlySpec()
	netName, relay := proxyNetworkName(spec.Name), proxyRelayName(spec.Name)

	// 1. Setup failure (network connect fails) -> ExitCode -1, ContainerName set, teardown executed.
	fr := &fakeCmdRunner{}
	fr.fn = func(_ context.Context, _ string, args []string) (CmdResult, error) {
		if argsHave(args, "network", "connect", "bridge", relay) {
			return CmdResult{ExitCode: 1, Stderr: "connect boom"}, errors.New("exit status 1")
		}
		return CmdResult{}, nil
	}
	res, err := NewDockerRunner("docker", fr, time.Second).Run(t.Context(), spec)
	if err == nil || res.ExitCode != -1 || res.ContainerName != spec.Name {
		t.Fatalf("setupRelay fail: res=%+v err=%v, want ExitCode=-1 ContainerName=%q err!=nil", res, err, spec.Name)
	}
	sawRmRelay, sawRmNet := false, false
	for _, c := range fr.calls {
		if argsHave(c.args, "rm", "-f", relay) {
			sawRmRelay = true
		}
		if argsHave(c.args, "network", "rm", netName) {
			sawRmNet = true
		}
	}
	if !sawRmRelay || !sawRmNet {
		t.Fatalf("setupRelay failure did not tear down relay/network: rmRelay=%v rmNet=%v", sawRmRelay, sawRmNet)
	}

	// 2. Readiness failure (relay exited immediately with 127) -> fails fast, ExitCode -1, teardown executed.
	fr2 := &fakeCmdRunner{}
	execCalls := 0
	fr2.fn = func(_ context.Context, _ string, args []string) (CmdResult, error) {
		if argsHave(args, "exec", relay) {
			execCalls++
			return CmdResult{ExitCode: 1, Stderr: "container not running"}, errors.New("exit status 1")
		}
		if argsHave(args, "inspect") {
			return CmdResult{Stdout: "false:127\n"}, nil
		}
		return CmdResult{}, nil
	}
	res2, err2 := NewDockerRunner("docker", fr2, time.Second).Run(t.Context(), spec)
	if err2 == nil || res2.ExitCode != -1 || res2.ContainerName != spec.Name {
		t.Fatalf("readiness fail: res=%+v err=%v, want ExitCode=-1 ContainerName=%q err!=nil", res2, err2, spec.Name)
	}
	if execCalls != 1 {
		t.Fatalf("readiness exit should fail fast on first probe, got %d exec calls", execCalls)
	}
	sawRmRelay2, sawRmNet2, sawRun2 := false, false, false
	for _, c := range fr2.calls {
		if len(c.args) > 0 && c.args[0] == "run" {
			sawRun2 = true
		}
		if argsHave(c.args, "rm", "-f", relay) {
			sawRmRelay2 = true
		}
		if argsHave(c.args, "network", "rm", netName) {
			sawRmNet2 = true
		}
	}
	if sawRun2 || !sawRmRelay2 || !sawRmNet2 {
		t.Fatalf("readiness fail: sawRun=%v rmRelay=%v rmNet=%v (want false, true, true)", sawRun2, sawRmRelay2, sawRmNet2)
	}
}

func TestDockerFilterEscapesDotsInContainerAndNetworkNames(t *testing.T) {
	spec := proxyOnlySpec()
	spec.Name = "dfs.agent.1"
	netName, relay := proxyNetworkName(spec.Name), proxyRelayName(spec.Name)

	fr := &fakeCmdRunner{}
	_, err := NewDockerRunner("docker", fr, time.Second).Run(t.Context(), spec)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	wantPS := `name=^/dfs\.agent\.1-relay$`
	wantLS := `name=^dfs-net-dfs\.agent\.1$`
	_ = netName
	_ = relay
	sawPS, sawLS := false, false
	for _, c := range fr.calls {
		if argsHave(c.args, "ps", "-aq", "--filter", wantPS) {
			sawPS = true
		}
		if argsHave(c.args, "network", "ls", "-q", "--filter", wantLS) {
			sawLS = true
		}
	}
	if !sawPS || !sawLS {
		t.Fatalf("docker filters not regexp-escaped: sawPS=%v (%s) sawLS=%v (%s); calls=%+v", sawPS, wantPS, sawLS, wantLS, fr.calls)
	}
}

func TestRelayListenHostOverride(t *testing.T) {
	for name, script := range map[string]string{"python": relayPython, "node": relayNode} {
		if !strings.Contains(script, "DFS_RELAY_LISTEN_HOST") || !strings.Contains(script, "0.0.0.0") {
			t.Errorf("%s relay must support DFS_RELAY_LISTEN_HOST with wildcard default", name)
		}
	}
}

func TestRelayLiveTCPHalfCloseAndConnectionClose(t *testing.T) {
	py := findPythonBinary(t)
	runRelaySmoke(t, "python", py, []string{"-c", relayPython})
	if node, err := exec.LookPath("node"); err == nil {
		runRelaySmoke(t, "node", node, []string{"-e", relayNode})
	}
}

func findPythonBinary(t *testing.T) string {
	t.Helper()
	usable := func(path string) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, path, "-c", "import asyncio").Run() == nil
	}
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil && usable(p) {
			return p
		}
	}
	if uv, err := exec.LookPath("uv"); err == nil {
		out, err := exec.Command(uv, "python", "find").Output()
		if err == nil {
			if p := strings.TrimSpace(string(out)); p != "" && usable(p) {
				return p
			}
		}
	}
	t.Fatalf("no python interpreter with asyncio found on PATH or via uv python find")
	return ""
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

type relayStderr struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *relayStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *relayStderr) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func runRelaySmoke(t *testing.T, label, bin string, args []string) {
	t.Helper()
	t.Run(label, func(t *testing.T) {
		payload := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB

		// 1. Half-close upstream server: reads until client EOF, then responds with full payload and closes.
		halfLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer halfLn.Close()
		reqCh := make(chan []byte, 1)
		go func() {
			for {
				conn, err := halfLn.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					got, _ := io.ReadAll(c)
					if len(got) == 0 {
						return // ignore readiness probe connect+close
					}
					reqCh <- got
					_, _ = c.Write(payload)
				}(conn)
			}
		}()

		startRelay := func(phase, targetPort string) (string, *relayStderr) {
			t.Helper()
			port := strconv.Itoa(freeLocalPort(t))
			addr := "127.0.0.1:" + port
			ctx, cancel := context.WithCancel(t.Context())
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = append(os.Environ(),
				"DFS_RELAY_TARGET_HOST=127.0.0.1",
				"DFS_RELAY_TARGET_PORT="+targetPort,
				"DFS_RELAY_LISTEN_HOST=127.0.0.1",
				"DFS_RELAY_LISTEN_PORT="+port,
			)
			stderr := new(relayStderr)
			cmd.Stderr = stderr
			if err := cmd.Start(); err != nil {
				cancel()
				t.Fatalf("start %s %s relay: %v", label, phase, err)
			}
			done := make(chan struct{})
			var waitErr error
			go func() {
				waitErr = cmd.Wait()
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			deadline := time.Now().Add(15 * time.Second)
			for {
				c, lastDialErr := net.DialTimeout("tcp", addr, 500*time.Millisecond)
				if lastDialErr == nil {
					_ = c.Close()
					return addr, stderr
				}
				select {
				case <-done:
					t.Fatalf("%s %s relay exited before listening on %s: state=%v wait=%v lastDialErr=%v stderr=%s", label, phase, addr, cmd.ProcessState, waitErr, lastDialErr, stderr.String())
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s %s relay never listened on %s: state=running pid=%d lastDialErr=%v stderr=%s", label, phase, addr, cmd.Process.Pid, lastDialErr, stderr.String())
				}
				time.Sleep(25 * time.Millisecond)
			}
		}

		relayAddr, stderr := startRelay("tcp", strconv.Itoa(halfLn.Addr().(*net.TCPAddr).Port))

		conn, err := net.DialTimeout("tcp", relayAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial relay: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte("half-close-request")); err != nil {
			t.Fatalf("write request: %v", err)
		}
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
		resp, err := io.ReadAll(conn)
		if err != nil {
			t.Fatalf("read response after half-close: %v (stderr=%s)", err, stderr.String())
		}
		if gotReq := <-reqCh; string(gotReq) != "half-close-request" {
			t.Fatalf("upstream got req %q, want half-close-request", gotReq)
		}
		if !bytes.Equal(resp, payload) {
			t.Fatalf("half-close response truncated/corrupted: got %d bytes, want %d bytes", len(resp), len(payload))
		}

		// 2. HTTP Connection: close integrity through a fresh relay pointing at httptest.Server.
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		defer httpSrv.Close()
		_, httpPortStr, _ := net.SplitHostPort(strings.TrimPrefix(httpSrv.URL, "http://"))
		httpRelayAddr, stderr2 := startRelay("http", httpPortStr)
		hc := &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+httpRelayAddr+"/big", nil)
		req.Close = true
		hResp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("HTTP Connection:close through %s relay failed: %v (stderr=%s)", label, err, stderr2.String())
		}
		defer hResp.Body.Close()
		body, err := io.ReadAll(hResp.Body)
		if err != nil || hResp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) {
			t.Fatalf("HTTP Connection:close integrity failed: status=%d len=%d want=%d err=%v", hResp.StatusCode, len(body), len(payload), err)
		}
	})
}
