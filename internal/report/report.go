package report

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/verdict"
)

// CandidateArtifact holds the candidate payload for blind review.
type CandidateArtifact struct {
	TrialKey        string         `json:"trial_key"`
	TaskID          string         `json:"task_id"`
	Group           manifest.Group `json:"group"`
	CandidateDigest string         `json:"candidate_digest"`
	PatchOrSummary  string         `json:"patch_or_summary"`
}

// SemanticReview records an evidence-backed post-hoc semantic evaluation (never overwrites Verdict.Status).
type SemanticReview struct {
	TrialKey     string   `json:"trial_key"`
	JudgeModel   string   `json:"judge_model"`
	EvidenceRefs []string `json:"evidence_refs"`
	Label        string   `json:"label"`
	Uncertain    bool     `json:"uncertain"`
	Notes        string   `json:"notes,omitempty"`
}

// HumanAnnotation records a blind human review decision keyed by BlindID.
type HumanAnnotation struct {
	BlindID    string `json:"blind_id"`
	ReviewerID string `json:"reviewer_id"`
	Label      string `json:"label"` // "pass" | "fail" | "uncertain"
	Uncertain  bool   `json:"uncertain"`
	Notes      string `json:"notes,omitempty"`
}

// BlindItem is an anonymized review unit that strips group identity and execution trajectory.
type BlindItem struct {
	BlindID         string `json:"blind_id"`
	TaskID          string `json:"task_id"`
	CandidateDigest string `json:"candidate_digest"`
	PatchOrSummary  string `json:"patch_or_summary"`
}

// GroupSummary aggregates metrics for one experimental arm.
type GroupSummary struct {
	Group                   manifest.Group `json:"group"`
	PlannedCount            int            `json:"planned_count"`
	ValidCount              int            `json:"valid_count"`
	InfraErrorCount         int            `json:"infra_error_count"`
	MissingCount            int            `json:"missing_count"`
	SuccessCount            int            `json:"success_count"`
	TaskFailedCount         int            `json:"task_failed_count"`
	HumanRequiredCount      int            `json:"human_required_count"`
	GateBlockedCount        int            `json:"gate_blocked_count"`
	BudgetExceededCount     int            `json:"budget_exceeded_count"`
	HumanDependencyCount    int            `json:"human_dependency_count"`
	TotalAgentCostNanoUSD   int64          `json:"total_agent_cost_nano_usd"`
	CostPerSuccessAvailable bool           `json:"cost_per_success_available"`
	CostPerSuccessNanoUSD   int64          `json:"cost_per_success_nano_usd,omitempty"`
	TotalDurationMS         int64          `json:"total_duration_ms"`
}

// PairComparison holds paired task comparison metrics for Left - Right (e.g. B - A).
type PairComparison struct {
	PairName       string         `json:"pair_name"`
	Left           manifest.Group `json:"left"`
	Right          manifest.Group `json:"right"`
	ValidPairs     int            `json:"valid_pairs"`
	ExcludedPairs  int            `json:"excluded_pairs"`
	LeftSuccesses  int            `json:"left_successes"`
	RightSuccesses int            `json:"right_successes"`
	LeftWins       int            `json:"left_wins"`
	RightWins      int            `json:"right_wins"`
	Ties           int            `json:"ties"`
	LeftRate       float64        `json:"left_rate"`
	RightRate      float64        `json:"right_rate"`
	DeltaRate      float64        `json:"delta_rate"`
	Available      bool           `json:"available"`
}

// TaskPairRow is the per-task paired JSONL record.
type TaskPairRow struct {
	TaskID   string                    `json:"task_id"`
	Repeat   int                       `json:"repeat"`
	Statuses map[manifest.Group]string `json:"statuses"`
	Costs    map[manifest.Group]int64  `json:"costs_nano_usd"`
	Reasons  map[manifest.Group]string `json:"reasons"`
}

