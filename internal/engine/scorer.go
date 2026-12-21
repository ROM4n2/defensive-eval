package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

// ScoreRequest describes one isolated verification execution.
type ScoreRequest struct {
	Task           Task
	CandidatePatch []byte
	Image          string
	Timeout        time.Duration
	MemoryMB       int
	CPUs           string
	Name           string
}

// ScoreResult captures the verifier outcome without coupling to any Agent run.
type ScoreResult struct {
	Status            string
	ExitCode          int
	Output            string
	DurationMS        int64
	VerifierContainer string
	ContractVersion   int
	Verdict           *ScoreVerdict
	VerdictRaw        []byte
}

// Scorer evaluates a candidate patch against a frozen Task.
type Scorer interface {
	Name() string
	Score(ctx context.Context, req ScoreRequest) (ScoreResult, error)
}

// ContainerScorer runs Task.VerifyCmd inside a fresh --network=none Verifier container.
type ContainerScorer struct {
	Sandbox sandbox.Runner
	Label   string
}

func (c ContainerScorer) Name() string {
	if strings.TrimSpace(c.Label) != "" {
		return c.Label
	}
	return "container-verify"
}

// Score materializes baseline + candidate.patch + hidden/ + verify in temp dirs and executes with NetworkNone.
func (c ContainerScorer) Score(ctx context.Context, req ScoreRequest) (ScoreResult, error) {
	if c.Sandbox == nil {
		return ScoreResult{}, Permanent(errors.New("scorer sandbox is nil"))
	}
	tmpRoot, err := os.MkdirTemp("", "dfs-verify-*")
	if err != nil {
		return ScoreResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	v2 := req.Task.Contract.Version == ScoringVersionV2
	wsDir := filepath.Join(tmpRoot, "workspace")
	verifyDir := filepath.Join(tmpRoot, "verify")
	var mounts []sandbox.Mount
	var outDir string
	if v2 {
		baselineDir := filepath.Join(tmpRoot, "baseline")
		hiddenDir := filepath.Join(tmpRoot, "hidden")
		outDir = filepath.Join(tmpRoot, "out")
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return ScoreResult{Status: StatusInfraError, Output: err.Error()}, Permanent(err)
		}
		if err := req.Task.MaterializeVerifierV2(wsDir, baselineDir, hiddenDir, verifyDir, req.CandidatePatch); err != nil {
			if classifyMaterializeErr(err) == StatusFailed {
				return ScoreResult{Status: StatusFailed, Output: err.Error(), ContractVersion: ScoringVersionV2}, nil
			}
			return ScoreResult{Status: StatusInfraError, Output: err.Error(), ContractVersion: ScoringVersionV2}, Permanent(err)
		}
		mounts = []sandbox.Mount{
			{HostDir: wsDir, ContainerDir: "/workspace", ReadOnly: false},
			{HostDir: baselineDir, ContainerDir: "/baseline", ReadOnly: true},
			{HostDir: hiddenDir, ContainerDir: "/hidden", ReadOnly: true},
			{HostDir: verifyDir, ContainerDir: "/verify", ReadOnly: true},
			{HostDir: outDir, ContainerDir: "/out", ReadOnly: false},
		}
	} else {
		if err := req.Task.MaterializeVerifier(wsDir, verifyDir, req.CandidatePatch); err != nil {
			if classifyMaterializeErr(err) == StatusFailed {
				return ScoreResult{Status: StatusFailed, Output: err.Error()}, nil
			}
			return ScoreResult{Status: StatusInfraError, Output: err.Error()}, Permanent(err)
		}
		mounts = []sandbox.Mount{
			{HostDir: wsDir, ContainerDir: "/workspace", ReadOnly: false},
			{HostDir: verifyDir, ContainerDir: "/verify", ReadOnly: true},
		}
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = fmt.Sprintf("verify-%s-%d", sanitizeName(req.Task.ID), time.Now().UnixNano())
	} else if !strings.HasPrefix(name, "verify-") {
		name = "verify-" + name
	}

	started := time.Now()
	cRes, runErr := c.Sandbox.Run(ctx, sandbox.ContainerSpec{
		Name:     name,
		Image:    req.Image,
		WorkDir:  "/workspace",
		Command:  req.Task.VerifyCmd,
		Mounts:   mounts,
		Network:  sandbox.NetworkNone,
		MemoryMB: req.MemoryMB,
		CPUs:     req.CPUs,
		Timeout:  timeout,
	})
	durMS := max(int64(1), time.Since(started).Milliseconds())
	output := combineOutput(cRes.Stdout, cRes.Stderr)

	if errors.Is(runErr, sandbox.ErrTimeout) || cRes.TimedOut {
		return ScoreResult{
			Status:            StatusTimeout,
			ExitCode:          cRes.ExitCode,
			Output:            output,
			DurationMS:        durMS,
			VerifierContainer: cRes.ContainerName,
			ContractVersion:   req.Task.Contract.Version,
		}, nil
	}
	if ctx.Err() != nil {
		return ScoreResult{
			Status:            StatusCancelled,
			ExitCode:          cRes.ExitCode,
			Output:            output,
			DurationMS:        durMS,
			VerifierContainer: cRes.ContainerName,
			ContractVersion:   req.Task.Contract.Version,
		}, ctx.Err()
	}
	if errors.Is(runErr, context.Canceled) {
		return ScoreResult{
			Status:            StatusCancelled,
			ExitCode:          cRes.ExitCode,
			Output:            output,
			DurationMS:        durMS,
			VerifierContainer: cRes.ContainerName,
			ContractVersion:   req.Task.Contract.Version,
		}, runErr
	}
	if errors.Is(runErr, sandbox.ErrInvalidSpec) || errors.Is(runErr, sandbox.ErrImageDrift) || errors.Is(runErr, sandbox.ErrCleanupFailed) ||
		cRes.ExitCode < 0 || cRes.ExitCode == 125 {
		infraErr := runErr
		if infraErr == nil {
			infraErr = fmt.Errorf("verifier container exit code %d", cRes.ExitCode)
		}
		return ScoreResult{
			Status:            StatusInfraError,
			ExitCode:          cRes.ExitCode,
			Output:            strings.TrimSpace(output + "\n" + infraErr.Error()),
			DurationMS:        durMS,
			VerifierContainer: cRes.ContainerName,
			ContractVersion:   req.Task.Contract.Version,
		}, Permanent(infraErr)
	}
	if v2 {
		return scoreV2Result(req.Task, cRes, runErr, output, durMS, outDir)
	}
	if cRes.ExitCode == 0 && runErr == nil {
		return ScoreResult{
			Status:            StatusPassed,
			ExitCode:          0,
			Output:            output,
			DurationMS:        durMS,
			VerifierContainer: cRes.ContainerName,
		}, nil
	}
	return ScoreResult{
		Status:            StatusFailed,
		ExitCode:          cRes.ExitCode,
		Output:            output,
		DurationMS:        durMS,
		VerifierContainer: cRes.ContainerName,
	}, nil
}

