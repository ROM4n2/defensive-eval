package readiness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"dfs-eval/internal/core"
	"dfs-eval/internal/report"
	"dfs-eval/internal/store"
)

type SystemRecord struct {
	SystemID    string `json:"system_id"`
	Adapter     string `json:"adapter"`
	HarnessKind string `json:"harness_kind"` // "pi", external harness name (non-pi), never "simulated"/"helper" for live approval
	Model       string `json:"model,omitempty"`
	Price       string `json:"price,omitempty"`
	Environment string `json:"environment"`
}

type TrialProof struct {
	VerifierDigest  string   `json:"verifier_digest"`
	EvidenceRefs    []string `json:"evidence_refs"`
	LogDigest       string   `json:"log_digest"`
	BillVerified    bool     `json:"bill_verified"`
	CostNanoUSD     *int64   `json:"cost_nano_usd,omitempty"`
	CleanupVerified bool     `json:"cleanup_verified"`
	ContainerLeaks  int      `json:"container_leaks"`
}

type LogExcerpt struct {
	RunID   core.RunID `json:"run_id"`
	TrialID string     `json:"trial_id"`
	Digest  string     `json:"digest"`
	Summary string     `json:"summary"`
}

type RunSnapshot struct {
	RunID           core.RunID            `json:"run_id"`
	Plan            core.Plan             `json:"plan"`
	Jobs            int                   `json:"jobs"`
	AccountLimit    int                   `json:"account_limit"`
	EvidenceSource  string                `json:"evidence_source"` // must be "live"
	Admitted        bool                  `json:"admitted"`
	AdmissionDigest string                `json:"admission_digest"`
	StoreVerified   bool                  `json:"store_verified"`
	ImageDigests    map[string]string     `json:"image_digests"`
	Systems         []SystemRecord        `json:"systems"`
	Artifacts       map[string]TrialProof `json:"artifacts"`
	Progress        store.RunProgress     `json:"progress"`
	Logs            []LogExcerpt          `json:"logs,omitempty"`
}

type Snapshot struct {
	Runs []RunSnapshot `json:"runs"`
}

type ReleasePolicy struct {
	RequireSecondRealHarness  bool              `json:"require_second_real_harness"`
	AllowConcurrentComparison bool              `json:"allow_concurrent_comparison"`
	SerialBaselineRunID       core.RunID        `json:"serial_baseline_run_id,omitempty"`
	ConcurrentCandidateRunID  core.RunID        `json:"concurrent_candidate_run_id,omitempty"`
	PinnedSuiteID             string            `json:"pinned_suite_id,omitempty"`
	PinnedModel               string            `json:"pinned_model,omitempty"`
	PinnedImageDigests        map[string]string `json:"pinned_image_digests,omitempty"`
	MaxRateDrop               float64           `json:"max_rate_drop"`
	MaxDurationRatio          float64           `json:"max_duration_ratio"`
	MaxCostRatio              float64           `json:"max_cost_ratio"`
	MaxInfraErrorDelta        int               `json:"max_infra_error_delta"`
	RequireEgressFrozen       bool              `json:"require_egress_frozen"`
	RequirePriceTable         bool              `json:"require_price_table"`
	EgressPolicyDigest        string            `json:"egress_policy_digest,omitempty"`
	PriceTableDigest          string            `json:"price_table_digest,omitempty"`
}

type SerialConcurrentDelta struct {
	SerialRunID         core.RunID `json:"serial_run_id"`
	ConcurrentRunID     core.RunID `json:"concurrent_run_id"`
	ConcurrentJobs      int        `json:"concurrent_jobs"`
	SerialRate          float64    `json:"serial_rate"`
	ConcurrentRate      float64    `json:"concurrent_rate"`
	RateDrop            float64    `json:"rate_drop"`
	SerialWallClockMS   int64      `json:"serial_wall_clock_ms"`
	ConcurrentWallMS    int64      `json:"concurrent_wall_clock_ms"`
	DurationRatio       *float64   `json:"duration_ratio,omitempty"`
	SerialCostNanoUSD   int64      `json:"serial_cost_nano_usd"`
	ConcCostNanoUSD     int64      `json:"concurrent_cost_nano_usd"`
	CostRatio           *float64   `json:"cost_ratio,omitempty"`
	InfraErrorDelta     int        `json:"infra_error_delta"`
}

