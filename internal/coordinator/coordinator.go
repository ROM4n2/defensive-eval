package coordinator

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/store"
)

var (
	ErrBackendUnconfigured = errors.New("coordinator backend not configured")
	ErrUnsupportedJobs     = errors.New("only jobs=1 serial scheduling is supported")
	ErrPendingVerification = errors.New("run has trials pending verification; manual reconciliation required")
	ErrRunCancelled        = errors.New("run cancelled")
)

type Progress = store.RunProgress

type Options struct {
	Jobs            int
	MaxInfraRetries int
	MaxTotalNanoUSD *int64
	CleanupTimeout  time.Duration
	Account         string
	AccountLimit    int
	KeyIssuer       KeyIssuer
	Reconciler      Reconciler
}

type IssuedKey struct {
	KeyID  string
	Secret string
}

type KeyIssuer interface {
	Issue(ctx context.Context, trialID, attemptToken, modelID string, maxNanoUSD, ttlSeconds int64) (IssuedKey, error)
	Revoke(ctx context.Context, keyID string) error
}

type AttemptRequest struct {
	RunID        core.RunID
	TrialID      string
	AttemptToken string
	AttemptNo    int64
	Cell         core.FrozenCell
	Key          *IssuedKey
	RecordIntent func(ctx context.Context, localReqID, source string) error
	RecordCharge func(ctx context.Context, localReqID, source string, cost *int64, upstreamID string) error
}

type ExecutionResult struct {
	Signal            string                  `json:"signal"`
	Duration          *int64                  `json:"duration,omitempty"`
	Charges           []core.Charge           `json:"charges,omitempty"`
	Findings          core.Findings           `json:"findings"`
	AssessmentInput   *domain.AssessmentInput `json:"assessment_input,omitempty"`
	Artifacts         map[string][]byte       `json:"artifacts,omitempty"`
	CandidateDigest   string                  `json:"candidate_digest,omitempty"`
	RetryableInfraErr bool                    `json:"retryable_infra_err,omitempty"`
	Reason            string                  `json:"reason,omitempty"`
}

type Backend interface {
	Execute(ctx context.Context, req AttemptRequest) (ExecutionResult, error)
	Cleanup(ctx context.Context, req AttemptRequest) error
}

type ReconcileDecision string

const (
	ReconcilePending      ReconcileDecision = "pending"
	ReconcileCleanNotSent ReconcileDecision = "clean_not_sent"
	ReconcileExecuted     ReconcileDecision = "executed"
)

type ReconcileReport struct {
	Decision   ReconcileDecision
	Result     *ExecutionResult
	Charges    []core.Charge
	CleanupOK  bool
	KeyRevoked bool
	Reason     string
}

type Reconciler interface {
	Reconcile(ctx context.Context, attempt store.AttemptSnapshot) (ReconcileReport, error)
}

type Coordinator struct {
	store   store.Store
	backend Backend
	opts    Options
	domain  domain.Domain
}

func New(s store.Store, b Backend, opts Options) *Coordinator {
	return &Coordinator{store: s, backend: b, opts: opts}
}

func (c *Coordinator) validateConfig() (int, error) {
	jobs := c.opts.Jobs
	if jobs == 0 {
		jobs = 1
	}
	if jobs != 1 {
		return 0, fmt.Errorf("%w: got jobs=%d", ErrUnsupportedJobs, jobs)
	}
	if c.backend == nil {
		return 0, ErrBackendUnconfigured
	}
	if c.opts.MaxInfraRetries < 0 {
		return 0, fmt.Errorf("max_infra_retries must be >= 0, got %d", c.opts.MaxInfraRetries)
	}
	return jobs, nil
}

func (c *Coordinator) cleanupTimeout() time.Duration {
	if c.opts.CleanupTimeout <= 0 {
		return 5 * time.Second
	}
	return c.opts.CleanupTimeout
}

func (c *Coordinator) accountFor(cell core.FrozenCell) string {
	if strings.TrimSpace(c.opts.Account) != "" {
		return strings.TrimSpace(c.opts.Account)
	}
	if strings.TrimSpace(cell.Spec.Subject.Model) != "" {
		return strings.TrimSpace(cell.Spec.Subject.Model)
	}
	return "default"
}

