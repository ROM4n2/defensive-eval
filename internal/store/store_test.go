package store

import (
	"context"
	"database/sql"
	"dfs-eval/internal/core"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExclusiveWriter(t *testing.T) {
	if len(os.Args) >= 3 && os.Args[len(os.Args)-2] == "--" {
		_, err := OpenStore(t.Context(), os.Args[len(os.Args)-1])
		if !errors.Is(err, ErrOwned) {
			t.Fatalf("second process: %v", err)
		}
		return
	}
	dir := t.TempDir()
	s, err := OpenStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), exe, "-test.run=^TestExclusiveWriter$", "--", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("writer lock %s %v", out, err)
	}
}
func newClaim(t *testing.T, s Store) (Lease, ClaimRequest) {
	t.Helper()
	p, err := core.Compile(core.Definition{Version: "eval/1", Repeats: 1, Cells: []core.Cell{{Task: core.Task{Domain: "order", Input: "q"}, Subject: core.Subject{Adapter: "a"}, Binding: core.Binding{Environment: "box", TimeoutMS: 1, MaxNanoUSD: "7"}, Assessment: core.Assessment{Rule: "r"}}}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(t.Context(), p, "run")
	if err != nil {
		t.Fatal(err)
	}
	req := ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}
	l, err := s.Claim(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return l, req
}
func TestStoreRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	s.db.SetMaxIdleConns(0)
	for range 2 {
		if err := s.checkConfig(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("INSERT INTO runs(id,plan) VALUES('invalid','missing')"); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("foreign keys: %v", err)
		}
	}
	l, req := newClaim(t, s)
	if _, err := s.Claim(ctx, req); err == nil {
		t.Fatal("duplicate claim")
	}
	cost := int64(7)
	b := Finalization{Decision: core.Decision{Trial: l.TrialID, Attempt: l.Token, Status: "TASK_FAILED", Cost: &cost}, Artifacts: map[string][]byte{"log": []byte("proof")}}
	if _, err := s.db.Exec("CREATE TRIGGER fail BEFORE INSERT ON commits BEGIN SELECT RAISE(ABORT,'commit injection'); END"); err != nil {
		t.Fatal(err)
	}
	if err := s.Finalize(ctx, l, b); err == nil || !strings.Contains(err.Error(), "commit injection") {
		t.Fatalf("missing injected failure %v", err)
	}
	status, err := s.Status(ctx)
	if err != nil || status.Sequence != 0 || status.Active != 1 {
		t.Fatalf("partial commit %+v %v", status, err)
	}
	if files, err := os.ReadDir(filepath.Join(dir, "blobs")); err != nil || len(files) == 0 {
		t.Fatalf("artifact not published before commit: %v", err)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Finalize(ctx, l, b); err != nil {
			t.Fatal(err)
		}
	}
	status, err = s.Status(ctx)
	if err != nil || status.Done != 1 || status.Sequence != 1 || status.Cost != 7 {
		t.Fatalf("double settlement %+v %v", status, err)
	}
	b.Artifacts["log"] = []byte("other")
	if err := s.Finalize(ctx, l, b); err == nil {
		t.Fatal("conflicting replay")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	b.Artifacts["log"] = []byte("proof")
	if err := s.Finalize(ctx, l, b); err == nil {
		t.Fatal("stale generation")
	}
	if err := s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}
func TestSchemaAndRollback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; UPDATE meta SET epoch=99"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.epoch != 2 {
		t.Fatalf("uncommitted epoch persisted: %d", s.epoch)
	}
	if _, err := s.db.Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(ctx, dir); err == nil {
		t.Fatal("future schema accepted")
	}
}
func TestPublicationFailure(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	l, _ := newClaim(t, s)
	if err := os.Rename(filepath.Join(dir, "blobs"), filepath.Join(dir, "disabled")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blobs"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cost := int64(9)
	if err := s.Finalize(t.Context(), l, Finalization{Decision: core.Decision{Trial: l.TrialID, Attempt: l.Token, Status: "BUDGET_EXCEEDED", Cost: &cost}, Artifacts: map[string][]byte{"error": []byte("failure")}}); err == nil {
		t.Fatal("publication failed silently")
	}
	if st, err := s.Status(t.Context()); err != nil || st.Done != 0 || st.Active != 1 {
		t.Fatalf("partial: %+v %v", st, err)
	}
}

func TestBoundDecisionAndMissingProof(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	l, _ := newClaim(t, s)
	var raw []byte
	if err := s.db.QueryRow("SELECT definition FROM plans").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	p, err := core.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	cell := p.Cells[0]
	cost, duration := int64(7), int64(1)
	b := Finalization{Decision: core.Decision{Trial: l.TrialID, Attempt: l.Token, Task: "other", Rule: cell.AssessmentID, System: cell.SubjectID, Status: "SUCCESS", Delivery: true, AcceptancePassed: true, Evidence: []string{"log"}, Cost: &cost, Duration: &duration}, Artifacts: map[string][]byte{"log": []byte("proof")}}
	if err := s.Finalize(ctx, l, b); err == nil {
		t.Fatal("accepted a decision for another task")
	}
	b.Decision.Task = cell.TaskID
	cost++
	if err := s.Finalize(ctx, l, b); err == nil {
		t.Fatal("over-budget success committed")
	}
	cost--
	if err := s.Finalize(ctx, l, b); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "blobs", digest([]byte("proof"))), filepath.Join(dir, "missing")); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing proof: %v", err)
	}
	if st, err := s.Status(ctx); err != nil || st.Done != 1 {
		t.Fatalf("lost original decision: %+v %v", st, err)
	}
}