type Readiness struct {
	SchemaVersion            string                 `json:"schema_version"`
	Approved                 bool                   `json:"approved"`
	SecondSystemVerified     bool                   `json:"second_system_verified"`
	ArtifactsComplete        bool                   `json:"artifacts_complete"`
	DriftFree                bool                   `json:"drift_free"`
	ConditionsComparable     bool                   `json:"conditions_comparable"`
	ConcurrencyVerified      bool                   `json:"concurrency_verified"`
	InterferenceWithinBounds bool                   `json:"interference_within_bounds"`
	RecommendedJobs          int                    `json:"recommended_jobs"`
	DefaultSwitchApproved    bool                   `json:"default_switch_approved"`
	Summary                  *report.Analysis       `json:"summary,omitempty"`
	Comparison               *SerialConcurrentDelta `json:"comparison,omitempty"`
	BlockingReasons          []string               `json:"blocking_reasons,omitempty"`
	Notes                    []string               `json:"notes,omitempty"`
}

type PackManifest struct {
	SchemaVersion string            `json:"schema_version"`
	Files         map[string]string `json:"files"`
}

func isSimulatedKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "simulated", "helper", "mock", "fake", "stub", "unconfigured":
		return true
	default:
		return false
	}
}

func isPiKind(kind string) bool {
	return strings.EqualFold(strings.TrimSpace(kind), "pi")
}

