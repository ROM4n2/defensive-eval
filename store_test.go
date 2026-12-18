package main

import (
	"bytes"
	"dfs-eval/internal/report"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCLIStoreRecovery(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "database")
	source := filepath.Join(dir, "legacy")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"trials.json":    `[{"trial_key":"t","experiment_digest":"e","task_digest":"q","task_id":"id","group":"A","repeat":1}]`,
		"verdicts.jsonl": `{"trial_key":"t","experiment_digest":"e","task_digest":"q","task_id":"id","group":"A","repeat":1,"attempt":1,"status":"SUCCESS","agent_cost_nano_usd":19,"agent_duration_ms":17}`,
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := func(op string, args ...string) ([]byte, error) {
		var b bytes.Buffer
		err := run(append([]string{"store", op, db}, args...), &b, &b)
		return b.Bytes(), err
	}
	for _, op := range []string{"init", "import", "import", "verify", "status"} {
		var args []string
		if op == "import" {
			args = []string{source}
		}
		data, err := cmd(op, args...)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if op == "status" {
			var s struct{ Sequence, Imports int }
			if err := json.Unmarshal(data, &s); err != nil || s.Sequence != 1 || s.Imports != 1 {
				t.Fatalf("duplicate import %s %v", data, err)
			}
		}
	}
	dst := filepath.Join(dir, "export")
	if _, err := cmd("export", "1", dst); err != nil {
		t.Fatal(err)
	}
	left, err := readSnapshot(source)
	if err != nil {
		t.Fatal(err)
	}
	right, err := readSnapshot(dst)
	if err != nil {
		t.Fatal(err)
	}
	c, err := report.Compare(left, right, report.ComparisonSpec{})
	if err != nil || c.Common != 1 || !reflect.DeepEqual(c.Left, c.Right) || *c.Right["A"].Cost != 19 {
		t.Fatalf("replay: %+v %v", c, err)
	}
	if _, err := cmd("export", "1", dst); err == nil {
		t.Fatal("overwrote export")
	}
	files, err := os.ReadDir(filepath.Join(db, "blobs"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no blobs %v", err)
	}
	if err := os.WriteFile(filepath.Join(db, "blobs", files[0].Name()), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd("verify"); err == nil {
		t.Fatal("corrupt blob accepted")
	}
	if _, err := cmd("export", "1", filepath.Join(dir, "bad")); err == nil {
		t.Fatal("corrupt export")
	}
}
