package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"dfs-eval/internal/core"
)

var (
	ErrRunBudgetExhausted = errors.New("run budget exhausted")
	ErrAccountBusy        = errors.New("account capacity busy")
	ErrAccountFrozen      = errors.New("account has unreclaimed frozen reservation")
	ErrBackendBusy        = errors.New("backend capacity busy")
	ErrChargeConflicted   = errors.New("conflicting charge observation")
)

type ClaimConstraints struct {
	Account      string
	AccountLimit int // <= 0 inherits run_policies.account_limit
	BackendLimit int // <= 0 disables per-run backend cap check (compatibility for 3-arg ClaimAttempt)
}

type RunPolicy struct {
	MaxTotalNanoUSD *int64
	MaxInfraRetries int
	Jobs            int
	AccountLimit    int
}

type TrialSnapshot struct {
	ID      string
	CellID  string
	Repeat  int
	State   string
	Reason  string
	Cell    core.FrozenCell
	Attempt *AttemptSnapshot
}

type ActionSnapshot struct {
	ActionID    string
	Kind        string
	State       string
	ExternalRef string
	Payload     []byte
}

type ChargeRecord struct {
	AttemptToken   string
	LocalRequestID string
	UpstreamID     string
	Source         string
	Cost           *int64
	State          string
	Raw            []byte
}

type AttemptSnapshot struct {
	RunID    core.RunID
	TrialID  string
	Token    string
	Number   int64
	Epoch    int64
	State    string
	Cost     *int64
	Duration *int64
	Reason   string
	Account  string
	Reserved int64
	ResState string
	Cell     core.FrozenCell
	Actions  []ActionSnapshot
	Charges  []ChargeRecord
}

type RunRecord struct {
	ID     core.RunID
	Plan   core.Plan
	Policy RunPolicy
	Status string
	Trials []TrialSnapshot
}

type RunProgress struct {
	RunID                core.RunID      `json:"run_id"`
	PlanID               string          `json:"plan_id"`
	Status               string          `json:"status"`
	Planned              int             `json:"planned"`
	Ready                int             `json:"ready"`
	Active               int             `json:"active"`
	PendingVerify        int             `json:"pending_verify"`
	Cancelled            int             `json:"cancelled"`
	Done                 int             `json:"done"`
	Valid                int             `json:"valid"`
	InfraErrors          int             `json:"infra_errors"`
	ReservedNanoUSD      int64           `json:"reserved_nano_usd"`
	SettledNanoUSD       int64           `json:"settled_nano_usd"`
	UnknownCost          int             `json:"unknown_cost"`
	QuarantinedConflicts int             `json:"quarantined_conflicts"`
	ExecutedThisRun      int             `json:"executed_this_run"`
	ExcludedReasons       []string           `json:"excluded_reasons,omitempty"`
	Decisions             []core.Decision    `json:"decisions,omitempty"`
	Jobs                  int                `json:"jobs,omitempty"`
	DispatchOrder         []string           `json:"dispatch_order,omitempty"`
	WaitReasons           map[string]int     `json:"wait_reasons,omitempty"`
	WallClockMS           int64              `json:"wall_clock_ms,omitempty"`
	MaxConcurrentObserved int                `json:"max_concurrent_observed,omitempty"`
	SuccessCount          int                `json:"success_count,omitempty"`
	EvidenceCount         int                `json:"evidence_count,omitempty"`
	EvidenceCoverage      *float64           `json:"evidence_coverage,omitempty"`
	SuccessRate           *float64           `json:"success_rate,omitempty"`
	SystemRates           map[string]float64 `json:"system_rates,omitempty"`
}

