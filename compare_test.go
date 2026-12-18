package main

import (
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/verdict"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLICompareHistoricalRuns(t *testing.T) {
	base := t.TempDir()
	makeDir := func(name string, groups ...manifest.Group) string {
		d := filepath.Join(base, name)
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
		var trials []manifest.TrialSpec
		var lines []byte
		for _, g := range groups {
			s := manifest.TrialSpec{TrialKey: string(g), Group: g, TaskID: "q", ExperimentDigest: "exp", TaskDigest: "task", Repeat: 1}
			trials = append(trials, s)
			v := verdict.Verdict{TrialKey: s.TrialKey, Group: g, TaskID: s.TaskID, TaskDigest: s.TaskDigest, ExperimentDigest: s.ExperimentDigest, Repeat: 1, Attempt: 1, Status: verdict.StatusTaskFailed, PrimaryReason: "DO-NOT-EXPORT", AgentCostNanoUSD: 27}
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(append(lines, raw...), '\n')
		}
		raw, err := json.Marshal(trials)
		if err != nil {
			t.Fatal(err)
		}
		for file, data := range map[string][]byte{"trials.json": raw, "verdicts.jsonl": lines} {
			if err := os.WriteFile(filepath.Join(d, file), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	left := makeDir("left", "A", "B", "C")
	right := makeDir("right", "A", "B")
	compare := func(dest string) error {
		return run([]string{"compare", left, right, "--out", dest}, io.Discard, io.Discard)
	}
	out := filepath.Join(base, "new")
	if err := compare(out); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"comparison.json", "comparison.md"} {
		data, err := os.ReadFile(filepath.Join(out, file))
		if err != nil || strings.Contains(string(data), "DO-NOT-EXPORT") {
			t.Fatalf("unsafe report: %v", err)
		}
		if file == "comparison.json" {
			var c struct {
				Common int
				Right  map[string]struct {
					Cost       int64
					Success    int
					PerSuccess *float64
				}
			}
			if err := json.Unmarshal(data, &c); err != nil || c.Common != 2 || len(c.Right) != 2 || c.Right["A"].Cost != 27 || c.Right["A"].Success != 0 || c.Right["A"].PerSuccess != nil {
				t.Fatalf("wrong common/failed costs %+v %v", c, err)
			}
		}
	}
	if compare(out) == nil || compare(filepath.Join(left, "nested")) == nil {
		t.Fatal("unsafe output accepted")
	}
	right = makeDir("one", "A")
	if err := compare(filepath.Join(base, "single")); err != nil {
		t.Fatal(err)
	}
}