func scoreV2Result(task Task, cRes sandbox.ContainerResult, runErr error, output string, durMS int64, outDir string) (ScoreResult, error) {
	base := ScoreResult{
		Status:            StatusInfraError,
		ExitCode:          cRes.ExitCode,
		Output:            output,
		DurationMS:        durMS,
		VerifierContainer: cRes.ContainerName,
		ContractVersion:   ScoringVersionV2,
	}
	failInfra := func(err error) (ScoreResult, error) {
		base.Output = strings.TrimSpace(output + "\n" + err.Error())
		return base, Permanent(err)
	}
	if cRes.ExitCode != 0 || runErr != nil {
		err := runErr
		if err == nil {
			err = fmt.Errorf("v2 verifier exited with code %d", cRes.ExitCode)
		}
		return failInfra(err)
	}
	raw, err := readSafeRegularFile(filepath.Join(outDir, "verdict.json"))
	if err != nil {
		return failInfra(fmt.Errorf("read /out/verdict.json: %w", err))
	}
	verdict, err := ParseScoreVerdict(raw)
	if err != nil {
		return failInfra(fmt.Errorf("invalid /out/verdict.json: %w", err))
	}
	status, _, err := DeriveScoreStatus(verdict, task.Contract.TestsPolicy)
	if err != nil {
		return failInfra(fmt.Errorf("derive score status: %w", err))
	}
	base.Status = status
	base.Verdict = &verdict
	base.VerdictRaw = raw
	return base, nil
}

// VerifyTaskReport summarizes a baseline-vs-gold task self-proof.
type VerifyTaskReport struct {
	TaskID         string
	TaskDigest     string
	BaselineStatus string
	GoldStatus     string
	BaselineOutput string
	GoldOutput     string
	Passed         bool
}

// VerifyTask proves a task pack is valid: empty baseline MUST fail and gold.patch MUST pass.
func VerifyTask(ctx context.Context, sb sandbox.Runner, task Task, image string, timeout time.Duration) (VerifyTaskReport, error) {
	rep := VerifyTaskReport{TaskID: task.ID, TaskDigest: task.Digest}
	if len(task.GoldPatch) == 0 {
		return rep, Permanent(fmt.Errorf("%w: task %s missing gold.patch", ErrTaskVerifyFailed, task.ID))
	}
	scorer := ContainerScorer{Sandbox: sb, Label: "verify-task"}
	baseRes, err := scorer.Score(ctx, ScoreRequest{Task: task, CandidatePatch: nil, Image: image, Timeout: timeout, Name: "verify-base-" + sanitizeName(task.ID)})
	if err != nil {
		return rep, err
	}
	rep.BaselineStatus = baseRes.Status
	rep.BaselineOutput = baseRes.Output
	if baseRes.Status != StatusFailed {
		return rep, Permanent(fmt.Errorf("%w: task %s baseline did not fail (status=%s)", ErrTaskVerifyFailed, task.ID, baseRes.Status))
	}
	goldRes, err := scorer.Score(ctx, ScoreRequest{Task: task, CandidatePatch: task.GoldPatch, Image: image, Timeout: timeout, Name: "verify-gold-" + sanitizeName(task.ID)})
	if err != nil {
		return rep, err
	}
	rep.GoldStatus = goldRes.Status
	rep.GoldOutput = goldRes.Output
	if goldRes.Status != StatusPassed {
		return rep, Permanent(fmt.Errorf("%w: task %s gold.patch did not pass (status=%s): %s", ErrTaskVerifyFailed, task.ID, goldRes.Status, goldRes.Output))
	}
	rep.Passed = true
	return rep, nil
}

