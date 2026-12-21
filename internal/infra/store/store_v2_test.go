package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const v1SchemaSQL = `
CREATE TABLE blobs (
	digest TEXT PRIMARY KEY,
	size   INTEGER NOT NULL CHECK(size >= 0)
) STRICT;

CREATE TABLE runs (
	id                 TEXT PRIMARY KEY,
	name               TEXT NOT NULL,
	config_digest      TEXT NOT NULL DEFAULT '',
	config_yaml        BLOB,
	max_total_nano_usd INTEGER CHECK(max_total_nano_usd IS NULL OR max_total_nano_usd >= 0),
	status             TEXT NOT NULL DEFAULT 'running',
	created_at         TEXT NOT NULL,
	updated_at         TEXT NOT NULL
) STRICT;

CREATE TABLE trials (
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
	PRIMARY KEY (run_id, task_id, variant, repeat)
) STRICT;

CREATE TABLE charges (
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

CREATE TABLE rescores (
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
	created_at             TEXT NOT NULL
) STRICT;

CREATE INDEX idx_rescores_trial ON rescores(run_id, task_id, variant, repeat);
`

func createV1Store(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqliteURI(filepath.Join(dir, "store.sqlite"), true))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(v1SchemaSQL); err != nil {
		t.Fatalf("v1 schema: %v", err)
	}
	if _, err := db.Exec("PRAGMA application_id = " + itoa(appID)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	stmts := []string{
		`INSERT INTO runs (id, name, config_digest, status, created_at, updated_at) VALUES ('r1', 'legacy', 'cfg', 'done', '` + now + `', '` + now + `')`,
		`INSERT INTO trials (run_id, task_id, variant, repeat, status, failure_reason, duration_ms, cost_nano_usd, patch_digest, verifier_output_digest, finished_at)
		 VALUES ('r1', 'e24', 'A', 1, 'passed', '', 1234, 42, 'pdig', 'odig', '` + now + `')`,
		`INSERT INTO charges (run_id, task_id, variant, repeat, local_request_id, protocol, cost_nano_usd, created_at)
		 VALUES ('r1', 'e24', 'A', 1, 'req-1', 'openai-chat', 42, '` + now + `')`,
		`INSERT INTO rescores (run_id, task_id, variant, repeat, scorer_name, status, failure_reason, verifier_output_digest, duration_ms, created_at)
		 VALUES ('r1', 'e24', 'A', 1, 'legacy-scorer', 'failed', 'old reason', 'odig2', 55, '` + now + `')`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed v1 row: %v", err)
		}
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func tableColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	return cols
}

func TestNewStoreCreatesSchemaV2(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ver int
	if err := s.readDB.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != 2 {
		t.Fatalf("user_version=%d want 2", ver)
	}
	wantCols := []string{"contract_version", "task_digest", "functional_status", "integrity_status", "regression_json", "verdict_digest"}
	for _, table := range []string{"trials", "rescores"} {
		cols := tableColumns(t, s.readDB, table)
		for _, c := range wantCols {
			if !cols[c] {
				t.Errorf("%s missing column %s", table, c)
			}
		}
	}
	if !tableColumns(t, s.readDB, "rescores")["patch_digest"] {
		t.Error("rescores missing patch_digest")
	}
	if len(tableColumns(t, s.readDB, "trials")) == 0 {
		t.Error("trials table missing")
	}
}

func TestOpenReadOnlyV1StoreSucceedsWithZeroV2Fields(t *testing.T) {
	dir := t.TempDir()
	createV1Store(t, dir)
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("OpenReadOnly v1: %v", err)
	}
	defer ro.Close()
	snap, err := ro.LoadRun(t.Context(), "r1")
	if err != nil {
		t.Fatalf("LoadRun v1: %v", err)
	}
	if len(snap.Trials) != 1 || snap.Trials[0].Status != "passed" || snap.Trials[0].FailureReason != "" {
		t.Fatalf("unexpected v1 trials: %+v", snap.Trials)
	}
	tr := snap.Trials[0]
	if tr.ContractVersion != 0 || tr.TaskDigest != "" || tr.FunctionalStatus != "" || tr.IntegrityStatus != "" || tr.RegressionJSON != "" || tr.VerdictDigest != "" {
		t.Fatalf("v1 trial new fields not zero: %+v", tr)
	}
	if len(snap.Rescores) != 1 || snap.Rescores[0].ScorerName != "legacy-scorer" || snap.Rescores[0].Status != "failed" || snap.Rescores[0].FailureReason != "old reason" {
		t.Fatalf("unexpected v1 rescores: %+v", snap.Rescores)
	}
	rc := snap.Rescores[0]
	if rc.PatchDigest != "" || rc.ContractVersion != 0 || rc.TaskDigest != "" || rc.FunctionalStatus != "" || rc.IntegrityStatus != "" || rc.RegressionJSON != "" || rc.VerdictDigest != "" {
		t.Fatalf("v1 rescore new fields not zero: %+v", rc)
	}
}

