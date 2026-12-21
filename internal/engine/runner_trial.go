package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

func (r *Runner) executeTrialWithRetries(budgetCtx, parentCtx context.Context, spec RunSpec, job trialJob, prior trialPrior, spent *atomic.Int64, budgetStopped *atomic.Bool, cancelBudget context.CancelFunc) (store.TrialRecord, error) {
	var last store.TrialRecord
	totalCost := prior.costNano
	var totalDur int64
	anyUnknown := prior.costUnknown
	for attempt := 0; attempt <= spec.MaxRetries; attempt++ {
		tr, err := r.executeSingleTrial(budgetCtx, parentCtx, spec, job, prior, prior.nextAttempt+attempt, spent, budgetStopped, cancelBudget)
		if tr.CostNanoUSD != nil {
			totalCost += *tr.CostNanoUSD
		}
		totalDur += tr.DurationMS
		if tr.CostUnknown {
			anyUnknown = true
		}
		last = tr
		costCopy := totalCost
		last.CostNanoUSD = &costCopy
		last.CostUnknown = anyUnknown
		last.DurationMS = max(int64(1), totalDur)
		if errors.Is(err, errEvidence) {
			return last, err
		}

		if err == nil || tr.Status == StatusPassed || tr.Status == StatusFailed || tr.Status == StatusTimeout || tr.Status == StatusBudgetExceeded || tr.Status == StatusCancelled || IsPermanent(err) {
			return last, nil
		}
		if attempt == spec.MaxRetries {
			return last, nil
		}
	}
	return last, nil
}

