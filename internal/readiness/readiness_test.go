package readiness

import (
	"os"
	"strings"
	"testing"

	"dfs-eval/internal/core"
	"dfs-eval/internal/store"
)

func TestReadinessPackageBoundaries(t *testing.T) {
	pRaw := `{
		"schema_version":"eval/1","suite_id":"s1","seed":1,"repeats":1,
		"cells":[
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"pi:a","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"p1"}},
			{"task":{"domain":"state/1","input":"q1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:b","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"p1"}}
		]
	}`
	plan, err := core.Parse([]byte(pRaw))
	if err != nil {
		t.Fatal(err)
	}
	mkRun := func(id core.RunID, jobs int, cost int64, infraErrOnSecond bool) RunSnapshot {
		r, _ := core.NewRun(plan, id)
		proofs := make(map[string]TrialProof, len(r.Trials))
		var decs []core.Decision
		var dispatch []string
		var validCount, infraCount, succCount int
		for i, tr := range r.Trials {
			dispatch = append(dispatch, tr.ID)
			var cell core.FrozenCell
			for _, c := range plan.Cells {
				if c.ID == tr.CellID {
					cell = c
				}
			}
			st := "SUCCESS"
			acc := true
			evs := []string{"verifier_result.json"}
			if infraErrOnSecond && i == 1 {
				st = "INFRA_ERROR"
				acc = false
				evs = nil
				infraCount++
			} else {
				validCount++
				succCount++
			}
			cVal := cost
			dur := int64(10)
			decs = append(decs, core.Decision{
				AcceptancePassed: acc,
				Trial:            tr.ID,
				Attempt:          "a-" + tr.ID[:8],
				Task:             cell.TaskID,
				System:           cell.SubjectID,
				Rule:             cell.AssessmentID,
				Status:           st,
				Delivery:         st == "SUCCESS",
				Cost:             &cVal,
				Duration:         &dur,
				Evidence:         evs,
			})
			proofs[tr.ID] = TrialProof{
				VerifierDigest:  "sha256:v",
				EvidenceRefs:    []string{"verifier_result.json"},
				LogDigest:       "sha256:l",
				BillVerified:    true,
				CostNanoUSD:     &cVal,
				CleanupVerified: true,
			}
		}
		return RunSnapshot{
			RunID: id, Plan: plan, Jobs: jobs, AccountLimit: jobs,
			EvidenceSource: "live", Admitted: true, AdmissionDigest: "sha256:adm", StoreVerified: true,
			ImageDigests: map[string]string{"box:1": "sha256:img"},
			Systems: []SystemRecord{
				{SystemID: plan.Cells[0].SubjectID, Adapter: "pi:a", HarnessKind: "pi", Model: "m1", Price: "p1", Environment: "box:1"},
				{SystemID: plan.Cells[1].SubjectID, Adapter: "ext:b", HarnessKind: "external", Model: "m1", Price: "p1", Environment: "box:1"},
			},
			Artifacts: proofs,
			Progress: store.RunProgress{
				RunID: id, PlanID: plan.ID, Status: "done", Planned: 2, Done: 2,
				Valid: validCount, InfraErrors: infraCount, SuccessCount: succCount,
				SettledNanoUSD: cost * 2, Jobs: jobs, DispatchOrder: dispatch, WallClockMS: 100,
				Decisions: decs,
			},
		}
	}

	if _, err := CheckReadiness(Snapshot{}, ReleasePolicy{MaxRateDrop: -0.1}); err == nil {
		t.Fatal("negative interference threshold must return error")
	}
	resEmpty, err := CheckReadiness(Snapshot{}, ReleasePolicy{})
	if err != nil || resEmpty.Approved || resEmpty.RecommendedJobs != 1 {
		t.Fatalf("empty snapshot must be rejected cleanly: res=%+v err=%v", resEmpty, err)
	}

	// Cost ratio overflow must reject concurrent approval and fallback RecommendedJobs=1.
	snapCost := Snapshot{Runs: []RunSnapshot{mkRun("r-s", 1, 50, false), mkRun("r-c", 2, 80, false)}}
	polCost := ReleasePolicy{
		RequireSecondRealHarness:  true,
		AllowConcurrentComparison: true,
		MaxCostRatio:              1.2,
		RequireEgressFrozen:       true,
		RequirePriceTable:         true,
		EgressPolicyDigest:        "sha256:eg",
		PriceTableDigest:          "sha256:pt",
	}
	resCost, err := CheckReadiness(snapCost, polCost)
	if err != nil || resCost.Approved || resCost.InterferenceWithinBounds || resCost.RecommendedJobs != 1 {
		t.Fatalf("cost ratio exceedance must fail readiness and fallback jobs=1: res=%+v err=%v", resCost, err)
	}

	// Infra error delta exceedance must reject concurrent approval.
	snapInf := Snapshot{Runs: []RunSnapshot{mkRun("r-s", 1, 50, false), mkRun("r-c", 2, 50, true)}}
	resInf, err := CheckReadiness(snapInf, polCost)
	if err != nil || resInf.Approved || resInf.InterferenceWithinBounds || resInf.RecommendedJobs != 1 {
		t.Fatalf("infra_error delta exceedance must fail readiness and fallback jobs=1: res=%+v err=%v", resInf, err)
	}

	// Zero concurrent WallClockMS with MaxDurationRatio > 0 must fail closed and fallback RecommendedJobs=1.
	zeroWall := Snapshot{Runs: []RunSnapshot{mkRun("r-s", 1, 50, false), mkRun("r-c", 2, 50, false)}}
	zeroWall.Runs[1].Progress.WallClockMS = 0
	polWall := polCost
	polWall.MaxDurationRatio = 0.9
	resZeroWall, err := CheckReadiness(zeroWall, polWall)
	if err != nil || resZeroWall.Approved || resZeroWall.ConcurrencyVerified || resZeroWall.RecommendedJobs != 1 {
		t.Fatalf("zero concurrent WallClockMS must fail closed when MaxDurationRatio>0: res=%+v err=%v", resZeroWall, err)
	}

	// Zero-cost serial baseline vs non-zero concurrent cost with MaxCostRatio > 0 must fail closed.
	zeroSerCost := Snapshot{Runs: []RunSnapshot{mkRun("r-s", 1, 0, false), mkRun("r-c", 2, 50, false)}}
	resZeroSerCost, err := CheckReadiness(zeroSerCost, polCost)
	if err != nil || resZeroSerCost.Approved || resZeroSerCost.ConcurrencyVerified || resZeroSerCost.RecommendedJobs != 1 {
		t.Fatalf("zero serial cost vs non-zero concurrent cost must fail closed: res=%+v err=%v", resZeroSerCost, err)
	}

	// Missing price table or egress digest fails readiness cleanly.
	if rNoPt, err := CheckReadiness(Snapshot{Runs: []RunSnapshot{mkRun("r-s", 1, 50, false)}}, ReleasePolicy{RequireSecondRealHarness: true, RequirePriceTable: true}); err != nil || rNoPt.Approved {
		t.Fatalf("missing price table digest must fail readiness: %+v %v", rNoPt, err)
	}

	// ExportSanitizedPack must redact Windows paths & quoted secrets inside Summary.Decisions[].Reason before JSON escaping!
	leakSnap := Snapshot{Runs: []RunSnapshot{mkRun("r-s", 1, 50, false), mkRun("r-c", 2, 50, false)}}
	leakSnap.Runs[0].Progress.Decisions[0].Reason = `failed at C:\Users\SecretOwner\work API_KEY="supersecret123"`
	resLeak, err := CheckReadiness(leakSnap, ReleasePolicy{RequireSecondRealHarness: true, RequireEgressFrozen: true, RequirePriceTable: true, EgressPolicyDigest: "sha256:eg", PriceTableDigest: "sha256:pt"})
	if err != nil || !resLeak.Approved {
		t.Fatalf("unexpected leakSnap CheckReadiness failure: %+v err=%v", resLeak, err)
	}
	packDir := t.TempDir() + "-pack"
	if _, err := ExportSanitizedPack(packDir, leakSnap, resLeak); err != nil {
		t.Fatal(err)
	}
	rawJSON, err := os.ReadFile(packDir + "/readiness.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "SecretOwner") || strings.Contains(string(rawJSON), "supersecret123") {
		t.Fatalf("Summary.Decisions leaked escaped path or secret into readiness.json: %s", rawJSON)
	}
}