func recordEvent(ctx context.Context, tx *sql.Tx, runID core.RunID, trialID, attemptToken, kind string, payload []byte) error {
	if payload == nil {
		payload = []byte("{}")
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO events(run,trial,attempt,kind,payload) VALUES(?,?,?,?,?)", string(runID), trialID, attemptToken, kind, payload)
	return err
}

func (s Store) CreateRunWithPolicy(ctx context.Context, p core.Plan, id core.RunID, policy RunPolicy) (core.Run, error) {
	if policy.Jobs <= 0 {
		policy.Jobs = 1
	}
	if policy.AccountLimit <= 0 {
		policy.AccountLimit = 1
	}
	if policy.MaxInfraRetries < 0 {
		return core.Run{}, errors.New("negative max_infra_retries")
	}
	if policy.MaxTotalNanoUSD != nil && *policy.MaxTotalNanoUSD < 0 {
		return core.Run{}, errors.New("negative max_total_nano_usd")
	}
	r, err := core.NewRun(p, id)
	if err != nil {
		return r, err
	}
	raw, err := json.Marshal(p.Definition)
	if err != nil {
		return r, err
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO plans VALUES(?,?) ON CONFLICT(id) DO NOTHING", p.ID, raw); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO runs VALUES(?,?)", string(id), p.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO run_policies(run,max_total_nano_usd,max_infra_retries,jobs,account_limit,status) VALUES(?,?,?,?,?,'active')",
			string(id), policy.MaxTotalNanoUSD, policy.MaxInfraRetries, policy.Jobs, policy.AccountLimit); err != nil {
			return err
		}
		for _, t := range r.Trials {
			if _, err := tx.ExecContext(ctx, "INSERT INTO trials(id,run,cell,repeat,state) VALUES(?,?,?,?,'ready')", t.ID, string(id), t.CellID, t.Repeat); err != nil {
				return err
			}
		}
		ev, _ := json.Marshal(map[string]any{"plan": p.ID, "trials": len(r.Trials)})
		return recordEvent(ctx, tx, id, "", "", "run_created", ev)
	})
	return r, err
}