// CalibrationSummary summarizes blind human annotation agreement without fabricating rates when absent.
type CalibrationSummary struct {
	Available         bool    `json:"available"`
	TotalAnnotated    int     `json:"total_annotated"`
	UncertainCount    int     `json:"uncertain_count"`
	DecisiveCount     int     `json:"decisive_count"`
	Agreements        int     `json:"agreements"`
	FalsePositives    int     `json:"false_positives"`
	FalseNegatives    int     `json:"false_negatives"`
	AgreementRate     float64 `json:"agreement_rate,omitempty"`
	FalsePositiveRate float64 `json:"false_positive_rate,omitempty"`
	FalseNegativeRate float64 `json:"false_negative_rate,omitempty"`
	UncertainRate     float64 `json:"uncertain_rate,omitempty"`
}

// InfraRecord lists an INFRA_ERROR separately from capability denominators.
type InfraRecord struct {
	TrialKey string         `json:"trial_key"`
	TaskID   string         `json:"task_id"`
	Group    manifest.Group `json:"group"`
	Reason   string         `json:"reason"`
}

// Report is the complete offline paired evaluation report.
type Report struct {
	ExperimentDigest string                          `json:"experiment_digest"`
	Groups           map[manifest.Group]GroupSummary `json:"groups"`
	Pairs            []PairComparison                `json:"pairs"`
	Tasks            []TaskPairRow                   `json:"tasks"`
	InfraErrors      []InfraRecord                   `json:"infra_errors,omitempty"`
	SemanticReviews  []SemanticReview                `json:"semantic_reviews,omitempty"`
	Calibration      CalibrationSummary              `json:"calibration"`
	BlindPack        []BlindItem                     `json:"blind_pack,omitempty"`
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`Bearer\s+[A-Za-z0-9._-]{16,}`),
	regexp.MustCompile(`(?i)(?:API_KEY|SECRET_KEY|ACCESS_TOKEN|MAGPIE_API_KEY)\s*[:=]\s*(?:"(?:\\.|[^"\\\r\n])+"|'(?:\\.|[^'\\\r\n])+'|[^\s"']+)`),
}

var blindLeakPattern = regexp.MustCompile(`(?i)\b(?:dfs-debug|dfs-plan|dfs-exec|dfs-spec|dfs-review|dfs-handoff|dfs-repo|dfs-ship|dfs-interview|dfs-cli|trajectory)\b`)

// ImportVerdicts merges verdicts idempotently and rejects conflicting duplicates.
func ImportVerdicts(existing map[string]verdict.Verdict, incoming []verdict.Verdict) (map[string]verdict.Verdict, error) {
	out := make(map[string]verdict.Verdict, len(existing)+len(incoming))
	for k, v := range existing {
		out[k] = v
	}
	for _, v := range incoming {
		if strings.TrimSpace(v.TrialKey) == "" {
			return nil, errors.New("verdict missing trial_key")
		}
		if prev, ok := out[v.TrialKey]; ok {
			if !verdictsEqual(prev, v) {
				return nil, fmt.Errorf("conflicting verdict for trial %q", v.TrialKey)
			}
			continue
		}
		out[v.TrialKey] = v
	}
	return out, nil
}

// ImportSemanticReviews merges evidence-backed semantic reviews idempotently and rejects conflicts or missing evidence.
func ImportSemanticReviews(existing map[string]SemanticReview, incoming []SemanticReview) (map[string]SemanticReview, error) {
	out := make(map[string]SemanticReview, len(existing)+len(incoming))
	for k, v := range existing {
		out[k] = v
	}
	for _, sr := range incoming {
		if strings.TrimSpace(sr.TrialKey) == "" || strings.TrimSpace(sr.JudgeModel) == "" {
			return nil, errors.New("semantic review missing trial_key or judge_model")
		}
		if len(sr.EvidenceRefs) == 0 {
			return nil, fmt.Errorf("semantic review for %q missing evidence_refs", sr.TrialKey)
		}
		sr.Notes = redactSecrets(sr.Notes)
		key := sr.TrialKey + "|" + sr.JudgeModel
		if prev, ok := out[key]; ok {
			if !semanticEqual(prev, sr) {
				return nil, fmt.Errorf("conflicting semantic review for %q", key)
			}
			continue
		}
		out[key] = sr
	}
	return out, nil
}

