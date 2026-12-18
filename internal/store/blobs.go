package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"

	"dfs-eval/internal/core"
)

type blob struct {
	Hash string
	Size int64
}
type entry struct {
	Identity string
	Files    map[string]blob
	Decision *core.Decision
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func (s Store) readBlob(b blob) ([]byte, error) {
	if len(b.Hash) != 64 {
		return nil, errors.New("invalid digest")
	}
	if _, err := hex.DecodeString(b.Hash); err != nil {
		return nil, err
	}
	path := filepath.Join(s.root, "blobs", b.Hash)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != b.Size {
		return nil, errors.New("invalid blob or length")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if digest(data) != b.Hash {
		return nil, fmt.Errorf("corrupt blob %s", b.Hash)
	}
	return data, nil
}

// Publish on the same volume with a hard link: an existing object is never replaced.
func (s Store) publish(data []byte) (b blob, err error) {
	if s.owner == nil {
		return b, errors.New("read-only store")
	}
	dir := filepath.Join(s.root, "blobs")
	info, err := os.Lstat(dir)
	if err != nil {
		return b, err
	}
	if !info.IsDir() {
		return b, errors.New("invalid blob directory")
	}
	b = blob{digest(data), int64(len(data))}
	if _, err := s.readBlob(b); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return b, err
	}
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return b, err
	}
	defer func() { err = errors.Join(err, os.Remove(f.Name())) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return b, err
	}
	staged, err := os.ReadFile(f.Name())
	if err != nil {
		return b, err
	}
	if !bytes.Equal(staged, data) {
		return b, errors.New("staging verification failed")
	}
	if err = os.Link(f.Name(), filepath.Join(dir, b.Hash)); err != nil && !errors.Is(err, fs.ErrExist) {
		return b, err
	}
	if err = syncDir(dir); err != nil {
		return b, err
	}
	_, err = s.readBlob(b)
	return b, err
}
func (s Store) prepare(ctx context.Context, id string, files map[string][]byte) (entry, error) {
	e := entry{Identity: id, Files: map[string]blob{}}
	if len(files) == 0 {
		return e, errors.New("missing original files")
	}
	if err := portableNames(files); err != nil {
		return e, err
	}
	for name, data := range files {
		if err := ctx.Err(); err != nil {
			return e, err
		}
		b, err := s.publish(data)
		if err != nil {
			return e, err
		}
		e.Files[name] = b
	}
	return e, nil
}

func appendEntry(ctx context.Context, tx *sql.Tx, kind string, e entry) (int64, bool, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return 0, false, err
	}
	var seq int64
	var prior []byte
	err = tx.QueryRowContext(ctx, "SELECT seq,payload FROM commits WHERE kind=? AND identity=?", kind, e.Identity).Scan(&seq, &prior)
	if err == nil {
		if !bytes.Equal(prior, raw) {
			return 0, false, errors.New("conflicting prior commit")
		}
		return seq, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	if err := tx.QueryRowContext(ctx, "INSERT INTO commits(kind,identity,payload) VALUES(?,?,?) RETURNING seq", kind, e.Identity, raw).Scan(&seq); err != nil {
		return 0, false, err
	}
	for name, b := range e.Files {
		if _, err := tx.ExecContext(ctx, "INSERT INTO blobs(digest,size) VALUES(?,?) ON CONFLICT(digest) DO NOTHING", b.Hash, b.Size); err != nil {
			return 0, false, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO refs VALUES(?,?,?)", seq, name, b.Hash); err != nil {
			return 0, false, err
		}
	}
	return seq, true, nil
}

func (s Store) Verify(ctx context.Context) error {
	var result string
	if err := s.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("SQLite integrity failure")
	}
	var bad int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&bad); err != nil {
		return err
	}
	if bad != 0 {
		return errors.New("broken foreign keys")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.seq,c.identity,c.payload,r.name,b.digest,b.size,c.kind,d.trial,d.token,d.cost
 FROM commits c LEFT JOIN refs r ON r.seq=c.seq LEFT JOIN blobs b ON b.digest=r.digest
 LEFT JOIN decisions d ON c.seq=d.seq ORDER BY c.seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var prev int64
	var e entry
	var refs map[string]blob
	for rows.Next() {
		var seq int64
		var id, name, kind string
		var raw []byte
		var b blob
		var trial, token sql.NullString
		var cost *int64
		if err := rows.Scan(&seq, &id, &raw, &name, &b.Hash, &b.Size, &kind, &trial, &token, &cost); err != nil {
			return err
		}
		if seq != prev {
			if prev != 0 && !reflect.DeepEqual(refs, e.Files) {
				return errors.New("incomplete references")
			}
			prev = seq
			refs = map[string]blob{}
			e = entry{}
			if err := json.Unmarshal(raw, &e); err != nil {
				return err
			}
			if err := portableNames(e.Files); err != nil {
				return err
			}
			if e.Identity != id || len(e.Files) == 0 {
				return errors.New("corrupt commit")
			}
			if kind == "terminal" && (e.Decision == nil || trial.String != id || token.String != e.Decision.Attempt || e.Decision.Trial != id || !reflect.DeepEqual(cost, e.Decision.Cost)) {
				return errors.New("decision mismatch")
			}
		}
		refs[name] = b
		if _, err := s.readBlob(b); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if prev != 0 && !reflect.DeepEqual(refs, e.Files) {
		return errors.New("incomplete references")
	}
	return nil
}
