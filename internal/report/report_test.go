package report_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/report"
	"dfs-eval/internal/verdict"
)

func makeTrials(taskIDs ...string) []manifest.TrialSpec {
	var trials []manifest.TrialSpec
	for _, tid := range taskIDs {
		for _, grp := range []manifest.Group{manifest.GroupA, manifest.GroupB, manifest.GroupC} {
			trials = append(trials, manifest.TrialSpec{
				ExperimentDigest: "sha256:exp1",
				TaskDigest:       "sha256:" + tid,
				TaskID:           tid,
				Group:            grp,
				Repeat:           1,
				TrialKey:         tid + "-" + string(grp),
			})
		}
	}
	return trials
}

func makeVerdict(tid string, grp manifest.Group, st verdict.Status, cost int64, reason string) verdict.Verdict {
	return verdict.Verdict{
		TrialKey:         tid + "-" + string(grp),
		ExperimentDigest: "sha256:exp1",
		TaskDigest:       "sha256:" + tid,
		TaskID:           tid,
		Group:            grp,
		Repeat:           1,
		Attempt:          1,
		Status:           st,
		PrimaryReason:    reason,
		CandidateDigest:  "cand-" + tid + "-" + string(grp),
		VerifierVersion:  "v1",
		VerifierDigest:   "vd",
		AgentCostNanoUSD: cost,
		AgentDurationMS:  1000,
	}
}

func TestBuildReportHandCalculatedPairsMissingCAndZeroSuccess(t *testing.T) {
	// 3 tasks:
	// t1: A=TASK_FAILED(100), B=SUCCESS(200), C=SUCCESS(300)
	// t2: A=SUCCESS(100),     B=SUCCESS(200), C=INFRA_ERROR(50)  -> missing/invalid C must NOT drop A/B pair!
	// t3: A=HUMAN_REQUIRED(50), B=GATE_BLOCKED(60), C=TASK_FAILED(100)
	//
	// Hand calculations:
	// Group A: valid=3, success=1 (t2), task_failed=1, human_req=1, total_cost=250, cost/success=250
	// Group B: valid=3, success=2 (t1,t2), gate_blocked=1, total_cost=460, cost/success=230
	// Group C: valid=2 (t1,t3), infra=1 (t2), success=1 (t1), task_failed=1 (t3), total_cost=450, cost/success=450
	// Pair B-A: valid_pairs=3 (t1,t2,t3). B=2/3, A=1/3 -> Delta = +1/3
	// Pair C-B: valid_pairs=2 (t1,t3; t2 excluded). C=1/2, B=1/2 -> Delta = 0
	// Pair C-A: valid_pairs=2 (t1,t3; t2 excluded). C=1/2, A=0/2 -> Delta = +1/2
	trials := makeTrials("t1", "t2", "t3")
	verdicts := []verdict.Verdict{
		makeVerdict("t1", manifest.GroupA, verdict.StatusTaskFailed, 100, "assert failed"),
		makeVerdict("t1", manifest.GroupB, verdict.StatusSuccess, 200, "ok"),
		makeVerdict("t1", manifest.GroupC, verdict.StatusSuccess, 300, "ok"),

		makeVerdict("t2", manifest.GroupA, verdict.StatusSuccess, 100, "ok"),
		makeVerdict("t2", manifest.GroupB, verdict.StatusSuccess, 200, "ok"),
		makeVerdict("t2", manifest.GroupC, verdict.StatusInfraError, 50, "container died"),

		makeVerdict("t3", manifest.GroupA, verdict.StatusHumanRequired, 50, "need approval"),
		makeVerdict("t3", manifest.GroupB, verdict.StatusGateBlocked, 60, "[BLOCK] gate"),
		makeVerdict("t3", manifest.GroupC, verdict.StatusTaskFailed, 100, "failed"),
	}

	r, err := report.BuildReport(trials, verdicts, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}

	gA := r.Groups[manifest.GroupA]
	gB := r.Groups[manifest.GroupB]
	gC := r.Groups[manifest.GroupC]
	if gA.ValidCount != 3 || gA.SuccessCount != 1 || gA.HumanDependencyCount != 1 || gA.CostPerSuccessNanoUSD != 250 {
		t.Fatalf("unexpected group A summary: %+v", gA)
	}
	if gB.ValidCount != 3 || gB.SuccessCount != 2 || gB.GateBlockedCount != 1 || gB.CostPerSuccessNanoUSD != 230 {
		t.Fatalf("unexpected group B summary: %+v", gB)
	}
	if gC.ValidCount != 2 || gC.InfraErrorCount != 1 || gC.SuccessCount != 1 || gC.CostPerSuccessNanoUSD != 450 {
		t.Fatalf("unexpected group C summary: %+v", gC)
	}
	if len(r.InfraErrors) != 1 || r.InfraErrors[0].TaskID != "t2" {
		t.Fatalf("expected 1 infra error listed separately, got %+v", r.InfraErrors)
	}

	pairMap := map[string]report.PairComparison{}
	for _, p := range r.Pairs {
		pairMap[p.PairName] = p
	}
	if pBA := pairMap["B-A"]; pBA.ValidPairs != 3 || math.Abs(pBA.DeltaRate-(1.0/3.0)) > 1e-9 {
		t.Fatalf("unexpected B-A pair: %+v", pBA)
	}
	if pCB := pairMap["C-B"]; pCB.ValidPairs != 2 || pCB.ExcludedPairs != 1 || math.Abs(pCB.DeltaRate) > 1e-9 {
		t.Fatalf("unexpected C-B pair: %+v", pCB)
	}
	if pCA := pairMap["C-A"]; pCA.ValidPairs != 2 || math.Abs(pCA.DeltaRate-0.5) > 1e-9 {
		t.Fatalf("unexpected C-A pair: %+v", pCA)
	}

	// No human annotations -> calibration must NOT report agreement rate.
	if r.Calibration.Available {
		t.Fatalf("calibration must not be available with 0 annotations")
	}
	md := report.RenderMarkdown(r)
	if !strings.Contains(md, "N/A") {
		t.Fatalf("markdown must state N/A when no annotations exist:\n%s", md)
	}

	// Zero successes must NOT divide by zero.
	zeroTrials := makeTrials("tz")
	zeroVerdicts := []verdict.Verdict{
		makeVerdict("tz", manifest.GroupA, verdict.StatusTaskFailed, 100, "fail"),
		makeVerdict("tz", manifest.GroupB, verdict.StatusTaskFailed, 200, "fail"),
		makeVerdict("tz", manifest.GroupC, verdict.StatusTaskFailed, 300, "fail"),
	}
	rz, err := report.BuildReport(zeroTrials, zeroVerdicts, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildReport zero-success failed: %v", err)
	}
	if rz.Groups[manifest.GroupA].CostPerSuccessAvailable || rz.Groups[manifest.GroupA].CostPerSuccessNanoUSD != 0 {
		t.Fatalf("zero successes must set CostPerSuccessAvailable=false: %+v", rz.Groups[manifest.GroupA])
	}
}