func (c *Coordinator) Start(ctx context.Context, plan core.Plan) (core.RunID, error) {
	return c.StartWithID(ctx, plan, core.RunID("run-"+rand.Text()))
}

func (c *Coordinator) StartWithID(ctx context.Context, plan core.Plan, id core.RunID) (core.RunID, error) {
	_, err := c.StartRun(ctx, plan, id)
	if err != nil && id != "" {
		// If CreateRunWithPolicy succeeded and Resume failed, return id so caller can Resume.
		if _, loadErr := c.store.LoadRun(context.Background(), id); loadErr == nil {
			return id, err
		}
		return "", err
	}
	return id, err
}

func (c *Coordinator) StartRun(ctx context.Context, plan core.Plan, id core.RunID) (Progress, error) {
	if strings.TrimSpace(string(id)) == "" {
		id = core.RunID("run-" + rand.Text())
	}
	jobs, err := c.validateConfig()
	if err != nil {
		return Progress{}, err
	}
	accLimit := c.opts.AccountLimit
	if accLimit <= 0 {
		accLimit = 1
	}
	_, err = c.store.CreateRunWithPolicy(ctx, plan, id, store.RunPolicy{
		MaxTotalNanoUSD: c.opts.MaxTotalNanoUSD,
		MaxInfraRetries: c.opts.MaxInfraRetries,
		Jobs:            jobs,
		AccountLimit:    accLimit,
	})
	if err != nil {
		return Progress{}, err
	}
	return c.Resume(ctx, id)
}

func (c *Coordinator) Status(ctx context.Context, id core.RunID) (Progress, error) {
	return c.store.RunProgress(ctx, id)
}

func (c *Coordinator) Resume(ctx context.Context, id core.RunID) (Progress, error) {
	if _, err := c.validateConfig(); err != nil {
		return Progress{}, err
	}
	rec, err := c.store.LoadRun(ctx, id)
	if err != nil {
		return Progress{}, err
	}
	if rec.Policy.Jobs != 1 {
		return Progress{}, fmt.Errorf("%w: run stored jobs=%d", ErrUnsupportedJobs, rec.Policy.Jobs)
	}

	if err := c.reconcileInterrupted(ctx, rec); err != nil {
		prog, pErr := c.readProgressDetached(id)
		if pErr != nil {
			return Progress{}, errors.Join(err, pErr)
		}
		return prog, err
	}

	rec, err = c.store.LoadRun(ctx, id)
	if err != nil {
		return Progress{}, err
	}

	executed := 0
	var blocker error
	if rec.Status == "cancelled" {
		c.cancelRemaining(id, "run cancelled")
	} else {
		for _, ts := range rec.Trials {
			if ts.State != "ready" {
				continue
			}
			if ctx.Err() != nil {
				c.cancelRemaining(id, "run context cancelled")
				blocker = ctx.Err()
				break
			}
			for {
				if ctx.Err() != nil {
					c.cancelRemaining(id, "run context cancelled")
					blocker = ctx.Err()
					break
				}
				lease, claimErr := c.store.ClaimAttempt(ctx, store.ClaimRequest{RunID: id, TrialID: ts.ID}, c.accountFor(ts.Cell))
				if claimErr != nil {
					if errors.Is(claimErr, store.ErrRunBudgetExhausted) || errors.Is(claimErr, store.ErrAccountFrozen) || errors.Is(claimErr, store.ErrAccountBusy) {
						blocker = claimErr
						break
					}
					prog, pErr := c.readProgressDetached(id)
					prog.ExecutedThisRun = executed
					return prog, errors.Join(claimErr, pErr)
				}
				executed++
				outcome, runErr := c.runOneAttempt(ctx, lease, ts.Cell, rec.Policy.MaxInfraRetries)
				if runErr != nil {
					if ctx.Err() != nil {
						c.cancelRemaining(id, "run context cancelled")
					}
					prog, pErr := c.readProgressDetached(id)
					prog.ExecutedThisRun = executed
					return prog, errors.Join(runErr, pErr)
				}
				if outcome == attemptRetryReady {
					continue
				}
				if outcome == attemptPendingVerify && blocker == nil {
					blocker = ErrPendingVerification
				}
				break
			}
			if errors.Is(blocker, context.Canceled) || errors.Is(blocker, context.DeadlineExceeded) {
				break
			}
		}
	}

	prog, err := c.readProgressDetached(id)
	if err != nil {
		return prog, err
	}
	prog.ExecutedThisRun = executed
	if prog.PendingVerify > 0 && blocker == nil {
		blocker = ErrPendingVerification
	}
	if blocker == nil && prog.Ready == 0 && prog.Active == 0 && prog.PendingVerify == 0 && prog.Cancelled == 0 && prog.Status == "active" {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
		defer cancel()
		if err := c.store.SetRunDone(cleanupCtx, id); err == nil {
			if next, nErr := c.readProgressDetached(id); nErr == nil {
				prog = next
				prog.ExecutedThisRun = executed
			}
		}
	}
	return prog, blocker
}