// ImportHumanAnnotations merges blind human annotations idempotently and rejects conflicting labels.
func ImportHumanAnnotations(existing map[string]HumanAnnotation, incoming []HumanAnnotation) (map[string]HumanAnnotation, error) {
	out := make(map[string]HumanAnnotation, len(existing)+len(incoming))
	for k, v := range existing {
		out[k] = v
	}
	for _, ann := range incoming {
		if strings.TrimSpace(ann.BlindID) == "" || strings.TrimSpace(ann.ReviewerID) == "" {
			return nil, errors.New("human annotation missing blind_id or reviewer_id")
		}
		switch ann.Label {
		case "pass", "fail", "uncertain":
		default:
			return nil, fmt.Errorf("invalid human annotation label %q", ann.Label)
		}
		if ann.Label == "uncertain" {
			ann.Uncertain = true
		}
		key := ann.BlindID + "|" + ann.ReviewerID
		if prev, ok := out[key]; ok {
			if prev.Label != ann.Label || prev.Uncertain != ann.Uncertain || redactSecrets(prev.Notes) != redactSecrets(ann.Notes) {
				return nil, fmt.Errorf("conflicting human annotation for %q", key)
			}
			continue
		}
		ann.Notes = redactSecrets(ann.Notes)
		out[key] = ann
	}
	return out, nil
}