func (s Store) LoadRun(ctx context.Context, id core.RunID) (RunRecord, error) {
	var rec RunRecord
	rec.ID = id
	var rawPlan []byte
	var planID string
	err := s.db.QueryRowContext(ctx, `SELECT r.plan, p.definition, rp.max_total_nano_usd, rp.max_infra_retries, rp.jobs, rp.account_limit, rp.status
 FROM runs r JOIN plans p ON r.plan=p.id JOIN run_policies rp ON rp.run=r.id WHERE r.id=?`, string(id)).
		Scan(&planID, &rawPlan, &rec.Policy.MaxTotalNanoUSD, &rec.Policy.MaxInfraRetries, &rec.Policy.Jobs, &rec.Policy.AccountLimit, &rec.Status)
	if err != nil {
		return rec, err
	}
	plan, err := core.Parse(rawPlan)
	if err != nil {
		return rec, err
	}
	if plan.ID != planID {
		return rec, errors.New("corrupt plan identity")
	}
	rec.Plan = plan
	cells := make(map[string]core.FrozenCell, len(plan.Cells))
	for _, c := range plan.Cells {
		cells[c.ID] = c
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id, cell, repeat, state, reason FROM trials WHERE run=? ORDER BY rowid`, string(id))
	if err != nil {
		return rec, err
	}
	for rows.Next() {
		var ts TrialSnapshot
		if err := rows.Scan(&ts.ID, &ts.CellID, &ts.Repeat, &ts.State, &ts.Reason); err != nil {
			_ = rows.Close()
			return rec, err
		}
		c, ok := cells[ts.CellID]
		if !ok {
			_ = rows.Close()
			return rec, errors.New("trial references unknown cell")
		}
		ts.Cell = c
		rec.Trials = append(rec.Trials, ts)
	}
	rowsErr := rows.Err()
	if err := errors.Join(rowsErr, rows.Close()); err != nil {
		return rec, err
	}
	for i := range rec.Trials {
		ts := &rec.Trials[i]
		snap, found, err := s.loadLatestAttempt(ctx, id, ts.ID, ts.Cell)
		if err != nil {
			return rec, err
		}
		if found {
			ts.Attempt = &snap
		}
	}
	return rec, nil
}

func (s Store) loadLatestAttempt(ctx context.Context, runID core.RunID, trialID string, cell core.FrozenCell) (AttemptSnapshot, bool, error) {
	var a AttemptSnapshot
	a.RunID = runID
	a.TrialID = trialID
	a.Cell = cell
	err := s.db.QueryRowContext(ctx, `SELECT a.token, a.number, a.epoch, a.state, a.cost, a.duration, a.reason,
 coalesce(res.account,''), coalesce(res.amount,0), coalesce(res.state,'')
 FROM attempts a LEFT JOIN reservations res ON res.token=a.token
 WHERE a.trial=? ORDER BY a.number DESC LIMIT 1`, trialID).
		Scan(&a.Token, &a.Number, &a.Epoch, &a.State, &a.Cost, &a.Duration, &a.Reason, &a.Account, &a.Reserved, &a.ResState)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	actRows, err := s.db.QueryContext(ctx, `SELECT action_id, kind, state, external_ref, payload FROM actions WHERE attempt=? ORDER BY id`, a.Token)
	if err != nil {
		return a, false, err
	}
	for actRows.Next() {
		var act ActionSnapshot
		if err := actRows.Scan(&act.ActionID, &act.Kind, &act.State, &act.ExternalRef, &act.Payload); err != nil {
			_ = actRows.Close()
			return a, false, err
		}
		a.Actions = append(a.Actions, act)
	}
	if err := errors.Join(actRows.Err(), actRows.Close()); err != nil {
		return a, false, err
	}
	chgRows, err := s.db.QueryContext(ctx, `SELECT attempt, local_request_id, upstream_id, source, cost, state, raw FROM charges WHERE attempt=? ORDER BY local_request_id`, a.Token)
	if err != nil {
		return a, false, err
	}
	for chgRows.Next() {
		var c ChargeRecord
		if err := chgRows.Scan(&c.AttemptToken, &c.LocalRequestID, &c.UpstreamID, &c.Source, &c.Cost, &c.State, &c.Raw); err != nil {
			_ = chgRows.Close()
			return a, false, err
		}
		a.Charges = append(a.Charges, c)
	}
	return a, true, errors.Join(chgRows.Err(), chgRows.Close())
}

func (s Store) ClaimAttempt(ctx context.Context, req ClaimRequest, account string) (Lease, error) {
	return s.ClaimAttemptWithLimits(ctx, req, ClaimConstraints{Account: account})
}

func (s Store) ClaimAttemptWithLimits(ctx context.Context, req ClaimRequest, c ClaimConstraints) (Lease, error) {
	account := c.Account
	if account == "" {
		account = "default"
	}
	l := Lease{ClaimRequest: req, Epoch: s.epoch, Token: newToken()}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var rawPlan []byte
		var cellID, runStatus string
		var trialRepeat int
		var maxTotal *int64
		var accountLimit int
		err := tx.QueryRowContext(ctx, `SELECT p.definition, t.cell, t.repeat, rp.max_total_nano_usd, rp.account_limit, rp.status
 FROM trials t JOIN runs r ON t.run=r.id JOIN plans p ON r.plan=p.id JOIN run_policies rp ON rp.run=r.id
 WHERE t.id=? AND r.id=?`, req.TrialID, string(req.RunID)).
			Scan(&rawPlan, &cellID, &trialRepeat, &maxTotal, &accountLimit, &runStatus)
		if err != nil {
			return err
		}
		if runStatus != "active" {
			return errors.New("run is not active")
		}
		plan, err := core.Parse(rawPlan)
		if err != nil {
			return err
		}
		var amount int64 = -1
		for _, cell := range plan.Cells {
			if cell.ID == cellID {
				n, pErr := strconv.ParseInt(cell.Spec.Binding.MaxNanoUSD, 10, 64)
				if pErr != nil {
					return pErr
				}
				amount = n
				break
			}
		}
		if amount < 0 {
			return errors.New("unknown cell budget")
		}

		if c.BackendLimit > 0 {
			var globalHeld int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM reservations WHERE run=? AND state='held'`, string(req.RunID)).Scan(&globalHeld); err != nil {
				return err
			}
			if globalHeld >= c.BackendLimit {
				return ErrBackendBusy
			}
		}

		if c.AccountLimit > 0 {
			accountLimit = c.AccountLimit
		}
		if accountLimit <= 0 {
			accountLimit = 1
		}
		// Check account slot / frozen unreclaimed resource atomically.
		var frozenCount, activeCount int
		if err := tx.QueryRowContext(ctx, `SELECT
 coalesce(sum(CASE WHEN state='frozen' THEN 1 ELSE 0 END),0),
 coalesce(sum(CASE WHEN state IN ('held','frozen') THEN 1 ELSE 0 END),0)
 FROM reservations WHERE run=? AND account=?`, string(req.RunID), account).Scan(&frozenCount, &activeCount); err != nil {
			return err
		}
		if frozenCount > 0 {
			return ErrAccountFrozen
		}
		if activeCount >= accountLimit {
			return ErrAccountBusy
		}

		// Check total run budget: settled attempts + active/frozen reservations + requested amount.
		if maxTotal != nil {
			var settled, reserved int64
			if err := tx.QueryRowContext(ctx, `SELECT
 coalesce((SELECT sum(coalesce(a.cost,0)) FROM attempts a JOIN trials t ON a.trial=t.id WHERE t.run=? AND a.state IN ('done','cancelled')),0)
 + coalesce((SELECT sum(d.cost) FROM decisions d JOIN trials t ON d.trial=t.id JOIN attempts a ON a.token=d.token WHERE t.run=? AND a.cost IS NULL AND d.cost IS NOT NULL),0),
 coalesce((SELECT sum(amount) FROM reservations WHERE run=? AND state IN ('held','frozen')),0)`, string(req.RunID), string(req.RunID), string(req.RunID)).Scan(&settled, &reserved); err != nil {
				return err
			}
			if settled > math.MaxInt64-reserved || settled+reserved > math.MaxInt64-amount || settled+reserved+amount > *maxTotal {
				return ErrRunBudgetExhausted
			}
		}

		if err := change(ctx, tx, "UPDATE trials SET state='active', reason='' WHERE id=? AND run=? AND state='ready' AND (SELECT epoch FROM meta)=?", req.TrialID, string(req.RunID), s.epoch); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO attempts(token,trial,number,epoch,state)
 SELECT ?,?,coalesce(max(number),0)+1,?,'claimed' FROM attempts WHERE trial=? RETURNING number`, l.Token, l.TrialID, l.Epoch, l.TrialID).Scan(&l.Number); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO reservations(token,run,account,amount,state) VALUES(?,?,?,?,'held')", l.Token, string(req.RunID), account, amount); err != nil {
			return err
		}
		ev, _ := json.Marshal(map[string]any{"account": account, "amount": amount, "number": l.Number, "cell": cellID, "repeat": trialRepeat})
		return recordEvent(ctx, tx, req.RunID, req.TrialID, l.Token, "trial_claimed", ev)
	})
	if err != nil {
		return Lease{}, err
	}
	return l, nil
}

func (s Store) AdoptAttempt(ctx context.Context, runID core.RunID, trialID, token string) (Lease, error) {
	var l Lease
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var num int64
		var state string
		err := tx.QueryRowContext(ctx, `SELECT a.number, a.state FROM attempts a JOIN trials t ON t.id=a.trial
 WHERE a.token=? AND a.trial=? AND t.run=? AND a.epoch<=? AND (SELECT epoch FROM meta)=? AND a.state IN ('claimed','running','pending_verify')`,
			token, trialID, string(runID), s.epoch, s.epoch).Scan(&num, &state)
		if err != nil {
			return err
		}
		if err := change(ctx, tx, "UPDATE attempts SET epoch=? WHERE token=? AND trial=? AND state=?", s.epoch, token, trialID, state); err != nil {
			return err
		}
		l = Lease{ClaimRequest: ClaimRequest{RunID: runID, TrialID: trialID}, Epoch: s.epoch, Number: num, Token: token}
		return recordEvent(ctx, tx, runID, trialID, token, "attempt_adopted", nil)
	})
	return l, err
}

func (s Store) RecordActionIntent(ctx context.Context, l Lease, actionID, kind, externalRef string, payload []byte) error {
	if l.Epoch != s.epoch || l.Token == "" || actionID == "" {
		return errors.New("stale lease or empty action_id")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT a.state FROM attempts a JOIN trials t ON t.id=a.trial
 WHERE a.token=? AND a.trial=? AND t.run=? AND a.epoch=? AND (SELECT epoch FROM meta)=?`,
			l.Token, l.TrialID, string(l.RunID), l.Epoch, s.epoch).Scan(&state); err != nil {
			return err
		}
		if state != "claimed" && state != "running" && state != "pending_verify" {
			return errors.New("attempt not active for action intent")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO actions(attempt,action_id,kind,state,external_ref,payload) VALUES(?,?,?,'intended',?,?)",
			l.Token, actionID, kind, externalRef, payload); err != nil {
			return err
		}
		if kind == "execute" && state == "claimed" {
			if err := change(ctx, tx, "UPDATE attempts SET state='running' WHERE token=? AND state='claimed'", l.Token); err != nil {
				return err
			}
		}
		ev, _ := json.Marshal(map[string]any{"action_id": actionID, "kind": kind})
		return recordEvent(ctx, tx, l.RunID, l.TrialID, l.Token, "action_intended", ev)
	})
}

