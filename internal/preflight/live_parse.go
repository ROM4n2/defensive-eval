package preflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	defaultBaseImage       = "dfs-eval-sandbox:pi-1.10.0"
	defaultListenAddr      = "0.0.0.0:0"
	defaultGatewayHost     = "host.docker.internal"
	defaultProbeTimeout    = 180 * time.Second
	defaultTimeoutProbeDur = 3 * time.Second
	defaultCleanupTimeout  = 20 * time.Second
	mockGatewayAPIKey      = "local-preflight-nocost"
	dfsPiStatusPrefix      = "[DFS-PI] "
)

var (
	semverPattern    = regexp.MustCompile(`^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$`)
	dockerRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
	hostEntryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,252}$`)
	dfsSkillPattern  = regexp.MustCompile(`\bdfs-[a-z0-9][a-z0-9-]*\b`)
)

func validateDockerImageRef(ref string) error {
	if !dockerRefPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("invalid docker base image reference %q", ref)
	}
	return nil
}

func validateGatewayHost(host string) error {
	if !hostEntryPattern.MatchString(host) {
		return fmt.Errorf("invalid gateway host %q", host)
	}
	return nil
}

// CommandResult captures separated stdout, stderr, and exit status from an external CLI invocation.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandRunner abstracts process execution for deterministic offline testing and live CLI calls.
type CommandRunner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (CommandResult, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) (CommandResult, error) {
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
	return CommandResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}, err
}

// DFSStopVerdict represents one structured `[DFS-PI] {...}` verdict emitted on Pi stderr.
type DFSStopVerdict struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// ParseHarborVersion parses `harbor --version` from stdout only (ignoring stderr warnings).
func ParseHarborVersion(stdout string) (string, error) {
	return parseLastSemverLine(stdout, "harbor")
}

// ParsePiVersion parses `pi --version` from stdout.
func ParsePiVersion(stdout string) (string, error) {
	return parseLastSemverLine(stdout, "pi")
}

// ParseDFSCLIVersion parses `dfs-cli --version` (e.g. "dfs-cli 4.3.0") from stdout.
func ParseDFSCLIVersion(stdout string) (string, error) {
	for _, rawLine := range reversedLines(stdout) {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		cand := fields[len(fields)-1]
		cand = strings.TrimPrefix(cand, "v")
		if semverPattern.MatchString(cand) {
			return cand, nil
		}
		return "", fmt.Errorf("unexpected dfs-cli version output %q", line)
	}
	return "", errors.New("empty dfs-cli version output")
}

// ParseDFSStopVerdicts extracts all `[DFS-PI] {...}` JSON verdicts from Pi stderr.
func ParseDFSStopVerdicts(stderr string) ([]DFSStopVerdict, error) {
	var verdicts []DFSStopVerdict
	for _, rawLine := range strings.Split(normalizeLineEndings(stderr), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, dfsPiStatusPrefix) {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, dfsPiStatusPrefix))
		var v DFSStopVerdict
		if err := json.Unmarshal([]byte(payload), &v); err != nil {
			return nil, fmt.Errorf("parse %s verdict %q: %w", dfsPiStatusPrefix, payload, err)
		}
		verdicts = append(verdicts, v)
	}
	return verdicts, nil
}

func parseLastSemverLine(stdout, tool string) (string, error) {
	for _, rawLine := range reversedLines(stdout) {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		cand := strings.TrimPrefix(line, "v")
		if semverPattern.MatchString(cand) {
			return cand, nil
		}
		return "", fmt.Errorf("unexpected %s version output %q", tool, line)
	}
	return "", fmt.Errorf("empty %s version output", tool)
}

func reversedLines(s string) []string {
	lines := strings.Split(normalizeLineEndings(s), "\n")
	slices.Reverse(lines)
	return lines
}

func normalizeLineEndings(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// DigestDirectory computes a canonical SHA-256 digest of all regular files under dir (excluding __pycache__ and .pyc).
func DigestDirectory(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("directory path is required")
	}
	var rels []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("symlink or irregular entry not allowed in %q", p)
		}
		if d.IsDir() {
			if name == "__pycache__" || name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular file not allowed in %q", p)
		}
		if strings.HasSuffix(name, ".pyc") {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("walk %q: %w", dir, err)
	}
	if len(rels) == 0 {
		return "", fmt.Errorf("directory %q contains no files", dir)
	}
	slices.Sort(rels)
	h := sha256.New()
	for _, rel := range rels {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", fmt.Errorf("read %q: %w", rel, err)
		}
		norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		sum := sha256Hex(norm)
		fmt.Fprintf(h, "%s\x00%s\x00%d\n", rel, sum, len(norm))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// DigestSkillsDirectory computes a canonical SHA-256 over all `dfs-*` skill subdirectories and returns their sorted names.
func DigestSkillsDirectory(dir string) (string, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", nil, fmt.Errorf("read skills dir %q: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "dfs-") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return "", nil, fmt.Errorf("no dfs-* skill directories found in %q", dir)
	}
	slices.Sort(names)

	var rels []string
	for _, skill := range names {
		skillDir := filepath.Join(dir, skill)
		err := filepath.WalkDir(skillDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return fmt.Errorf("symlink or irregular entry not allowed in skill %q: %s", skill, p)
			}
			if d.IsDir() {
				if d.Name() == "__pycache__" || d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("non-regular file not allowed in skill %q: %s", skill, p)
			}
			if strings.HasSuffix(d.Name(), ".pyc") {
				return nil
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			rels = append(rels, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return "", nil, fmt.Errorf("walk skill %q: %w", skill, err)
		}
	}
	slices.Sort(rels)
	h := sha256.New()
	for _, rel := range rels {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", nil, fmt.Errorf("read skill file %q: %w", rel, err)
		}
		norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		fmt.Fprintf(h, "%s\x00%s\x00%d\n", rel, sha256Hex(norm), len(norm))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), names, nil
}