// BuildReport compiles paired comparisons, blind pack, and calibration metrics from frozen trials and verdicts.
func BuildReport(
	trials []manifest.TrialSpec,
	verdicts []verdict.Verdict,
	candidates []CandidateArtifact,
	semantics []SemanticReview,
	annotations []HumanAnnotation,
) (Report, error) {
	if len(trials) == 0 {
		return Report{}, errors.New("trials must not be empty")
	}
	expDigest := trials[0].ExperimentDigest

	verdictMap, err := ImportVerdicts(nil, verdicts)
	if err != nil {
		return Report{}, err
	}
	semMap, err := ImportSemanticReviews(nil, semantics)
	if err != nil {
		return Report{}, err
	}
	annMap, err := ImportHumanAnnotations(nil, annotations)
	if err != nil {
		return Report{}, err
	}

	groups := map[manifest.Group]GroupSummary{
		manifest.GroupA: {Group: manifest.GroupA},
		manifest.GroupB: {Group: manifest.GroupB},
		manifest.GroupC: {Group: manifest.GroupC},
	}

	type taskUnit struct {
		TaskID   string
		Repeat   int
		Verdicts map[manifest.Group]*verdict.Verdict
	}
	unitOrder := make([]string, 0)
	units := make(map[string]*taskUnit)
	var infraErrors []InfraRecord

	for _, tr := range trials {
		gs := groups[tr.Group]
		gs.PlannedCount++

		uKey := fmt.Sprintf("%s|%d", tr.TaskID, tr.Repeat)
		u, exists := units[uKey]
		if !exists {
			u = &taskUnit{TaskID: tr.TaskID, Repeat: tr.Repeat, Verdicts: make(map[manifest.Group]*verdict.Verdict)}
			units[uKey] = u
			unitOrder = append(unitOrder, uKey)
		}

		v, hasVerdict := verdictMap[tr.TrialKey]
		if !hasVerdict {
			gs.MissingCount++
			groups[tr.Group] = gs
			continue
		}
		vCopy := v
		u.Verdicts[tr.Group] = &vCopy

		gs.TotalAgentCostNanoUSD += v.AgentCostNanoUSD
		gs.TotalDurationMS += v.AgentDurationMS

		if v.Status == verdict.StatusInfraError {
			gs.InfraErrorCount++
			infraErrors = append(infraErrors, InfraRecord{
				TrialKey: v.TrialKey,
				TaskID:   v.TaskID,
				Group:    v.Group,
				Reason:   redactSecrets(v.PrimaryReason),
			})
			groups[tr.Group] = gs
			continue
		}

		gs.ValidCount++
		switch v.Status {
		case verdict.StatusSuccess:
			gs.SuccessCount++
		case verdict.StatusTaskFailed:
			gs.TaskFailedCount++
		case verdict.StatusHumanRequired:
			gs.HumanRequiredCount++
			gs.HumanDependencyCount++
		case verdict.StatusGateBlocked:
			gs.GateBlockedCount++
			gs.HumanDependencyCount++
		case verdict.StatusBudgetExceeded:
			gs.BudgetExceededCount++
		}
		groups[tr.Group] = gs
	}

	for g, gs := range groups {
		if gs.SuccessCount > 0 {
			gs.CostPerSuccessAvailable = true
			gs.CostPerSuccessNanoUSD = gs.TotalAgentCostNanoUSD / int64(gs.SuccessCount)
		}
		groups[g] = gs
	}

	taskRows := make([]TaskPairRow, 0, len(unitOrder))
	for _, uKey := range unitOrder {
		u := units[uKey]
		row := TaskPairRow{
			TaskID:   u.TaskID,
			Repeat:   u.Repeat,
			Statuses: make(map[manifest.Group]string, 3),
			Costs:    make(map[manifest.Group]int64, 3),
			Reasons:  make(map[manifest.Group]string, 3),
		}
		for _, g := range []manifest.Group{manifest.GroupA, manifest.GroupB, manifest.GroupC} {
			if v := u.Verdicts[g]; v != nil {
				row.Statuses[g] = string(v.Status)
				row.Costs[g] = v.AgentCostNanoUSD
				row.Reasons[g] = redactSecrets(v.PrimaryReason)
			} else {
				row.Statuses[g] = "MISSING"
			}
		}
		taskRows = append(taskRows, row)
	}

	pairs := []PairComparison{
		computePair("B-A", manifest.GroupB, manifest.GroupA, unitOrder, func(k string) map[manifest.Group]*verdict.Verdict { return units[k].Verdicts }),
		computePair("C-B", manifest.GroupC, manifest.GroupB, unitOrder, func(k string) map[manifest.Group]*verdict.Verdict { return units[k].Verdicts }),
		computePair("C-A", manifest.GroupC, manifest.GroupA, unitOrder, func(k string) map[manifest.Group]*verdict.Verdict { return units[k].Verdicts }),
	}

	blindPack, blindToVerdict, err := buildBlindPack(expDigest, trials, verdictMap, candidates)
	if err != nil {
		return Report{}, err
	}
	calibration := computeCalibration(annMap, blindToVerdict)

	semKeys := make([]string, 0, len(semMap))
	for k := range semMap {
		semKeys = append(semKeys, k)
	}
	slices.Sort(semKeys)
	semList := make([]SemanticReview, 0, len(semKeys))
	for _, k := range semKeys {
		semList = append(semList, semMap[k])
	}

	return Report{
		ExperimentDigest: expDigest,
		Groups:           groups,
		Pairs:            pairs,
		Tasks:            taskRows,
		InfraErrors:      infraErrors,
		SemanticReviews:  semList,
		Calibration:      calibration,
		BlindPack:        blindPack,
	}, nil
}

func computePair(name string, left, right manifest.Group, unitOrder []string, getVerdicts func(string) map[manifest.Group]*verdict.Verdict) PairComparison {
	pc := PairComparison{
		PairName: name,
		Left:     left,
		Right:    right,
	}
	for _, uKey := range unitOrder {
		vm := getVerdicts(uKey)
		lv, lok := vm[left]
		rv, rok := vm[right]
		if !lok || !rok || lv == nil || rv == nil || lv.Status == verdict.StatusInfraError || rv.Status == verdict.StatusInfraError {
			pc.ExcludedPairs++
			continue
		}
		pc.ValidPairs++
		lWin := lv.Status == verdict.StatusSuccess
		rWin := rv.Status == verdict.StatusSuccess
		if lWin {
			pc.LeftSuccesses++
		}
		if rWin {
			pc.RightSuccesses++
		}
		switch {
		case lWin && !rWin:
			pc.LeftWins++
		case !lWin && rWin:
			pc.RightWins++
		default:
			pc.Ties++
		}
	}
	if pc.ValidPairs > 0 {
		pc.Available = true
		pc.LeftRate = float64(pc.LeftSuccesses) / float64(pc.ValidPairs)
		pc.RightRate = float64(pc.RightSuccesses) / float64(pc.ValidPairs)
		pc.DeltaRate = pc.LeftRate - pc.RightRate
	}
	return pc
}