func TestImportIdempotencyConflictRejectionAndNoOverride(t *testing.T) {
	v1 := makeVerdict("t1", manifest.GroupA, verdict.StatusSuccess, 100, "ok")
	merged, err := report.ImportVerdicts(nil, []verdict.Verdict{v1})
	if err != nil {
		t.Fatalf("first import failed: %v", err)
	}
	// Duplicate import must succeed and stay unchanged.
	merged2, err := report.ImportVerdicts(merged, []verdict.Verdict{v1})
	if err != nil || len(merged2) != 1 {
		t.Fatalf("duplicate import failed: len=%d err=%v", len(merged2), err)
	}
	// Conflicting verdict must fail.
	vConflict := v1
	vConflict.Status = verdict.StatusTaskFailed
	if _, err := report.ImportVerdicts(merged2, []verdict.Verdict{vConflict}); err == nil {
		t.Fatalf("expected conflict error on different verdict status")
	}

	// Semantic review without evidence must fail; valid semantic review must NOT alter Verdict.Status.
	if _, err := report.ImportSemanticReviews(nil, []report.SemanticReview{
		{TrialKey: v1.TrialKey, JudgeModel: "judge-1", Label: "good"},
	}); err == nil {
		t.Fatalf("expected error for semantic review without evidence_refs")
	}

	sem := report.SemanticReview{
		TrialKey:     v1.TrialKey,
		JudgeModel:   "judge-1",
		EvidenceRefs: []string{"diff:L10"},
		Label:        "flawed_style",
	}
	r, err := report.BuildReport(makeTrials("t1"), []verdict.Verdict{v1}, nil, []report.SemanticReview{sem}, nil)
	if err != nil {
		t.Fatalf("BuildReport with semantic review failed: %v", err)
	}
	if r.Tasks[0].Statuses[manifest.GroupA] != string(verdict.StatusSuccess) {
		t.Fatalf("semantic review must not overwrite deterministic status: %+v", r.Tasks[0])
	}

	// Human annotation conflict rejection.
	ann1 := report.HumanAnnotation{BlindID: "b1", ReviewerID: "rev1", Label: "pass"}
	annMap, err := report.ImportHumanAnnotations(nil, []report.HumanAnnotation{ann1})
	if err != nil {
		t.Fatalf("import human annotation failed: %v", err)
	}
	if _, err := report.ImportHumanAnnotations(annMap, []report.HumanAnnotation{ann1}); err != nil {
		t.Fatalf("duplicate human annotation should be idempotent: %v", err)
	}
	annConflict := ann1
	annConflict.Label = "fail"
	if _, err := report.ImportHumanAnnotations(annMap, []report.HumanAnnotation{annConflict}); err == nil {
		t.Fatalf("expected conflict error on conflicting human annotation")
	}
}

