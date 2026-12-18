package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"dfs-eval/internal/report"
)

// memoryFS retains the exact bytes validated by ReadLegacy; never re-read
// a mutable source between validation and content addressing.
type recordingFS struct {
	fs.FS
	files map[string][]byte
}

func (r recordingFS) ReadFile(name string) ([]byte, error) {
	raw, err := fs.ReadFile(r.FS, name)
	if err == nil {
		r.files[name] = raw
	}
	return raw, err
}

func (s Store) ImportLegacy(ctx context.Context, src fs.FS, origin report.Origin) (int64, error) {
	capture := recordingFS{src, map[string][]byte{}}
	snap, err := report.ReadLegacy(capture, origin)
	if err != nil {
		return 0, err
	}
	e, err := s.prepare(ctx, digest([]byte(snap.ID)), capture.files)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		n, _, err := appendEntry(ctx, tx, "legacy", e)
		seq = n
		return err
	})
	return seq, err
}

// Export reconstructs a single committed snapshot, never a live working tree.
// Exports are local and private, not a public release bundle.
func (s Store) Export(ctx context.Context, seq int64, dst string) error {
	if seq < 1 {
		return errors.New("invalid sequence")
	}
	if err := s.Verify(ctx); err != nil {
		return err
	}
	var kind string
	var raw []byte
	if err := s.db.QueryRowContext(ctx, "SELECT kind,payload FROM commits WHERE seq=?", seq).Scan(&kind, &raw); err != nil {
		return err
	}
	var e entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return err
	}
	dst, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dst))
	if err != nil {
		return err
	}
	dst = filepath.Join(parent, filepath.Base(dst))
	root, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(root, dst); err == nil && filepath.IsLocal(rel) {
		return errors.New("export inside store")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("new export directory required")
	}
	if err := portableNames(e.Files); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".export-")
	if err != nil {
		return err
	}
	for name, b := range e.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := s.readBlob(b)
		if err != nil {
			return err
		}
		if kind == "terminal" {
			name = "artifacts/" + name
		}
		path := filepath.Join(stage, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	meta, err := json.Marshal(struct {
		Sequence int64
		Kind     string
		Entry    entry
	}{seq, kind, e})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "commit.json"), meta, 0600); err != nil {
		return err
	}
	if err := os.Rename(stage, dst); err != nil {
		return fmt.Errorf("publish export: %w", err)
	}
	return nil
}