func buildBlindPack(expDigest string, trials []manifest.TrialSpec, verdictMap map[string]verdict.Verdict, candidates []CandidateArtifact) ([]BlindItem, map[string]verdict.Verdict, error) {
	candByTrial := make(map[string]CandidateArtifact, len(candidates))
	for _, c := range candidates {
		sanitized := c
		sanitized.PatchOrSummary = sanitizeBlindText(redactSecrets(c.PatchOrSummary))
		if prev, exists := candByTrial[c.TrialKey]; exists {
			if prev.CandidateDigest != sanitized.CandidateDigest || prev.PatchOrSummary != sanitized.PatchOrSummary || prev.TaskID != sanitized.TaskID || prev.Group != sanitized.Group {
				return nil, nil, fmt.Errorf("conflicting candidate artifact for trial %q", c.TrialKey)
			}
			continue
		}
		candByTrial[c.TrialKey] = sanitized
	}

	blindToVerdict := make(map[string]verdict.Verdict, len(trials))
	items := make([]BlindItem, 0, len(candidates))
	seenTrials := make(map[string]bool, len(trials))

	for _, tr := range trials {
		if seenTrials[tr.TrialKey] {
			continue
		}
		seenTrials[tr.TrialKey] = true
		v, ok := verdictMap[tr.TrialKey]
		if !ok || v.Status == verdict.StatusInfraError {
			continue
		}
		bid := blindID(expDigest, v.TrialKey)
		blindToVerdict[bid] = v
		if cand, hasCand := candByTrial[v.TrialKey]; hasCand {
			items = append(items, BlindItem{
				BlindID:         bid,
				TaskID:          v.TaskID,
				CandidateDigest: cand.CandidateDigest,
				PatchOrSummary:  cand.PatchOrSummary,
			})
		}
	}

	slices.SortFunc(items, func(a, b BlindItem) int {
		return strings.Compare(a.BlindID, b.BlindID)
	})
	return items, blindToVerdict, nil
}

func computeCalibration(annMap map[string]HumanAnnotation, blindToVerdict map[string]verdict.Verdict) CalibrationSummary {
	if len(annMap) == 0 {
		return CalibrationSummary{Available: false}
	}
	cal := CalibrationSummary{Available: true}
	for _, ann := range annMap {
		v, ok := blindToVerdict[ann.BlindID]
		if !ok {
			continue
		}
		cal.TotalAnnotated++
		if ann.Uncertain || ann.Label == "uncertain" {
			cal.UncertainCount++
			continue
		}
		cal.DecisiveCount++
		detSuccess := v.Status == verdict.StatusSuccess
		humPass := ann.Label == "pass"
		switch {
		case detSuccess == humPass:
			cal.Agreements++
		case detSuccess && !humPass:
			cal.FalsePositives++
		case !detSuccess && humPass:
			cal.FalseNegatives++
		}
	}
	if cal.TotalAnnotated == 0 {
		return CalibrationSummary{Available: false}
	}
	cal.UncertainRate = float64(cal.UncertainCount) / float64(cal.TotalAnnotated)
	if cal.DecisiveCount > 0 {
		cal.AgreementRate = float64(cal.Agreements) / float64(cal.DecisiveCount)
		cal.FalsePositiveRate = float64(cal.FalsePositives) / float64(cal.DecisiveCount)
		cal.FalseNegativeRate = float64(cal.FalseNegatives) / float64(cal.DecisiveCount)
	}
	return cal
}