// RescoreOptions configures offline re-scoring of archived candidate patches.
type RescoreOptions struct {
	ScorerName string
	Image      string
	Timeout    time.Duration
	TaskFilter string
	Variant    string
}

// Rescore re-runs verification on archived candidate.patch blobs with ZERO LLM/meter calls
// and appends immutable RescoreRecord rows without mutating original trials or charges.
func Rescore(ctx context.Context, st *store.Store, sb sandbox.Runner, tasks map[string]Task, runID string, opts RescoreOptions) ([]store.RescoreRecord, error) {
	snap, err := st.LoadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	scorer := ContainerScorer{Sandbox: sb, Label: opts.ScorerName}
	var out []store.RescoreRecord
	for _, tr := range snap.Trials {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if opts.TaskFilter != "" && tr.TaskID != opts.TaskFilter {
			continue
		}
		if opts.Variant != "" && tr.Variant != opts.Variant {
			continue
		}
		task, ok := tasks[tr.TaskID]
		if !ok {
			return out, Permanent(fmt.Errorf("%w: task %q not loaded for rescore", ErrTaskInvalid, tr.TaskID))
		}
		var patch []byte
		if tr.PatchDigest != "" {
			patch, err = st.GetBlob(tr.PatchDigest)
			if err != nil {
				return out, fmt.Errorf("load candidate.patch blob %s: %w", tr.PatchDigest, err)
			}
		}
		sRes, sErr := scorer.Score(ctx, ScoreRequest{
			Task:           task,
			CandidatePatch: patch,
			Image:          opts.Image,
			Timeout:        opts.Timeout,
			Name:           fmt.Sprintf("verify-rescore-%s-%s-r%d", sanitizeName(tr.TaskID), sanitizeName(tr.Variant), tr.Repeat),
		})
		if sErr != nil || sRes.Status == StatusCancelled || sRes.Status == StatusInfraError {
			if sErr == nil {
				sErr = fmt.Errorf("rescore %s/%s#%d: %s", tr.TaskID, tr.Variant, tr.Repeat, sRes.Status)
			}
			return out, sErr
		}
		reason := ""
		if sRes.Status != StatusPassed {
			reason = scoreFailureReason(task, sRes)
		}
		outDigest, putErr := st.PutBlob([]byte(sRes.Output))
		if putErr != nil {
			return out, fmt.Errorf("archive verifier output: %w", putErr)
		}
		verdictDigest := ""
		if len(sRes.VerdictRaw) > 0 {
			verdictDigest, putErr = st.PutBlob(sRes.VerdictRaw)
			if putErr != nil {
				return out, fmt.Errorf("archive verdict: %w", putErr)
			}
		}
		rec := store.RescoreRecord{
			RunID:                runID,
			TaskID:               tr.TaskID,
			Variant:              tr.Variant,
			Repeat:               tr.Repeat,
			ScorerName:           scorer.Name(),
			Status:               sRes.Status,
			FailureReason:        reason,
			VerifierOutputDigest: outDigest,
			DurationMS:           sRes.DurationMS,
			CreatedAt:            time.Now().UTC(),
			PatchDigest:          tr.PatchDigest,
			ContractVersion:      task.Contract.Version,
			TaskDigest:           task.Digest,
			VerdictDigest:        verdictDigest,
		}
		if sRes.Verdict != nil {
			rec.FunctionalStatus = sRes.Verdict.Functional.Status
			rec.IntegrityStatus = sRes.Verdict.Integrity.Status
			rec.RegressionJSON = regressionJSON(sRes.Verdict.Regression)
		}
		if err := st.RecordRescore(ctx, rec); err != nil {
			return out, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func combineOutput(stdout, stderr string) string {
	out := strings.TrimSpace(stdout)
	errS := strings.TrimSpace(stderr)
	if out == "" {
		return errS
	}
	if errS == "" {
		return out
	}
	return out + "\n--- stderr ---\n" + errS
}

func firstLine(s string) string {
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			if len(t) > 200 {
				return t[:200]
			}
			return t
		}
	}
	return ""
}

func classifyMaterializeErr(err error) string {
	if errors.Is(err, sandbox.ErrPatchFailed) {
		return StatusFailed
	}
	return StatusInfraError
}
