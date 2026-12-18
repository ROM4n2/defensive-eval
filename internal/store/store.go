// Package store owns the local experiment ledger. All state changes go through
// one SQLite writer. Published files are immutable, but are not commits.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

var ErrOwned = errors.New("store already owned")

type Store struct {
	db      *sql.DB
	owner   *os.File
	root    string
	epoch   int64
	version int
}

const schema = `
CREATE TABLE meta(epoch INTEGER NOT NULL) STRICT;
INSERT INTO meta VALUES(0);
CREATE TABLE plans(id TEXT PRIMARY KEY, definition BLOB NOT NULL) STRICT;
CREATE TABLE runs(id TEXT PRIMARY KEY, plan TEXT NOT NULL REFERENCES plans(id)) STRICT;
CREATE TABLE run_policies(run TEXT PRIMARY KEY REFERENCES runs(id), max_total_nano_usd INTEGER CHECK(max_total_nano_usd IS NULL OR max_total_nano_usd>=0), max_infra_retries INTEGER NOT NULL CHECK(max_infra_retries>=0), jobs INTEGER NOT NULL DEFAULT 1 CHECK(jobs>=1), account_limit INTEGER NOT NULL DEFAULT 1 CHECK(account_limit>=1), status TEXT NOT NULL CHECK(status IN ('active','cancelled','done'))) STRICT;
CREATE TABLE trials(id TEXT PRIMARY KEY, run TEXT NOT NULL REFERENCES runs(id), cell TEXT NOT NULL, repeat INTEGER NOT NULL CHECK(repeat>0), state TEXT NOT NULL CHECK(state IN ('ready','active','pending_verify','cancelled','done')), reason TEXT NOT NULL DEFAULT '', UNIQUE(run,cell,repeat)) STRICT;
CREATE TABLE attempts(token TEXT PRIMARY KEY, trial TEXT NOT NULL REFERENCES trials(id), number INTEGER NOT NULL CHECK(number>0), epoch INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('claimed','running','pending_verify','aborted','cancelled','done')), cost INTEGER CHECK(cost>=0), duration INTEGER CHECK(duration>=0), reason TEXT NOT NULL DEFAULT '', UNIQUE(trial,number), UNIQUE(token,trial)) STRICT;
CREATE UNIQUE INDEX one_active ON attempts(trial) WHERE state IN ('claimed','running','pending_verify');
CREATE TABLE reservations(token TEXT PRIMARY KEY REFERENCES attempts(token), run TEXT NOT NULL REFERENCES runs(id), account TEXT NOT NULL, amount INTEGER NOT NULL CHECK(amount>=0), state TEXT NOT NULL CHECK(state IN ('held','frozen','settled','released'))) STRICT;
CREATE TABLE actions(id INTEGER PRIMARY KEY, attempt TEXT NOT NULL REFERENCES attempts(token), action_id TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('key_issue','execute','meter_request','assess','key_revoke','cleanup')), state TEXT NOT NULL CHECK(state IN ('intended','confirmed','failed_clean','unknown')), external_ref TEXT NOT NULL DEFAULT '', payload BLOB, UNIQUE(attempt,action_id)) STRICT;
CREATE TABLE charges(attempt TEXT NOT NULL REFERENCES attempts(token), local_request_id TEXT NOT NULL, upstream_id TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '', cost INTEGER CHECK(cost>=0), state TEXT NOT NULL CHECK(state IN ('intended','settled','unknown','conflicted')), raw BLOB, PRIMARY KEY(attempt,local_request_id)) STRICT;
CREATE TABLE charge_conflicts(id INTEGER PRIMARY KEY, attempt TEXT NOT NULL REFERENCES attempts(token), local_request_id TEXT NOT NULL, existing_cost INTEGER, incoming_cost INTEGER, existing_upstream TEXT NOT NULL DEFAULT '', incoming_upstream TEXT NOT NULL DEFAULT '', payload BLOB) STRICT;
CREATE TABLE events(id INTEGER PRIMARY KEY, run TEXT NOT NULL REFERENCES runs(id), trial TEXT NOT NULL, attempt TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, payload BLOB NOT NULL) STRICT;
CREATE TABLE commits(seq INTEGER PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('legacy','terminal')), identity TEXT NOT NULL, payload BLOB NOT NULL, UNIQUE(kind,identity)) STRICT;
CREATE TABLE decisions(trial TEXT PRIMARY KEY REFERENCES trials(id),token TEXT NOT NULL UNIQUE, seq INTEGER NOT NULL UNIQUE REFERENCES commits(seq),cost INTEGER CHECK(cost>=0), FOREIGN KEY(token,trial) REFERENCES attempts(token,trial)) STRICT;
CREATE TABLE blobs(digest TEXT PRIMARY KEY, size INTEGER NOT NULL CHECK(size>=0)) STRICT;
CREATE TABLE refs(seq INTEGER NOT NULL REFERENCES commits(seq),name TEXT NOT NULL,digest TEXT NOT NULL REFERENCES blobs(digest), PRIMARY KEY(seq,name)) STRICT;
PRAGMA application_id=1145459525;
PRAGMA user_version=2;`