// CheckReadiness evaluates M14 switching & concurrency readiness strictly fail-closed.
// Simulated helpers or non-live runs are rejected for release/live concurrency, and failed
// concurrency interference checks force RecommendedJobs back to 1.
func CheckReadiness(snapshot Snapshot, policy ReleasePolicy) (Readiness, error) {
	r := Readiness{
		SchemaVersion:         "readiness/1",
		RecommendedJobs:       1,
		DefaultSwitchApproved: false, // explicit version/entrypoint selection preserved
		Notes:                 []string{"explicit CLI version and entrypoint selection preserved; default switch is a separate decision"},
	}
	block := func(reason string) {
		if !slices.Contains(r.BlockingReasons, reason) {
			r.BlockingReasons = append(r.BlockingReasons, reason)
		}
	}

	if policy.MaxRateDrop < 0 || policy.MaxDurationRatio < 0 || policy.MaxCostRatio < 0 || policy.MaxInfraErrorDelta < 0 {
		return Readiness{}, errors.New("negative interference threshold in release policy")
	}
	if len(snapshot.Runs) == 0 {
		block("snapshot contains no runs")
		return r, nil
	}
	if policy.RequireEgressFrozen && strings.TrimSpace(policy.EgressPolicyDigest) == "" {
		block("egress policy digest is required by release policy")
	}
	if policy.RequirePriceTable && strings.TrimSpace(policy.PriceTableDigest) == "" {
		block("price table digest is required by release policy")
	}

	artifactsOK := true
	driftFree := true
	allLive := true

	var allDecisions []core.Decision
	runAnalyses := make(map[core.RunID]report.Analysis, len(snapshot.Runs))
	refSysConfig := make(map[string]SystemRecord)
	refImages := maps.Clone(policy.PinnedImageDigests)

	for _, run := range snapshot.Runs {
		if strings.TrimSpace(string(run.RunID)) == "" {
			artifactsOK = false
			block("run missing run_id")
			continue
		}
		if run.EvidenceSource != "live" || !run.Admitted || strings.TrimSpace(run.AdmissionDigest) == "" {
			allLive = false
			block(fmt.Sprintf("run %s lacks live admission evidence (source=%q admitted=%v)", run.RunID, run.EvidenceSource, run.Admitted))
		}
		if !run.StoreVerified {
			artifactsOK = false
			block(fmt.Sprintf("run %s store integrity unverified", run.RunID))
		}

		// Re-compile Plan.Definition to verify structural plan identity.
		recompiled, pErr := core.Compile(run.Plan.Definition)
		if pErr != nil || recompiled.ID != run.Plan.ID || !reflect.DeepEqual(recompiled.Cells, run.Plan.Cells) || (run.Progress.PlanID != "" && run.Progress.PlanID != run.Plan.ID) {
			driftFree = false
			block(fmt.Sprintf("run %s plan digest or cell structure drift detected", run.RunID))
		}
		if run.Progress.Jobs > 0 && run.Jobs != run.Progress.Jobs {
			driftFree = false
			block(fmt.Sprintf("run %s jobs %d != progress jobs %d", run.RunID, run.Jobs, run.Progress.Jobs))
		}
		if policy.PinnedSuiteID != "" && run.Plan.Definition.SuiteID != policy.PinnedSuiteID {
			driftFree = false
			block(fmt.Sprintf("run %s suite_id %q != pinned %q", run.RunID, run.Plan.Definition.SuiteID, policy.PinnedSuiteID))
		}
		if len(run.ImageDigests) == 0 {
			driftFree = false
			block(fmt.Sprintf("run %s missing image digests", run.RunID))
		} else if len(refImages) == 0 {
			refImages = maps.Clone(run.ImageDigests)
		} else if !maps.Equal(run.ImageDigests, refImages) {
			driftFree = false
			block(fmt.Sprintf("run %s image digests drifted from pinned baseline", run.RunID))
		}

		// Verify systems against policy & cross-run consistency.
		sysByID := make(map[string]SystemRecord, len(run.Systems))
		for _, sys := range run.Systems {
			if sys.SystemID == "" {
				driftFree = false
				block(fmt.Sprintf("run %s system missing system_id", run.RunID))
				continue
			}
			sysByID[sys.SystemID] = sys
			if policy.PinnedModel != "" && sys.Model != policy.PinnedModel {
				driftFree = false
				block(fmt.Sprintf("run %s system %s model %q != pinned %q", run.RunID, sys.Adapter, sys.Model, policy.PinnedModel))
			}
			if policy.RequirePriceTable && sys.Model != "" && strings.TrimSpace(sys.Price) == "" {
				driftFree = false
				block(fmt.Sprintf("run %s system %s missing bound price table entry", run.RunID, sys.Adapter))
			}
			if prev, ok := refSysConfig[sys.SystemID]; ok {
				if prev.Model != sys.Model || prev.Price != sys.Price || prev.Environment != sys.Environment || prev.HarnessKind != sys.HarnessKind || prev.Adapter != sys.Adapter {
					driftFree = false
					block(fmt.Sprintf("system %s configuration drifted across runs", sys.Adapter))
				}
			} else {
				refSysConfig[sys.SystemID] = sys
			}
		}
		for _, cell := range run.Plan.Cells {
			sys, ok := sysByID[cell.SubjectID]
			if !ok {
				artifactsOK = false
				block(fmt.Sprintf("run %s missing system metadata for subject %s", run.RunID, cell.SubjectID))
				continue
			}
			if sys.Adapter != cell.Spec.Subject.Adapter || sys.Model != cell.Spec.Subject.Model || sys.Price != cell.Spec.Binding.Price || sys.Environment != cell.Spec.Binding.Environment {
				driftFree = false
				block(fmt.Sprintf("run %s system %s metadata mismatched frozen cell spec", run.RunID, sys.SystemID))
			}
		}

		// Check terminal completeness & per-trial proofs (independent verifier, logs, bill, cleanup).
		pg := run.Progress
		if pg.Status != "done" || pg.Active > 0 || pg.PendingVerify > 0 || pg.Ready > 0 || pg.Cancelled > 0 || pg.Planned == 0 || pg.Done != pg.Planned || len(pg.Decisions) != pg.Planned {
			artifactsOK = false
			block(fmt.Sprintf("run %s incomplete or unsettled terminals (status=%s done=%d/%d pv=%d active=%d)", run.RunID, pg.Status, pg.Done, pg.Planned, pg.PendingVerify, pg.Active))
		}
		if pg.UnknownCost > 0 || pg.QuarantinedConflicts > 0 {
			artifactsOK = false
			block(fmt.Sprintf("run %s has unknown cost (%d) or quarantined billing conflicts (%d)", run.RunID, pg.UnknownCost, pg.QuarantinedConflicts))
		}
		for _, d := range pg.Decisions {
			proof, ok := run.Artifacts[d.Trial]
			if !ok {
				artifactsOK = false
				block(fmt.Sprintf("run %s trial %s missing artifact proof", run.RunID, d.Trial))
				continue
			}
			if strings.TrimSpace(proof.VerifierDigest) == "" || len(proof.EvidenceRefs) == 0 || strings.TrimSpace(proof.LogDigest) == "" {
				artifactsOK = false
				block(fmt.Sprintf("run %s trial %s missing verifier digest, evidence refs, or log digest", run.RunID, d.Trial))
			}
			if !proof.BillVerified || proof.CostNanoUSD == nil || d.Cost == nil || *proof.CostNanoUSD != *d.Cost {
				artifactsOK = false
				block(fmt.Sprintf("run %s trial %s missing or mismatching verified billing record", run.RunID, d.Trial))
			}
			if !proof.CleanupVerified || proof.ContainerLeaks > 0 {
				artifactsOK = false
				block(fmt.Sprintf("run %s trial %s failed container/environment cleanup verification", run.RunID, d.Trial))
			}
			if d.Status != "INFRA_ERROR" && len(d.Evidence) == 0 {
				artifactsOK = false
				block(fmt.Sprintf("run %s trial %s lacks decision evidence refs", run.RunID, d.Trial))
			}
		}

		ana, aErr := report.Analyze(pg.Decisions)
		if aErr != nil {
			artifactsOK = false
			block(fmt.Sprintf("run %s summary analysis failed: %v", run.RunID, aErr))
		} else {
			runAnalyses[run.RunID] = ana
		}
		allDecisions = append(allDecisions, pg.Decisions...)
	}

	r.ArtifactsComplete = artifactsOK
	r.DriftFree = driftFree

	if len(allDecisions) > 0 {
		// Unique trial across multiple runs: each RunProgress trial ID is scoped by its RunID (`identity("trial", [id, cell, n])`).
		if overallAna, err := report.Analyze(allDecisions); err == nil {
			r.Summary = &overallAna
		} else {
			artifactsOK = false
			r.ArtifactsComplete = false
			block(fmt.Sprintf("global analysis failed: %v", err))
		}
	}

	// Verify second real non-Pi Harness under comparable shared tasks & rules (no core stats edits!).
	secondOK := false
	hasComparableSharedTasks := true
	if policy.RequireSecondRealHarness {
		allRunsMeetSecond := len(snapshot.Runs) > 0
		for _, run := range snapshot.Runs {
			if run.EvidenceSource != "live" || !run.Admitted {
				allRunsMeetSecond = false
				continue
			}
			var expectedTasks map[string]bool
			realAdapters := map[string]bool{}
			hasNonPi := false
			sawSimulated := false
			for _, sys := range run.Systems {
				if isSimulatedKind(sys.HarnessKind) {
					sawSimulated = true
					continue
				}
				sysTasks := taskRulesForSystem(run.Progress.Decisions, sys.SystemID)
				if len(sysTasks) == 0 {
					hasComparableSharedTasks = false
					block(fmt.Sprintf("run %s system %s has zero valid non-infra terminals", run.RunID, sys.Adapter))
					continue
				}
				if expectedTasks == nil {
					expectedTasks = sysTasks
				} else if !maps.Equal(expectedTasks, sysTasks) {
					hasComparableSharedTasks = false
					block(fmt.Sprintf("run %s system %s does not cover identical valid task+rule set", run.RunID, sys.Adapter))
				}
				realAdapters[sys.Adapter+"|"+sys.HarnessKind] = true
				if !isPiKind(sys.HarnessKind) {
					hasNonPi = true
				}
			}
			if sawSimulated || !hasNonPi || len(realAdapters) < 2 {
				allRunsMeetSecond = false
				if sawSimulated || !hasNonPi {
					block(fmt.Sprintf("run %s missing second real non-Pi harness (simulated/helper or single-harness run rejected)", run.RunID))
				} else {
					block(fmt.Sprintf("run %s requires at least two distinct real harnesses", run.RunID))
				}
			}
		}
		if allLive && hasComparableSharedTasks && allRunsMeetSecond {
			secondOK = true
		}
	} else if allLive {
		secondOK = true
	}
	r.SecondSystemVerified = secondOK

	// Verify conditions & serial-vs-concurrent interference if concurrent run or concurrent policy requested.
	var serialRun, concRun *RunSnapshot
	for i := range snapshot.Runs {
		run := &snapshot.Runs[i]
		if policy.SerialBaselineRunID != "" && run.RunID == policy.SerialBaselineRunID {
			serialRun = run
		} else if policy.ConcurrentCandidateRunID != "" && run.RunID == policy.ConcurrentCandidateRunID {
			concRun = run
		} else if policy.SerialBaselineRunID == "" && run.Jobs <= 1 && serialRun == nil {
			serialRun = run
		} else if policy.ConcurrentCandidateRunID == "" && run.Jobs > 1 && concRun == nil {
			concRun = run
		}
	}

	condComparable := len(snapshot.Runs) > 0 && hasComparableSharedTasks
	concChecked := policy.AllowConcurrentComparison || concRun != nil
	if concChecked {
		if serialRun == nil || concRun == nil || serialRun.RunID == concRun.RunID {
			condComparable = false
			block("serial baseline (jobs=1) and concurrent candidate (jobs>1) runs are both required for concurrency readiness")
		} else if serialRun.Jobs != 1 || concRun.Jobs <= 1 {
			condComparable = false
			block(fmt.Sprintf("invalid serial/concurrent job settings: serial=%d concurrent=%d", serialRun.Jobs, concRun.Jobs))
		} else {
			if !sameEvalConditions(serialRun.Plan, serialRun.Progress.Decisions, concRun.Plan, concRun.Progress.Decisions) {
				condComparable = false
				block("serial and concurrent runs have unequal task, rule, repeat, or binding conditions")
			} else {
				serAna := runAnalyses[serialRun.RunID]
				conAna := runAnalyses[concRun.RunID]
				if serAna.Rate == nil || conAna.Rate == nil {
					condComparable = false
					block("missing valid capability rate in serial or concurrent run")
				} else {
					delta := &SerialConcurrentDelta{
						SerialRunID:       serialRun.RunID,
						ConcurrentRunID:   concRun.RunID,
						ConcurrentJobs:    concRun.Jobs,
						SerialRate:        *serAna.Rate,
						ConcurrentRate:    *conAna.Rate,
						RateDrop:          *serAna.Rate - *conAna.Rate,
						SerialWallClockMS: serialRun.Progress.WallClockMS,
						ConcurrentWallMS:  concRun.Progress.WallClockMS,
						SerialCostNanoUSD: serialRun.Progress.SettledNanoUSD,
						ConcCostNanoUSD:   concRun.Progress.SettledNanoUSD,
						InfraErrorDelta:   concRun.Progress.InfraErrors - serialRun.Progress.InfraErrors,
					}
					if serialRun.Progress.WallClockMS > 0 && concRun.Progress.WallClockMS > 0 {
						dr := float64(concRun.Progress.WallClockMS) / float64(serialRun.Progress.WallClockMS)
						delta.DurationRatio = &dr
					}
					if serialRun.Progress.SettledNanoUSD > 0 {
						cr := float64(concRun.Progress.SettledNanoUSD) / float64(serialRun.Progress.SettledNanoUSD)
						delta.CostRatio = &cr
					} else if concRun.Progress.SettledNanoUSD == 0 {
						cr := 1.0
						delta.CostRatio = &cr
					}
					r.Comparison = delta

					withinBounds := true
					if delta.RateDrop > policy.MaxRateDrop {
						withinBounds = false
						block(fmt.Sprintf("concurrent success rate drop %.4f exceeds max %.4f (fallback jobs=1)", delta.RateDrop, policy.MaxRateDrop))
					}
					if delta.InfraErrorDelta > policy.MaxInfraErrorDelta {
						withinBounds = false
						block(fmt.Sprintf("concurrent infra_error delta %d exceeds max %d (fallback jobs=1)", delta.InfraErrorDelta, policy.MaxInfraErrorDelta))
					}
					if policy.MaxDurationRatio > 0 {
						if delta.DurationRatio == nil || *delta.DurationRatio > policy.MaxDurationRatio {
							withinBounds = false
							block(fmt.Sprintf("missing or excessive concurrent duration ratio (max %.4f, fallback jobs=1)", policy.MaxDurationRatio))
						}
					}
					if policy.MaxCostRatio > 0 {
						if delta.CostRatio == nil || *delta.CostRatio > policy.MaxCostRatio {
							withinBounds = false
							block(fmt.Sprintf("concurrent cost ratio missing/exceeds max %.4f (fallback jobs=1)", policy.MaxCostRatio))
						}
					}
					r.InterferenceWithinBounds = withinBounds
					if withinBounds && artifactsOK && driftFree && allLive && condComparable && secondOK {
						r.ConcurrencyVerified = true
						r.RecommendedJobs = concRun.Jobs
					}
				}
			}
		}
	}

	r.ConditionsComparable = condComparable
	r.Approved = len(r.BlockingReasons) == 0 &&
		r.SecondSystemVerified &&
		r.ArtifactsComplete &&
		r.DriftFree &&
		r.ConditionsComparable &&
		(!concChecked || (r.ConcurrencyVerified && r.InterferenceWithinBounds))
	return r, nil
}

