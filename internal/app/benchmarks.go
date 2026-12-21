package app

import (
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// SHA-256 of the reviewed SHA256SUMS, never supplied by the source checkout.
const benchmarkPin = "6191c13494186ecf936de7e2e676a48d6c86afd9b7bb76e1fef52e82599fbdf8"

func cmdLoadBenchmarks(args []string, deps Deps) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: dfs-eval load-benchmarks <source-tree> <new-directory>")
	}
	info, err := os.Lstat(args[0])
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a benchmark directory, not a link or file")
	}
	root, err := os.OpenRoot(args[0])
	if err != nil {
		return err
	}
	defer root.Close()
	if err := loadBenchmarkTree(root.FS(), args[1], benchmarkPin); err != nil {
		return err
	}
	fmt.Fprintf(deps.Stdout, "loaded benchmarks sha256:%s into %s\n", benchmarkPin, args[1])
	return nil
}

// Hash the same bytes that will be written. No second read from a mutable checkout.
func loadBenchmarkTree(tree fs.FS, dst, pin string) error {
	data := map[string][]byte{}
	remaining := int64(64 << 20)
	err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || strings.ContainsAny(name, "\r\n\\") || len(data) >= 4096 {
			return fmt.Errorf("invalid benchmark entry %q", name)
		}
		f, err := tree.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, remaining+1))
		if err != nil {
			return err
		}
		remaining -= int64(len(b))
		if remaining < 0 {
			return fmt.Errorf("benchmark snapshot exceeds size limit")
		}
		data[name] = b
		return nil
	})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(data))
	for name := range data {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(data[name]), name)
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != pin {
		return fmt.Errorf("benchmark inventory mismatch: expected sha256:%s", pin)
	}
	return writeBenchmarkTree(dst, names, data)
}

func writeBenchmarkTree(dst string, names []string, data map[string][]byte) error {
	if err := os.Mkdir(dst, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range names {
		path := filepath.FromSlash(name)
		if err := root.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		mode := fs.FileMode(0644)
		if strings.HasSuffix(name, "/verify") || strings.HasSuffix(name, "/bin/dfs-cli") {
			mode = 0755
		}
		f, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, err = f.Write(data[name])
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}