func (c *Coordinator) readProgressDetached(id core.RunID) (Progress, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
	defer cancel()
	return c.store.RunProgress(ctx, id)
}

func (c *Coordinator) cancelRemaining(id core.RunID, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
	defer cancel()
	_ = c.store.CancelRun(ctx, id, reason)
}

type attemptOutcome int

const (
	attemptDone attemptOutcome = iota
	attemptRetryReady
	attemptPendingVerify
	attemptCancelled
)

func (c *Coordinator) reconcileInterrupted(ctx context.Context, rec store.RunRecord) error {
	runCancelled := rec.Status == "cancelled"
	for _, ts := range rec.Trials {
		if ts.State != "active" && ts.State != "pending_verify" {
			continue
		}
		if ts.Attempt == nil {
			return fmt.Errorf("trial %s in state %s without attempt record", ts.ID, ts.State)
		}
		snap := *ts.Attempt
		cleanupCtx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
		if snap.State == "claimed" && len(snap.Actions) == 0 && len(snap.Charges) == 0 {
			if runCancelled {
				lease, err := c.store.AdoptAttempt(cleanupCtx, rec.ID, ts.ID, snap.Token)
				if err != nil {
					cancel()
					return err
				}
				var zero int64
				err = c.store.MarkTrialCancelled(cleanupCtx, lease, &zero, nil, "run cancelled before execution")
				cancel()
				if err != nil {
					return err
				}
				continue
			}
			cancel()
			if err := c.store.AbortUnstartedAttempt(ctx, rec.ID, ts.ID, snap.Token, "aborted unstarted claim on resume"); err != nil {
				return err
			}
			continue
		}

		lease, err := c.store.AdoptAttempt(cleanupCtx, rec.ID, ts.ID, snap.Token)
		if err != nil {
			cancel()
			return err
		}

		execAct, hasExec := findAction(snap.Actions, "execute")
		if hasExec && execAct.State == "confirmed" && len(execAct.Payload) > 0 {
			var res ExecutionResult
			if err := json.Unmarshal(execAct.Payload, &res); err != nil {
				_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, "corrupt saved execution payload")
				cancel()
				continue
			}
			if err := c.ensurePostExecCleanedUp(cleanupCtx, lease, snap, res.CandidateDigest); err != nil {
				_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, err.Error())
				cancel()
				continue
			}
			_, err := c.concludeAttempt(ctx, cleanupCtx, lease, ts.Cell, res, rec.Policy.MaxInfraRetries, !runCancelled)
			cancel()
			if err != nil {
				return err
			}
			continue
		}

		if c.opts.Reconciler == nil {
			_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, "unconfirmed external action requires reconciliation")
			cancel()
			continue
		}
		rep, rErr := c.opts.Reconciler.Reconcile(cleanupCtx, snap)
		var recChargeErr error
		for _, chg := range rep.Charges {
			if cErr := c.store.ReconcileCharge(cleanupCtx, store.ChargeRecord{
				AttemptToken:   snap.Token,
				LocalRequestID: chg.Request,
				Cost:           chg.Cost,
				Source:         "reconcile",
			}); cErr != nil {
				recChargeErr = errors.Join(recChargeErr, cErr)
			}
		}
		if rErr != nil || recChargeErr != nil || rep.Decision == ReconcilePending || !rep.CleanupOK || !rep.KeyRevoked {
			reason := firstErrReason(rErr, recChargeErr)
			if rep.Reason != "" && rErr == nil && recChargeErr == nil {
				reason = rep.Reason
			}
			if reason == "pending verification" {
				reason = "external execution or billing unconfirmed"
			}
			_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, reason)
			cancel()
			continue
		}
		if rep.Decision == ReconcileCleanNotSent {
			var zero int64
			if runCancelled {
				err = c.store.MarkTrialCancelled(cleanupCtx, lease, &zero, nil, "run cancelled; unexecuted attempt")
			} else {
				err = c.store.MarkRetryReady(cleanupCtx, lease, &zero, nil, rep.Reason)
			}
			cancel()
			if err != nil {
				return err
			}
			continue
		}
		if rep.Decision == ReconcileExecuted && rep.Result != nil {
			if err := c.settleResultCharges(cleanupCtx, lease.Token, rep.Result.Charges); err != nil {
				_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, err.Error())
				cancel()
				continue
			}
			if err := c.checkpointResult(cleanupCtx, lease, *rep.Result); err != nil {
				_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, err.Error())
				cancel()
				continue
			}
			_, err := c.concludeAttempt(ctx, cleanupCtx, lease, ts.Cell, *rep.Result, rec.Policy.MaxInfraRetries, !runCancelled)
			cancel()
			if err != nil {
				return err
			}
			continue
		}
		_ = c.store.MarkAttemptPendingVerify(cleanupCtx, rec.ID, ts.ID, snap.Token, "incomplete reconciliation report")
		cancel()
	}
	return nil
}