func (s Store) UpdateActionState(ctx context.Context, l Lease, actionID, newState, externalRef string, payload []byte) error {
	if l.Epoch != s.epoch || l.Token == "" || actionID == "" {
		return errors.New("stale lease or empty action_id")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT a.state FROM attempts a JOIN trials t ON t.id=a.trial
 WHERE a.token=? AND a.trial=? AND t.run=? AND a.epoch=? AND (SELECT epoch FROM meta)=?`,
			l.Token, l.TrialID, string(l.RunID), l.Epoch, s.epoch).Scan(&state); err != nil {
			return err
		}
		if state != "claimed" && state != "running" && state != "pending_verify" {
			return errors.New("attempt not active for action update")
		}
		if err := change(ctx, tx, `UPDATE actions SET state=?, external_ref=CASE WHEN ?!='' THEN ? ELSE external_ref END,
 payload=CASE WHEN ? IS NOT NULL THEN ? ELSE payload END WHERE attempt=? AND action_id=?`,
			newState, externalRef, externalRef, payload, payload, l.Token, actionID); err != nil {
			return err
		}
		ev, _ := json.Marshal(map[string]any{"action_id": actionID, "state": newState})
		return recordEvent(ctx, tx, l.RunID, l.TrialID, l.Token, "action_"+newState, ev)
	})
}

func (s Store) RecordChargeIntent(ctx context.Context, l Lease, localReqID, source string) error {
	if l.Epoch != s.epoch || l.Token == "" || localReqID == "" {
		return errors.New("stale lease or empty request_id")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT a.state FROM attempts a JOIN trials t ON t.id=a.trial
 WHERE a.token=? AND a.trial=? AND t.run=? AND a.epoch=? AND (SELECT epoch FROM meta)=?`,
			l.Token, l.TrialID, string(l.RunID), l.Epoch, s.epoch).Scan(&state); err != nil {
			return err
		}
		if state != "claimed" && state != "running" && state != "pending_verify" {
			return errors.New("attempt not active for charge intent")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO charges(attempt,local_request_id,source,state) VALUES(?,?,?,'intended')",
			l.Token, localReqID, source); err != nil {
			return err
		}
		return nil
	})
}

