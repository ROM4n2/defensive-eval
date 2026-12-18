package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestDomainContractRoundTrip(t *testing.T) {
	row := func(id, system, task, kind, signal string) map[string]any {
		return map[string]any{"trial": id, "attempt": id + "-1", "task": task, "system": system, "rule": "r1", "kind": kind, "signal": signal, "limit": 20, "duration": 5, "timeout": 10,
			"observation": map[string]any{"attempt": id + "-1", "rule": "r1", "ref": "independent-" + id, "expected": "accepted", "actual": "accepted"},
			"charges":     []any{map[string]any{"request": "q", "cost": 7}, map[string]any{"request": "q", "cost": 7}}}
	}
	order := row("1", "one", "order", "state", "completed")
	gate := row("2", "two", "order", "state", "gate_blocked")
	cli := row("3", "one", "cli", "exit", "completed")
	cli["observation"].(map[string]any)["expected"] = "2"
	cli["observation"].(map[string]any)["actual"] = "2"
	failed := row("4", "one", "cli", "exit", "completed")
	failed["observation"].(map[string]any)["expected"] = "2"
	failed["observation"].(map[string]any)["actual"] = "0"
	empty := row("5", "one", "code", "engineering", "completed")
	input := []any{order, gate, cli, failed, empty}
	call := func() ([]byte, error) {
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "facts.json")
		if err := os.WriteFile(p, raw, 0600); err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		err = run([]string{"assess", p}, &b, io.Discard)
		return b.Bytes(), err
	}
	raw, err := call()
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Decisions []struct {
			Status                     string
			Delivery, AcceptancePassed bool
			Cost                       int64
		}
		Systems map[string]struct {
			Rate      float64
			Stability *float64
			Cost      int64
		}
	}
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Decisions) != 5 {
		t.Fatalf("invalid assessment %s %v", raw, err)
	}
	for i, want := range []string{"SUCCESS", "GATE_BLOCKED", "SUCCESS", "TASK_FAILED", "INFRA_ERROR"} {
		if got := res.Decisions[i]; got.Status != want || got.Cost != 7 {
			t.Fatalf("row %d: expected %s cost 7 got %+v", i, want, got)
		}
	}
	if res.Decisions[1].Delivery || !res.Decisions[1].AcceptancePassed || res.Systems["one"].Rate != 0.75 || res.Systems["one"].Stability != nil || res.Systems["one"].Cost != 28 {
		t.Fatalf("wrong aggregation %s", raw)
	}
	input = append(input, order)
	if _, err := call(); err == nil {
		t.Fatal("duplicate terminal counted")
	}
}