func TestOpenMigratesV1StorePreservingRows(t *testing.T) {
	dir := t.TempDir()
	createV1Store(t, dir)
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer s.Close()
	var ver int
	if err := s.readDB.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != 2 {
		t.Fatalf("migrated user_version=%d want 2", ver)
	}
	snap, err := s.LoadRun(t.Context(), "r1")
	if err != nil {
		t.Fatalf("LoadRun migrated: %v", err)
	}
	if len(snap.Trials) != 1 {
		t.Fatalf("trials=%d", len(snap.Trials))
	}
	tr := snap.Trials[0]
	if tr.Status != "passed" || tr.DurationMS != 1234 || tr.CostNanoUSD == nil || *tr.CostNanoUSD != 42 || tr.PatchDigest != "pdig" || tr.VerifierOutputDigest != "odig" || tr.FinishedAt.IsZero() {
		t.Fatalf("v1 trial values changed: %+v", tr)
	}
	if tr.ContractVersion != 0 || tr.TaskDigest != "" || tr.FunctionalStatus != "" || tr.IntegrityStatus != "" || tr.RegressionJSON != "" || tr.VerdictDigest != "" {
		t.Fatalf("migrated trial new fields not default: %+v", tr)
	}
	if len(snap.Charges) != 1 || snap.Charges[0].LocalRequestID != "req-1" || snap.Charges[0].CostNanoUSD == nil || *snap.Charges[0].CostNanoUSD != 42 {
		t.Fatalf("charges changed after migration: %+v", snap.Charges)
	}
	if len(snap.Rescores) != 1 {
		t.Fatalf("rescores=%d", len(snap.Rescores))
	}
	rc := snap.Rescores[0]
	if rc.ScorerName != "legacy-scorer" || rc.Status != "failed" || rc.FailureReason != "old reason" || rc.VerifierOutputDigest != "odig2" || rc.DurationMS != 55 {
		t.Fatalf("v1 rescore values changed: %+v", rc)
	}
	if rc.PatchDigest != "" || rc.ContractVersion != 0 || rc.TaskDigest != "" || rc.FunctionalStatus != "" || rc.IntegrityStatus != "" || rc.RegressionJSON != "" || rc.VerdictDigest != "" {
		t.Fatalf("migrated rescore new fields not default: %+v", rc)
	}
}

func TestRecordTrialAndRescoreRoundTripV2Fields(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	newRun(t, s, "r2")

	cost := int64(777)
	tr := TrialRecord{
		RunID: "r2", TaskID: "e24", Variant: "B", Repeat: 1, Status: "passed",
		DurationMS: 900, CostNanoUSD: &cost, PatchDigest: "patch-sha",
		VerifierOutputDigest: "out-sha", FinishedAt: time.Now().UTC(),
		ContractVersion: 2, TaskDigest: "task-sha", FunctionalStatus: "passed",
		IntegrityStatus: "added_only", RegressionJSON: `{"added_cases":9,"valid_red_green":6,"invalid_cases":3,"reasons":[]}`,
		VerdictDigest: "verdict-sha",
	}
	if err := s.RecordTrial(ctx, tr); err != nil {
		t.Fatalf("RecordTrial: %v", err)
	}
	snap, err := s.LoadRun(ctx, "r2")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Trials) != 1 {
		t.Fatalf("trials=%d", len(snap.Trials))
	}
	got := snap.Trials[0]
	if got.ContractVersion != 2 || got.TaskDigest != "task-sha" || got.FunctionalStatus != "passed" ||
		got.IntegrityStatus != "added_only" || got.RegressionJSON != tr.RegressionJSON || got.VerdictDigest != "verdict-sha" {
		t.Fatalf("trial v2 fields mismatch: %+v", got)
	}

	// Upsert must refresh v2 fields too.
	tr.Status = "failed"
	tr.FunctionalStatus = "failed"
	tr.IntegrityStatus = "tampered"
	tr.RegressionJSON = `{"added_cases":0,"valid_red_green":0,"invalid_cases":0,"reasons":["skipped"]}`
	tr.VerdictDigest = "verdict-sha-2"
	if err := s.RecordTrial(ctx, tr); err != nil {
		t.Fatalf("RecordTrial upsert: %v", err)
	}
	beforeRescores, err := s.LoadRun(ctx, "r2")
	if err != nil {
		t.Fatal(err)
	}
	if beforeRescores.Trials[0].FunctionalStatus != "failed" || beforeRescores.Trials[0].IntegrityStatus != "tampered" ||
		beforeRescores.Trials[0].RegressionJSON != tr.RegressionJSON || beforeRescores.Trials[0].VerdictDigest != "verdict-sha-2" {
		t.Fatalf("trial upsert did not update v2 fields: %+v", beforeRescores.Trials[0])
	}

	rc := RescoreRecord{
		RunID: "r2", TaskID: "e24", Variant: "B", Repeat: 1, ScorerName: "container-verify",
		Status: "passed", VerifierOutputDigest: "out-sha-2", DurationMS: 800, CreatedAt: time.Now().UTC(),
		PatchDigest: "patch-sha", ContractVersion: 2, TaskDigest: "task-sha", FunctionalStatus: "passed",
		IntegrityStatus: "added_only", RegressionJSON: tr.RegressionJSON, VerdictDigest: "verdict-sha-2",
	}
	if err := s.RecordRescore(ctx, rc); err != nil {
		t.Fatalf("RecordRescore: %v", err)
	}
	after, err := s.LoadRun(ctx, "r2")
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Rescores) != 1 {
		t.Fatalf("rescores=%d", len(after.Rescores))
	}
	gotR := after.Rescores[0]
	if gotR.PatchDigest != "patch-sha" || gotR.ContractVersion != 2 || gotR.TaskDigest != "task-sha" ||
		gotR.FunctionalStatus != "passed" || gotR.IntegrityStatus != "added_only" ||
		gotR.RegressionJSON != tr.RegressionJSON || gotR.VerdictDigest != "verdict-sha-2" {
		t.Fatalf("rescore v2 fields mismatch: %+v", gotR)
	}
	if len(after.Trials) != 1 || after.Trials[0].VerdictDigest != "verdict-sha-2" || after.Trials[0].CostNanoUSD == nil || *after.Trials[0].CostNanoUSD != 777 {
		t.Fatalf("RecordRescore mutated original trial: %+v", after.Trials)
	}
}