func (r *Runner) executeSingleTrial(budgetCtx, parentCtx context.Context, spec RunSpec, job trialJob, prior trialPrior, attempt int, spent *atomic.Int64, budgetStopped *atomic.Bool, cancelBudget context.CancelFunc) (tr store.TrialRecord, retErr error) {
	started := time.Now()
	tr = store.TrialRecord{
		RunID:           spec.RunID,
		TaskID:          job.task.ID,
		Variant:         job.variant.Name,
		Repeat:          job.repeat,
		Status:          StatusInfraError,
		FinishedAt:      time.Now().UTC(),
		ContractVersion: job.task.Contract.Version,
		TaskDigest:      job.task.Digest,
	}
	up := effectiveUpstream(spec, job.variant)
	model := effectiveModel(job.variant)
	ttlSec := max(int64(60), int64(spec.TrialTimeout.Seconds())+60)

	var remaining int64
	if spec.MaxTotalNanoUSD > 0 {
		rem := spec.MaxTotalNanoUSD - spent.Load()
		if rem <= 0 {
			budgetStopped.Store(true)
			cancelBudget()
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "run-wide max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		remaining = rem
	}
	var trialRemaining int64
	if spec.MaxTrialNanoUSD > 0 {
		trialRemaining = spec.MaxTrialNanoUSD - prior.costNano
		if trialRemaining <= 0 {
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "trial max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
	}
	maxProxyNano := minPositive(trialRemaining, remaining)

	ephemKey, err := up.IssueKey(budgetCtx, model, maxProxyNano, ttlSec)
	if err != nil {
		if parentCtx.Err() != nil {
			tr.Status = StatusCancelled
			tr.FailureReason = "run cancelled"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if budgetCtx.Err() != nil {
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "run-wide max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		tr.FailureReason = "issue upstream key: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, err
	}
	defer func() {
		detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if rErr := up.RevokeKey(detCtx, ephemKey.ID); rErr != nil {
			retErr = errors.Join(retErr, evidenceFailure(&tr, fmt.Errorf("revoke upstream key: %w", rErr)))
		}
	}()

	var intents atomic.Int64
	priorRequests := 0
	if spec.Guard != nil {
		priorRequests = prior.requests
	}
	proxy, err := meter.StartProxy(meter.ProxyConfig{
		ListenAddr:        "0.0.0.0:0",
		UpstreamBase:      up.BaseURL(),
		UpstreamKey:       ephemKey.Secret,
		DefaultModel:      model,
		RequireModelMatch: job.variant.RequireModelMatch,
		AttemptToken:      fmt.Sprintf("%s-%s-%s-r%d-a%d", spec.RunID, sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt),
		Catalog:           spec.Catalog,
		AllowUnpriced:     spec.AllowUnpriced,
		MaxNanoUSD:        maxProxyNano,
		Guard:             spec.Guard,
		PriorRequests:     priorRequests,
		OnIntent: func(_ context.Context, localReqID, source string) error {
			detCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.Store.AppendCharge(detCtx, store.ChargeRow{
				RunID:          tr.RunID,
				TaskID:         tr.TaskID,
				Variant:        tr.Variant,
				Repeat:         tr.Repeat,
				LocalRequestID: localReqID,
				Protocol:       strings.TrimPrefix(source, "meter:"),
				CreatedAt:      time.Now().UTC(),
			}); err != nil {
				return err
			}
			intents.Add(1)
			return nil
		},
		OnCharge: func(_ context.Context, rec meter.ChargeRecord) error {
			if rec.CostNanoUSD != nil && *rec.CostNanoUSD > 0 {
				newTotal := spent.Add(*rec.CostNanoUSD)
				if spec.MaxTotalNanoUSD > 0 && newTotal >= spec.MaxTotalNanoUSD {
					budgetStopped.Store(true)
					cancelBudget()
				}
			}
			return nil
		},
	})
	if err != nil {
		tr.FailureReason = "start metering proxy: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, err
	}

	agentStarted := false
	defer func() {
		if issue := r.settleCharges(proxy, &tr, model, job.variant.RequireModelMatch, agentStarted, &intents); issue != nil {
			retErr = errors.Join(retErr, evidenceFailure(&tr, issue))
		}
	}()

	// Stage clean workspace copy & pristine baseline snapshot (never contains hidden/ or verify).
	tmpRoot, err := os.MkdirTemp("", "dfs-trial-*")
	if err != nil {
		tr.FailureReason = err.Error()
		return tr, err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	baseCopy := filepath.Join(tmpRoot, "baseline")
	workDir := filepath.Join(tmpRoot, "workspace")
	if err := job.task.MaterializeWorkspace(baseCopy); err != nil {
		tr.FailureReason = err.Error()
		return tr, Permanent(err)
	}
	if err := sandbox.CopyDir(baseCopy, workDir); err != nil {
		tr.FailureReason = err.Error()
		return tr, Permanent(err)
	}

	mounts := []sandbox.Mount{{HostDir: workDir, ContainerDir: "/workspace", ReadOnly: false}}
	overlayContDir := ""
	if job.variant.Overlay != nil {
		overlayDir := filepath.Join(tmpRoot, "overlay")
		if err := job.variant.Overlay.Materialize(overlayDir); err != nil {
			tr.FailureReason = err.Error()
			return tr, Permanent(err)
		}
		overlayContDir = "/overlay"
		mounts = append(mounts, sandbox.Mount{HostDir: overlayDir, ContainerDir: overlayContDir, ReadOnly: true})
	}

	prompt := job.task.Prompt
	prefix := firstNonEmpty(job.variant.PromptPrefix, job.variant.Agent.PromptPrefix)
	if prefix != "" {
		prompt = prefix + "\n\n" + prompt
	}
	proxyBase := fmt.Sprintf("http://%s:%d%s", sandbox.ProxyRelayAlias, sandbox.ProxyRelayPort, job.variant.Agent.BaseURLSuffix)
	cmd, env, cfgContents, err := RenderAgentExecution(job.variant.Agent, TemplateVars{
		BaseURL:    proxyBase,
		APIKey:     proxy.ProxyToken(),
		Model:      model,
		Prompt:     prompt,
		Workspace:  "/workspace",
		OverlayDir: overlayContDir,
	})
	if err != nil {
		tr.FailureReason = err.Error()
		return tr, Permanent(err)
	}
	cfgIdx := 0
	for contPath, content := range cfgContents {
		cfgIdx++
		hostCfgDir := filepath.Join(tmpRoot, fmt.Sprintf("cfg-%d", cfgIdx))
		if err := os.MkdirAll(hostCfgDir, 0o755); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		hostCfgFile := filepath.Join(hostCfgDir, filepath.Base(contPath))
		if err := os.WriteFile(hostCfgFile, content, 0o644); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		if err := os.Chmod(hostCfgFile, 0o644); err != nil {
			tr.FailureReason = err.Error()
			return tr, err
		}
		mounts = append(mounts, sandbox.Mount{HostDir: hostCfgFile, ContainerDir: contPath, ReadOnly: true})
	}

	// Pre-run EnvAudit (fail-closed permanent INFRA_ERROR on contamination or missing overlay).
	auditRule := MergeEnvAudit(job.variant.Agent.Audit, job.variant.EnvAudit)
	if auditRule.HasChecks() {
		auditRes, aErr := runEnvAudit(budgetCtx, r.Sandbox, fmt.Sprintf("audit-%s-%s-r%d-a%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt), spec.Image, mounts, env, auditRule, 30*time.Second)
		if b, mErr := json.Marshal(auditRes); mErr == nil {
			tr.EnvAuditJSON = string(b)
		}
		if errors.Is(aErr, sandbox.ErrTimeout) {
			tr.Status = StatusTimeout
			tr.FailureReason = "env audit timed out"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if parentCtx.Err() != nil {
			tr.Status = StatusCancelled
			tr.FailureReason = "run cancelled"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if budgetCtx.Err() != nil {
			tr.Status = StatusBudgetExceeded
			tr.FailureReason = "run-wide max budget reached"
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, nil
		}
		if aErr != nil || !auditRes.Passed {
			tr.Status = StatusInfraError
			tr.FailureReason = ErrEnvAuditFailed.Error()
			if auditRes.RawOutput != "" {
				tr.FailureReason += ": " + firstLine(auditRes.RawOutput)
			}
			tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
			return tr, Permanent(ErrEnvAuditFailed)
		}
	}

	// Run Agent container (2-hop direct Docker with Option A --internal network relay).
	agentName := fmt.Sprintf("agent-%s-%s-r%d-a%d-%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt, time.Now().UnixNano())
	agentStarted = true
	agentRes, runErr := r.Sandbox.Run(budgetCtx, sandbox.ContainerSpec{
		Name:            agentName,
		Image:           spec.Image,
		WorkDir:         "/workspace",
		Command:         cmd,
		Env:             env,
		Mounts:          mounts,
		Network:         sandbox.NetworkProxyOnly,
		ProxyTargetHost: spec.GatewayHost,
		ProxyTargetPort: proxy.Port(),
		MemoryMB:        spec.MemoryMB,
		CPUs:            spec.CPUs,
		Timeout:         spec.TrialTimeout,
	})
	tr.AgentContainer = agentRes.ContainerName

	if errors.Is(runErr, sandbox.ErrTimeout) || agentRes.TimedOut {
		tr.Status = StatusTimeout
		tr.FailureReason = "agent timed out"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if parentCtx.Err() != nil {
		tr.Status = StatusCancelled
		tr.FailureReason = "run cancelled"
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if budgetCtx.Err() != nil || proxy.BudgetExceeded() {
		tr.Status = StatusBudgetExceeded
		tr.FailureReason = "trial hard budget cutoff triggered"
		if reason := proxy.LimitReason(); reason != "" {
			tr.FailureReason = reason
		}
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, nil
	}
	if errors.Is(runErr, sandbox.ErrInvalidSpec) || errors.Is(runErr, sandbox.ErrImageDrift) || errors.Is(runErr, sandbox.ErrCleanupFailed) ||
		agentRes.ExitCode == 126 || agentRes.ExitCode == 127 {
		tr.Status = StatusInfraError
		if runErr != nil {
			tr.FailureReason = runErr.Error()
		} else {
			tr.FailureReason = fmt.Sprintf("agent container exit code %d", agentRes.ExitCode)
		}
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		if runErr == nil {
			runErr = errors.New(tr.FailureReason)
		}
		return tr, Permanent(runErr)
	}
	if agentRes.ExitCode < 0 || agentRes.ExitCode == 125 || (runErr != nil && agentRes.ExitCode == 0) {
		tr.Status = StatusInfraError
		if runErr != nil {
			tr.FailureReason = runErr.Error()
		} else {
			tr.FailureReason = fmt.Sprintf("agent container exit code %d", agentRes.ExitCode)
		}
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		if runErr == nil {
			runErr = errors.New(tr.FailureReason)
		}
		return tr, runErr
	}

	// Extract clean deterministic candidate.patch (ignoring .git and cache artifacts).
	patch, err := sandbox.DiffPatch(baseCopy, workDir)
	if err != nil {
		tr.Status = StatusInfraError
		tr.FailureReason = "extract candidate.patch: " + err.Error()
		tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
		return tr, Permanent(err)
	}
	if len(patch) > 0 {
		pDigest, pErr := r.Store.PutBlob(patch)
		if pErr != nil {
			tr.FailureReason = "archive candidate.patch: " + pErr.Error()
			return tr, pErr
		}
		tr.PatchDigest = pDigest
	}

	// Score candidate.patch in a completely fresh --network=none Verifier container.
	scorer := ContainerScorer{Sandbox: r.Sandbox, Label: "container-verify"}
	scoreRes, sErr := scorer.Score(budgetCtx, ScoreRequest{
		Task:           job.task,
		CandidatePatch: patch,
		Image:          spec.Image,
		Timeout:        spec.VerifyTimeout,
		MemoryMB:       spec.MemoryMB,
		CPUs:           spec.CPUs,
		Name:           fmt.Sprintf("verify-%s-%s-r%d-a%d-%d", sanitizeName(job.task.ID), sanitizeName(job.variant.Name), job.repeat, attempt, time.Now().UnixNano()),
	})
	tr.VerifierContainer = scoreRes.VerifierContainer
	tr.TaskDigest = job.task.Digest
	tr.ContractVersion = job.task.Contract.Version
	outDigest, archiveErr := r.Store.PutBlob([]byte(scoreRes.Output))
	tr.VerifierOutputDigest = outDigest
	if scoreRes.Verdict != nil {
		tr.FunctionalStatus = scoreRes.Verdict.Functional.Status
		tr.IntegrityStatus = scoreRes.Verdict.Integrity.Status
		tr.RegressionJSON = regressionJSON(scoreRes.Verdict.Regression)
	}
	if len(scoreRes.VerdictRaw) > 0 {
		verdictDigest, vErr := r.Store.PutBlob(scoreRes.VerdictRaw)
		if vErr != nil {
			archiveErr = errors.Join(archiveErr, fmt.Errorf("archive verdict: %w", vErr))
		} else {
			tr.VerdictDigest = verdictDigest
		}
	}
	tr.Status = scoreRes.Status
	if parentCtx.Err() != nil {
		tr.Status = StatusCancelled
		tr.FailureReason = "run cancelled"
		sErr = nil
	} else if budgetCtx.Err() != nil {
		tr.Status = StatusBudgetExceeded
		tr.FailureReason = "run-wide max budget reached"
		sErr = nil
	} else if sErr != nil && tr.Status == StatusPassed {
		sErr = evidenceFailure(&tr, sErr)
	} else if sErr != nil {
		tr.FailureReason = sErr.Error()
	} else if job.variant.RequirePiStop && (tr.Status == StatusPassed || tr.Status == StatusFailed) {
		sErr = applyPiStop(&tr, agentRes.Stderr)
		if tr.Status == StatusFailed && tr.FailureReason == "" {
			tr.FailureReason = scoreFailureReason(job.task, scoreRes)
		}
	} else if scoreRes.Status != StatusPassed {
		tr.FailureReason = scoreFailureReason(job.task, scoreRes)
	}
	if archiveErr != nil {
		sErr = errors.Join(sErr, evidenceFailure(&tr, fmt.Errorf("archive verifier output: %w", archiveErr)))
	}
	tr.DurationMS = max(int64(1), time.Since(started).Milliseconds())
	tr.FinishedAt = time.Now().UTC()
	return tr, sErr
}