const migrateV1ToV2 = `
PRAGMA foreign_keys=OFF;
DROP INDEX IF EXISTS one_active;
ALTER TABLE trials RENAME TO trials_v1;
ALTER TABLE attempts RENAME TO attempts_v1;
ALTER TABLE decisions RENAME TO decisions_v1;
CREATE TABLE trials(id TEXT PRIMARY KEY, run TEXT NOT NULL REFERENCES runs(id), cell TEXT NOT NULL, repeat INTEGER NOT NULL CHECK(repeat>0), state TEXT NOT NULL CHECK(state IN ('ready','active','pending_verify','cancelled','done')), reason TEXT NOT NULL DEFAULT '', UNIQUE(run,cell,repeat)) STRICT;
INSERT INTO trials(id,run,cell,repeat,state) SELECT id,run,cell,repeat,state FROM trials_v1;
CREATE TABLE attempts(token TEXT PRIMARY KEY, trial TEXT NOT NULL REFERENCES trials(id), number INTEGER NOT NULL CHECK(number>0), epoch INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('claimed','running','pending_verify','aborted','cancelled','done')), cost INTEGER CHECK(cost>=0), duration INTEGER CHECK(duration>=0), reason TEXT NOT NULL DEFAULT '', UNIQUE(trial,number), UNIQUE(token,trial)) STRICT;
INSERT INTO attempts(token,trial,number,epoch,state) SELECT token,trial,number,epoch,state FROM attempts_v1;
CREATE UNIQUE INDEX one_active ON attempts(trial) WHERE state IN ('claimed','running','pending_verify');
CREATE TABLE decisions(trial TEXT PRIMARY KEY REFERENCES trials(id),token TEXT NOT NULL UNIQUE, seq INTEGER NOT NULL UNIQUE REFERENCES commits(seq),cost INTEGER CHECK(cost>=0), FOREIGN KEY(token,trial) REFERENCES attempts(token,trial)) STRICT;
INSERT INTO decisions SELECT trial,token,seq,cost FROM decisions_v1;
DROP TABLE decisions_v1;
DROP TABLE attempts_v1;
DROP TABLE trials_v1;
CREATE TABLE run_policies(run TEXT PRIMARY KEY REFERENCES runs(id), max_total_nano_usd INTEGER CHECK(max_total_nano_usd IS NULL OR max_total_nano_usd>=0), max_infra_retries INTEGER NOT NULL CHECK(max_infra_retries>=0), jobs INTEGER NOT NULL DEFAULT 1 CHECK(jobs>=1), account_limit INTEGER NOT NULL DEFAULT 1 CHECK(account_limit>=1), status TEXT NOT NULL CHECK(status IN ('active','cancelled','done'))) STRICT;
INSERT INTO run_policies(run,max_infra_retries,jobs,account_limit,status) SELECT id,0,1,1,'active' FROM runs;
CREATE TABLE reservations(token TEXT PRIMARY KEY REFERENCES attempts(token), run TEXT NOT NULL REFERENCES runs(id), account TEXT NOT NULL, amount INTEGER NOT NULL CHECK(amount>=0), state TEXT NOT NULL CHECK(state IN ('held','frozen','settled','released'))) STRICT;
CREATE TABLE actions(id INTEGER PRIMARY KEY, attempt TEXT NOT NULL REFERENCES attempts(token), action_id TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('key_issue','execute','meter_request','assess','key_revoke','cleanup')), state TEXT NOT NULL CHECK(state IN ('intended','confirmed','failed_clean','unknown')), external_ref TEXT NOT NULL DEFAULT '', payload BLOB, UNIQUE(attempt,action_id)) STRICT;
CREATE TABLE charges(attempt TEXT NOT NULL REFERENCES attempts(token), local_request_id TEXT NOT NULL, upstream_id TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '', cost INTEGER CHECK(cost>=0), state TEXT NOT NULL CHECK(state IN ('intended','settled','unknown','conflicted')), raw BLOB, PRIMARY KEY(attempt,local_request_id)) STRICT;
CREATE TABLE charge_conflicts(id INTEGER PRIMARY KEY, attempt TEXT NOT NULL REFERENCES attempts(token), local_request_id TEXT NOT NULL, existing_cost INTEGER, incoming_cost INTEGER, existing_upstream TEXT NOT NULL DEFAULT '', incoming_upstream TEXT NOT NULL DEFAULT '', payload BLOB) STRICT;
CREATE TABLE events(id INTEGER PRIMARY KEY, run TEXT NOT NULL REFERENCES runs(id), trial TEXT NOT NULL, attempt TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, payload BLOB NOT NULL) STRICT;
PRAGMA foreign_keys=ON;
PRAGMA user_version=2;`

