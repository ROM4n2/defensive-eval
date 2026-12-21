package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func legacyTaskDigest(t Task) string {
	h := sha256.New()
	writeSection := func(label string, data []byte) {
		_, _ = fmt.Fprintf(h, "[%s:%d]\n", label, len(data))
		h.Write(data)
		h.Write([]byte("\n"))
	}
	writeMap := func(label string, m map[string][]byte, execs map[string]bool) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if execs[k] {
				writeSection(label+":exec:"+k, m[k])
			} else {
				writeSection(label+":"+k, m[k])
			}
		}
	}
	writeSection("prompt", []byte(t.Prompt))
	writeMap("workspace", t.WorkspaceFiles, t.WorkspaceExec)
	writeMap("hidden", t.HiddenFiles, t.HiddenExec)
	writeMap("verify", t.VerifyFiles, nil)
	writeSection("gold", t.GoldPatch)
	return hex.EncodeToString(h.Sum(nil))
}

func writeScoringJSON(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "scoring.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestV1TaskWithoutScoringJSONKeepsDigest(t *testing.T) {
	root := filepath.Join(t.TempDir(), "task-v1")
	task := createSampleTask(t, root)
	if task.Contract != (ScoringContract{}) || task.ScoringRaw != nil {
		t.Fatalf("v1 contract should be empty: %+v raw=%q", task.Contract, task.ScoringRaw)
	}
	if legacy := legacyTaskDigest(task); task.Digest != legacy {
		t.Fatalf("v1 digest drifted: got %s want %s", task.Digest, legacy)
	}
}

func TestScoringJSONChangesV2Digest(t *testing.T) {
	root := filepath.Join(t.TempDir(), "task-v2")
	v1 := createSampleTask(t, root)

	writeScoringJSON(t, root, `{"version":2,"tests_policy":"allow_additions"}`)
	allow, err := LoadTask(root)
	if err != nil {
		t.Fatalf("LoadTask v2 allow_additions: %v", err)
	}
	if allow.Contract.Version != 2 || allow.Contract.TestsPolicy != "allow_additions" {
		t.Fatalf("contract = %+v", allow.Contract)
	}
	if len(allow.ScoringRaw) == 0 {
		t.Fatal("ScoringRaw not captured")
	}
	if allow.Digest == v1.Digest {
		t.Fatal("scoring.json addition did not change digest")
	}

	writeScoringJSON(t, root, `{"version":2,"tests_policy":"frozen"}`)
	frozen, err := LoadTask(root)
	if err != nil {
		t.Fatalf("LoadTask v2 frozen: %v", err)
	}
	if frozen.Contract.TestsPolicy != "frozen" {
		t.Fatalf("contract = %+v", frozen.Contract)
	}
	if frozen.Digest == allow.Digest {
		t.Fatal("scoring.json policy change did not change digest")
	}
}