func (s Store) ReconcileCharge(ctx context.Context, c ChargeRecord) error {
	if c.AttemptToken == "" || c.LocalRequestID == "" {
		return errors.New("missing attempt token or local_request_id")
	}
	if c.Cost != nil && *c.Cost < 0 {
		return errors.New("negative charge cost")
	}
	var conflicted bool
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var runID, trialID, attemptState string
		if err := tx.QueryRowContext(ctx, `SELECT t.run, t.id, a.state FROM attempts a JOIN trials t ON t.id=a.trial WHERE a.token=?`, c.AttemptToken).
			Scan(&runID, &trialID, &attemptState); err != nil {
			return err
		}
		var existingCost *int64
		var existingUp, existingState string
		err := tx.QueryRowContext(ctx, "SELECT cost, upstream_id, state FROM charges WHERE attempt=? AND local_request_id=?", c.AttemptToken, c.LocalRequestID).
			Scan(&existingCost, &existingUp, &existingState)
		if errors.Is(err, sql.ErrNoRows) {
			st := "settled"
			if c.Cost == nil {
				st = "unknown"
			}
			_, insErr := tx.ExecContext(ctx, "INSERT INTO charges(attempt,local_request_id,upstream_id,source,cost,state,raw) VALUES(?,?,?,?,?,?,?)",
				c.AttemptToken, c.LocalRequestID, c.UpstreamID, c.Source, c.Cost, st, c.Raw)
			return insErr
		}
		if err != nil {
			return err
		}
		if existingState == "conflicted" {
			conflicted = true
			return nil
		}
		if existingState == "intended" || existingState == "unknown" {
			if c.Cost == nil {
				_, uErr := tx.ExecContext(ctx, `UPDATE charges SET state='unknown', upstream_id=CASE WHEN ?!='' THEN ? ELSE upstream_id END,
 source=CASE WHEN ?!='' THEN ? ELSE source END, raw=coalesce(?,raw) WHERE attempt=? AND local_request_id=?`,
					c.UpstreamID, c.UpstreamID, c.Source, c.Source, c.Raw, c.AttemptToken, c.LocalRequestID)
				return uErr
			}
			return change(ctx, tx, `UPDATE charges SET state='settled', cost=?, upstream_id=CASE WHEN ?!='' THEN ? ELSE upstream_id END,
 source=CASE WHEN ?!='' THEN ? ELSE source END, raw=coalesce(?,raw) WHERE attempt=? AND local_request_id=?`,
				*c.Cost, c.UpstreamID, c.UpstreamID, c.Source, c.Source, c.Raw, c.AttemptToken, c.LocalRequestID)
		}
		// Already settled: identical value/upstream is idempotent; mismatch commits quarantine!
		sameCost := c.Cost != nil && existingCost != nil && *c.Cost == *existingCost
		sameUp := c.UpstreamID == "" || existingUp == "" || c.UpstreamID == existingUp
		if sameCost && sameUp {
			return nil
		}
		if err := change(ctx, tx, "UPDATE charges SET state='conflicted' WHERE attempt=? AND local_request_id=?", c.AttemptToken, c.LocalRequestID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO charge_conflicts(attempt,local_request_id,existing_cost,incoming_cost,existing_upstream,incoming_upstream,payload) VALUES(?,?,?,?,?,?,?)`,
			c.AttemptToken, c.LocalRequestID, existingCost, c.Cost, existingUp, c.UpstreamID, c.Raw); err != nil {
			return err
		}
		if attemptState == "claimed" || attemptState == "running" || attemptState == "pending_verify" {
			if _, err := tx.ExecContext(ctx, "UPDATE attempts SET state='pending_verify', reason='conflicting charge' WHERE token=?", c.AttemptToken); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE reservations SET state='frozen' WHERE token=? AND state IN ('held','frozen')", c.AttemptToken); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE trials SET state='pending_verify', reason='conflicting charge' WHERE id=? AND state IN ('active','pending_verify')", trialID); err != nil {
				return err
			}
		}
		ev, _ := json.Marshal(map[string]any{"request_id": c.LocalRequestID, "existing_cost": existingCost, "incoming_cost": c.Cost})
		if err := recordEvent(ctx, tx, core.RunID(runID), trialID, c.AttemptToken, "charge_conflicted", ev); err != nil {
			return err
		}
		conflicted = true
		return nil
	})
	if err != nil {
		return err
	}
	if conflicted {
		return ErrChargeConflicted
	}
	return nil
}

func (s Store) AbortUnstartedAttempt(ctx context.Context, runID core.RunID, trialID, token, reason string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var actCount, chgCount int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM actions WHERE attempt=?", token).Scan(&actCount); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM charges WHERE attempt=?", token).Scan(&chgCount); err != nil {
			return err
		}
		if actCount != 0 || chgCount != 0 {
			return errors.New("cannot abort attempt with recorded external actions or charges")
		}
		if err := change(ctx, tx, "UPDATE attempts SET state='aborted', cost=0, reason=? WHERE token=? AND trial=? AND state='claimed'", reason, token, trialID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE reservations SET state='released' WHERE token=? AND state='held'", token); err != nil {
			return err
		}
		if err := change(ctx, tx, "UPDATE trials SET state='ready', reason=? WHERE id=? AND run=? AND state='active'", reason, trialID, string(runID)); err != nil {
			return err
		}
		return recordEvent(ctx, tx, runID, trialID, token, "attempt_aborted_unstarted", nil)
	})
}

func (s Store) MarkRetryReady(ctx context.Context, l Lease, cost, duration *int64, reason string) error {
	if l.Epoch != s.epoch || l.Token == "" {
		return errors.New("stale lease")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := change(ctx, tx, "UPDATE attempts SET state='done', cost=?, duration=?, reason=? WHERE token=? AND trial=? AND epoch=? AND (SELECT epoch FROM meta)=? AND state IN ('claimed','running','pending_verify')",
			cost, duration, reason, l.Token, l.TrialID, l.Epoch, s.epoch); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE reservations SET state='settled' WHERE token=? AND state IN ('held','frozen')", l.Token); err != nil {
			return err
		}
		if err := change(ctx, tx, "UPDATE trials SET state='ready', reason=? WHERE id=? AND run=? AND state IN ('active','pending_verify')", reason, l.TrialID, string(l.RunID)); err != nil {
			return err
		}
		ev, _ := json.Marshal(map[string]any{"cost": cost, "reason": reason})
		return recordEvent(ctx, tx, l.RunID, l.TrialID, l.Token, "attempt_retry_ready", ev)
	})
}

func (s Store) MarkAttemptPendingVerify(ctx context.Context, runID core.RunID, trialID, token, reason string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := change(ctx, tx, "UPDATE attempts SET state='pending_verify', reason=? WHERE token=? AND trial=? AND state IN ('claimed','running','pending_verify')", reason, token, trialID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE reservations SET state='frozen' WHERE token=? AND state IN ('held','frozen')", token); err != nil {
			return err
		}
		if err := change(ctx, tx, "UPDATE trials SET state='pending_verify', reason=? WHERE id=? AND run=? AND state IN ('active','pending_verify')", reason, trialID, string(runID)); err != nil {
			return err
		}
		ev, _ := json.Marshal(map[string]any{"reason": reason})
		return recordEvent(ctx, tx, runID, trialID, token, "trial_pending_verify", ev)
	})
}

func (s Store) MarkTrialCancelled(ctx context.Context, l Lease, cost, duration *int64, reason string) error {
	if l.Epoch != s.epoch || l.Token == "" {
		return errors.New("stale lease")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := change(ctx, tx, "UPDATE attempts SET state='cancelled', cost=?, duration=?, reason=? WHERE token=? AND trial=? AND epoch=? AND (SELECT epoch FROM meta)=? AND state IN ('claimed','running','pending_verify')",
			cost, duration, reason, l.Token, l.TrialID, l.Epoch, s.epoch); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE reservations SET state='settled' WHERE token=? AND state IN ('held','frozen')", l.Token); err != nil {
			return err
		}
		if err := change(ctx, tx, "UPDATE trials SET state='cancelled', reason=? WHERE id=? AND run=? AND state IN ('active','pending_verify')", reason, l.TrialID, string(l.RunID)); err != nil {
			return err
		}
		ev, _ := json.Marshal(map[string]any{"cost": cost, "reason": reason})
		return recordEvent(ctx, tx, l.RunID, l.TrialID, l.Token, "trial_cancelled", ev)
	})
}

func (s Store) CancelRun(ctx context.Context, id core.RunID, reason string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var prevStatus string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM run_policies WHERE run=?", string(id)).Scan(&prevStatus); err != nil {
			return err
		}
		if prevStatus != "active" && prevStatus != "cancelled" {
			return errors.New("unexpected row count")
		}
		if prevStatus == "active" {
			if err := change(ctx, tx, "UPDATE run_policies SET status='cancelled' WHERE run=? AND status='active'", string(id)); err != nil {
				return err
			}
		}
		tRes, err := tx.ExecContext(ctx, "UPDATE trials SET state='cancelled', reason=? WHERE run=? AND state='ready'", reason, string(id))
		if err != nil {
			return err
		}
		tChanged, _ := tRes.RowsAffected()
		if prevStatus == "active" || tChanged > 0 {
			ev, _ := json.Marshal(map[string]any{"reason": reason})
			return recordEvent(ctx, tx, id, "", "", "run_cancelled", ev)
		}
		return nil
	})
}

func (s Store) SetRunDone(ctx context.Context, id core.RunID) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE run_policies SET status='done' WHERE run=? AND status='active'
 AND NOT EXISTS (SELECT 1 FROM trials WHERE run=? AND state!='done')`, string(id), string(id))
		return err
	})
}

