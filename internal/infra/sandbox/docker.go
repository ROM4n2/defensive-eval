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
	dockerRefRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
	safeEnvKeyRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	containerRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	positiveCPURe  = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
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
		args = append(args, "--add-host=host.docker.internal:host-gateway")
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

// Run launches a container, enforces timeout, and guarantees detached `docker rm -f` teardown.
func (d *DockerRunner) Run(ctx context.Context, spec ContainerSpec) (ContainerResult, error) {
	if strings.TrimSpace(spec.Name) == "" {
		spec.Name = randomContainerName("dfs-eval")
	}
	args, err := BuildRunArgs(spec)
	if err != nil {
		return ContainerResult{}, err
	}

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
	if cleanupErr != nil {
		if timedOut {
			return res, errors.Join(fmt.Errorf("%w: %s", ErrTimeout, spec.Name), cleanupErr)
		}
		return res, cleanupErr
	}
	if timedOut {
		return res, fmt.Errorf("%w: %s after %s", ErrTimeout, spec.Name, dur.Round(time.Millisecond))
	}
	return res, runErr
}

func (d *DockerRunner) forceRemove(name string) error {
	// Always use a fresh bounded context so parent cancellation/timeout cannot skip cleanup.
	cleanCtx, cancel := context.WithTimeout(context.Background(), d.cleanupTimeout)
	defer cancel()

	if _, err := d.runner.Run(cleanCtx, "", nil, d.bin, "rm", "-f", name); err != nil {
		return fmt.Errorf("%w: docker rm -f %s: %v", ErrCleanupFailed, name, err)
	}
	psRes, psErr := d.runner.Run(cleanCtx, "", nil, d.bin, "ps", "-aq", "--filter", "name=^/"+name+"$")
	if psErr != nil {
		return fmt.Errorf("%w: docker ps verify %s: %v", ErrCleanupFailed, name, psErr)
	}
	if strings.TrimSpace(psRes.Stdout) != "" {
		return fmt.Errorf("%w: container %s still present after rm -f", ErrCleanupFailed, name)
	}
	return nil
}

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