func TestBlindPackAnonymizationAndSecretRedaction(t *testing.T) {
	trials := makeTrials("t1")
	verdicts := []verdict.Verdict{
		makeVerdict("t1", manifest.GroupA, verdict.StatusSuccess, 100, "secret sk-ant-api03-ABCDEF1234567890 leaked"),
		makeVerdict("t1", manifest.GroupB, verdict.StatusTaskFailed, 200, "failed"),
		makeVerdict("t1", manifest.GroupC, verdict.StatusSuccess, 300, "ok"),
	}
	cands := []report.CandidateArtifact{
		{TrialKey: "t1-A", TaskID: "t1", Group: manifest.GroupA, CandidateDigest: "sha256:aaaa1111", PatchOrSummary: "diff --git a/x b/x\n+key=sk-ant-api03-SECRETTOKEN123456"},
		{TrialKey: "t1-B", TaskID: "t1", Group: manifest.GroupB, CandidateDigest: "sha256:bbbb2222", PatchOrSummary: "diff --git a/y b/y\n+dfs-debug trajectory"},
		{TrialKey: "t1-C", TaskID: "t1", Group: manifest.GroupC, CandidateDigest: "sha256:cccc3333", PatchOrSummary: "diff --git a/z b/z"},
	}
	r, err := report.BuildReport(trials, verdicts, cands, nil, nil)
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}
	if len(r.BlindPack) != 3 {
		t.Fatalf("expected 3 blind items, got %d", len(r.BlindPack))
	}
	rawPack, err := json.Marshal(r.BlindPack)
	if err != nil {
		t.Fatalf("marshal blind pack: %v", err)
	}
	packStr := string(rawPack)
	if strings.Contains(packStr, "t1-A") || strings.Contains(packStr, `"Group"`) || strings.Contains(packStr, "dfs-debug") {
		t.Fatalf("blind pack leaked group or skill/trajectory marker: %s", packStr)
	}
	if strings.Contains(packStr, "sk-ant-api03-") {
		t.Fatalf("blind pack leaked API key: %s", packStr)
	}
	md := report.RenderMarkdown(r)
	if strings.Contains(md, "sk-ant-api03-") {
		t.Fatalf("markdown report leaked API key: %s", md)
	}
}