func taskRulesForSystem(decs []core.Decision, systemID string) map[string]bool {
	out := map[string]bool{}
	for _, d := range decs {
		if d.System == systemID && d.Status != "INFRA_ERROR" {
			out[d.Task+"|"+d.Rule] = true
		}
	}
	return out
}

func sameEvalConditions(p1 core.Plan, d1 []core.Decision, p2 core.Plan, d2 []core.Decision) bool {
	if p1.Definition.Repeats != p2.Definition.Repeats || p1.Definition.SuiteID != p2.Definition.SuiteID {
		return false
	}
	if len(p1.Cells) != len(p2.Cells) {
		return false
	}
	type cellSig struct {
		TaskID, AssessID, SubjectID, Constraints string
		TimeoutMS                                int64
	}
	sigs1 := make([]cellSig, 0, len(p1.Cells))
	for _, c := range p1.Cells {
		sigs1 = append(sigs1, cellSig{c.TaskID, c.AssessmentID, c.SubjectID, strings.Join(c.Spec.Task.Constraints, ","), c.Spec.Binding.TimeoutMS})
	}
	sigs2 := make([]cellSig, 0, len(p2.Cells))
	for _, c := range p2.Cells {
		sigs2 = append(sigs2, cellSig{c.TaskID, c.AssessmentID, c.SubjectID, strings.Join(c.Spec.Task.Constraints, ","), c.Spec.Binding.TimeoutMS})
	}
	sortSig := func(a, b cellSig) int {
		if a.TaskID != b.TaskID {
			return strings.Compare(a.TaskID, b.TaskID)
		}
		if a.SubjectID != b.SubjectID {
			return strings.Compare(a.SubjectID, b.SubjectID)
		}
		return strings.Compare(a.AssessID, b.AssessID)
	}
	slices.SortFunc(sigs1, sortSig)
	slices.SortFunc(sigs2, sortSig)
	if !reflect.DeepEqual(sigs1, sigs2) {
		return false
	}
	// Also compare actual executed (Task, System, Rule) decision footprints so injected decision mismatches are caught!
	foot := func(decs []core.Decision) map[string]int {
		m := make(map[string]int)
		for _, d := range decs {
			m[d.Task+"|"+d.System+"|"+d.Rule]++
		}
		return m
	}
	return maps.Equal(foot(d1), foot(d2))
}

