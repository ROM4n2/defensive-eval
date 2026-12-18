package report_test

import (
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/report"
	"dfs-eval/internal/verdict"
	"encoding/json"
	"testing"
	"testing/fstest"
)

func TestLegacyReadOnlySnapshot(t *testing.T) {
	trials := makeTrials("q")
	raw, err := json.Marshal(trials)
	if err != nil {
		t.Fatal(err)
	}
	v := makeVerdict("q", manifest.GroupA, verdict.StatusSuccess, 42, "private")
	line, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	src := fstest.MapFS{"trials.json": {Data: raw, Mode: 0444}, "verdicts.jsonl": {Data: []byte(string(line) + "\n" + string(line)), Mode: 0444}}
	a, err := report.ReadLegacy(src, "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := report.ReadLegacy(src, "b")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Verdicts) != 1 || len(a.Trials) != 3 || a.ID == b.ID || a.Verdicts[v.TrialKey].AgentCostNanoUSD != 42 || len(a.Unknown) == 0 || len(src) != 2 {
		t.Fatalf("bad snapshot %+v", a)
	}
	v.TaskDigest = "wrong"
	src["verdicts.jsonl"].Data, err = json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := report.ReadLegacy(src, "a"); err == nil {
		t.Fatal("accepted conflicting identity")
	}
}
