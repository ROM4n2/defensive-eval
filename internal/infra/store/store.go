package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	appID         = 1145459526
	schemaVersion = 2
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS blobs (
	digest TEXT PRIMARY KEY,
	size   INTEGER NOT NULL CHECK(size >= 0)
) STRICT;

CREATE TABLE IF NOT EXISTS runs (
	id                 TEXT PRIMARY KEY,
	name               TEXT NOT NULL,
	config_digest      TEXT NOT NULL DEFAULT '',
	config_yaml        BLOB,
	max_total_nano_usd INTEGER CHECK(max_total_nano_usd IS NULL OR max_total_nano_usd >= 0),
	status             TEXT NOT NULL DEFAULT 'running',
	created_at         TEXT NOT NULL,
	updated_at         TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS trials (
	run_id                 TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
	task_id                TEXT NOT NULL,
	variant                TEXT NOT NULL,
	repeat                 INTEGER NOT NULL CHECK(repeat >= 1),
	status                 TEXT NOT NULL,
	failure_reason         TEXT NOT NULL DEFAULT '',
	duration_ms            INTEGER NOT NULL DEFAULT 0 CHECK(duration_ms >= 0),
	cost_nano_usd          INTEGER CHECK(cost_nano_usd IS NULL OR cost_nano_usd >= 0),
	cost_unknown           INTEGER NOT NULL DEFAULT 0 CHECK(cost_unknown IN (0, 1)),
	patch_digest           TEXT NOT NULL DEFAULT '',
	verifier_output_digest TEXT NOT NULL DEFAULT '',
	env_audit_json         TEXT NOT NULL DEFAULT '',
	agent_container        TEXT NOT NULL DEFAULT '',
	verifier_container     TEXT NOT NULL DEFAULT '',
	finished_at            TEXT NOT NULL,
	contract_version       INTEGER NOT NULL DEFAULT 0,
	task_digest            TEXT NOT NULL DEFAULT '',
	functional_status      TEXT NOT NULL DEFAULT '',
	integrity_status       TEXT NOT NULL DEFAULT '',
	regression_json        TEXT NOT NULL DEFAULT '',
	verdict_digest         TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, task_id, variant, repeat)
) STRICT;

CREATE TABLE IF NOT EXISTS charges (
	run_id             TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
	task_id            TEXT NOT NULL,
	variant            TEXT NOT NULL,
	repeat             INTEGER NOT NULL CHECK(repeat >= 1),
	local_request_id   TEXT NOT NULL,
	protocol           TEXT NOT NULL DEFAULT '',
	upstream_id        TEXT NOT NULL DEFAULT '',
	requested_model    TEXT NOT NULL DEFAULT '',
	served_model       TEXT NOT NULL DEFAULT '',
	input_tokens       INTEGER NOT NULL DEFAULT 0 CHECK(input_tokens >= 0),
	output_tokens      INTEGER NOT NULL DEFAULT 0 CHECK(output_tokens >= 0),
	cache_read_tokens  INTEGER NOT NULL DEFAULT 0 CHECK(cache_read_tokens >= 0),
	cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cache_write_tokens >= 0),
	cost_nano_usd      INTEGER CHECK(cost_nano_usd IS NULL OR cost_nano_usd >= 0),
	status_code        INTEGER NOT NULL DEFAULT 0,
	duration_ms        INTEGER NOT NULL DEFAULT 0 CHECK(duration_ms >= 0),
	error              TEXT NOT NULL DEFAULT '',
	created_at         TEXT NOT NULL,
	PRIMARY KEY (run_id, task_id, variant, repeat, local_request_id)
) STRICT;