func (c *Coordinator) ensurePostExecCleanedUp(cleanupCtx context.Context, lease store.Lease, snap store.AttemptSnapshot, candDigest string) error {
	req := c.buildRequest(lease, snap.Cell, nil)
	if keyAct, ok := findAction(snap.Actions, "key-issue"); ok && keyAct.State == "confirmed" && keyAct.ExternalRef != "" {
		req.Key = &IssuedKey{KeyID: keyAct.ExternalRef}
	}
	if clnAct, ok := findAction(snap.Actions, "cleanup"); !ok || clnAct.State != "confirmed" {
		if !ok {
			if err := c.store.RecordActionIntent(cleanupCtx, lease, "cleanup", "cleanup", candDigest, nil); err != nil {
				return err
			}
		}
		if err := c.backend.Cleanup(cleanupCtx, req); err != nil {
			_ = c.store.UpdateActionState(cleanupCtx, lease, "cleanup", "unknown", "", []byte(err.Error()))
			return fmt.Errorf("cleanup failed: %w", err)
		}
		if err := c.store.UpdateActionState(cleanupCtx, lease, "cleanup", "confirmed", "", nil); err != nil {
			return err
		}
	}
	if req.Key != nil {
		if revAct, ok := findAction(snap.Actions, "key-revoke"); !ok || revAct.State != "confirmed" {
			if c.opts.KeyIssuer == nil {
				return errors.New("unrevoked gateway key requires KeyIssuer to revoke")
			}
			if !ok {
				if err := c.store.RecordActionIntent(cleanupCtx, lease, "key-revoke", "key_revoke", req.Key.KeyID, nil); err != nil {
					return err
				}
			}
			if err := c.opts.KeyIssuer.Revoke(cleanupCtx, req.Key.KeyID); err != nil {
				_ = c.store.UpdateActionState(cleanupCtx, lease, "key-revoke", "unknown", req.Key.KeyID, []byte(err.Error()))
				return fmt.Errorf("key revoke failed: %w", err)
			}
			if err := c.store.UpdateActionState(cleanupCtx, lease, "key-revoke", "confirmed", req.Key.KeyID, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func findAction(actions []store.ActionSnapshot, actionID string) (store.ActionSnapshot, bool) {
	for _, a := range actions {
		if a.ActionID == actionID {
			return a, true
		}
	}
	return store.ActionSnapshot{}, false
}

func (c *Coordinator) buildRequest(lease store.Lease, cell core.FrozenCell, key *IssuedKey) AttemptRequest {
	return AttemptRequest{
		RunID:        lease.RunID,
		TrialID:      lease.TrialID,
		AttemptToken: lease.Token,
		AttemptNo:    lease.Number,
		Cell:         cell,
		Key:          key,
		RecordIntent: func(ctx context.Context, localReqID, source string) error {
			return c.store.RecordChargeIntent(ctx, lease, localReqID, source)
		},
		RecordCharge: func(ctx context.Context, localReqID, source string, cost *int64, upstreamID string) error {
			return c.store.ReconcileCharge(ctx, store.ChargeRecord{
				AttemptToken:   lease.Token,
				LocalRequestID: localReqID,
				UpstreamID:     upstreamID,
				Source:         source,
				Cost:           cost,
			})
		},
	}
}

func (c *Coordinator) runOneAttempt(ctx context.Context, lease store.Lease, cell core.FrozenCell, maxInfraRetries int) (attemptOutcome, error) {
	if ctx.Err() != nil {
		return attemptPendingVerify, ctx.Err()
	}

	var issuedKey *IssuedKey
	if c.opts.KeyIssuer != nil {
		if err := c.store.RecordActionIntent(ctx, lease, "key-issue", "key_issue", "", nil); err != nil {
			return attemptPendingVerify, err
		}
		limit, _ := strconv.ParseInt(cell.Spec.Binding.MaxNanoUSD, 10, 64)
		ttl := max(int64(60), (cell.Spec.Binding.TimeoutMS+999)/1000+60)
		k, err := c.opts.KeyIssuer.Issue(ctx, lease.TrialID, lease.Token, cell.Spec.Subject.Model, limit, ttl)
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
			defer cancel()
			if ctx.Err() != nil {
				_ = c.store.UpdateActionState(cleanupCtx, lease, "key-issue", "unknown", "", []byte(err.Error()))
				_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, "key issue interrupted: "+err.Error())
				return attemptPendingVerify, ctx.Err()
			}
			_ = c.store.UpdateActionState(cleanupCtx, lease, "key-issue", "failed_clean", "", []byte(err.Error()))
			_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, "key issue failed: "+err.Error())
			return attemptPendingVerify, nil
		}
		if err := c.store.UpdateActionState(ctx, lease, "key-issue", "confirmed", k.KeyID, nil); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
			defer cancel()
			_ = c.revokeWithLedger(cleanupCtx, lease, k.KeyID)
			return attemptPendingVerify, err
		}
		issuedKey = &k
	}

	req := c.buildRequest(lease, cell, issuedKey)
	if err := c.store.RecordActionIntent(ctx, lease, "execute", "execute", "", nil); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
		defer cancel()
		if issuedKey != nil {
			_ = c.revokeWithLedger(cleanupCtx, lease, issuedKey.KeyID)
		}
		return attemptPendingVerify, err
	}

	res, execErr := c.backend.Execute(ctx, req)

	cleanupCtx, cancel := context.WithTimeout(context.Background(), c.cleanupTimeout())
	defer cancel()

	// Always run detached bounded cleanup & key revocation before inspecting completion.
	cleanupErr := c.cleanupWithLedger(cleanupCtx, lease, req)
	var revokeErr error
	if issuedKey != nil {
		revokeErr = c.revokeWithLedger(cleanupCtx, lease, issuedKey.KeyID)
	}

	// Settle any reported charges first (conflict or unknown billing must freeze!).
	chargeErr := c.settleResultCharges(cleanupCtx, lease.Token, res.Charges)

	// If execution returned a complete payload (even if ctx was cancelled right after),
	// checkpoint it so Resume does not re-dispatch the subprocess.
	if execErr == nil && res.Signal != "" && res.Signal != "cancelled" {
		if err := c.checkpointResult(cleanupCtx, lease, res); err != nil {
			_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, err.Error())
			return attemptPendingVerify, err
		}
		if cleanupErr != nil || revokeErr != nil || chargeErr != nil {
			reason := firstErrReason(cleanupErr, revokeErr, chargeErr)
			_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, reason)
			if ctx.Err() != nil {
				return attemptPendingVerify, ctx.Err()
			}
			return attemptPendingVerify, nil
		}
		if ctx.Err() != nil {
			return attemptPendingVerify, ctx.Err()
		}
		return c.concludeAttempt(ctx, cleanupCtx, lease, cell, res, maxInfraRetries, true)
	}

	// Execution failed or was cancelled mid-flight.
	if cleanupErr != nil || revokeErr != nil || chargeErr != nil {
		reason := firstErrReason(cleanupErr, revokeErr, chargeErr)
		_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, reason)
		if ctx.Err() != nil {
			return attemptPendingVerify, ctx.Err()
		}
		return attemptPendingVerify, nil
	}

	if ctx.Err() != nil || res.Signal == "cancelled" {
		totalCost, hasUnknown, _, err := c.summarizeAttemptCharges(cleanupCtx, lease.Token, res.Charges)
		if err != nil || hasUnknown {
			_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, "cancelled attempt has unknown billing")
			if ctx.Err() != nil {
				return attemptPendingVerify, ctx.Err()
			}
			return attemptPendingVerify, nil
		}
		if err := c.store.MarkTrialCancelled(cleanupCtx, lease, &totalCost, res.Duration, "attempt cancelled"); err != nil {
			return attemptPendingVerify, err
		}
		if ctx.Err() != nil {
			return attemptCancelled, ctx.Err()
		}
		return attemptCancelled, nil
	}

	// Non-context execution error from backend without a structured ExecutionResult:
	// execution side-effects may be unknown -> freeze as pending_verify!
	reason := res.Reason
	if execErr != nil {
		reason = execErr.Error()
	}
	_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, "execution error: "+reason)
	return attemptPendingVerify, nil
}

