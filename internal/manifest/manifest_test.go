package manifest_test

import (
	"fmt"
	"strings"
	"testing"

	"dfs-eval/internal/manifest"
)

func validSampleManifest() manifest.Manifest {
	return manifest.Manifest{
		SchemaVersion: "v1",
		Mode:          manifest.ModeSample,
		Seed:          42,
		Repeats:       1,
		Model: manifest.ModelSpec{
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			ReasoningEffort: "high",
			PiVersion:       "1.10.0",
			HarborVersion:   "0.9.0",
		},
		Environment: manifest.EnvironmentSpec{
			BaseImageDigest:    "sha256:baseimg",
			InstructionsDigest: "sha256:instr",
			Tools:              []string{"bash", "read", "write", "edit"},
			Permissions:        []string{"workspace-write"},
		},
		DFSSnapshot: manifest.DFSSnapshot{
			SkillsVersion: "4.1.0",
			SkillsDigest:  "sha256:e7ee1a4",
			CLIVersion:    "4.2.3",
			CLIDigest:     "sha256:dfscli",
			HooksDigest:   "sha256:hooks",
		},
		Budget: manifest.Budget{
			TimeoutSeconds: 900,
			MaxCostNanoUSD: 5_000_000_000, // $5.00
		},
		PriceTable: manifest.PriceTable{
			Version:                "2026-12-16",
			Currency:               "USD",
			InputPer1MNanoUSD:      3_000_000_000,
			OutputPer1MNanoUSD:     15_000_000_000,
			CacheReadPer1MNanoUSD:  300_000_000,
			CacheWritePer1MNanoUSD: 3_750_000_000,
		},
		Verifier: manifest.VerifierSpec{
			Version: "v1.0.0",
			Digest:  "sha256:verifier-v1",
		},
		Tasks: []manifest.TaskSpec{
			{
				ID:                 "task-1",
				Source:             manifest.SourceOwned,
				Category:           manifest.CategoryLocalFix,
				BaselineSHA:        "abc1234",
				PromptDigest:       "sha256:prompt1",
				ExistingTests:      []string{"go test ./..."},
				HiddenVerifierHash: "sha256:hidden1",
				HardConstraints:    []string{"no-network"},
				ReferenceFixDigest: "sha256:ref1",
				CEntry:             "dfs-debug",
			},
		},
	}
}

func validFormalManifest() manifest.Manifest {
	m := validSampleManifest()
	m.Mode = manifest.ModeFormal
	specs := []struct {
		id  string
		src manifest.TaskSource
		cat manifest.TaskCategory
	}{
		{"t1", manifest.SourceOwned, manifest.CategoryLocalFix},
		{"t2", manifest.SourceOwned, manifest.CategoryCrossFileFix},
		{"t3", manifest.SourceOwned, manifest.CategoryCompat},
		{"t4", manifest.SourceOwned, manifest.CategoryBoundary},
		{"t5", manifest.SourceExternal, manifest.CategoryLocalFix},
		{"t6", manifest.SourceExternal, manifest.CategoryCrossFileFix},
		{"t7", manifest.SourceExternal, manifest.CategoryCompat},
		{"t8", manifest.SourceExternal, manifest.CategoryBoundary},
	}
	m.Tasks = make([]manifest.TaskSpec, 0, len(specs))
	for _, s := range specs {
		m.Tasks = append(m.Tasks, manifest.TaskSpec{
			ID:                 s.id,
			Source:             s.src,
			Category:           s.cat,
			BaselineSHA:        "sha-" + s.id,
			PromptDigest:       "prompt-" + s.id,
			ExistingTests:      []string{"test-" + s.id},
			HiddenVerifierHash: "hidden-" + s.id,
			HardConstraints:    []string{"no-net"},
			ReferenceFixDigest: "ref-" + s.id,
			CEntry:             "dfs-debug",
		})
	}
	return m
}

