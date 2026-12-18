package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"dfs-eval/internal/report"
	"dfs-eval/internal/store"
)

func storeCLI(ctx context.Context, args []string, out io.Writer) (err error) {
	usage := errors.New("usage: store init|status|verify <root> | store import <root> <legacy-dir> | store export <root> <sequence> <new-dir>")
	if len(args) < 2 {
		return usage
	}
	op, root := args[0], args[1]
	n, ok := map[string]int{"init": 2, "status": 2, "verify": 2, "import": 3, "export": 4}[op]
	if !ok || n != len(args) {
		return usage
	}
	var s store.Store
	if op == "init" {
		s, err = store.OpenStore(ctx, root)
	} else if op == "import" {
		var src string
		src, err = filepath.Abs(args[2])
		if err != nil {
			return err
		}
		src, err = filepath.EvalSymlinks(src)
		if err != nil {
			return err
		}
		root, err = filepath.Abs(root)
		if err != nil {
			return err
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}
		for _, pair := range [][2]string{{src, root}, {root, src}} {
			if rel, e := filepath.Rel(pair[0], pair[1]); e == nil && filepath.IsLocal(rel) {
				return errors.New("legacy and store roots overlap")
			}
		}
		args[2] = src
		s, err = store.OpenStore(ctx, root)
	} else {
		s, err = store.Inspect(ctx, root)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	enc := json.NewEncoder(out)
	switch op {
	case "verify":
		if err := s.Verify(ctx); err != nil {
			return err
		}
	case "import":
		dir, err := os.OpenRoot(args[2])
		if err != nil {
			return err
		}
		seq, importErr := s.ImportLegacy(ctx, dir.FS(), report.Origin(args[2]))
		if err := errors.Join(importErr, dir.Close()); err != nil {
			return err
		}
		return enc.Encode(map[string]int64{"sequence": seq})
	case "export":
		seq, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return err
		}
		return s.Export(ctx, seq, args[3])
	}
	status, err := s.Status(ctx)
	if err != nil {
		return err
	}
	return enc.Encode(status)
}