func (c *Coordinator) cleanupWithLedger(ctx context.Context, lease store.Lease, req AttemptRequest) error {
	if err := c.store.RecordActionIntent(ctx, lease, "cleanup", "cleanup", "", nil); err != nil {
		return err
	}
	if err := c.backend.Cleanup(ctx, req); err != nil {
		_ = c.store.UpdateActionState(ctx, lease, "cleanup", "unknown", "", []byte(err.Error()))
		return fmt.Errorf("cleanup failed: %w", err)
	}
	return c.store.UpdateActionState(ctx, lease, "cleanup", "confirmed", "", nil)
}

func (c *Coordinator) revokeWithLedger(ctx context.Context, lease store.Lease, keyID string) error {
	if err := c.store.RecordActionIntent(ctx, lease, "key-revoke", "key_revoke", keyID, nil); err != nil {
		return err
	}
	if err := c.opts.KeyIssuer.Revoke(ctx, keyID); err != nil {
		_ = c.store.UpdateActionState(ctx, lease, "key-revoke", "unknown", keyID, []byte(err.Error()))
		return fmt.Errorf("key revoke failed: %w", err)
	}
	return c.store.UpdateActionState(ctx, lease, "key-revoke", "confirmed", keyID, nil)
}

func (c *Coordinator) settleResultCharges(ctx context.Context, token string, charges []core.Charge) error {
	for _, ch := range charges {
		if ch.Request == "" {
			return errors.New("charge missing local request id")
		}
		if err := c.store.ReconcileCharge(ctx, store.ChargeRecord{
			AttemptToken:   token,
			LocalRequestID: ch.Request,
			Cost:           ch.Cost,
			Source:         "execution",
		}); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) checkpointResult(ctx context.Context, lease store.Lease, res ExecutionResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return c.store.UpdateActionState(ctx, lease, "execute", "confirmed", res.CandidateDigest, raw)
}

func (c *Coordinator) summarizeAttemptCharges(ctx context.Context, token string, extra []core.Charge) (int64, bool, []core.Charge, error) {
	// Load all persisted charges for this attempt from store via LoadRun? Better: query via Store helper or pass extra.
	// Since settleResultCharges already reconciled extra into charges table, let's build core.Charges from DB!
	charges, err := c.store.AttemptCharges(ctx, token)
	if err != nil {
		return 0, true, nil, err
	}
	var total int64
	hasUnknown := false
	out := make([]core.Charge, 0, len(charges))
	for _, ch := range charges {
		if ch.State == "conflicted" {
			return 0, true, nil, store.ErrChargeConflicted
		}
		if ch.State == "intended" || ch.State == "unknown" || ch.Cost == nil {
			hasUnknown = true
		} else {
			total += *ch.Cost
		}
		out = append(out, core.Charge{Request: ch.LocalRequestID, Cost: ch.Cost})
	}
	// If no charges were ever recorded in DB and extra is non-empty, fail closed (must settle first).
	if len(out) == 0 && len(extra) > 0 {
		return 0, true, nil, errors.New("unsettled execution charges")
	}
	if len(out) == 0 && extra != nil {
		out = []core.Charge{}
	} else if len(out) == 0 && extra == nil {
		out = nil
	}
	return total, hasUnknown, out, nil
}

func (c *Coordinator) concludeAttempt(ctx, cleanupCtx context.Context, lease store.Lease, cell core.FrozenCell, res ExecutionResult, maxInfraRetries int, allowRetry bool) (attemptOutcome, error) {
	totalCost, hasUnknown, charges, err := c.summarizeAttemptCharges(cleanupCtx, lease.Token, res.Charges)
	if err != nil {
		_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, err.Error())
		return attemptPendingVerify, nil
	}
	if hasUnknown {
		_ = c.store.MarkAttemptPendingVerify(cleanupCtx, lease.RunID, lease.TrialID, lease.Token, "unknown billing cannot conclude or retry")
		return attemptPendingVerify, nil
	}

	if allowRetry && res.Signal == "infra_error" && res.RetryableInfraErr && lease.Number < 1+int64(maxInfraRetries) {
		if err := c.store.MarkRetryReady(cleanupCtx, lease, &totalCost, res.Duration, res.Reason); err != nil {
			return attemptPendingVerify, err
		}
		return attemptRetryReady, nil
	}

	findings := res.Findings
	if res.AssessmentInput != nil {
		assessAct, hasAssess, aLoadErr := c.store.AttemptAction(cleanupCtx, lease.Token, "assess")
		if aLoadErr != nil {
			return attemptPendingVerify, aLoadErr
		}
		if hasAssess && assessAct.State == "confirmed" && len(assessAct.Payload) > 0 {
			if err := json.Unmarshal(assessAct.Payload, &findings); err != nil {
				return attemptPendingVerify, err
			}
		} else {
			in := *res.AssessmentInput
			in.Trial = lease.TrialID
			in.Attempt = lease.Token
			in.Task = cell.TaskID
			in.System = cell.SubjectID
			in.Rule = cell.AssessmentID
			if !hasAssess {
				if err := c.store.RecordActionIntent(ctx, lease, "assess", "assess", "", nil); err != nil {
					return attemptPendingVerify, err
				}
			}
			f, aErr := c.domain.Assess(ctx, in)
			if aErr != nil {
				_ = c.store.UpdateActionState(cleanupCtx, lease, "assess", "unknown", "", []byte(aErr.Error()))
				return attemptPendingVerify, aErr
			}
			fRaw, _ := json.Marshal(f)
			if err := c.store.UpdateActionState(ctx, lease, "assess", "confirmed", strings.Join(f.Evidence, ","), fRaw); err != nil {
				return attemptPendingVerify, err
			}
			findings = f
		}
	}
	if findings.Reason == "" && res.Reason != "" {
		findings.Reason = res.Reason
	}

	limit, err := strconv.ParseInt(cell.Spec.Binding.MaxNanoUSD, 10, 64)
	if err != nil {
		return attemptPendingVerify, err
	}
	dec, err := core.DecideAttempt(core.Facts{
		Trial:    lease.TrialID,
		Attempt:  lease.Token,
		Task:     cell.TaskID,
		System:   cell.SubjectID,
		Rule:     cell.AssessmentID,
		Signal:   res.Signal,
		Duration: res.Duration,
		Charges:  charges,
		Findings: findings,
	}, core.Policy{Limit: limit, Timeout: cell.Spec.Binding.TimeoutMS})
	if err != nil {
		return attemptPendingVerify, err
	}

	artifacts := make(map[string][]byte, len(res.Artifacts))
	for k, v := range res.Artifacts {
		artifacts[k] = slices.Clone(v)
	}
	if len(artifacts) == 0 && dec.Status != "SUCCESS" {
		msg := dec.Reason
		if msg == "" {
			msg = dec.Status
		}
		artifacts["attempt.log"] = []byte(msg)
	}

	if err := c.store.Finalize(ctx, lease, store.Finalization{Decision: dec, Artifacts: artifacts}); err != nil {
		return attemptPendingVerify, err
	}
	return attemptDone, nil
}

func firstErrReason(errs ...error) string {
	for _, err := range errs {
		if err != nil {
			return err.Error()
		}
	}
	return "pending verification"
}
