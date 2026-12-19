package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// CmdResult captures stdout, stderr, and exit code from a subprocess call.
type CmdResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CmdRunner abstracts external CLI invocations (e.g. docker) for unit testing.
type CmdRunner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (CmdResult, error)
}

type execCmdRunner struct{}

func (execCmdRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) (CmdResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return CmdResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exitCode}, err
}

// DefaultCmdRunner returns the live OS subprocess CmdRunner.
func DefaultCmdRunner() CmdRunner {
	return execCmdRunner{}
}

// NetworkMode selects container network isolation.
type NetworkMode string

const (
	// NetworkNone completely disconnects the container network stack (Verifier default).
	NetworkNone NetworkMode = "none"
	// NetworkProxyOnly allows reaching the host-side metering proxy via host.docker.internal.
	NetworkProxyOnly NetworkMode = "proxy-only"
)

const (
	// ProxyRelayAlias is the DNS alias the Agent uses on the per-trial --internal network.
	ProxyRelayAlias = "dfs-proxy"
	// ProxyRelayPort is the TCP port the relay listens on inside the --internal network.
	ProxyRelayPort = 18080

	maxProxyOnlyNameLen = 100 // leaves room for the "-relay" suffix within containerRe limits
)

// Mount binds a host directory into a container path.
type Mount struct {
	HostDir      string
	ContainerDir string
	ReadOnly     bool
}

// ContainerSpec describes a single isolated Docker container invocation.
type ContainerSpec struct {
	Name      string
	Image     string
	WorkDir   string
	Command   []string
	Env       map[string]string
	Mounts    []Mount
	Network   NetworkMode
	MemoryMB  int
	CPUs      string
	PIDsLimit int
	Timeout   time.Duration

	// ProxyTargetHost/Port locate the host-side metering proxy for NetworkProxyOnly (relay upstream).
	ProxyTargetHost string
	ProxyTargetPort int
}

// ContainerResult holds execution outputs and timeout status.
type ContainerResult struct {
	ContainerName string
	Stdout        string
	Stderr        string
	ExitCode      int
	Duration      time.Duration
	TimedOut      bool
}

// Runner abstracts image verification and isolated container execution.
type Runner interface {
	InspectImage(ctx context.Context, ref string) (string, error)
	VerifyImage(ctx context.Context, ref, expectedDigest string) error
	Run(ctx context.Context, spec ContainerSpec) (ContainerResult, error)
}

var (
	dockerRefRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
	safeEnvKeyRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	containerRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	positiveCPURe = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
	proxyHostRe   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

// DockerRunner executes containers directly via the Docker CLI (2-hop execution, zero Harbor/Python).
type DockerRunner struct {
	bin            string
	runner         CmdRunner
	cleanupTimeout time.Duration
}

// NewDockerRunner builds a DockerRunner with safe defaults.
func NewDockerRunner(bin string, runner CmdRunner, cleanupTimeout time.Duration) *DockerRunner {
	if strings.TrimSpace(bin) == "" {
		bin = "docker"
	}
	if runner == nil {
		runner = DefaultCmdRunner()
	}
	if cleanupTimeout <= 0 {
		cleanupTimeout = 15 * time.Second
	}
	return &DockerRunner{
		bin:            bin,
		runner:         runner,
		cleanupTimeout: cleanupTimeout,
	}
}

// InspectImage validates the image reference and resolves its immutable local image ID/digest.
func (d *DockerRunner) InspectImage(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if !validateImageRef(ref) {
		return "", fmt.Errorf("%w: unsafe image ref %q", ErrInvalidSpec, ref)
	}
	res, err := d.runner.Run(ctx, "", nil, d.bin, "image", "inspect", "--format", "{{.Id}}", ref)
	if err != nil {
		return "", fmt.Errorf("docker image inspect %q failed: %w", ref, err)
	}
	digest := strings.TrimSpace(res.Stdout)
	if digest == "" {
		return "", fmt.Errorf("docker image inspect %q returned empty digest", ref)
	}
	return digest, nil
}

// VerifyImage fails closed with ErrImageDrift if the resolved digest differs from expectedDigest.
func (d *DockerRunner) VerifyImage(ctx context.Context, ref, expectedDigest string) error {
	expected := strings.TrimSpace(expectedDigest)
	if expected == "" {
		return fmt.Errorf("%w: empty expected digest for %q", ErrInvalidSpec, ref)
	}
	actual, err := d.InspectImage(ctx, ref)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("%w: %s expected %s got %s", ErrImageDrift, ref, expected, actual)
	}
	return nil
}