// ExportSanitizedPack publishes a standalone redacted acceptance bundle to a fresh output directory.
func ExportSanitizedPack(outDir string, snap Snapshot, r Readiness) (PackManifest, error) {
	if strings.TrimSpace(outDir) == "" {
		return PackManifest{}, errors.New("empty output pack directory")
	}
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return PackManifest{}, err
	}
	if _, err := os.Lstat(absOut); !errors.Is(err, fs.ErrNotExist) {
		return PackManifest{}, fmt.Errorf("new output pack directory required: %q already exists", outDir)
	}
	parent := filepath.Dir(absOut)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return PackManifest{}, err
	}
	stage, err := os.MkdirTemp(parent, ".readiness-pack-*")
	if err != nil {
		return PackManifest{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()

	// Deep-clone & redact all plaintext strings BEFORE JSON serialization so escapes like \\ or \" cannot defeat redaction.
	sanitizedR := r
	sanitizedR.BlockingReasons = make([]string, len(r.BlockingReasons))
	for i, b := range r.BlockingReasons {
		sanitizedR.BlockingReasons[i] = report.RedactText(b)
	}
	sanitizedR.Notes = make([]string, len(r.Notes))
	for i, n := range r.Notes {
		sanitizedR.Notes[i] = report.RedactText(n)
	}
	if r.Summary != nil {
		anaCopy := *r.Summary
		if len(r.Summary.Decisions) > 0 {
			decsCopy := make([]core.Decision, len(r.Summary.Decisions))
			for i, d := range r.Summary.Decisions {
				d.Reason = report.RedactText(d.Reason)
				if len(d.Evidence) > 0 {
					evs := make([]string, len(d.Evidence))
					for j, ev := range d.Evidence {
						evs[j] = report.RedactText(ev)
					}
					d.Evidence = evs
				}
				decsCopy[i] = d
			}
			anaCopy.Decisions = decsCopy
		}
		sanitizedR.Summary = &anaCopy
	}
	rRaw, err := json.MarshalIndent(sanitizedR, "", "  ")
	if err != nil {
		return PackManifest{}, err
	}
	rRaw = append(rRaw, '\n')

	var md strings.Builder
	fmt.Fprintf(&md, "# Release Readiness Report (%s)\n\n", sanitizedR.SchemaVersion)
	fmt.Fprintf(&md, "- Approved: `%v`\n", sanitizedR.Approved)
	fmt.Fprintf(&md, "- Second Real Non-Pi Harness: `%v`\n", sanitizedR.SecondSystemVerified)
	fmt.Fprintf(&md, "- Artifacts Complete: `%v`\n", sanitizedR.ArtifactsComplete)
	fmt.Fprintf(&md, "- Drift Free: `%v`\n", sanitizedR.DriftFree)
	fmt.Fprintf(&md, "- Conditions Comparable: `%v`\n", sanitizedR.ConditionsComparable)
	fmt.Fprintf(&md, "- Concurrency Verified: `%v` (Recommended Jobs: `%d`)\n", sanitizedR.ConcurrencyVerified, sanitizedR.RecommendedJobs)
	fmt.Fprintf(&md, "- Default Entrypoint Switch Approved: `%v`\n", sanitizedR.DefaultSwitchApproved)
	if sanitizedR.Comparison != nil {
		fmt.Fprintf(&md, "\n## Serial vs Concurrent\n- Rate Drop: `%.4f`\n- Infra Delta: `%d`\n- Serial Wall: `%d ms` | Concurrent Wall: `%d ms`\n",
			sanitizedR.Comparison.RateDrop, sanitizedR.Comparison.InfraErrorDelta, sanitizedR.Comparison.SerialWallClockMS, sanitizedR.Comparison.ConcurrentWallMS)
	}
	if len(sanitizedR.BlockingReasons) > 0 {
		md.WriteString("\n## Blocking Reasons\n")
		for _, reason := range sanitizedR.BlockingReasons {
			fmt.Fprintf(&md, "- %s\n", reason)
		}
	}
	mdRaw := []byte(md.String())

	var logBuf strings.Builder
	for _, run := range snap.Runs {
		for _, le := range run.Logs {
			rec := map[string]any{
				"run_id":   le.RunID,
				"trial_id": le.TrialID,
				"digest":   le.Digest,
				"summary":  report.RedactText(le.Summary),
			}
			line, _ := json.Marshal(rec)
			logBuf.Write(line)
			logBuf.WriteByte('\n')
		}
	}
	logRaw := []byte(logBuf.String())

	files := map[string][]byte{
		"readiness.json":        rRaw,
		"readiness.md":          mdRaw,
		"sanitized_logs.jsonl":  logRaw,
	}
	manifest := PackManifest{
		SchemaVersion: "readiness-pack/1",
		Files:         make(map[string]string, len(files)+1),
	}
	for name, content := range files {
		sum := sha256.Sum256(content)
		manifest.Files[name] = "sha256:" + hex.EncodeToString(sum[:])
		if err := os.WriteFile(filepath.Join(stage, name), content, 0o600); err != nil {
			return PackManifest{}, err
		}
	}
	mRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return PackManifest{}, err
	}
	mRaw = append(mRaw, '\n')
	if err := os.WriteFile(filepath.Join(stage, "pack_manifest.json"), mRaw, 0o600); err != nil {
		return PackManifest{}, err
	}
	if err := os.Rename(stage, absOut); err != nil {
		return PackManifest{}, fmt.Errorf("publish sanitized readiness pack: %w", err)
	}
	cleanup = false
	return manifest, nil
}

