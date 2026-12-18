package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestStoreExclusiveLockAndWALReopenDedupe(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Second concurrent writer must fail with ErrOwned.
	if _, err := Open(dir); !errors.Is(err, ErrOwned) {
		t.Fatalf("expected ErrOwned on second writer, got %v", err)
	}

	ctx := t.Context()
	capVal := int64(500_000_000)
	run := RunRecord{
		ID:              "run-1",
		Name:            "smoke",
		ConfigDigest:    "cfg-sha",
		MaxTotalNanoUSD: &capVal,
		Status:          "running",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if err := s.CreateRun(ctx, run); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// Idempotent duplicate CreateRun succeeds.
	if err := s.CreateRun(ctx, run); err != nil {
		t.Fatalf("idempotent CreateRun: %v", err)
	}

	cost1 := int64(1_250_000)
	tr := TrialRecord{
		RunID:      "run-1",
		TaskID:     "task-a",
		Variant:    "base",
		Repeat:     1,
		Status:     "passed",
		DurationMS: 420,
		CostNanoUSD: &cost1,
		FinishedAt: time.Now().UTC(),
	}
	if err := s.RecordTrial(ctx, tr); err != nil {
		t.Fatalf("RecordTrial: %v", err)
	}
	// Re-entry must deduplicate (absolute progress semantics).
	if err := s.RecordTrial(ctx, tr); err != nil {
		t.Fatalf("RecordTrial duplicate: %v", err)
	}
	if err := s.AppendCharge(ctx, ChargeRow{
		RunID:          "run-1",
		TaskID:         "task-a",
		Variant:        "base",
		Repeat:         1,
		LocalRequestID: "req-1",
		Protocol:       "openai-chat",
		RequestedModel: "gpt-4o",
		InputTokens:    100,
		OutputTokens:   50,
		CostNanoUSD:    &cost1,
		StatusCode:     200,
		DurationMS:     120,
	}); err != nil {
		t.Fatalf("AppendCharge: %v", err)
	}

	// Concurrent readers + writer under -race must succeed without SQLITE_BUSY.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 10 {
				if _, err := s.LoadRun(ctx, "run-1"); err != nil {
					errCh <- fmt.Errorf("reader %d/%d: %w", id, j, err)
					return
				}
				if _, err := s.ListRuns(ctx); err != nil {
					errCh <- fmt.Errorf("list %d/%d: %w", id, j, err)
					return
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 2; j <= 10; j++ {
			c := int64(100_000)
			if err := s.RecordTrial(ctx, TrialRecord{
				RunID:       "run-1",
				TaskID:      "task-a",
				Variant:     "overlay",
				Repeat:      j,
				Status:      "passed",
				CostNanoUSD: &c,
				FinishedAt:  time.Now().UTC(),
			}); err != nil {
				errCh <- fmt.Errorf("writer %d: %w", j, err)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening after Close must succeed (lock released) and recover exact totals.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	snap, err := s2.LoadRun(ctx, "run-1")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if len(snap.Trials) != 10 {
		t.Fatalf("expected 10 deduplicated trials, got %d", len(snap.Trials))
	}
	if len(snap.Charges) != 1 {
		t.Fatalf("expected 1 charge, got %d", len(snap.Charges))
	}
	summaries, err := s2.ListRuns(ctx)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ListRuns: %v %+v", err, summaries)
	}
	wantTotal := int64(1_250_000 + 9*100_000)
	if summaries[0].TotalCostNanoUSD != wantTotal || summaries[0].PassedTrials != 10 {
		t.Fatalf("unexpected summary: %+v (want cost=%d)", summaries[0], wantTotal)
	}
}

func TestBlobIntegrityAndCorruptionDetection(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	data := []byte("--- a/x.py\n+++ b/x.py\n")
	digest, err := s.PutBlob(data)
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	got, err := s.GetBlob(digest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("GetBlob mismatch: err=%v got=%q", err, got)
	}
	// Idempotent put returns same digest.
	digest2, err := s.PutBlob(data)
	if err != nil || digest2 != digest {
		t.Fatalf("idempotent PutBlob: %q err=%v", digest2, err)
	}

	// Tamper blob bytes on disk -> must fail with ErrBlobCorrupt.
	blobPath := filepath.Join(dir, "blobs", digest)
	if err := os.Chmod(blobPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, bytes.Repeat([]byte("X"), len(data)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBlob(digest); !errors.Is(err, ErrBlobCorrupt) {
		t.Fatalf("expected ErrBlobCorrupt on tampered blob, got %v", err)
	}
}

func TestRecordRescoreDoesNotMutateOriginalTrialOrCharges(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := t.Context()
	if err := s.CreateRun(ctx, RunRecord{ID: "r1", Name: "rescore-test", Status: "done", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	origCost := int64(2_000_000)
	if err := s.RecordTrial(ctx, TrialRecord{
		RunID: "r1", TaskID: "t1", Variant: "v1", Repeat: 1, Status: "passed", CostNanoUSD: &origCost, FinishedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendCharge(ctx, ChargeRow{
		RunID: "r1", TaskID: "t1", Variant: "v1", Repeat: 1, LocalRequestID: "req-1", Protocol: "anthropic-messages", CostNanoUSD: &origCost, StatusCode: 200,
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.RecordRescore(ctx, RescoreRecord{
		RunID: "r1", TaskID: "t1", Variant: "v1", Repeat: 1,
		ScorerName: "strict-v2", Status: "failed", FailureReason: "new hidden assertion", DurationMS: 90,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RecordRescore: %v", err)
	}

	snap, err := s.LoadRun(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Trials[0].Status != "passed" || snap.Trials[0].CostNanoUSD == nil || *snap.Trials[0].CostNanoUSD != origCost {
		t.Fatalf("rescore mutated original trial: %+v", snap.Trials[0])
	}
	if len(snap.Charges) != 1 || *snap.Charges[0].CostNanoUSD != origCost {
		t.Fatalf("rescore mutated charges: %+v", snap.Charges)
	}
	if len(snap.Rescores) != 1 || snap.Rescores[0].Status != "failed" || snap.Rescores[0].ScorerName != "strict-v2" {
		t.Fatalf("unexpected rescore rows: %+v", snap.Rescores)
	}
}