func TestGenerateExperimentDirRoundTrip(t *testing.T) {
	dir := t.TempDir()
	trials := makeTrials("t1")
	trialsBytes, err := json.Marshal(trials)
	if err != nil {
		t.Fatalf("marshal trials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trials.json"), trialsBytes, 0o600); err != nil {
		t.Fatalf("write trials.json: %v", err)
	}
	v1, err := json.Marshal(makeVerdict("t1", manifest.GroupA, verdict.StatusSuccess, 100, "ok"))
	if err != nil {
		t.Fatalf("marshal v1: %v", err)
	}
	v2, err := json.Marshal(makeVerdict("t1", manifest.GroupB, verdict.StatusSuccess, 200, "ok"))
	if err != nil {
		t.Fatalf("marshal v2: %v", err)
	}
	v3, err := json.Marshal(makeVerdict("t1", manifest.GroupC, verdict.StatusTaskFailed, 300, "fail"))
	if err != nil {
		t.Fatalf("marshal v3: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "verdicts.jsonl"), []byte(string(v1)+"\n"+string(v2)+"\n"+string(v3)+"\n"), 0o600); err != nil {
		t.Fatalf("write verdicts.jsonl: %v", err)
	}

	r, err := report.GenerateExperimentDir(dir)
	if err != nil {
		t.Fatalf("GenerateExperimentDir failed: %v", err)
	}
	if r.Groups[manifest.GroupA].SuccessCount != 1 {
		t.Fatalf("unexpected report: %+v", r)
	}
	for _, name := range []string{"tasks.jsonl", "report.md", "blind_pack.jsonl", "summary.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected generated artifact %s: %v", name, err)
		}
	}

	// Bidirectional format round-trip: parse tasks.jsonl back from disk.
	tasksData, err := os.ReadFile(filepath.Join(dir, "tasks.jsonl"))
	if err != nil {
		t.Fatalf("read tasks.jsonl: %v", err)
	}
	var row report.TaskPairRow
	if err := json.Unmarshal(bytesTrimLine(tasksData), &row); err != nil {
		t.Fatalf("round-trip unmarshal tasks.jsonl: %v", err)
	}
	if row.TaskID != "t1" || row.Statuses[manifest.GroupA] != "SUCCESS" || row.Statuses[manifest.GroupC] != "TASK_FAILED" {
		t.Fatalf("unexpected round-trip task row: %+v", row)
	}
}