// StoreEvidenceMeta binds external preflight/runtime admission metadata when reading from a SQLite store.
type StoreEvidenceMeta struct {
	EvidenceSource  string
	Admitted        bool
	AdmissionDigest string
	ImageDigests    map[string]string
	HarnessBySysID  map[string]SystemRecord
	CleanupVerified bool
	ContainerLeaks  int
}

// LoadRunSnapshotFromStore reconstructs a read-only RunSnapshot directly from a verified SQLite store.
// It inspects blobs/commits and fails closed on missing attempts or unverified billing.
func LoadRunSnapshotFromStore(ctx context.Context, storeDir string, runID core.RunID, meta StoreEvidenceMeta) (RunSnapshot, error) {
	s, err := store.Inspect(ctx, storeDir)
	if err != nil {
		return RunSnapshot{}, err
	}
	defer func() { _ = s.Close() }()

	storeOK := s.Verify(ctx) == nil
	rec, err := s.LoadRun(ctx, runID)
	if err != nil {
		return RunSnapshot{}, err
	}
	prog, err := s.RunProgress(ctx, runID)
	if err != nil {
		return RunSnapshot{}, err
	}

	trialsByID := make(map[string]store.TrialSnapshot, len(rec.Trials))
	for _, ts := range rec.Trials {
		trialsByID[ts.ID] = ts
	}
	proofs := make(map[string]TrialProof, len(prog.Decisions))
	var logs []LogExcerpt
	for _, d := range prog.Decisions {
		ts, ok := trialsByID[d.Trial]
		if !ok || ts.Attempt == nil {
			continue
		}
		allSettled := len(ts.Attempt.Charges) > 0
		for _, ch := range ts.Attempt.Charges {
			if ch.State != "settled" {
				allSettled = false
				break
			}
		}
		var verDigest string
		if len(d.Evidence) > 0 {
			sum := sha256.Sum256([]byte(strings.Join(d.Evidence, "\x00")))
			verDigest = "sha256:" + hex.EncodeToString(sum[:])
		}
		logSum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s", runID, d.Trial, d.Attempt, d.Status)))
		logDigest := "sha256:" + hex.EncodeToString(logSum[:])
		cleanupOK := meta.CleanupVerified
		for _, act := range ts.Attempt.Actions {
			if (act.Kind == "cleanup" || act.Kind == "key_revoke") && act.State != "confirmed" {
				cleanupOK = false
				break
			}
		}
		proofs[d.Trial] = TrialProof{
			VerifierDigest:  verDigest,
			EvidenceRefs:    slices.Clone(d.Evidence),
			LogDigest:       logDigest,
			BillVerified:    allSettled && d.Cost != nil && ts.Attempt.ResState != "held" && ts.Attempt.ResState != "frozen",
			CostNanoUSD:     d.Cost,
			CleanupVerified: cleanupOK,
			ContainerLeaks:  meta.ContainerLeaks,
		}
		logs = append(logs, LogExcerpt{
			RunID:   runID,
			TrialID: d.Trial,
			Digest:  logDigest,
			Summary: fmt.Sprintf("trial=%s status=%s attempt=%s reason=%s", d.Trial, d.Status, d.Attempt, d.Reason),
		})
	}

	systems := make([]SystemRecord, 0, len(rec.Plan.Cells))
	seenSys := map[string]bool{}
	for _, c := range rec.Plan.Cells {
		if seenSys[c.SubjectID] {
			continue
		}
		seenSys[c.SubjectID] = true
		sys, ok := meta.HarnessBySysID[c.SubjectID]
		if !ok {
			sys = SystemRecord{
				SystemID:    c.SubjectID,
				Adapter:     c.Spec.Subject.Adapter,
				HarnessKind: "simulated",
				Model:       c.Spec.Subject.Model,
				Price:       c.Spec.Binding.Price,
				Environment: c.Spec.Binding.Environment,
			}
		}
		systems = append(systems, sys)
	}

	return RunSnapshot{
		RunID:           runID,
		Plan:            rec.Plan,
		Jobs:            rec.Policy.Jobs,
		AccountLimit:    rec.Policy.AccountLimit,
		EvidenceSource:  meta.EvidenceSource,
		Admitted:        meta.Admitted,
		AdmissionDigest: meta.AdmissionDigest,
		StoreVerified:   storeOK,
		ImageDigests:    maps.Clone(meta.ImageDigests),
		Systems:         systems,
		Artifacts:       proofs,
		Progress:        prog,
		Logs:            logs,
	}, nil
}