func (s Store) RunProgress(ctx context.Context, id core.RunID) (RunProgress, error) {
	p := RunProgress{RunID: id}
	if err := s.db.QueryRowContext(ctx, `SELECT r.plan, rp.jobs, rp.status FROM runs r JOIN run_policies rp ON rp.run=r.id WHERE r.id=?`, string(id)).
		Scan(&p.PlanID, &p.Jobs, &p.Status); err != nil {
		return p, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT state, reason FROM trials WHERE run=? ORDER BY rowid`, string(id))
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var st, reason string
		if err := rows.Scan(&st, &reason); err != nil {
			_ = rows.Close()
			return p, err
		}
		p.Planned++
		switch st {
		case "ready":
			p.Ready++
		case "active":
			p.Active++
		case "pending_verify":
			p.PendingVerify++
			if reason != "" {
				p.ExcludedReasons = append(p.ExcludedReasons, "pending_verify: "+reason)
			}
		case "cancelled":
			p.Cancelled++
			if reason != "" {
				p.ExcludedReasons = append(p.ExcludedReasons, "cancelled: "+reason)
			}
		case "done":
			p.Done++
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return p, err
	}

	if err := s.db.QueryRowContext(ctx, `SELECT
 coalesce((SELECT sum(amount) FROM reservations WHERE run=? AND state IN ('held','frozen')),0),
 coalesce((SELECT sum(coalesce(a.cost,0)) FROM attempts a JOIN trials t ON a.trial=t.id WHERE t.run=? AND a.state IN ('done','cancelled')),0)
 + coalesce((SELECT sum(d.cost) FROM decisions d JOIN trials t ON d.trial=t.id JOIN attempts a ON a.token=d.token WHERE t.run=? AND a.cost IS NULL AND d.cost IS NOT NULL),0),
 (SELECT count(*) FROM charge_conflicts cc JOIN attempts a ON cc.attempt=a.token JOIN trials t ON a.trial=t.id WHERE t.run=?)`,
		string(id), string(id), string(id), string(id)).
		Scan(&p.ReservedNanoUSD, &p.SettledNanoUSD, &p.QuarantinedConflicts); err != nil {
		return p, err
	}

	decRows, err := s.db.QueryContext(ctx, `SELECT c.payload FROM commits c JOIN decisions d ON d.seq=c.seq JOIN trials t ON d.trial=t.id WHERE t.run=? ORDER BY c.seq`, string(id))
	if err != nil {
		return p, err
	}
	for decRows.Next() {
		var raw []byte
		if err := decRows.Scan(&raw); err != nil {
			_ = decRows.Close()
			return p, err
		}
		var ent struct {
			Decision *core.Decision
		}
		if err := json.Unmarshal(raw, &ent); err != nil || ent.Decision == nil {
			_ = decRows.Close()
			return p, fmt.Errorf("corrupt decision commit for run %s", id)
		}
		d := *ent.Decision
		p.Decisions = append(p.Decisions, d)
		if d.Cost == nil {
			p.UnknownCost++
		}
		if len(d.Evidence) > 0 {
			p.EvidenceCount++
		}
		if d.Status == "SUCCESS" {
			p.SuccessCount++
		}
		if d.Status == "INFRA_ERROR" {
			p.InfraErrors++
			if d.Reason != "" {
				p.ExcludedReasons = append(p.ExcludedReasons, "infra_error: "+d.Reason)
			}
		} else {
			p.Valid++
		}
	}
	if err := errors.Join(decRows.Err(), decRows.Close()); err != nil {
		return p, err
	}
	if len(p.Decisions) > 0 {
		cov := float64(p.EvidenceCount) / float64(len(p.Decisions))
		p.EvidenceCoverage = &cov
	}

	dispRows, err := s.db.QueryContext(ctx, `SELECT trial FROM events WHERE run=? AND kind='trial_claimed' ORDER BY id`, string(id))
	if err != nil {
		return p, err
	}
	for dispRows.Next() {
		var trialID string
		if err := dispRows.Scan(&trialID); err != nil {
			_ = dispRows.Close()
			return p, err
		}
		p.DispatchOrder = append(p.DispatchOrder, trialID)
	}
	return p, errors.Join(dispRows.Err(), dispRows.Close())
}

func (s Store) AttemptCharges(ctx context.Context, token string) ([]ChargeRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT attempt, local_request_id, upstream_id, source, cost, state, raw FROM charges WHERE attempt=? ORDER BY local_request_id`, token)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChargeRecord
	for rows.Next() {
		var c ChargeRecord
		if err := rows.Scan(&c.AttemptToken, &c.LocalRequestID, &c.UpstreamID, &c.Source, &c.Cost, &c.State, &c.Raw); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s Store) AttemptAction(ctx context.Context, token, actionID string) (ActionSnapshot, bool, error) {
	var a ActionSnapshot
	err := s.db.QueryRowContext(ctx, `SELECT action_id, kind, state, external_ref, payload FROM actions WHERE attempt=? AND action_id=?`, token, actionID).
		Scan(&a.ActionID, &a.Kind, &a.State, &a.ExternalRef, &a.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}
