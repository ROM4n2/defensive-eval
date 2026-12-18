package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"dfs-eval/internal/core"
	"dfs-eval/internal/store"
)

func TestCLIStoreRecoveryAndExport(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "database")
	cmd := func(op string, args ...string) ([]byte, error) {
		var b bytes.Buffer
		err := run(append([]string{"store", op, db}, args...), &b, &b)
		return b.Bytes(), err
	}
	if _, err := cmd("init"); err != nil {
		t.Fatalf("init: %v", err)
	}

	// Finalize one real vNext trial directly in the store, then verify/status/export via CLI.
	s, err := store.OpenStore(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()
	plan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"ok"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a"},"binding":{"timeout_ms":1000,"environment":"box:1","max_nano_usd":"0"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(t.Context(), plan, "run-store-export")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.Claim(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	cost, dur := int64(0), int64(17)
	dec, err := core.DecideAttempt(core.Facts{
		Trial:    lease.TrialID,
		Attempt:  lease.Token,
		Task:     plan.Cells[0].TaskID,
		System:   plan.Cells[0].SubjectID,
		Rule:     plan.Cells[0].AssessmentID,
		Signal:   "completed",
		Duration: &dur,
		Charges:  []core.Charge{{Request: "zero", Cost: &cost}},
		Findings: core.Findings{
			Attempt:        lease.Token,
			Rule:           plan.Cells[0].AssessmentID,
			Evidence:       []string{"proof.json"},
			Target:         true,
			RegressionFree: true,
			Constraints:    true,
		},
	}, core.Policy{Limit: 0, Timeout: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finalize(t.Context(), lease, store.Finalization{
		Decision:  dec,
		Artifacts: map[string][]byte{"proof.json": []byte(`{"ok":true}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true

	if _, err := cmd("verify"); err != nil {
		t.Fatalf("verify: %v", err)
	}
	statusRaw, err := cmd("status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var st struct{ Sequence, Done int }
	if err := json.Unmarshal(statusRaw, &st); err != nil || st.Sequence != 1 || st.Done != 1 {
		t.Fatalf("unexpected status %s %v", statusRaw, err)
	}

	dst := filepath.Join(dir, "export")
	if _, err := cmd("export", "1", dst); err != nil {
		t.Fatalf("export: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "artifacts", "proof.json")); err != nil {
		t.Fatalf("missing exported artifact: %v", err)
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
		t.Fatal("corrupt export accepted")
	}
}
