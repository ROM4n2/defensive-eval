package meter

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

// CmdResult captures stdout, stderr, and exit status from an external CLI invocation.
type CmdResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CmdRunner abstracts external CLI execution for unit tests.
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

// DefaultCmdRunner returns the live OS process CmdRunner.
func DefaultCmdRunner() CmdRunner {
	return execCmdRunner{}
}

// EphemeralKey represents a per-attempt upstream credential; Secret must never be logged or persisted.
type EphemeralKey struct {
	ID        string
	Secret    string
	Model     string
	ExpiresAt string
}

// UpstreamProvider supplies upstream endpoint URL, optional live pricing, and per-attempt key lifecycle.
type UpstreamProvider interface {
	PriceSource
	Name() string
	BaseURL() string
	IssueKey(ctx context.Context, model string, maxNanoUSD, ttlSeconds int64) (EphemeralKey, error)
	RevokeKey(ctx context.Context, keyID string) error
}

// DirectUpstream is the standalone default provider using a standard API key and base URL directly.
type DirectUpstream struct {
	name    string
	baseURL string
	apiKey  string
}

// NewDirectUpstream builds a standalone DirectUpstream provider.
func NewDirectUpstream(name, baseURL, apiKey string) *DirectUpstream {
	if strings.TrimSpace(name) == "" {
		name = "direct"
	}
	return &DirectUpstream{
		name:    strings.TrimSpace(name),
		baseURL: strings.TrimSpace(baseURL),
		apiKey:  apiKey,
	}
}

func (d *DirectUpstream) Name() string    { return d.name }
func (d *DirectUpstream) BaseURL() string { return d.baseURL }

func (d *DirectUpstream) LookupPrice(context.Context, string) (ModelPrice, bool) {
	return ModelPrice{}, false
}

func (d *DirectUpstream) IssueKey(_ context.Context, model string, _, _ int64) (EphemeralKey, error) {
	return EphemeralKey{
		Secret: d.apiKey,
		Model:  strings.TrimSpace(model),
	}, nil
}

func (d *DirectUpstream) RevokeKey(context.Context, string) error {
	return nil
}
