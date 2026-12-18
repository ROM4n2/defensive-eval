package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"

	"dfs-eval/internal/core"
)

type ClaimRequest struct {
	RunID   core.RunID
	TrialID string
}
type Lease struct {
	ClaimRequest
	Epoch, Number int64
	Token         string
}
type Finalization struct {
	Decision  core.Decision
	Artifacts map[string][]byte
}

func (s Store) CreateRun(ctx context.Context, p core.Plan, id core.RunID) (core.Run, error) {
	return s.CreateRunWithPolicy(ctx, p, id, RunPolicy{Jobs: 1, AccountLimit: 1})
}
func change(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("stale or conflicting state transition")
	}
	return nil
}
func (s Store) Claim(ctx context.Context, req ClaimRequest) (Lease, error) {
	return s.ClaimAttempt(ctx, req, "default")
}
func (s Store) Finalize(ctx context.Context, l Lease, b Finalization) error {
	d := b.Decision
	if l.Epoch != s.epoch || l.TrialID != d.Trial || l.Token != d.Attempt || l.Token == "" {
		return errors.New("stale lease or mismatched decision")
	}
	if err := s.bind(ctx, l, &d); err != nil {
		return err
	}
	switch d.Status {
	case "SUCCESS":
		if !d.AcceptancePassed || !d.Delivery || d.Cost == nil || len(d.Evidence) == 0 {
			return errors.New("incomplete success")
		}
	case "INFRA_ERROR", "TASK_FAILED", "BUDGET_EXCEEDED", "GATE_BLOCKED", "HUMAN_REQUIRED":
		if d.Delivery {
			return errors.New("non-success claims delivery")
		}
	default:
		return errors.New("unknown terminal")
	}
	for _, name := range d.Evidence {
		if len(b.Artifacts[name]) == 0 {
			return errors.New("missing evidence")
		}
	}
	e, err := s.prepare(ctx, l.TrialID, b.Artifacts)
	if err != nil {
		return err
	}
	e.Decision = &d
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var runID, state string
		if err := tx.QueryRowContext(ctx, `SELECT t.run, a.state FROM attempts a JOIN trials t ON t.id=a.trial
 WHERE a.trial=? AND t.run=? AND a.token=? AND a.number=? AND a.epoch=? AND a.epoch=(SELECT epoch FROM meta)`, l.TrialID, l.RunID, l.Token, l.Number, l.Epoch).Scan(&runID, &state); err != nil {
			return err
		}
		seq, created, err := appendEntry(ctx, tx, "terminal", e)
		if err != nil {
			return err
		}
		if !created && state == "done" {
			return nil
		}
		if !created || (state != "claimed" && state != "running" && state != "pending_verify") {
			return errors.New("attempt not active")
		}
		if err := change(ctx, tx, "UPDATE attempts SET state='done', cost=coalesce(cost,?), duration=coalesce(duration,?), reason=? WHERE token=? AND state IN ('claimed','running','pending_verify')", d.Cost, d.Duration, d.Reason, l.Token); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE reservations SET state='settled' WHERE token=? AND state IN ('held','frozen')", l.Token); err != nil {
			return err
		}
		if err := change(ctx, tx, "UPDATE trials SET state='done', reason=? WHERE id=? AND state IN ('active','pending_verify')", d.Reason, l.TrialID); err != nil {
			return err
		}
		if err := change(ctx, tx, "INSERT INTO decisions VALUES(?,?,?,?)", l.TrialID, l.Token, seq, d.Cost); err != nil {
			return err
		}
		evPayload, _ := json.Marshal(map[string]any{"status": d.Status, "seq": seq, "cost": d.Cost})
		return recordEvent(ctx, tx, core.RunID(runID), l.TrialID, l.Token, "trial_finalized", evPayload)
	})
}

func newToken() string { return rand.Text() }

// Bind the decision to the compiled cell, not to labels supplied by the
// producer. Compilation and blob publication stay outside the writer transaction.
func (s Store) bind(ctx context.Context, l Lease, d *core.Decision) error {
	var raw []byte
	var cellID, planID string
	if err := s.db.QueryRowContext(ctx, `SELECT p.definition,p.id,t.cell FROM trials t
 JOIN runs r ON t.run=r.id JOIN plans p ON r.plan=p.id JOIN attempts a ON a.trial=t.id
 WHERE t.id=? AND r.id=? AND a.token=? AND a.number=? AND a.epoch=?`, l.TrialID, l.RunID, l.Token, l.Number, l.Epoch).Scan(&raw, &planID, &cellID); err != nil {
		return err
	}
	p, err := core.Parse(raw)
	if err != nil {
		return err
	}
	if p.ID != planID {
		return errors.New("corrupt plan identity")
	}
	for _, c := range p.Cells {
		if c.ID != cellID {
			continue
		}
		if (d.Task != "" && d.Task != c.TaskID) || (d.System != "" && d.System != c.SubjectID) || (d.Rule != "" && d.Rule != c.AssessmentID) {
			return errors.New("decision does not match frozen cell")
		}
		if d.Status == "SUCCESS" {
			limit, err := strconv.ParseInt(c.Spec.Binding.MaxNanoUSD, 10, 64)
			if err != nil {
				return err
			}
			if d.Task == "" || d.System == "" || d.Rule == "" || d.Duration == nil || d.Cost == nil || *d.Cost > limit || *d.Duration > c.Spec.Binding.TimeoutMS {
				return errors.New("incomplete or over-budget success")
			}
		}
		if d.Duration != nil && *d.Duration < 0 || d.Cost != nil && *d.Cost < 0 {
			return errors.New("negative usage")
		}
		d.Task, d.System, d.Rule = c.TaskID, c.SubjectID, c.AssessmentID
		return nil
	}
	return errors.New("unknown plan cell")
}