// BuildRunArgs validates ContainerSpec and constructs a hardened `docker run` argument vector.
func BuildRunArgs(spec ContainerSpec) ([]string, error) {
	if !validateImageRef(spec.Image) {
		return nil, fmt.Errorf("%w: invalid image ref %q", ErrInvalidSpec, spec.Image)
	}
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("%w: command is required", ErrInvalidSpec)
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = randomContainerName("dfs-eval")
	} else if !containerRe.MatchString(name) {
		return nil, fmt.Errorf("%w: invalid container name %q", ErrInvalidSpec, name)
	}
	netMode := spec.Network
	if netMode == "" {
		netMode = NetworkNone
	}
	if netMode != NetworkNone && netMode != NetworkProxyOnly {
		return nil, fmt.Errorf("%w: unsupported network mode %q", ErrInvalidSpec, netMode)
	}
	if netMode == NetworkProxyOnly {
		if err := validateProxyTarget(spec, name); err != nil {
			return nil, err
		}
	}
	workDir := strings.TrimSpace(spec.WorkDir)
	if workDir == "" {
		workDir = "/workspace"
	}
	if !isSafeContainerPath(workDir) {
		return nil, fmt.Errorf("%w: unsafe workdir %q", ErrInvalidSpec, workDir)
	}

	memMB := spec.MemoryMB
	if memMB <= 0 {
		memMB = 2048
	}
	cpus := strings.TrimSpace(spec.CPUs)
	if cpus == "" {
		cpus = "2"
	}
	if !positiveCPURe.MatchString(cpus) {
		return nil, fmt.Errorf("%w: invalid cpus value %q", ErrInvalidSpec, cpus)
	}
	pids := spec.PIDsLimit
	if pids <= 0 {
		pids = 256
	}

	args := []string{
		"run",
		"--rm=false",
		"--name", name,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		fmt.Sprintf("--memory=%dm", memMB),
		fmt.Sprintf("--cpus=%s", cpus),
		fmt.Sprintf("--pids-limit=%d", pids),
		"-w", workDir,
	}
	switch netMode {
	case NetworkNone:
		args = append(args, "--network=none")
	case NetworkProxyOnly:
		// Option A: the Agent joins ONLY the per-trial --internal network (no bridge, no add-host).
		args = append(args, "--network="+proxyNetworkName(name))
	}

	for _, m := range spec.Mounts {
		host := strings.TrimSpace(m.HostDir)
		cont := strings.TrimSpace(m.ContainerDir)
		if !filepath.IsAbs(host) || strings.Contains(host, "..") {
			return nil, fmt.Errorf("%w: host mount must be absolute without traversal: %q", ErrInvalidSpec, m.HostDir)
		}
		if !isSafeContainerPath(cont) || cont == "/" {
			return nil, fmt.Errorf("%w: unsafe container mount path %q", ErrInvalidSpec, m.ContainerDir)
		}
		mode := "rw"
		if m.ReadOnly {
			mode = "ro"
		}
		args = append(args, "-v", fmt.Sprintf("%s:%s:%s", host, cont, mode))
	}

	envKeys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		if !safeEnvKeyRe.MatchString(k) {
			return nil, fmt.Errorf("%w: unsafe env var key %q", ErrInvalidSpec, k)
		}
		envKeys = append(envKeys, k)
	}
	slices.Sort(envKeys)
	for _, k := range envKeys {
		args = append(args, "-e", k+"="+spec.Env[k])
	}

	args = append(args, spec.Image)
	args = append(args, spec.Command...)
	return args, nil
}

