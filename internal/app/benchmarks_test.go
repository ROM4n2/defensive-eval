package app

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func TestLoadBenchmarksRejectsUnpinnedSource(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "copy")
	var out bytes.Buffer
	if Run([]string{"load-benchmarks", src, dst}, Deps{Stderr: &out}) == 0 || !bytes.Contains(out.Bytes(), []byte("inventory mismatch")) {
		t.Fatalf("expected inventory mismatch: %s", out.String())
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("unexpected destination")
	}
}

func TestLoadBenchmarkTree(t *testing.T) {
	const file = "suite/tasks/example/verify"
	original := []byte("verify fixture\n")
	pin := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(original), file)))
	dst := filepath.Join(t.TempDir(), "snapshot")
	for name, tree := range map[string]fstest.MapFS{
		"changed": {file: {Data: []byte("changed")}},
		"missing": {},
		"extra":   {file: {Data: original}, "other": {}},
		"link":    {file: {Mode: os.ModeSymlink, Data: original}},
	} {
		if err := loadBenchmarkTree(tree, dst, pin); err == nil {
			t.Fatalf("accepted %s", name)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("wrote %s", name)
		}
	}
	tree := fstest.MapFS{file: {Data: original}}
	if err := loadBenchmarkTree(tree, dst, pin); err != nil {
		t.Fatal(err)
	}
	if err := loadBenchmarkTree(tree, dst, pin); err == nil {
		t.Fatal("overwrote destination")
	}
	got, err := os.ReadFile(filepath.Join(dst, file))
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestBenchmarkPin(t *testing.T) {
	b, err := os.ReadFile("../../docs/benchmarks/SHA256SUMS")
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != benchmarkPin {
		t.Fatalf("pin differs from reviewed manifest: %v", err)
	}
}
