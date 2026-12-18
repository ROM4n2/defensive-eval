package gateway

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
)

// CommandResult captures stdout, stderr, and exit status from an external process invocation.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandRunner is the L3 execution seam for host CLI invocations (harbor, docker, magpie).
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
	return CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exitCode}, err
}

// DefaultCommandRunner returns the live OS process CommandRunner.
func DefaultCommandRunner() CommandRunner {
	return execCommandRunner{}
}