func TestNoSilentReset(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	newClaim(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "store.sqlite"), filepath.Join(dir, "offline")); err != nil {
		t.Fatal(err)
	}
	if replacement, err := OpenStore(t.Context(), dir); err == nil {
		if err := replacement.Close(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("silently initialized over missing state")
	}
}

func TestPortableExport(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	s, err := OpenStore(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	l, _ := newClaim(t, s)
	cost := int64(1)
	b := Finalization{Decision: core.Decision{Trial: l.TrialID, Attempt: l.Token, Status: "TASK_FAILED", Cost: &cost}}
	for _, name := range []string{"NUL", "CON", "sub/prn.txt", "log/COM1.txt", "AUX", "file.", "a\\b", "log:bad", "A.json", "a.json/child"} {
		b.Artifacts = map[string][]byte{"a.json": []byte("log"), name: []byte("proof")}
		b.Decision.Evidence = []string{name}
		if e := s.Finalize(ctx, l, b); e == nil {
			t.Fatalf("accepted unexportable evidence %q", name)
		}
	}
	b.Artifacts = map[string][]byte{"nested/valid.json": []byte("proof")}
	b.Decision.Evidence = []string{"nested/valid.json"}
	if err := s.Finalize(ctx, l, b); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "new")
	if err := s.Export(ctx, 1, dst); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "artifacts", "nested", "valid.json")); err != nil || string(data) != "proof" {
		t.Fatalf("evidence export: %s %v", data, err)
	}
}

