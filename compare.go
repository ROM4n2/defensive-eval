package main

import (
	"dfs-eval/internal/report"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func readSnapshot(dir string) (report.Snapshot, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return report.Snapshot{}, err
	}
	s, err := report.ReadLegacy(r.FS(), report.Origin(dir))
	return s, errors.Join(err, r.Close())
}
func compareCLI(args []string) error {
	if len(args) != 4 || args[2] != "--out" {
		return errors.New("usage: compare <left> <right> --out <new-dir>")
	}
	out, err := filepath.Abs(args[3])
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(out))
	if err != nil {
		return err
	}
	out = filepath.Join(parent, filepath.Base(out))
	for _, src := range args[:2] {
		root, err := filepath.Abs(src)
		if err != nil {
			return err
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, out)
		if err == nil && filepath.IsLocal(rel) {
			return errors.New("output overlaps source")
		}
	}
	l, err := readSnapshot(args[0])
	if err != nil {
		return err
	}
	r, err := readSnapshot(args[1])
	if err != nil {
		return err
	}
	c, err := report.Compare(l, r, report.ComparisonSpec{})
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.Mkdir(out, 0700); err != nil {
		return fmt.Errorf("create new output: %w", err)
	}
	if err := os.WriteFile(filepath.Join(out, "comparison.json"), raw, 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "comparison.md"), []byte(c.Markdown()), 0600)
}