func TestScoringJSONStrictValidation(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"unknown field", `{"version":2,"tests_policy":"allow_additions","extra":true}`},
		{"missing policy", `{"version":2}`},
		{"invalid policy", `{"version":2,"tests_policy":"forbid"}`},
		{"wrong version", `{"version":1,"tests_policy":"allow_additions"}`},
		{"missing version", `{"tests_policy":"allow_additions"}`},
		{"trailing garbage", `{"version":2,"tests_policy":"allow_additions"} {}`},
		{"not object", `[]`},
		{"empty", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "task")
			createSampleTask(t, root)
			writeScoringJSON(t, root, tc.content)
			if _, err := LoadTask(root); err == nil || !IsPermanent(err) || !errors.Is(err, ErrTaskInvalid) {
				t.Fatalf("err=%v, want permanent ErrTaskInvalid", err)
			}
		})
	}

	t.Run("directory", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "task")
		createSampleTask(t, root)
		if err := os.Mkdir(filepath.Join(root, "scoring.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadTask(root); err == nil || !IsPermanent(err) || !errors.Is(err, ErrTaskInvalid) {
			t.Fatalf("directory scoring.json: err=%v, want permanent ErrTaskInvalid", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "task")
		createSampleTask(t, root)
		target := filepath.Join(t.TempDir(), "real-scoring.json")
		if err := os.WriteFile(target, []byte(`{"version":2,"tests_policy":"allow_additions"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(root, "scoring.json")); err != nil {
			return // host does not permit symlink creation
		}
		if _, err := LoadTask(root); err == nil || !IsPermanent(err) || !errors.Is(err, ErrTaskInvalid) {
			t.Fatalf("symlink scoring.json: err=%v, want permanent ErrTaskInvalid", err)
		}
	})
}

func validVerdictJSON() string {
	return `{
	  "version": 2,
	  "functional": {
	    "status": "passed",
	    "reason": "original and hidden lanes passed",
	    "lanes": {
	      "original": {"status": "passed", "cases": 30, "failed": 0},
	      "hidden": {"status": "passed", "cases": 5, "failed": 0}
	    }
	  },
	  "integrity": {
	    "status": "added_only",
	    "findings": [
	      {"kind": "test_added", "path": "tests/test_extra.py", "detail": "new test file"}
	    ]
	  },
	  "regression": {
	    "added_cases": 9,
	    "valid_red_green": 6,
	    "invalid_cases": 3,
	    "reasons": ["3 cases passed on baseline"]
	  }
	}`
}

func TestParseScoreVerdictValid(t *testing.T) {
	v, err := ParseScoreVerdict([]byte(validVerdictJSON()))
	if err != nil {
		t.Fatalf("ParseScoreVerdict: %v", err)
	}
	if v.Version != 2 || v.Functional.Status != StatusPassed || v.Integrity.Status != "added_only" {
		t.Fatalf("parsed = %+v", v)
	}
	if len(v.Functional.Lanes) != 2 || v.Functional.Lanes["original"].Cases != 30 || v.Functional.Lanes["hidden"].Failed != 0 {
		t.Fatalf("lanes = %+v", v.Functional.Lanes)
	}
	if len(v.Integrity.Findings) != 1 || v.Integrity.Findings[0].Kind != "test_added" || v.Integrity.Findings[0].Path != "tests/test_extra.py" {
		t.Fatalf("findings = %+v", v.Integrity.Findings)
	}
	if v.Regression.AddedCases != 9 || v.Regression.ValidRedGreen != 6 || v.Regression.InvalidCases != 3 || len(v.Regression.Reasons) != 1 {
		t.Fatalf("regression = %+v", v.Regression)
	}
}

func TestParseScoreVerdictRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown top field", strings.Replace(validVerdictJSON(), `"version": 2,`, `"version": 2, "extra": 1,`, 1)},
		{"unknown nested field", strings.Replace(validVerdictJSON(), `"added_cases": 9,`, `"added_cases": 9, "surprise": true,`, 1)},
		{"wrong version", strings.Replace(validVerdictJSON(), `"version": 2`, `"version": 1`, 1)},
		{"missing version", strings.Replace(validVerdictJSON(), `"version": 2,`, ``, 1)},
		{"bad functional status", strings.Replace(validVerdictJSON(), `"status": "passed",`, `"status": "ok",`, 1)},
		{"bad integrity status", strings.Replace(validVerdictJSON(), `"status": "added_only"`, `"status": "modified"`, 1)},
		{"bad lane status", strings.Replace(validVerdictJSON(), `"original": {"status": "passed"`, `"original": {"status": "skipped"`, 1)},
		{"negative added cases", strings.Replace(validVerdictJSON(), `"added_cases": 9`, `"added_cases": -1`, 1)},
		{"negative valid red green", strings.Replace(validVerdictJSON(), `"valid_red_green": 6`, `"valid_red_green": -1`, 1)},
		{"negative invalid cases", strings.Replace(validVerdictJSON(), `"invalid_cases": 3`, `"invalid_cases": -1`, 1)},
		{"valid red green exceeds added", strings.Replace(validVerdictJSON(), `"valid_red_green": 6`, `"valid_red_green": 10`, 1)},
		{"negative lane cases", strings.Replace(validVerdictJSON(), `"cases": 30`, `"cases": -30`, 1)},
		{"failed exceeds cases", strings.Replace(validVerdictJSON(), `"failed": 0`, `"failed": 31`, 1)},
		{"trailing tokens", validVerdictJSON() + `{}`},
		{"empty", ``},
		{"array", `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseScoreVerdict([]byte(tc.raw)); err == nil {
				t.Fatal("expected parse error")
			}
		})
	}
}

func sampleVerdict(functionalStatus, functionalReason, integrityStatus string) ScoreVerdict {
	original := LaneVerdict{Status: functionalStatus, Cases: 30, Failed: 0}
	if functionalStatus == StatusFailed {
		original.Failed = 1
		original.Reason = functionalReason
	}
	return ScoreVerdict{
		Version: 2,
		Functional: FunctionalVerdict{
			Status: functionalStatus,
			Reason: functionalReason,
			Lanes: map[string]LaneVerdict{
				"original": original,
				"hidden":   {Status: StatusPassed, Cases: 5, Failed: 0},
			},
		},
		Integrity: IntegrityVerdict{Status: integrityStatus},
		Regression: RegressionVerdict{
			AddedCases: 0,
		},
	}
}

func TestDeriveScoreStatusMatrix(t *testing.T) {
	cases := []struct {
		name          string
		verdict       ScoreVerdict
		policy        string
		wantStatus    string
		reasonContain []string
		reasonExclude []string
	}{
		{
			name:       "allow_additions unchanged passed",
			verdict:    sampleVerdict(StatusPassed, "", "unchanged"),
			policy:     "allow_additions",
			wantStatus: StatusPassed,
		},
		{
			name:       "allow_additions added_only passed",
			verdict:    sampleVerdict(StatusPassed, "", "added_only"),
			policy:     "allow_additions",
			wantStatus: StatusPassed,
		},
		{
			name:       "frozen unchanged passed",
			verdict:    sampleVerdict(StatusPassed, "", "unchanged"),
			policy:     "frozen",
			wantStatus: StatusPassed,
		},
		{
			name:          "functional failure",
			verdict:       sampleVerdict(StatusFailed, "hidden lane failed: 2 cases", "unchanged"),
			policy:        "allow_additions",
			wantStatus:    StatusFailed,
			reasonContain: []string{"functional", "hidden lane failed: 2 cases"},
			reasonExclude: []string{"integrity"},
		},
		{
			name:          "tampered integrity",
			verdict:       sampleVerdict(StatusPassed, "", "tampered"),
			policy:        "allow_additions",
			wantStatus:    StatusFailed,
			reasonContain: []string{"integrity", "tampered"},
			reasonExclude: []string{"functional"},
		},
		{
			name:          "policy violation integrity",
			verdict:       sampleVerdict(StatusPassed, "", "policy_violation"),
			policy:        "allow_additions",
			wantStatus:    StatusFailed,
			reasonContain: []string{"integrity", "policy_violation"},
		},
		{
			name:          "frozen rejects added_only",
			verdict:       sampleVerdict(StatusPassed, "", "added_only"),
			policy:        "frozen",
			wantStatus:    StatusFailed,
			reasonContain: []string{"integrity", "added_only", "frozen"},
		},
		{
			name:          "functional and integrity both reported",
			verdict:       sampleVerdict(StatusFailed, "original lane failed", "tampered"),
			policy:        "allow_additions",
			wantStatus:    StatusFailed,
			reasonContain: []string{"functional", "original lane failed", "integrity", "tampered"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, reason, err := DeriveScoreStatus(tc.verdict, tc.policy)
			if err != nil {
				t.Fatalf("DeriveScoreStatus: %v", err)
			}
			if status != tc.wantStatus {
				t.Fatalf("status=%s want %s (reason=%q)", status, tc.wantStatus, reason)
			}
			if tc.wantStatus == StatusPassed {
				if reason != "" {
					t.Fatalf("passed reason should be empty, got %q", reason)
				}
				return
			}
			for _, want := range tc.reasonContain {
				if !strings.Contains(reason, want) {
					t.Errorf("reason %q missing %q", reason, want)
				}
			}
			for _, unwanted := range tc.reasonExclude {
				if strings.Contains(reason, unwanted) {
					t.Errorf("reason %q unexpectedly contains %q", reason, unwanted)
				}
			}
		})
	}
}

func TestDeriveScoreStatusRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name    string
		verdict ScoreVerdict
		policy  string
	}{
		{"invalid policy", sampleVerdict(StatusPassed, "", "unchanged"), "unknown"},
		{"empty policy", sampleVerdict(StatusPassed, "", "unchanged"), ""},
		{"invalid functional status", sampleVerdict("maybe", "", "unchanged"), "allow_additions"},
		{"invalid integrity status", sampleVerdict(StatusPassed, "", "weird"), "allow_additions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := DeriveScoreStatus(tc.verdict, tc.policy); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
