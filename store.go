package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"

	"dfs-eval/internal/store"
)

func storeCLI(ctx context.Context, args []string, out io.Writer) (err error) {
	usage := errors.New("usage: store init|status|verify <root> | store export <root> <sequence> <new-dir>")
	if len(args) < 2 {
		return usage
	}
	op, root := args[0], args[1]
	n, ok := map[string]int{"init": 2, "status": 2, "verify": 2, "export": 4}[op]
	if !ok || n != len(args) {
		return usage
	}
	var s store.Store
	if op == "init" {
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