// RenderMarkdown formats the paired evaluation report in Markdown.
func RenderMarkdown(r Report) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# dfs-eval Report (%s)\n\n", r.ExperimentDigest)
	sb.WriteString("## Group Summary\n\n")
	sb.WriteString("| Group | Planned | Valid | Infra | Missing | Success | TaskFailed | HumanReq | GateBlock | BudgetExc | Cost/Success (nanoUSD) |\n")
	sb.WriteString("|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, g := range []manifest.Group{manifest.GroupA, manifest.GroupB, manifest.GroupC} {
		gs := r.Groups[g]
		cps := "N/A"
		if gs.CostPerSuccessAvailable {
			cps = fmt.Sprintf("%d", gs.CostPerSuccessNanoUSD)
		}
		fmt.Fprintf(&sb, "| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %s |\n",
			g, gs.PlannedCount, gs.ValidCount, gs.InfraErrorCount, gs.MissingCount,
			gs.SuccessCount, gs.TaskFailedCount, gs.HumanRequiredCount, gs.GateBlockedCount, gs.BudgetExceededCount, cps)
	}

	sb.WriteString("\n## Paired Comparisons\n\n")
	sb.WriteString("| Pair | Valid Pairs | Excluded | Left Rate | Right Rate | Delta | W/L/T |\n")
	sb.WriteString("|---|---|---|---|---|---|---|\n")
	for _, p := range r.Pairs {
		if !p.Available {
			fmt.Fprintf(&sb, "| %s | 0 | %d | N/A | N/A | N/A | 0/0/0 |\n", p.PairName, p.ExcludedPairs)
			continue
		}
		fmt.Fprintf(&sb, "| %s | %d | %d | %.4f | %.4f | %+.4f | %d/%d/%d |\n",
			p.PairName, p.ValidPairs, p.ExcludedPairs, p.LeftRate, p.RightRate, p.DeltaRate, p.LeftWins, p.RightWins, p.Ties)
	}

	sb.WriteString("\n## Blind Human Calibration\n\n")
	if !r.Calibration.Available {
		sb.WriteString("N/A (no human annotations)\n")
	} else if r.Calibration.DecisiveCount == 0 {
		fmt.Fprintf(&sb, "- Annotated: %d, Uncertain: %d (%.2f%%), Agreement: N/A, FP: N/A, FN: N/A\n",
			r.Calibration.TotalAnnotated, r.Calibration.UncertainCount, r.Calibration.UncertainRate*100)
	} else {
		fmt.Fprintf(&sb, "- Annotated: %d, Uncertain: %d (%.2f%%), Agreement: %.2f%%, FP: %.2f%%, FN: %.2f%%\n",
			r.Calibration.TotalAnnotated, r.Calibration.UncertainCount,
			r.Calibration.UncertainRate*100, r.Calibration.AgreementRate*100,
			r.Calibration.FalsePositiveRate*100, r.Calibration.FalseNegativeRate*100)
	}

	if len(r.InfraErrors) > 0 {
		sb.WriteString("\n## Infrastructure Errors\n\n")
		for _, ie := range r.InfraErrors {
			fmt.Fprintf(&sb, "- %s (%s): %s\n", ie.TaskID, ie.Group, redactSecrets(ie.Reason))
		}
	}
	return redactSecrets(sb.String())
}

// RenderTasksJSONL serializes TaskPairRow records as JSONL.
func RenderTasksJSONL(r Report) ([]byte, error) {
	return encodeJSONL(r.Tasks)
}

// RenderBlindPackJSONL serializes anonymized BlindItem records as JSONL.
func RenderBlindPackJSONL(items []BlindItem) ([]byte, error) {
	return encodeJSONL(items)
}