CREATE TABLE IF NOT EXISTS rescores (
	id                     INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id                 TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
	task_id                TEXT NOT NULL,
	variant                TEXT NOT NULL,
	repeat                 INTEGER NOT NULL CHECK(repeat >= 1),
	scorer_name            TEXT NOT NULL,
	status                 TEXT NOT NULL,
	failure_reason         TEXT NOT NULL DEFAULT '',
	verifier_output_digest TEXT NOT NULL DEFAULT '',
	duration_ms            INTEGER NOT NULL DEFAULT 0 CHECK(duration_ms >= 0),
	created_at             TEXT NOT NULL,
	patch_digest           TEXT NOT NULL DEFAULT '',
	contract_version       INTEGER NOT NULL DEFAULT 0,
	task_digest            TEXT NOT NULL DEFAULT '',
	functional_status      TEXT NOT NULL DEFAULT '',
	integrity_status       TEXT NOT NULL DEFAULT '',
	regression_json        TEXT NOT NULL DEFAULT '',
	verdict_digest         TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX IF NOT EXISTS idx_rescores_trial ON rescores(run_id, task_id, variant, repeat);
`

var migrateV1ToV2SQL = []string{
	`ALTER TABLE trials ADD COLUMN contract_version INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE trials ADD COLUMN task_digest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE trials ADD COLUMN functional_status TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE trials ADD COLUMN integrity_status TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE trials ADD COLUMN regression_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE trials ADD COLUMN verdict_digest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rescores ADD COLUMN patch_digest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rescores ADD COLUMN contract_version INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE rescores ADD COLUMN task_digest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rescores ADD COLUMN functional_status TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rescores ADD COLUMN integrity_status TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rescores ADD COLUMN regression_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rescores ADD COLUMN verdict_digest TEXT NOT NULL DEFAULT ''`,
}

// Store owns the SQLite WAL ledger and content-addressed blob directory.
type Store struct {
	root      string
	owner     *os.File
	writeDB   *sql.DB
	readDB    *sql.DB
	schemaVer int
}

// Open opens or initializes a read-write store protected by an exclusive writer lock.
func Open(dir string) (*Store, error) {
	return openStore(dir, true)
}

// OpenReadOnly opens an existing store for concurrent inspection without acquiring the writer lock.
func OpenReadOnly(dir string) (*Store, error) {
	return openStore(dir, false)
}

func openStore(dir string, writable bool) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("store directory is required")
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if writable {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{".", "owner.lock", "store.sqlite", "blobs"} {
		info, e := os.Lstat(filepath.Join(root, name))
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, e
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return nil, fmt.Errorf("unsafe symlink or irregular path in store: %s", name)
		}
		if (name == "." || name == "blobs") != info.IsDir() {
			return nil, fmt.Errorf("unexpected file type in store: %s", name)
		}
	}

	s := &Store{root: root}
	if writable {
		lockFile, err := acquireLock(filepath.Join(root, "owner.lock"))
		if err != nil {
			return nil, err
		}
		s.owner = lockFile
	}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()

	dbPath := filepath.Join(root, "store.sqlite")
	if writable {
		if err = os.MkdirAll(filepath.Join(root, "blobs"), 0o700); err != nil {
			return nil, err
		}
		wDSN := sqliteURI(dbPath, true)
		s.writeDB, err = sql.Open("sqlite", wDSN)
		if err != nil {
			return nil, err
		}
		s.writeDB.SetMaxOpenConns(1)
		if err = initOrVerifySchema(s.writeDB); err != nil {
			return nil, err
		}
		s.schemaVer = schemaVersion
	} else {
		if _, statErr := os.Stat(dbPath); statErr != nil {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, dbPath)
		}
	}

	rDSN := sqliteURI(dbPath, false)
	s.readDB, err = sql.Open("sqlite", rDSN)
	if err != nil {
		return nil, err
	}
	s.readDB.SetMaxOpenConns(4)
	if err = s.readDB.Ping(); err != nil {
		return nil, err
	}
	if !writable {
		var ver int
		if err = s.readDB.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
			return nil, err
		}
		s.schemaVer = ver
	}
	return s, nil
}

func sqliteURI(dbPath string, writable bool) string {
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	if writable {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(FULL)")
		q.Set("_txlock", "immediate")
	} else {
		q.Set("mode", "ro")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func initOrVerifySchema(db *sql.DB) error {
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("expected WAL journal_mode, got %q", mode)
	}
	var curApp, curVer int
	if err := db.QueryRow("PRAGMA application_id").Scan(&curApp); err != nil {
		return err
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&curVer); err != nil {
		return err
	}
	if curApp == 0 && curVer == 0 {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(schemaSQL); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA application_id = %d", appID)); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return err
		}
		return tx.Commit()
	}
	if curApp != appID {
		return fmt.Errorf("incompatible store schema (app_id=%d version=%d)", curApp, curVer)
	}
	if curVer == schemaVersion {
		return nil
	}
	if curVer != 1 {
		return fmt.Errorf("incompatible store schema (app_id=%d version=%d)", curApp, curVer)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range migrateV1ToV2SQL {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrate v1->v2: %w", err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// Root returns the absolute store directory path.
func (s *Store) Root() string { return s.root }

// Close checkpoints the WAL log (for writers), closes DB connections, and releases the lock file.
func (s *Store) Close() error {
	var err error
	if s.readDB != nil {
		err = errors.Join(err, s.readDB.Close())
		s.readDB = nil
	}
	if s.writeDB != nil {
		_, _ = s.writeDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		err = errors.Join(err, s.writeDB.Close())
		s.writeDB = nil
	}
	if s.owner != nil {
		err = errors.Join(err, s.owner.Close())
		s.owner = nil
	}
	return err
}

func (s *Store) requireWriter() error {
	if s.owner == nil || s.writeDB == nil {
		return ErrReadOnly
	}
	return nil
}

// CreateRun inserts a run record idempotently.
func (s *Store) CreateRun(ctx context.Context, r RunRecord) error {
	if err := s.requireWriter(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	if strings.TrimSpace(r.Status) == "" {
		r.Status = "running"
	}
	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO runs (id, name, config_digest, config_yaml, max_total_nano_usd, status, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO NOTHING`,
		r.ID, r.Name, r.ConfigDigest, r.ConfigYAML, r.MaxTotalNanoUSD, r.Status,
		r.CreatedAt.UTC().Format(time.RFC3339Nano), r.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// UpdateRunStatus updates the lifecycle status of a run.
func (s *Store) UpdateRunStatus(ctx context.Context, runID, status string) error {
	if err := s.requireWriter(); err != nil {
		return err
	}
	_, err := s.writeDB.ExecContext(ctx,
		"UPDATE runs SET status = ?, updated_at = ? WHERE id = ?",
		status, time.Now().UTC().Format(time.RFC3339Nano), runID,
	)
	return err
}

// RecordTrial idempotently upserts a terminal trial record.
func (s *Store) RecordTrial(ctx context.Context, t TrialRecord) error {
	if err := s.requireWriter(); err != nil {
		return err
	}
	if t.FinishedAt.IsZero() {
		t.FinishedAt = time.Now().UTC()
	}
	costUnknown := 0
	if t.CostUnknown {
		costUnknown = 1
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO trials (
	run_id, task_id, variant, repeat, status, failure_reason, duration_ms,
	cost_nano_usd, cost_unknown, patch_digest, verifier_output_digest,
	env_audit_json, agent_container, verifier_container, finished_at,
	contract_version, task_digest, functional_status, integrity_status,
	regression_json, verdict_digest
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(run_id, task_id, variant, repeat) DO UPDATE SET
	status = excluded.status,
	failure_reason = excluded.failure_reason,
	duration_ms = excluded.duration_ms,
	cost_nano_usd = excluded.cost_nano_usd,
	cost_unknown = excluded.cost_unknown,
	patch_digest = excluded.patch_digest,
	verifier_output_digest = excluded.verifier_output_digest,
	env_audit_json = excluded.env_audit_json,
	agent_container = excluded.agent_container,
	verifier_container = excluded.verifier_container,
	finished_at = excluded.finished_at,
	contract_version = excluded.contract_version,
	task_digest = excluded.task_digest,
	functional_status = excluded.functional_status,
	integrity_status = excluded.integrity_status,
	regression_json = excluded.regression_json,
	verdict_digest = excluded.verdict_digest`,
		t.RunID, t.TaskID, t.Variant, t.Repeat, t.Status, t.FailureReason, t.DurationMS,
		t.CostNanoUSD, costUnknown, t.PatchDigest, t.VerifierOutputDigest,
		t.EnvAuditJSON, t.AgentContainer, t.VerifierContainer,
		t.FinishedAt.UTC().Format(time.RFC3339Nano),
		t.ContractVersion, t.TaskDigest, t.FunctionalStatus, t.IntegrityStatus,
		t.RegressionJSON, t.VerdictDigest,
	)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE runs SET updated_at = ? WHERE id = ?", time.Now().UTC().Format(time.RFC3339Nano), t.RunID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// AppendCharge records a metered upstream LLM call idempotently.
func (s *Store) AppendCharge(ctx context.Context, c ChargeRow) error {
	if err := s.requireWriter(); err != nil {
		return err
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO charges (
	run_id, task_id, variant, repeat, local_request_id, protocol, upstream_id,
	requested_model, served_model, input_tokens, output_tokens, cache_read_tokens,
	cache_write_tokens, cost_nano_usd, status_code, duration_ms, error, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(run_id, task_id, variant, repeat, local_request_id) DO UPDATE SET
	protocol = excluded.protocol,
	requested_model = excluded.requested_model,
	upstream_id = excluded.upstream_id,
	served_model = excluded.served_model,
	input_tokens = excluded.input_tokens,
	output_tokens = excluded.output_tokens,
	cache_read_tokens = excluded.cache_read_tokens,
	cache_write_tokens = excluded.cache_write_tokens,
	cost_nano_usd = excluded.cost_nano_usd,
	status_code = excluded.status_code,
	duration_ms = excluded.duration_ms,
	error = excluded.error`,
		c.RunID, c.TaskID, c.Variant, c.Repeat, c.LocalRequestID, c.Protocol, c.UpstreamID,
		c.RequestedModel, c.ServedModel, c.InputTokens, c.OutputTokens, c.CacheReadTokens,
		c.CacheWriteTokens, c.CostNanoUSD, c.StatusCode, c.DurationMS, c.Error,
		c.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// RecordRescore attaches an offline rescore verdict without modifying trials or charges.
func (s *Store) RecordRescore(ctx context.Context, r RescoreRecord) error {
	if err := s.requireWriter(); err != nil {
		return err
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO rescores (
	run_id, task_id, variant, repeat, scorer_name, status, failure_reason,
	verifier_output_digest, duration_ms, created_at,
	patch_digest, contract_version, task_digest, functional_status,
	integrity_status, regression_json, verdict_digest
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RunID, r.TaskID, r.Variant, r.Repeat, r.ScorerName, r.Status, r.FailureReason,
		r.VerifierOutputDigest, r.DurationMS, r.CreatedAt.UTC().Format(time.RFC3339Nano),
		r.PatchDigest, r.ContractVersion, r.TaskDigest, r.FunctionalStatus,
		r.IntegrityStatus, r.RegressionJSON, r.VerdictDigest,
	)
	return err
}

// LoadRun returns the complete snapshot (run, trials, charges, rescores) for runID.
func (s *Store) LoadRun(ctx context.Context, runID string) (RunSnapshot, error) {
	var snap RunSnapshot
	// One read transaction = one WAL snapshot across all four queries (no torn reads).
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snap, err
	}
	defer func() { _ = tx.Rollback() }()
	var createdStr, updatedStr string
	var maxCap sql.NullInt64
	err = tx.QueryRowContext(ctx, `
SELECT id, name, config_digest, config_yaml, max_total_nano_usd, status, created_at, updated_at
FROM runs WHERE id = ?`, runID).Scan(
		&snap.Run.ID, &snap.Run.Name, &snap.Run.ConfigDigest, &snap.Run.ConfigYAML,
		&maxCap, &snap.Run.Status, &createdStr, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return snap, fmt.Errorf("%w: run %s", ErrNotFound, runID)
	}
	if err != nil {
		return snap, err
	}
	if maxCap.Valid {
		v := maxCap.Int64
		snap.Run.MaxTotalNanoUSD = &v
	}
	snap.Run.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	snap.Run.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)

	// Load trials. v1 stores lack the v2 columns; read them only when present.
	trialV2Select := ""
	if s.schemaVer >= 2 {
		trialV2Select = `, contract_version, task_digest, functional_status, integrity_status, regression_json, verdict_digest`
	}
	tRows, err := tx.QueryContext(ctx, `
SELECT run_id, task_id, variant, repeat, status, failure_reason, duration_ms,
	cost_nano_usd, cost_unknown, patch_digest, verifier_output_digest,
	env_audit_json, agent_container, verifier_container, finished_at`+trialV2Select+`
FROM trials WHERE run_id = ? ORDER BY task_id, variant, repeat`, runID)
	if err != nil {
		return snap, err
	}
	defer tRows.Close()
	for tRows.Next() {
		var tr TrialRecord
		var cost sql.NullInt64
		var unknownInt int
		var finStr string
		dest := []any{
			&tr.RunID, &tr.TaskID, &tr.Variant, &tr.Repeat, &tr.Status, &tr.FailureReason,
			&tr.DurationMS, &cost, &unknownInt, &tr.PatchDigest, &tr.VerifierOutputDigest,
			&tr.EnvAuditJSON, &tr.AgentContainer, &tr.VerifierContainer, &finStr,
		}
		if s.schemaVer >= 2 {
			dest = append(dest,
				&tr.ContractVersion, &tr.TaskDigest, &tr.FunctionalStatus, &tr.IntegrityStatus,
				&tr.RegressionJSON, &tr.VerdictDigest,
			)
		}
		if err := tRows.Scan(dest...); err != nil {
			return snap, err
		}
		if cost.Valid {
			v := cost.Int64
			tr.CostNanoUSD = &v
		}
		tr.CostUnknown = unknownInt != 0
		tr.FinishedAt, _ = time.Parse(time.RFC3339Nano, finStr)
		snap.Trials = append(snap.Trials, tr)
	}
	if err := tRows.Err(); err != nil {
		return snap, err
	}

	// Load charges.
	cRows, err := tx.QueryContext(ctx, `
SELECT run_id, task_id, variant, repeat, local_request_id, protocol, upstream_id,
	requested_model, served_model, input_tokens, output_tokens, cache_read_tokens,
	cache_write_tokens, cost_nano_usd, status_code, duration_ms, error, created_at
FROM charges WHERE run_id = ? ORDER BY task_id, variant, repeat, local_request_id`, runID)
	if err != nil {
		return snap, err
	}
	defer cRows.Close()
	for cRows.Next() {
		var c ChargeRow
		var cost sql.NullInt64
		var cStr string
		if err := cRows.Scan(
			&c.RunID, &c.TaskID, &c.Variant, &c.Repeat, &c.LocalRequestID, &c.Protocol, &c.UpstreamID,
			&c.RequestedModel, &c.ServedModel, &c.InputTokens, &c.OutputTokens, &c.CacheReadTokens,
			&c.CacheWriteTokens, &cost, &c.StatusCode, &c.DurationMS, &c.Error, &cStr,
		); err != nil {
			return snap, err
		}
		if cost.Valid {
			v := cost.Int64
			c.CostNanoUSD = &v
		}
		c.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
		snap.Charges = append(snap.Charges, c)
	}
	if err := cRows.Err(); err != nil {
		return snap, err
	}

	// Load rescores.
	rescoreV2Select := ""
	if s.schemaVer >= 2 {
		rescoreV2Select = `, patch_digest, contract_version, task_digest, functional_status, integrity_status, regression_json, verdict_digest`
	}
	rRows, err := tx.QueryContext(ctx, `
SELECT id, run_id, task_id, variant, repeat, scorer_name, status, failure_reason,
	verifier_output_digest, duration_ms, created_at`+rescoreV2Select+`
FROM rescores WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return snap, err
	}
	defer rRows.Close()
	for rRows.Next() {
		var rc RescoreRecord
		var cStr string
		dest := []any{
			&rc.ID, &rc.RunID, &rc.TaskID, &rc.Variant, &rc.Repeat, &rc.ScorerName,
			&rc.Status, &rc.FailureReason, &rc.VerifierOutputDigest, &rc.DurationMS, &cStr,
		}
		if s.schemaVer >= 2 {
			dest = append(dest,
				&rc.PatchDigest, &rc.ContractVersion, &rc.TaskDigest, &rc.FunctionalStatus,
				&rc.IntegrityStatus, &rc.RegressionJSON, &rc.VerdictDigest,
			)
		}
		if err := rRows.Scan(dest...); err != nil {
			return snap, err
		}
		rc.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
		snap.Rescores = append(snap.Rescores, rc)
	}
	return snap, rRows.Err()
}

// ListRuns returns aggregate summaries derived directly from deduplicated trial rows.
func (s *Store) ListRuns(ctx context.Context) ([]RunSummaryRow, error) {
	rows, err := s.readDB.QueryContext(ctx, `
SELECT
	r.id, r.name, r.config_digest, r.max_total_nano_usd, r.status, r.created_at, r.updated_at,
	COUNT(t.task_id),
	COALESCE(SUM(CASE WHEN t.status = 'passed' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN t.status IN ('failed', 'timeout', 'budget_exceeded', 'gate_blocked') THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN t.status NOT IN ('passed', 'failed', 'timeout', 'budget_exceeded', 'gate_blocked', 'missing') AND t.task_id IS NOT NULL THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN t.status = 'missing' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(COALESCE(t.cost_nano_usd, 0)), 0),
	COALESCE(SUM(CASE WHEN t.cost_unknown = 1 THEN 1 ELSE 0 END), 0)
FROM runs r
LEFT JOIN trials t ON t.run_id = r.id
GROUP BY r.id
ORDER BY r.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunSummaryRow
	for rows.Next() {
		var row RunSummaryRow
		var maxCap sql.NullInt64
		var cStr, uStr string
		if err := rows.Scan(
			&row.Run.ID, &row.Run.Name, &row.Run.ConfigDigest, &maxCap, &row.Run.Status, &cStr, &uStr,
			&row.TotalTrials, &row.PassedTrials, &row.FailedTrials, &row.ErrorTrials, &row.MissingTrials,
			&row.TotalCostNanoUSD, &row.UnknownCostTrials,
		); err != nil {
			return nil, err
		}
		if maxCap.Valid {
			v := maxCap.Int64
			row.Run.MaxTotalNanoUSD = &v
		}
		row.Run.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
		row.Run.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uStr)
		out = append(out, row)
	}
	return out, rows.Err()
}