func TestCompileDeterministicReplayAndGroupIsolation(t *testing.T) {
	m := validSampleManifest()
	trials1, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	trials2, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("second Compile failed: %v", err)
	}
	if len(trials1) != 3 {
		t.Fatalf("expected 3 trials (A, B, C), got %d", len(trials1))
	}
	seenGroups := map[manifest.Group]bool{}
	seenKeys := map[string]bool{}
	var trialB, trialC manifest.TrialSpec
	for i := range trials1 {
		if trials1[i].TrialKey != trials2[i].TrialKey {
			t.Fatalf("trial %d not deterministic: %s != %s", i, trials1[i].TrialKey, trials2[i].TrialKey)
		}
		if trials1[i].Group != trials2[i].Group {
			t.Fatalf("group order not deterministic: %s != %s", trials1[i].Group, trials2[i].Group)
		}
		if len(trials1[i].GroupOrder) != 3 {
			t.Fatalf("expected recorded group order of length 3, got %v", trials1[i].GroupOrder)
		}
		seenGroups[trials1[i].Group] = true
		if seenKeys[trials1[i].TrialKey] {
			t.Fatalf("duplicate trial key: %s", trials1[i].TrialKey)
		}
		seenKeys[trials1[i].TrialKey] = true
		switch trials1[i].Group {
		case manifest.GroupA:
			if trials1[i].DFSEnabled || trials1[i].DFSSnapshot != nil || trials1[i].EntrySkill != "" {
				t.Fatalf("group A leaked DFS or entry skill: %+v", trials1[i])
			}
		case manifest.GroupB:
			trialB = trials1[i]
			if !trials1[i].DFSEnabled || trials1[i].DFSSnapshot == nil || trials1[i].EntrySkill != "" {
				t.Fatalf("group B invalid DFS/entry config: %+v", trials1[i])
			}
		case manifest.GroupC:
			trialC = trials1[i]
			if !trials1[i].DFSEnabled || trials1[i].DFSSnapshot == nil || trials1[i].EntrySkill != "dfs-debug" {
				t.Fatalf("group C invalid DFS/entry config: %+v", trials1[i])
			}
		}
	}
	if len(seenGroups) != 3 {
		t.Fatalf("expected A, B, C each once, got %v", seenGroups)
	}
	if *trialB.DFSSnapshot != *trialC.DFSSnapshot {
		t.Fatalf("B and C DFS snapshots differ: %+v vs %+v", trialB.DFSSnapshot, trialC.DFSSnapshot)
	}
	if trialB.Budget != trialC.Budget || trialB.Model.ModelID != trialC.Model.ModelID || trialB.Verifier != trialC.Verifier {
		t.Fatalf("B and C differ outside entry skill")
	}
}

func TestCompileDigestChangesOnBudgetOrVerifierChange(t *testing.T) {
	base := validSampleManifest()
	baseTrials, err := manifest.Compile(base)
	if err != nil {
		t.Fatalf("base compile failed: %v", err)
	}

	diffBudget := validSampleManifest()
	diffBudget.Budget.MaxCostNanoUSD++
	budgetTrials, err := manifest.Compile(diffBudget)
	if err != nil {
		t.Fatalf("diffBudget compile failed: %v", err)
	}
	if baseTrials[0].ExperimentDigest == budgetTrials[0].ExperimentDigest {
		t.Fatalf("changing budget must change ExperimentDigest")
	}
	if baseTrials[0].TrialKey == budgetTrials[0].TrialKey {
		t.Fatalf("changing budget must change TrialKey")
	}

	diffVerifier := validSampleManifest()
	diffVerifier.Verifier.Version = "v1.0.1"
	verifierTrials, err := manifest.Compile(diffVerifier)
	if err != nil {
		t.Fatalf("diffVerifier compile failed: %v", err)
	}
	if baseTrials[0].ExperimentDigest == verifierTrials[0].ExperimentDigest {
		t.Fatalf("changing verifier version must change ExperimentDigest")
	}
}

