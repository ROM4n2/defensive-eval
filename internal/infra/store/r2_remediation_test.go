package store

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func newRun(t *testing.T, s *Store, id string) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.CreateRun(t.Context(), RunRecord{ID: id, Name: id, Status: "running", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
}

func TestAppendChargeSettleUpdatesProtocolAndRequestedModel(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	newRun(t, s, "r")
	ctx := t.Context()

	key := ChargeRow{RunID: "r", TaskID: "t", Variant: "v", Repeat: 1, LocalRequestID: "req-1"}
	intent := key // phase 1: intent row, protocol / model not yet resolved
	if err := s.AppendCharge(ctx, intent); err != nil {
		t.Fatalf("intent: %v", err)
	}
	cost := int64(42)
	settle := key
	settle.Protocol = "anthropic-messages"
	settle.RequestedModel = "claude-sonnet-4-6"
	settle.ServedModel = "claude-sonnet-4-6-20260101"
	settle.InputTokens = 10
	settle.CostNanoUSD = &cost
	settle.StatusCode = 200
	if err := s.AppendCharge(ctx, settle); err != nil {
		t.Fatalf("settle: %v", err)
	}

	snap, err := s.LoadRun(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Charges) != 1 {
		t.Fatalf("want 1 deduplicated charge, got %d", len(snap.Charges))
	}
	got := snap.Charges[0]
	if got.Protocol != "anthropic-messages" || got.RequestedModel != "claude-sonnet-4-6" ||
		got.ServedModel != "claude-sonnet-4-6-20260101" || got.CostNanoUSD == nil || *got.CostNanoUSD != 42 || got.InputTokens != 10 {
		t.Fatalf("settle did not overwrite intent row: %+v", got)
	}
}

func TestLoadRunSnapshotIsConsistentUnderConcurrentWrites(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	newRun(t, s, "r")
	ctx := t.Context()

	const n = 400
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // each iteration commits the trial BEFORE its charge
		defer wg.Done()
		for i := 1; i <= n; i++ {
			tr := TrialRecord{RunID: "r", TaskID: "t", Variant: "v", Repeat: i, Status: "passed", FinishedAt: time.Now().UTC()}
			if err := s.RecordTrial(ctx, tr); err != nil {
				t.Errorf("RecordTrial: %v", err)
				return
			}
			c := ChargeRow{RunID: "r", TaskID: "t", Variant: "v", Repeat: i, LocalRequestID: "req"}
			if err := s.AppendCharge(ctx, c); err != nil {
				t.Errorf("AppendCharge: %v", err)
				return
			}
		}
	}()

	var checked int
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		snap, err := s.LoadRun(ctx, "r")
		if err != nil {
			t.Fatalf("LoadRun: %v", err)
		}
		have := map[int]bool{}
		for _, tr := range snap.Trials {
			have[tr.Repeat] = true
		}
		for _, c := range snap.Charges {
			if !have[c.Repeat] {
				t.Fatalf("torn snapshot: charge repeat=%d has no trial (trials=%d charges=%d)", c.Repeat, len(snap.Trials), len(snap.Charges))
			}
		}
		checked++
	}
	if checked < 2 {
		t.Fatalf("reader ran only %d times; test did not overlap writer", checked)
	}
	final, _ := s.LoadRun(ctx, "r")
	if len(final.Trials) != n || len(final.Charges) != n {
		t.Fatalf("final snapshot trials=%d charges=%d, want %d each", len(final.Trials), len(final.Charges), n)
	}
}

func TestOpenReadOnlyReadsRejectsWritesAndInvalidDigests(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	newRun(t, w, "r")
	digest, err := w.PutBlob([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer ro.Close()
	if snap, err := ro.LoadRun(t.Context(), "r"); err != nil || snap.Run.ID != "r" {
		t.Fatalf("LoadRun via read-only: %+v %v", snap.Run, err)
	}
	if b, err := ro.GetBlob(digest); err != nil || string(b) != "hello" {
		t.Fatalf("GetBlob via read-only: %q %v", b, err)
	}

	writes := map[string]error{
		"CreateRun":       ro.CreateRun(t.Context(), RunRecord{ID: "x"}),
		"UpdateRunStatus": ro.UpdateRunStatus(t.Context(), "r", "done"),
		"RecordTrial":     ro.RecordTrial(t.Context(), TrialRecord{RunID: "r"}),
		"AppendCharge":    ro.AppendCharge(t.Context(), ChargeRow{RunID: "r"}),
		"RecordRescore":   ro.RecordRescore(t.Context(), RescoreRecord{RunID: "r"}),
	}
	for name, err := range writes {
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s on read-only store: err=%v, want ErrReadOnly", name, err)
		}
	}
	if _, err := ro.PutBlob([]byte("x")); !errors.Is(err, ErrReadOnly) {
		t.Errorf("PutBlob on read-only store: err=%v, want ErrReadOnly", err)
	}

	for _, bad := range []string{"../../etc/passwd", "..", "", "ZZ", digest + "00", "../" + digest} {
		if _, err := ro.GetBlob(bad); !errors.Is(err, ErrInvalidDigest) {
			t.Errorf("GetBlob(%q) err=%v, want ErrInvalidDigest", bad, err)
		}
	}
}