// GenerateExperimentDir reads experiment files from dir and writes tasks.jsonl, report.md, blind_pack.jsonl, and summary.json.
func GenerateExperimentDir(dir string) (Report, error) {
	trialsData, err := os.ReadFile(filepath.Join(dir, "trials.json"))
	if err != nil {
		return Report{}, fmt.Errorf("read trials.json: %w", err)
	}
	var trials []manifest.TrialSpec
	if err := json.Unmarshal(trialsData, &trials); err != nil {
		return Report{}, fmt.Errorf("parse trials.json: %w", err)
	}

	verdicts, err := readJSONLRequired[verdict.Verdict](filepath.Join(dir, "verdicts.jsonl"))
	if err != nil {
		return Report{}, err
	}
	candidates, err := readJSONLOptional[CandidateArtifact](filepath.Join(dir, "candidates.jsonl"))
	if err != nil {
		return Report{}, err
	}
	semantics, err := readJSONLOptional[SemanticReview](filepath.Join(dir, "semantic_reviews.jsonl"))
	if err != nil {
		return Report{}, err
	}
	annotations, err := readJSONLOptional[HumanAnnotation](filepath.Join(dir, "human_annotations.jsonl"))
	if err != nil {
		return Report{}, err
	}

	r, err := BuildReport(trials, verdicts, candidates, semantics, annotations)
	if err != nil {
		return Report{}, err
	}

	tasksBytes, err := RenderTasksJSONL(r)
	if err != nil {
		return Report{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tasks.jsonl"), tasksBytes, 0o600); err != nil {
		return Report{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte(RenderMarkdown(r)), 0o600); err != nil {
		return Report{}, err
	}
	blindBytes, err := RenderBlindPackJSONL(r.BlindPack)
	if err != nil {
		return Report{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "blind_pack.jsonl"), blindBytes, 0o600); err != nil {
		return Report{}, err
	}
	summaryBytes, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return Report{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), summaryBytes, 0o600); err != nil {
		return Report{}, err
	}
	return r, nil
}

func encodeJSONL[T any](items []T) ([]byte, error) {
	var buf bytes.Buffer
	for _, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func readJSONLRequired[T any](path string) ([]T, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return parseJSONL[T](data, filepath.Base(path))
}

func readJSONLOptional[T any](path string) ([]T, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return parseJSONL[T](data, filepath.Base(path))
}

func parseJSONL[T any](data []byte, name string) ([]T, error) {
	var items []T
	reader := bufio.NewReader(bytes.NewReader(data))
	lineNum := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		lineNum++
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			var item T
			if uErr := json.Unmarshal([]byte(trimmed), &item); uErr != nil {
				return nil, fmt.Errorf("parse %s line %d: %w", name, lineNum, uErr)
			}
			items = append(items, item)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return items, nil
}

func blindID(expDigest, trialKey string) string {
	sum := sha256.Sum256([]byte(expDigest + "|" + trialKey))
	return "blind-" + hex.EncodeToString(sum[:6])
}

func sanitizeBlindText(s string) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(strings.ToLower(line), "trajectory") {
			continue
		}
		kept = append(kept, blindLeakPattern.ReplaceAllString(line, "[REDACTED_WORKFLOW]"))
	}
	return strings.Join(kept, "\n")
}

var hostPathPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)[A-Z]:\\Users\\[^\\/\s"']+`),
	regexp.MustCompile(`/(?:Users|home)/[^/\s"']+`),
}

// RedactText strips known secret patterns and host user home paths before external bundle export.
func RedactText(s string) string {
	out := redactSecrets(s)
	for _, re := range hostPathPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_PATH]")
	}
	return out
}

func redactSecrets(s string) string {
	out := s
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	return out
}

func verdictsEqual(a, b verdict.Verdict) bool {
	return a.TrialKey == b.TrialKey &&
		a.ExperimentDigest == b.ExperimentDigest &&
		a.TaskDigest == b.TaskDigest &&
		a.TaskID == b.TaskID &&
		a.Group == b.Group &&
		a.Repeat == b.Repeat &&
		a.Attempt == b.Attempt &&
		a.Status == b.Status &&
		a.PrimaryReason == b.PrimaryReason &&
		slices.Equal(a.AccompanyingReasons, b.AccompanyingReasons) &&
		a.CandidateDigest == b.CandidateDigest &&
		a.VerifierVersion == b.VerifierVersion &&
		a.VerifierDigest == b.VerifierDigest &&
		a.LogDigest == b.LogDigest &&
		a.AgentCostNanoUSD == b.AgentCostNanoUSD &&
		a.AgentDurationMS == b.AgentDurationMS
}

func semanticEqual(a, b SemanticReview) bool {
	return a.Label == b.Label &&
		a.Uncertain == b.Uncertain &&
		a.Notes == b.Notes &&
		slices.Equal(a.EvidenceRefs, b.EvidenceRefs)
}