func proxyNetworkName(name string) string { return "dfs-net-" + name }
func proxyRelayName(name string) string   { return name + "-relay" }

func validateProxyTarget(spec ContainerSpec, name string) error {
	if len(name) > maxProxyOnlyNameLen {
		return fmt.Errorf("%w: container name too long for proxy-only mode (%d > %d)", ErrInvalidSpec, len(name), maxProxyOnlyNameLen)
	}
	if !proxyHostRe.MatchString(spec.ProxyTargetHost) {
		return fmt.Errorf("%w: proxy-only requires a valid ProxyTargetHost, got %q", ErrInvalidSpec, spec.ProxyTargetHost)
	}
	if spec.ProxyTargetPort < 1 || spec.ProxyTargetPort > 65535 {
		return fmt.Errorf("%w: proxy-only requires ProxyTargetPort in 1..65535, got %d", ErrInvalidSpec, spec.ProxyTargetPort)
	}
	return nil
}

// Run launches a container, enforces timeout, and guarantees detached teardown.
// For NetworkProxyOnly it provisions a per-trial --internal network plus a dual-homed relay,
// so the Agent has no route to the public internet.
func (d *DockerRunner) Run(ctx context.Context, spec ContainerSpec) (ContainerResult, error) {
	if strings.TrimSpace(spec.Name) == "" {
		spec.Name = randomContainerName("dfs-eval")
	}
	args, err := BuildRunArgs(spec)
	if err != nil {
		return ContainerResult{}, err
	}
	if spec.Network != NetworkProxyOnly {
		return d.runAgent(ctx, spec, args)
	}

	netName, relay := proxyNetworkName(spec.Name), proxyRelayName(spec.Name)
	setupErr := d.setupRelay(ctx, spec, netName, relay)
	var res ContainerResult
	var runErr error
	if setupErr != nil {
		res = ContainerResult{ContainerName: spec.Name, ExitCode: -1}
		runErr = setupErr
	} else {
		res, runErr = d.runAgent(ctx, spec, args)
	}
	cleanupErr := errors.Join(d.forceRemove(relay), d.removeNetwork(netName))
	if cleanupErr == nil {
		return res, runErr
	}
	return res, errors.Join(runErr, cleanupErr)
}

func (d *DockerRunner) setupRelay(ctx context.Context, spec ContainerSpec, netName, relay string) error {
	step := func(what string, args ...string) error {
		if _, err := d.runner.Run(ctx, "", nil, d.bin, args...); err != nil {
			return fmt.Errorf("docker %s: %w", what, err)
		}
		return nil
	}
	if err := step("network create", "network", "create", "--internal", netName); err != nil {
		return err
	}
	create := []string{
		"create", "--name", relay,
		"--network=" + netName, "--network-alias=" + ProxyRelayAlias,
		"--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--memory=128m", "--pids-limit=64",
		"--entrypoint=sh",
	}
	if spec.ProxyTargetHost == "host.docker.internal" {
		create = append(create, "--add-host=host.docker.internal:host-gateway")
	}
	create = append(create,
		"-e", "DFS_RELAY_TARGET_HOST="+spec.ProxyTargetHost,
		"-e", fmt.Sprintf("DFS_RELAY_TARGET_PORT=%d", spec.ProxyTargetPort),
		"-e", fmt.Sprintf("DFS_RELAY_LISTEN_PORT=%d", ProxyRelayPort),
		"-e", "DFS_RELAY_PY="+relayPython,
		"-e", "DFS_RELAY_JS="+relayNode,
		spec.Image, "-c", relayLauncher,
	)
	if err := step("create relay", create...); err != nil {
		return err
	}
	// Second leg: default bridge gives ONLY the relay a route to the host-side proxy.
	if err := step("network connect", "network", "connect", "bridge", relay); err != nil {
		return err
	}
	if err := step("start relay", "start", relay); err != nil {
		return err
	}
	return d.waitRelayReady(ctx, relay)
}