func TestMigrateV1ToV2(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	v1Schema := `
PRAGMA foreign_keys=ON;
CREATE TABLE meta(epoch INTEGER NOT NULL) STRICT;
INSERT INTO meta VALUES(3);
CREATE TABLE plans(id TEXT PRIMARY KEY, definition BLOB NOT NULL) STRICT;
CREATE TABLE runs(id TEXT PRIMARY KEY, plan TEXT NOT NULL REFERENCES plans(id)) STRICT;
CREATE TABLE trials(id TEXT PRIMARY KEY, run TEXT NOT NULL REFERENCES runs(id), cell TEXT NOT NULL, repeat INTEGER NOT NULL CHECK(repeat>0), state TEXT NOT NULL CHECK(state IN ('ready','active','done')), UNIQUE(run,cell,repeat)) STRICT;
CREATE TABLE attempts(token TEXT PRIMARY KEY, trial TEXT NOT NULL REFERENCES trials(id), number INTEGER NOT NULL CHECK(number>0), epoch INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('claimed','done')), UNIQUE(trial,number), UNIQUE(token,trial)) STRICT;
CREATE UNIQUE INDEX one_active ON attempts(trial) WHERE state='claimed';
CREATE TABLE commits(seq INTEGER PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('legacy','terminal')), identity TEXT NOT NULL, payload BLOB NOT NULL, UNIQUE(kind,identity)) STRICT;
CREATE TABLE decisions(trial TEXT PRIMARY KEY REFERENCES trials(id),token TEXT NOT NULL UNIQUE, seq INTEGER NOT NULL UNIQUE REFERENCES commits(seq),cost INTEGER CHECK(cost>=0), FOREIGN KEY(token,trial) REFERENCES attempts(token,trial)) STRICT;
CREATE TABLE blobs(digest TEXT PRIMARY KEY, size INTEGER NOT NULL CHECK(size>=0)) STRICT;
CREATE TABLE refs(seq INTEGER NOT NULL REFERENCES commits(seq),name TEXT NOT NULL,digest TEXT NOT NULL REFERENCES blobs(digest), PRIMARY KEY(seq,name)) STRICT;
PRAGMA application_id=1145459525;
PRAGMA user_version=1;`
	if _, err := db.Exec(v1Schema); err != nil {
		db.Close()
		t.Fatal(err)
	}
	p, err := core.Compile(core.Definition{Version: "eval/1", Repeats: 1, Cells: []core.Cell{{Task: core.Task{Domain: "order", Input: "q"}, Subject: core.Subject{Adapter: "a"}, Binding: core.Binding{Environment: "box", TimeoutMS: 1, MaxNanoUSD: "7"}, Assessment: core.Assessment{Rule: "r"}}}})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	r, err := core.NewRun(p, "v1-run")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO plans VALUES(?,?)", p.ID, []byte(`{"schema_version":"eval/1","seed":0,"repeats":1,"cells":[{"task":{"domain":"order","input":"q"},"assessment":{"rule":"r"},"subject":{"adapter":"a"},"binding":{"timeout_ms":1,"environment":"box","max_nano_usd":"7"}}]}`)); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO runs VALUES(?,?)", string(r.ID), p.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO trials VALUES(?,?,?,?,'ready')", r.Trials[0].ID, string(r.ID), r.Trials[0].CellID, 1); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenStore(ctx, dir)
	if err != nil {
		t.Fatalf("open v1 store for migration failed: %v", err)
	}
	defer s.Close()
	if s.version != 2 || s.epoch != 4 {
		t.Fatalf("unexpected migrated version/epoch: %d/%d", s.version, s.epoch)
	}
	prog, err := s.RunProgress(ctx, "v1-run")
	if err != nil || prog.Planned != 1 || prog.Ready != 1 {
		t.Fatalf("migrated run progress failed: %+v %v", prog, err)
	}
	if err := s.Verify(ctx); err != nil {
		t.Fatalf("verify after v1->v2 migration failed: %v", err)
	}
}

func TestClaimWithLimitsAndIdempotentCancel(t *testing.T) {
	ctx := t.Context()
	p, err := core.Compile(core.Definition{
		Version: "eval/1",
		Repeats: 1,
		Cells: []core.Cell{
			{Task: core.Task{Domain: "state/1", Input: "q1"}, Assessment: core.Assessment{Rule: "state/1"}, Subject: core.Subject{Adapter: "a1"}, Binding: core.Binding{Environment: "box", TimeoutMS: 1, MaxNanoUSD: "10"}},
			{Task: core.Task{Domain: "state/1", Input: "q2"}, Assessment: core.Assessment{Rule: "state/1"}, Subject: core.Subject{Adapter: "a2"}, Binding: core.Binding{Environment: "box", TimeoutMS: 1, MaxNanoUSD: "10"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.CreateRunWithPolicy(ctx, p, "run-lim", RunPolicy{Jobs: 2, AccountLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimAttemptWithLimits(ctx, ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, ClaimConstraints{Account: "acct-1", AccountLimit: 2, BackendLimit: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimAttemptWithLimits(ctx, ClaimRequest{RunID: r.ID, TrialID: r.Trials[1].ID}, ClaimConstraints{Account: "acct-2", AccountLimit: 2, BackendLimit: 1}); !errors.Is(err, ErrBackendBusy) {
		t.Fatalf("expected ErrBackendBusy across distinct accounts when BackendLimit=1, got %v", err)
	}
	if err := s.CancelRun(ctx, r.ID, "first cancel"); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE run=?`, string(r.ID)).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelRun(ctx, r.ID, "second cancel no-op"); err != nil {
		t.Fatal(err)
	}
	var after int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE run=?`, string(r.ID)).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("idempotent CancelRun emitted duplicate event: before=%d after=%d", before, after)
	}
}