func bytesTrimLine(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func TestHumanCalibrationMetricsAndStrictLabelParser(t *testing.T) {
	trials := makeTrials("t1", "t2")
	verdicts := []verdict.Verdict{
		makeVerdict("t1", manifest.GroupA, verdict.StatusSuccess, 100, "ok"),
		makeVerdict("t1", manifest.GroupB, verdict.StatusSuccess, 100, "ok"),
		makeVerdict("t1", manifest.GroupC, verdict.StatusTaskFailed, 100, "fail"),
		makeVerdict("t2", manifest.GroupA, verdict.StatusTaskFailed, 100, "fail"),
		makeVerdict("t2", manifest.GroupB, verdict.StatusSuccess, 100, "ok"),
		makeVerdict("t2", manifest.GroupC, verdict.StatusTaskFailed, 100, "fail"),
	}
	cands := make([]report.CandidateArtifact, 0, len(verdicts))
	for _, v := range verdicts {
		cands = append(cands, report.CandidateArtifact{
			TrialKey:        v.TrialKey,
			TaskID:          v.TaskID,
			Group:           v.Group,
			CandidateDigest: v.CandidateDigest,
			PatchOrSummary:  "diff",
		})
	}

	// First build without annotations to discover deterministic BlindIDs.
	baseRep, err := report.BuildReport(trials, verdicts, cands, nil, nil)
	if err != nil {
		t.Fatalf("BuildReport base failed: %v", err)
	}
	if len(baseRep.BlindPack) != 6 {
		t.Fatalf("expected 6 blind items, got %d", len(baseRep.BlindPack))
	}

	// Find BlindIDs by CandidateDigest.
	byDigest := map[string]string{}
	for _, item := range baseRep.BlindPack {
		byDigest[item.CandidateDigest] = item.BlindID
	}

	anns := []report.HumanAnnotation{
		{BlindID: byDigest["cand-t1-A"], ReviewerID: "r1", Label: "pass"},      // agree (SUCCESS vs pass)
		{BlindID: byDigest["cand-t1-B"], ReviewerID: "r1", Label: "fail"},      // FP (SUCCESS vs fail)
		{BlindID: byDigest["cand-t1-C"], ReviewerID: "r1", Label: "pass"},      // FN (TASK_FAILED vs pass)
		{BlindID: byDigest["cand-t2-A"], ReviewerID: "r1", Label: "uncertain"}, // uncertain
	}
	calRep, err := report.BuildReport(trials, verdicts, cands, nil, anns)
	if err != nil {
		t.Fatalf("BuildReport with annotations failed: %v", err)
	}
	cal := calRep.Calibration
	if !cal.Available || cal.TotalAnnotated != 4 || cal.UncertainCount != 1 || cal.DecisiveCount != 3 {
		t.Fatalf("unexpected calibration counts: %+v", cal)
	}
	if math.Abs(cal.AgreementRate-(1.0/3.0)) > 1e-9 || math.Abs(cal.FalsePositiveRate-(1.0/3.0)) > 1e-9 || math.Abs(cal.FalseNegativeRate-(1.0/3.0)) > 1e-9 {
		t.Fatalf("unexpected calibration rates: %+v", cal)
	}

	// Strict human parser rejects invalid label.
	if _, err := report.ImportHumanAnnotations(nil, []report.HumanAnnotation{
		{BlindID: "b1", ReviewerID: "r1", Label: "maybe"},
	}); err == nil {
		t.Fatalf("expected invalid label error")
	}
}

func TestReportReviewRedCardCounterexamples(t *testing.T) {
	// 1. Semantic review containing secret must still be idempotent on re-import.
	sem := report.SemanticReview{
		TrialKey:     "t1-A",
		JudgeModel:   "judge-1",
		EvidenceRefs: []string{"diff:L1"},
		Label:        "ok",
		Notes:        "found sk-ant-api03-ABCDEF1234567890 in fixture",
	}
	m1, err := report.ImportSemanticReviews(nil, []report.SemanticReview{sem})
	if err != nil {
		t.Fatalf("first semantic import failed: %v", err)
	}
	if _, err := report.ImportSemanticReviews(m1, []report.SemanticReview{sem}); err != nil {
		t.Fatalf("re-import of identical semantic review with secret failed: %v", err)
	}

	// 2. Duplicate identical verdicts passed to BuildReport must NOT emit duplicate BlindPack items.
	trials := makeTrials("t1")
	vA := makeVerdict("t1", manifest.GroupA, verdict.StatusSuccess, 100, "ok")
	vB := makeVerdict("t1", manifest.GroupB, verdict.StatusSuccess, 100, "ok")
	vC := makeVerdict("t1", manifest.GroupC, verdict.StatusSuccess, 100, "ok")
	cands := []report.CandidateArtifact{
		{TrialKey: "t1-A", TaskID: "t1", Group: manifest.GroupA, CandidateDigest: "sha256:aaa", PatchOrSummary: "diff a"},
	}
	rep, err := report.BuildReport(trials, []verdict.Verdict{vA, vA, vB, vC}, cands, nil, nil)
	if err != nil {
		t.Fatalf("BuildReport with duplicate verdicts failed: %v", err)
	}
	if len(rep.BlindPack) != 1 {
		t.Fatalf("expected 1 blind item after deduplicating identical verdicts, got %d", len(rep.BlindPack))
	}

	// 3. Conflicting LogDigest on same TrialKey must fail ImportVerdicts.
	vA2 := vA
	vA2.LogDigest = "sha256:different-log"
	if _, err := report.ImportVerdicts(map[string]verdict.Verdict{vA.TrialKey: vA}, []verdict.Verdict{vA2}); err == nil {
		t.Fatalf("expected conflict error on differing LogDigest")
	}

	// 4. Large candidate (> 64 KiB) in candidates.jsonl must parse cleanly in GenerateExperimentDir.
	dir := t.TempDir()
	tb, err := json.Marshal(trials)
	if err != nil {
		t.Fatalf("marshal trials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trials.json"), tb, 0o600); err != nil {
		t.Fatalf("write trials.json: %v", err)
	}
	bA, _ := json.Marshal(vA)
	bB, _ := json.Marshal(vB)
	bC, _ := json.Marshal(vC)
	if err := os.WriteFile(filepath.Join(dir, "verdicts.jsonl"), []byte(string(bA)+"\n"+string(bB)+"\n"+string(bC)+"\n"), 0o600); err != nil {
		t.Fatalf("write verdicts.jsonl: %v", err)
	}
	largePatch := strings.Repeat("x", 100*1024)
	candBytes, err := json.Marshal(report.CandidateArtifact{
		TrialKey: "t1-A", TaskID: "t1", Group: manifest.GroupA, CandidateDigest: "sha256:aaa", PatchOrSummary: largePatch,
	})
	if err != nil {
		t.Fatalf("marshal large candidate: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "candidates.jsonl"), append(candBytes, '\n'), 0o600); err != nil {
		t.Fatalf("write candidates.jsonl: %v", err)
	}
	largeRep, err := report.GenerateExperimentDir(dir)
	if err != nil {
		t.Fatalf("GenerateExperimentDir failed on >64KiB candidate: %v", err)
	}
	if len(largeRep.BlindPack) != 1 || len(largeRep.BlindPack[0].PatchOrSummary) != len(largePatch) {
		t.Fatalf("unexpected large blind item length: %d", len(largeRep.BlindPack))
	}

	// 5. All-uncertain human annotations must render N/A for Agreement/FP/FN instead of 0.00%.
	md := report.RenderMarkdown(report.Report{
		ExperimentDigest: "sha256:exp1",
		Groups:           rep.Groups,
		Calibration: report.CalibrationSummary{
			Available:      true,
			TotalAnnotated: 2,
			UncertainCount: 2,
			DecisiveCount:  0,
			UncertainRate:  1.0,
		},
	})
	if !strings.Contains(md, "Agreement: N/A, FP: N/A, FN: N/A") {
		t.Fatalf("expected N/A for decisive calibration rates when DecisiveCount==0:\n%s", md)
	}

	// 6. Quoted secrets (double & single) must be redacted without corrupting JSON/JSONL syntax.
	dirQuoted := t.TempDir()
	tbQ, err := json.Marshal(trials)
	if err != nil {
		t.Fatalf("marshal trials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirQuoted, "trials.json"), tbQ, 0o600); err != nil {
		t.Fatalf("write trials.json: %v", err)
	}
	vAQ := makeVerdict("t1", manifest.GroupA, verdict.StatusTaskFailed, 100, `failed with API_KEY="supersecret123" and SECRET_KEY="part1\"part2" and MAGPIE_API_KEY='secret456'`)
	vBQ := makeVerdict("t1", manifest.GroupB, verdict.StatusSuccess, 100, "ok")
	vCQ := makeVerdict("t1", manifest.GroupC, verdict.StatusSuccess, 100, "ok")
	bAQ, _ := json.Marshal(vAQ)
	bBQ, _ := json.Marshal(vBQ)
	bCQ, _ := json.Marshal(vCQ)
	if err := os.WriteFile(filepath.Join(dirQuoted, "verdicts.jsonl"), []byte(string(bAQ)+"\n"+string(bBQ)+"\n"+string(bCQ)+"\n"), 0o600); err != nil {
		t.Fatalf("write verdicts.jsonl: %v", err)
	}
	cQ, err := json.Marshal(report.CandidateArtifact{
		TrialKey: "t1-A", TaskID: "t1", Group: manifest.GroupA, CandidateDigest: "sha256:aaa",
		PatchOrSummary: `diff --git a/x b/x` + "\n" + `+API_KEY="supersecret123" MAGPIE_API_KEY='secret456'`,
	})
	if err != nil {
		t.Fatalf("marshal candidate: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirQuoted, "candidates.jsonl"), append(cQ, '\n'), 0o600); err != nil {
		t.Fatalf("write candidates.jsonl: %v", err)
	}
	if _, err := report.GenerateExperimentDir(dirQuoted); err != nil {
		t.Fatalf("GenerateExperimentDir failed on quoted secrets: %v", err)
	}
	for _, fname := range []string{"tasks.jsonl", "blind_pack.jsonl", "summary.json", "report.md"} {
		raw, err := os.ReadFile(filepath.Join(dirQuoted, fname))
		if err != nil {
			t.Fatalf("read %s: %v", fname, err)
		}
		text := string(raw)
		if strings.Contains(text, "supersecret123") || strings.Contains(text, "secret456") || strings.Contains(text, "part2") {
			t.Fatalf("%s leaked quoted secret: %s", fname, text)
		}
		switch fname {
		case "summary.json":
			var repCheck report.Report
			if err := json.Unmarshal(raw, &repCheck); err != nil {
				t.Fatalf("summary.json corrupted by redaction: %v\n%s", err, text)
			}
		case "tasks.jsonl":
			var rowCheck report.TaskPairRow
			if err := json.Unmarshal(bytesTrimLine(raw), &rowCheck); err != nil {
				t.Fatalf("tasks.jsonl corrupted by redaction: %v\n%s", err, text)
			}
		case "blind_pack.jsonl":
			var blindCheck report.BlindItem
			if err := json.Unmarshal(bytesTrimLine(raw), &blindCheck); err != nil {
				t.Fatalf("blind_pack.jsonl corrupted by redaction: %v\n%s", err, text)
			}
		}
	}
}