func TestCompileRejections(t *testing.T) {
	cases := []struct {
		name    string
		wantErr string
		mutate  func(*manifest.Manifest)
	}{
		{
			name:    "missing c_entry",
			wantErr: "missing c_entry",
			mutate: func(m *manifest.Manifest) {
				m.Tasks[0].CEntry = ""
			},
		},
		{
			name:    "negative budget cost",
			wantErr: "max_cost_nano_usd",
			mutate: func(m *manifest.Manifest) {
				m.Budget.MaxCostNanoUSD = -1
			},
		},
		{
			name:    "zero timeout",
			wantErr: "timeout_seconds",
			mutate: func(m *manifest.Manifest) {
				m.Budget.TimeoutSeconds = 0
			},
		},
		{
			name:    "negative price",
			wantErr: "price_table rates",
			mutate: func(m *manifest.Manifest) {
				m.PriceTable.InputPer1MNanoUSD = -10
			},
		},
		{
			name:    "forced dfs-exec without approved contract",
			wantErr: "approved contract",
			mutate: func(m *manifest.Manifest) {
				m.Tasks[0].CEntry = "dfs-exec"
				m.Tasks[0].ApprovedContract = nil
			},
		},
		{
			name:    "forced dfs-exec contract not visible to all groups",
			wantErr: "approved contract",
			mutate: func(m *manifest.Manifest) {
				m.Tasks[0].CEntry = "dfs-exec"
				m.Tasks[0].ApprovedContract = &manifest.ApprovedContract{
					Digest:             "sha256:contract",
					VisibleToAllGroups: false,
				}
			},
		},
		{
			name:    "duplicate task ids",
			wantErr: "duplicate task id",
			mutate: func(m *manifest.Manifest) {
				m.Tasks = append(m.Tasks, m.Tasks[0])
			},
		},
		{
			name:    "undeclared group override budget",
			wantErr: "undeclared group difference",
			mutate: func(m *manifest.Manifest) {
				m.GroupOverrides = map[manifest.Group]manifest.GroupOverride{
					manifest.GroupC: {
						Budget: &manifest.Budget{TimeoutSeconds: 1800, MaxCostNanoUSD: 5_000_000_000},
					},
				}
			},
		},
		{
			name:    "group A dfs enabled override",
			wantErr: "undeclared group difference",
			mutate: func(m *manifest.Manifest) {
				on := true
				m.GroupOverrides = map[manifest.Group]manifest.GroupOverride{
					manifest.GroupA: {DFSEnabled: &on},
				}
			},
		},
		{
			name:    "group C skip internal rules",
			wantErr: "cannot skip internal rules",
			mutate: func(m *manifest.Manifest) {
				m.GroupOverrides = map[manifest.Group]manifest.GroupOverride{
					manifest.GroupC: {SkipInternalRules: true},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validSampleManifest()
			tc.mutate(&m)
			_, err := manifest.Compile(m)
			if err == nil {
				t.Fatalf("expected error containing %q for %s, got nil", tc.wantErr, tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q for %s, got: %v", tc.wantErr, tc.name, err)
			}
		})
	}
}

func TestCompileApprovedExecAccepted(t *testing.T) {
	m := validSampleManifest()
	m.Tasks[0].CEntry = "dfs-exec"
	m.Tasks[0].ApprovedContract = &manifest.ApprovedContract{
		Digest:             "sha256:approved-contract",
		VisibleToAllGroups: true,
	}
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("expected approved dfs-exec to succeed, got: %v", err)
	}
	if len(trials) != 3 {
		t.Fatalf("expected 3 trials, got %d", len(trials))
	}
}

func TestCompileFormalQuotaEnforcement(t *testing.T) {
	formal := validFormalManifest()
	trials, err := manifest.Compile(formal)
	if err != nil {
		t.Fatalf("valid formal manifest failed: %v", err)
	}
	if len(trials) != 24 {
		t.Fatalf("expected 24 trials for 8 tasks x 3 groups, got %d", len(trials))
	}

	// Fewer than 8 tasks must fail in formal mode.
	tooFew := validFormalManifest()
	tooFew.Tasks = tooFew.Tasks[:7]
	if _, err := manifest.Compile(tooFew); err == nil {
		t.Fatalf("expected formal mode with 7 tasks to fail")
	}

	// Wrong source quota (5 owned, 3 external) must fail.
	badSource := validFormalManifest()
	badSource.Tasks[4].Source = manifest.SourceOwned
	if _, err := manifest.Compile(badSource); err == nil {
		t.Fatalf("expected formal mode with 5/3 source quota to fail")
	}

	// Wrong category quota (3 local_fix, 1 boundary) must fail.
	badCat := validFormalManifest()
	badCat.Tasks[3].Category = manifest.CategoryLocalFix
	if _, err := manifest.Compile(badCat); err == nil {
		t.Fatalf("expected formal mode with skewed category quota to fail")
	}

	// Verify seed produces varying orders across tasks (not constant).
	orders := map[string]bool{}
	for i := 0; i < len(trials); i += 3 {
		orders[fmt.Sprintf("%v", trials[i].GroupOrder)] = true
	}
	if len(orders) < 2 {
		t.Fatalf("expected per-task permutations to vary across 8 tasks, got %v", orders)
	}
}

func TestParseManifestRejectsTrailingTopLevelJSON(t *testing.T) {
	if _, err := manifest.ParseManifest([]byte(`{"schema_version":"v1"} {"extra":1}`)); err == nil {
		t.Fatalf("expected error for trailing top-level JSON object")
	}
}