const (
	relayReadyTimeout  = 5 * time.Second
	relayReadyInterval = 100 * time.Millisecond
)

func relayReadyProbe(port int) string {
	return fmt.Sprintf(
		`if command -v python3 >/dev/null 2>&1; then python3 -c 'import socket; s=socket.create_connection(("127.0.0.1",%d),1); s.close()'; `+
			`elif command -v node >/dev/null 2>&1; then node -e 'const s=require("net").connect(%d,"127.0.0.1");s.setTimeout(1000,()=>{s.destroy();process.exit(1)});s.on("connect",()=>{s.destroy();process.exit(0)});s.on("error",()=>process.exit(1))'; `+
			`else echo "dfs relay: neither python3 nor node in image" >&2; exit 127; fi`,
		port, port,
	)
}

func (d *DockerRunner) waitRelayReady(ctx context.Context, relay string) error {
	deadline := time.Now().Add(relayReadyTimeout)
	probeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	probe := relayReadyProbe(ProxyRelayPort)
	var lastErr error
	for {
		res, err := d.runner.Run(probeCtx, "", nil, d.bin, "exec", relay, "sh", "-c", probe)
		if err == nil && res.ExitCode == 0 {
			return nil
		}
		lastErr = err
		if lastErr == nil {
			lastErr = fmt.Errorf("exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		// Fail fast if the relay container exited before opening the listener.
		if iRes, iErr := d.runner.Run(probeCtx, "", nil, d.bin, "inspect", "--format", "{{.State.Running}}:{{.State.ExitCode}}", relay); iErr == nil {
			state := strings.TrimSpace(iRes.Stdout)
			if state == "false" || strings.HasPrefix(state, "false:") {
				return fmt.Errorf("docker relay %s exited before ready (%s): %v", relay, state, lastErr)
			}
		}
		if ctx.Err() != nil {
			return fmt.Errorf("docker relay %s readiness canceled: %w", relay, ctx.Err())
		}
		if probeCtx.Err() != nil || time.Now().After(deadline) {
			return fmt.Errorf("docker relay %s readiness timed out after %s: %v", relay, relayReadyTimeout, lastErr)
		}
		select {
		case <-probeCtx.Done():
			if ctx.Err() != nil {
				return fmt.Errorf("docker relay %s readiness canceled: %w", relay, ctx.Err())
			}
			return fmt.Errorf("docker relay %s readiness timed out after %s: %v", relay, relayReadyTimeout, lastErr)
		case <-time.After(relayReadyInterval):
		}
	}
}

// runAgent executes one container and force-removes it with a detached context.
func (d *DockerRunner) runAgent(ctx context.Context, spec ContainerSpec, args []string) (ContainerResult, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	started := time.Now()
	cmdRes, runErr := d.runner.Run(runCtx, "", nil, d.bin, args...)
	dur := time.Since(started)

	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(runErr, context.DeadlineExceeded)
	cleanupErr := d.forceRemove(spec.Name)

	res := ContainerResult{
		ContainerName: spec.Name,
		Stdout:        cmdRes.Stdout,
		Stderr:        cmdRes.Stderr,
		ExitCode:      cmdRes.ExitCode,
		Duration:      dur,
		TimedOut:      timedOut,
	}
	base := runErr
	if timedOut {
		base = fmt.Errorf("%w: %s after %s", ErrTimeout, spec.Name, dur.Round(time.Millisecond))
	}
	if cleanupErr == nil {
		return res, base
	}
	return res, errors.Join(base, cleanupErr)
}

// forceRemove removes a container with a fresh bounded context. A failing `rm -f` is tolerated
// when `ps` proves the container is absent (e.g. it was never created).
func (d *DockerRunner) forceRemove(name string) error {
	cleanCtx, cancel := context.WithTimeout(context.Background(), d.cleanupTimeout)
	defer cancel()

	_, rmErr := d.runner.Run(cleanCtx, "", nil, d.bin, "rm", "-f", name)
	psRes, psErr := d.runner.Run(cleanCtx, "", nil, d.bin, "ps", "-aq", "--filter", "name=^/"+regexp.QuoteMeta(name)+"$")
	if psErr != nil {
		return fmt.Errorf("%w: docker ps verify %s: %w", ErrCleanupFailed, name, errors.Join(rmErr, psErr))
	}
	if strings.TrimSpace(psRes.Stdout) != "" {
		return fmt.Errorf("%w: container %s still present after rm -f (%v)", ErrCleanupFailed, name, rmErr)
	}
	return nil
}

// removeNetwork deletes the per-trial network and verifies it is gone.
func (d *DockerRunner) removeNetwork(name string) error {
	cleanCtx, cancel := context.WithTimeout(context.Background(), d.cleanupTimeout)
	defer cancel()

	_, rmErr := d.runner.Run(cleanCtx, "", nil, d.bin, "network", "rm", name)
	lsRes, lsErr := d.runner.Run(cleanCtx, "", nil, d.bin, "network", "ls", "-q", "--filter", "name=^"+regexp.QuoteMeta(name)+"$")
	if lsErr != nil {
		return fmt.Errorf("%w: docker network ls verify %s: %w", ErrCleanupFailed, name, errors.Join(rmErr, lsErr))
	}
	if strings.TrimSpace(lsRes.Stdout) != "" {
		return fmt.Errorf("%w: network %s still present after rm (%v)", ErrCleanupFailed, name, rmErr)
	}
	return nil
}

const relayLauncher = `if command -v python3 >/dev/null 2>&1; then exec python3 -c "$DFS_RELAY_PY"; ` +
	`elif command -v node >/dev/null 2>&1; then exec node -e "$DFS_RELAY_JS"; ` +
	`else echo "dfs relay: neither python3 nor node in image" >&2; exit 127; fi`

const relayPython = `import asyncio, os
H = os.environ["DFS_RELAY_TARGET_HOST"]
P = int(os.environ["DFS_RELAY_TARGET_PORT"])
L = int(os.environ["DFS_RELAY_LISTEN_PORT"])
async def pipe(r, w):
    eof = False
    try:
        while True:
            d = await r.read(65536)
            if not d:
                eof = True
                break
            w.write(d)
            await w.drain()
        if eof and w.can_write_eof():
            w.write_eof()
    except Exception:
        pass
    if not eof:
        try:
            w.close()
        except Exception:
            pass
async def handle(r, w):
    uw = None
    try:
        ur, uw = await asyncio.open_connection(H, P)
        await asyncio.gather(pipe(r, uw), pipe(ur, w))
    except Exception:
        pass
    finally:
        for s in (uw, w):
            if s is not None:
                try:
                    s.close()
                except Exception:
                    pass
async def main():
    s = await asyncio.start_server(handle, os.environ.get("DFS_RELAY_LISTEN_HOST", "0.0.0.0"), L)
    async with s:
        await s.serve_forever()
asyncio.run(main())
`

const relayNode = `const net = require("net");
const H = process.env.DFS_RELAY_TARGET_HOST, P = +process.env.DFS_RELAY_TARGET_PORT, L = +process.env.DFS_RELAY_LISTEN_PORT;
net.createServer({allowHalfOpen: true}, (c) => {
  const u = net.connect({port: P, host: H, allowHalfOpen: true});
  const x = () => { c.destroy(); u.destroy(); };
  c.on("error", x); u.on("error", x);
  c.pipe(u); u.pipe(c);
}).listen(L, process.env.DFS_RELAY_LISTEN_HOST || "0.0.0.0");
`

func validateImageRef(ref string) bool {
	ref = strings.TrimSpace(ref)
	return ref != "" && dockerRefRe.MatchString(ref) && !strings.Contains(ref, "..")
}

func isSafeContainerPath(p string) bool {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, ":,\x00\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return path.Clean(p) != ""
}

func randomContainerName(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}