const configSQL = "SELECT (SELECT journal_mode FROM pragma_journal_mode), (SELECT synchronous FROM pragma_synchronous), (SELECT foreign_keys FROM pragma_foreign_keys), (SELECT timeout FROM pragma_busy_timeout)"

type connector struct {
	dsn string
	drv *sqlite.Driver
}

func (c connector) Driver() driver.Driver { return c.drv }
func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	q, ok := conn.(driver.QueryerContext)
	if !ok {
		return nil, errors.Join(errors.New("driver lacks config readback"), conn.Close())
	}
	rows, err := q.QueryContext(ctx, configSQL, nil)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	values := make([]driver.Value, 4)
	err = errors.Join(rows.Next(values), rows.Close())
	if err != nil || values[0] != "delete" || values[1] != int64(3) || values[2] != int64(1) || values[3] != int64(1000) {
		return nil, errors.Join(fmt.Errorf("unsafe SQLite configuration: %v", values), err, conn.Close())
	}
	return conn, nil
}

func (s Store) checkConfig(ctx context.Context) error {
	var journal string
	var sync, fk, timeout int
	if err := s.db.QueryRowContext(ctx, configSQL).Scan(&journal, &sync, &fk, &timeout); err != nil {
		return err
	}
	if journal != "delete" || sync != 3 || fk != 1 || timeout != 1000 {
		return errors.New("unsafe SQLite settings")
	}
	return nil
}

func OpenStore(ctx context.Context, root string) (Store, error) { return open(ctx, root, true) }
func Inspect(ctx context.Context, root string) (Store, error)   { return open(ctx, root, false) }
func open(ctx context.Context, root string, write bool) (s Store, err error) {
	if strings.TrimSpace(root) == "" {
		return s, errors.New("missing store directory")
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return s, err
	}
	if strings.HasPrefix(filepath.ToSlash(root), "//") {
		return s, errors.New("local store required")
	}
	if write {
		if err = os.MkdirAll(root, 0700); err != nil {
			return s, err
		}
	}
	s.root = root
	fresh := false
	if write {
		info, e := os.Lstat(filepath.Join(root, "store.sqlite"))
		if errors.Is(e, os.ErrNotExist) {
			entries, e := os.ReadDir(root)
			if e != nil {
				return s, e
			}
			if len(entries) > 0 {
				return s, errors.New("refusing to create missing database in non-empty directory")
			}
			fresh = true
		} else if e != nil {
			return s, e
		} else if !info.Mode().IsRegular() || info.Size() == 0 {
			return s, errors.New("invalid or truncated store database")
		}
	}
	for _, name := range []string{".", "owner.lock", "store.sqlite", "blobs"} {
		info, e := os.Lstat(filepath.Join(root, name))
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return s, e
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || ((name == "." || name == "blobs") != info.IsDir()) {
			return s, errors.New("unsafe store path")
		}
	}
	if write {
		s.owner, err = acquire(filepath.Join(root, "owner.lock"))
		if err != nil {
			return s, err
		}
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
			s = Store{}
		}
	}()
	path := filepath.ToSlash(filepath.Join(root, "store.sqlite"))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path}
	params := url.Values{"_pragma": {"busy_timeout(1000)", "foreign_keys(ON)", "synchronous(EXTRA)"}}
	if write {
		params.Set("_txlock", "immediate")
	} else {
		params.Set("mode", "ro")
	}
	uri.RawQuery = params.Encode()
	s.db = sql.OpenDB(connector{uri.String(), &sqlite.Driver{}})
	s.db.SetMaxOpenConns(1)
	if err = s.checkConfig(ctx); err != nil {
		return s, err
	}
	var version, app, count int
	if err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return s, err
	}
	if err = s.db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return s, err
	}
	if version == 0 && app == 0 && fresh {
		if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count); err != nil {
			return s, err
		}
		if count != 0 {
			return s, errors.New("unrecognized database")
		}
		if err = s.transaction(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, schema); return e }); err != nil {
			return s, err
		}
		s.version = 2
	} else if app != 1145459525 || (version != 1 && version != 2) {
		return s, fmt.Errorf("unsupported store schema %d", version)
	} else if version == 1 && write {
		if err = s.transaction(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, migrateV1ToV2); return e }); err != nil {
			return s, err
		}
		s.version = 2
	} else {
		s.version = version
	}
	if write {
		if err = os.MkdirAll(filepath.Join(root, "blobs"), 0700); err != nil {
			return s, err
		}
		if err = s.Verify(ctx); err != nil {
			return s, err
		}
		err = s.db.QueryRowContext(ctx, "UPDATE meta SET epoch=epoch+1 RETURNING epoch").Scan(&s.epoch)
	} else {
		err = s.db.QueryRowContext(ctx, "SELECT epoch FROM meta").Scan(&s.epoch)
	}
	return s, err
}

func (s Store) Close() error {
	var err error
	if s.db != nil {
		err = s.db.Close()
	}
	if s.owner != nil {
		err = errors.Join(err, s.owner.Close())
	}
	return err
}
func (s Store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.owner == nil {
		return errors.New("read-only store")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type Status struct{ Epoch, Sequence, Imports, Active, Done, Ready, Cost, UnknownCost int64 }

func (s Store) Status(ctx context.Context) (Status, error) {
	var r Status
	err := s.db.QueryRowContext(ctx, `SELECT epoch, (SELECT coalesce(max(seq),0) FROM commits),
 (SELECT count(*) FROM commits WHERE kind='legacy'),
 (SELECT count(*) FROM trials WHERE state='active'),
 (SELECT count(*) FROM trials WHERE state='done'),
 (SELECT count(*) FROM trials WHERE state='ready'),
 (SELECT coalesce(sum(cost),0) FROM decisions),
 (SELECT count(*) FROM decisions WHERE cost IS NULL) FROM meta`).Scan(&r.Epoch, &r.Sequence, &r.Imports, &r.Active, &r.Done, &r.Ready, &r.Cost, &r.UnknownCost)
	return r, err
}
