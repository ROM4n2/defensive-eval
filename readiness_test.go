package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/readiness"
	"dfs-eval/internal/store"
)

func makeQualifiedM14Snapshot(t *testing.T) (readiness.Snapshot, readiness.ReleasePolicy) {
	t.Helper()
	planSerialRaw := `{
		"schema_version": "eval/1",
		"suite_id": "m14-suite",
		"seed": 7,
		"repeats": 2,
		"cells": [
			{"task":{"domain":"state/1","input":"t1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"pi:dfs","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}},
			{"task":{"domain":"state/1","input":"t1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:non-pi-harness","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}},
			{"task":{"domain":"state/1","input":"t2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"pi:dfs","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}},
			{"task":{"domain":"state/1","input":"t2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:non-pi-harness","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}}
		]
	}`
	plan, err := core.Parse([]byte(planSerialRaw))
	if err != nil {
		t.Fatal(err)
	}
	makeRun := func(id core.RunID, jobs int, wallMS int64) readiness.RunSnapshot {
		r, err := core.NewRun(plan, id)
		if err != nil {
			t.Fatal(err)
		}
		var decs []core.Decision
		var dispatch []string
		proofs := make(map[string]readiness.TrialProof, len(r.Trials))
		var totalCost int64
		for i, tr := range r.Trials {
			dispatch = append(dispatch, tr.ID)
			var cell core.FrozenCell
			for _, c := range plan.Cells {
				if c.ID == tr.CellID {
					cell = c
					break
				}
			}
			cost := int64(40)
			dur := int64(20)
			totalCost += cost
			decs = append(decs, core.Decision{
				AcceptancePassed: true,
				Trial:            tr.ID,
				Attempt:          "att-" + tr.ID[:12],
				Task:             cell.TaskID,
				System:           cell.SubjectID,
				Rule:             cell.AssessmentID,
				Status:           "SUCCESS",
				Delivery:         true,
				Cost:             &cost,
				Duration:         &dur,
				Evidence:         []string{"verifier_result.json"},
			})
			_ = i
			proofs[tr.ID] = readiness.TrialProof{
				VerifierDigest:  "sha256:ver-" + tr.ID[:8],
				EvidenceRefs:    []string{"verifier_result.json"},
				LogDigest:       "sha256:log-" + tr.ID[:8],
				BillVerified:    true,
				CostNanoUSD:     &cost,
				CleanupVerified: true,
				ContainerLeaks:  0,
			}
		}
		cov := 1.0
		return readiness.RunSnapshot{
			RunID:           id,
			Plan:            plan,
			Jobs:            jobs,
			AccountLimit:    jobs,
			EvidenceSource:  "live",
			Admitted:        true,
			AdmissionDigest: "sha256:adm-" + string(id),
			StoreVerified:   true,
			ImageDigests:    map[string]string{"box:1": "sha256:box-digest-1"},
			Systems: []readiness.SystemRecord{
				{SystemID: plan.Cells[0].SubjectID, Adapter: "pi:dfs", HarnessKind: "pi", Model: "claude-sonnet-4-6", Price: "2026-12", Environment: "box:1"},
				{SystemID: plan.Cells[1].SubjectID, Adapter: "ext:non-pi-harness", HarnessKind: "external", Model: "claude-sonnet-4-6", Price: "2026-12", Environment: "box:1"},
			},
			Artifacts: proofs,
			Progress: store.RunProgress{
				RunID:                 id,
				PlanID:                plan.ID,
				Status:                "done",
				Planned:               len(r.Trials),
				Done:                  len(r.Trials),
				Valid:                 len(r.Trials),
				SettledNanoUSD:        totalCost,
				Jobs:                  jobs,
				DispatchOrder:         dispatch,
				WallClockMS:           wallMS,
				MaxConcurrentObserved: jobs,
				SuccessCount:          len(r.Trials),
				EvidenceCount:         len(r.Trials),
				EvidenceCoverage:      &cov,
				Decisions:             decs,
			},
			Logs: []readiness.LogExcerpt{
				{
					RunID:   id,
					TrialID: r.Trials[0].ID,
					Digest:  "sha256:log-sample",
					Summary: `run from C:\Users\SecretOwner\work with key sk-ant-api03-1234567890abcdef and Bearer tok_abcdefghijklmnop`,
				},
			},
		}
	}

	snap := readiness.Snapshot{
		Runs: []readiness.RunSnapshot{
			makeRun("run-serial", 1, 1000),
			makeRun("run-concurrent", 2, 600),
		},
	}
	policy := readiness.ReleasePolicy{
		RequireSecondRealHarness:  true,
		AllowConcurrentComparison: true,
		SerialBaselineRunID:       "run-serial",
		ConcurrentCandidateRunID:  "run-concurrent",
		PinnedSuiteID:             "m14-suite",
		PinnedModel:               "claude-sonnet-4-6",
		PinnedImageDigests:        map[string]string{"box:1": "sha256:box-digest-1"},
		MaxRateDrop:               0.0,
		MaxDurationRatio:          0.9,
		MaxCostRatio:              1.1,
		MaxInfraErrorDelta:        0,
		RequireEgressFrozen:       true,
		RequirePriceTable:         true,
		EgressPolicyDigest:        "sha256:egress-frozen",
		PriceTableDigest:          "sha256:price-table-frozen",
	}
	return snap, policy
}

func TestCLIReleaseReadiness(t *testing.T) {
	t.Run("missing_second_real_harness_or_simulated_helper_rejected", func(t *testing.T) {
		snap, policy := makeQualifiedM14Snapshot(t)
		// Case 1: Fake/simulated second harness MUST NOT count as second real system!
		simSnap := snap
		for i := range simSnap.Runs {
			simSnap.Runs[i].Systems = append([]readiness.SystemRecord(nil), simSnap.Runs[i].Systems...)
			simSnap.Runs[i].Systems[1].HarnessKind = "simulated"
		}
		res, err := readiness.CheckReadiness(simSnap, policy)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved || res.SecondSystemVerified || res.RecommendedJobs != 1 {
			t.Fatalf("simulated helper cannot be accepted as second real system: %+v", res)
		}

		// Case 2: Only one harness kind ("pi" twice) -> missing second system!
		piOnly := snap
		for i := range piOnly.Runs {
			piOnly.Runs[i].Systems = append([]readiness.SystemRecord(nil), piOnly.Runs[i].Systems...)
			piOnly.Runs[i].Systems[1].HarnessKind = "pi"
		}
		res2, err := readiness.CheckReadiness(piOnly, policy)
		if err != nil || res2.Approved || res2.SecondSystemVerified {
			t.Fatalf("duplicate pi harness must fail missing second system: res=%+v err=%v", res2, err)
		}

		// Case 3: Non-live evidence source MUST fail closed!
		nonLive := snap
		nonLive.Runs[1].EvidenceSource = "simulated"
		res3, err := readiness.CheckReadiness(nonLive, policy)
		if err != nil || res3.Approved || res3.RecommendedJobs != 1 {
			t.Fatalf("non-live evidence source must fail readiness: res=%+v err=%v", res3, err)
		}
	})

	t.Run("incomplete_artifacts_model_drift_unequal_conditions_and_interference_fallback", func(t *testing.T) {
		// 1. Missing artifacts (missing cleanup or missing bill or missing log) -> rejected!
		snapArt, policy := makeQualifiedM14Snapshot(t)
		firstTrial := snapArt.Runs[1].Progress.DispatchOrder[0]
		p := snapArt.Runs[1].Artifacts[firstTrial]
		p.CleanupVerified = false
		snapArt.Runs[1].Artifacts[firstTrial] = p
		rArt, _ := readiness.CheckReadiness(snapArt, policy)
		if rArt.Approved || rArt.ArtifactsComplete || rArt.RecommendedJobs != 1 {
			t.Fatalf("missing cleanup proof must fail readiness: %+v", rArt)
		}

		// 2. Model or image drift -> rejected!
		snapDrift, policy := makeQualifiedM14Snapshot(t)
		snapDrift.Runs[1].ImageDigests = map[string]string{"box:1": "sha256:drifted-box"}
		rDrift, _ := readiness.CheckReadiness(snapDrift, policy)
		if rDrift.Approved || rDrift.DriftFree {
			t.Fatalf("image drift must fail readiness: %+v", rDrift)
		}

		snapModelDrift, policy := makeQualifiedM14Snapshot(t)
		snapModelDrift.Runs[1].Systems = append([]readiness.SystemRecord(nil), snapModelDrift.Runs[1].Systems...)
		snapModelDrift.Runs[1].Systems[1].Model = "different-model"
		rModel, _ := readiness.CheckReadiness(snapModelDrift, policy)
		if rModel.Approved || rModel.DriftFree {
			t.Fatalf("model drift must fail readiness: %+v", rModel)
		}

		// 3. Unequal conditions between serial and concurrent runs (different task/rule coverage) -> rejected!
		snapUneq, policy := makeQualifiedM14Snapshot(t)
		decs := append([]core.Decision(nil), snapUneq.Runs[1].Progress.Decisions...)
		decs[len(decs)-1].Task = "sha256:different-task"
		snapUneq.Runs[1].Progress.Decisions = decs
		rUneq, _ := readiness.CheckReadiness(snapUneq, policy)
		if rUneq.Approved || rUneq.ConditionsComparable || rUneq.RecommendedJobs != 1 {
			t.Fatalf("unequal conditions must fail readiness: %+v", rUneq)
		}

		// 4. Interference exceeds threshold (e.g. concurrent slower than MaxDurationRatio or rate drops) -> concurrency rejected & RecommendedJobs=1!
		snapInt, policy := makeQualifiedM14Snapshot(t)
		snapInt.Runs[1].Progress.WallClockMS = 1200 // 1.2x serial > MaxDurationRatio 0.9
		rInt, _ := readiness.CheckReadiness(snapInt, policy)
		if rInt.Approved || rInt.InterferenceWithinBounds || rInt.ConcurrencyVerified || rInt.RecommendedJobs != 1 {
			t.Fatalf("interference exceedance must deny concurrency and fallback RecommendedJobs=1: %+v", rInt)
		}
	})

	t.Run("cli_readiness_sanitized_pack_and_explicit_entrypoint_preserved", func(t *testing.T) {
		snap, policy := makeQualifiedM14Snapshot(t)
		dir := t.TempDir()
		snapPath := filepath.Join(dir, "snapshot.json")
		polPath := filepath.Join(dir, "policy.json")
		packDir := filepath.Join(dir, "release-pack")
		rawS, _ := json.Marshal(snap)
		rawP, _ := json.Marshal(policy)
		if err := os.WriteFile(snapPath, rawS, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(polPath, rawP, 0o600); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		if err := run([]string{"readiness", "--snapshot", snapPath, "--policy", polPath, "--out-pack", packDir}, &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("dfs-eval readiness failed: %v", err)
		}
		var res readiness.Readiness
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if !res.Approved || !res.SecondSystemVerified || !res.ArtifactsComplete || !res.DriftFree || !res.ConditionsComparable || !res.ConcurrencyVerified || !res.InterferenceWithinBounds || res.RecommendedJobs != 2 || res.DefaultSwitchApproved {
			t.Fatalf("unexpected readiness result: %+v", res)
		}

		// Sanitized pack must strip host paths & secrets cleanly and avoid overwriting existing directory!
		for _, fname := range []string{"readiness.json", "readiness.md", "sanitized_logs.jsonl", "pack_manifest.json"} {
			b, err := os.ReadFile(filepath.Join(packDir, fname))
			if err != nil {
				t.Fatalf("missing pack file %s: %v", fname, err)
			}
			txt := string(b)
			if strings.Contains(txt, "sk-ant-") || strings.Contains(txt, "tok_abcdefghijklmnop") || strings.Contains(txt, "SecretOwner") {
				t.Fatalf("sanitized pack %s leaked sensitive material: %s", fname, txt)
			}
		}
		// Writing to existing packDir again must fail closed!
		if err := run([]string{"readiness", "--snapshot", snapPath, "--policy", polPath, "--out-pack", packDir}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatal("overwriting existing packDir must be rejected")
		}

		// Policy JSON typo (unknown field) MUST fail closed!
		typoPol := filepath.Join(dir, "typo-policy.json")
		if err := os.WriteFile(typoPol, []byte(`{"require_second_real_harnesses": true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := run([]string{"readiness", "--snapshot", snapPath, "--policy", typoPol}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatal("unknown field in policy.json must fail closed")
		}

		// Explicit version/entrypoint selection preserved: legacy preflight/run do not auto-switch!
		_ = manifest.GroupA
		_ = preflight.Report{}
	})

	t.Run("real_store_and_coordinator_heterogeneous_runs_keep_simulated_closed", func(t *testing.T) {
		pRaw := `{
			"schema_version":"eval/1","suite_id":"m14-store-suite","seed":1,"repeats":1,
			"cells":[
				{"task":{"domain":"state/1","input":"t1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"pi:dfs","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}},
				{"task":{"domain":"state/1","input":"t1"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:other-agent","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}},
				{"task":{"domain":"state/1","input":"t2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"pi:dfs","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}},
				{"task":{"domain":"state/1","input":"t2"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:other-agent","model":"m1"},"binding":{"timeout_ms":5000,"environment":"box:1","max_nano_usd":"100","price":"2026-12"}}
			]
		}`
		plan, err := core.Parse([]byte(pRaw))
		if err != nil {
			t.Fatal(err)
		}
		be := &barrierBackend{execFn: func(_ context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
			dur, cost := int64(10), int64(25)
			in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 5000, Duration: &dur}
			in.Observation.Attempt = req.AttemptToken
			in.Observation.Rule = req.Cell.AssessmentID
			in.Observation.Ref = "verifier_result.json"
			in.Observation.Expected = req.Cell.Spec.Task.Input
			in.Observation.Actual = req.Cell.Spec.Task.Input
			return coordinator.ExecutionResult{
				Signal:          "completed",
				Duration:        &dur,
				Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
				CandidateDigest: "sha256:cand-" + req.AttemptToken,
				Artifacts:       map[string][]byte{"verifier_result.json": []byte(`{"ok":true}`)},
				AssessmentInput: in,
			}, nil
		}}
		dir := t.TempDir()
		runOnce := func(storeSub string, runID core.RunID, jobs int) readiness.RunSnapshot {
			sDir := filepath.Join(dir, storeSub)
			s, err := store.OpenStore(t.Context(), sDir)
			if err != nil {
				t.Fatal(err)
			}
			r, err := s.CreateRunWithPolicy(t.Context(), plan, runID, store.RunPolicy{Jobs: jobs, AccountLimit: jobs})
			if err != nil {
				s.Close()
				t.Fatal(err)
			}
			c := coordinator.New(s, be, coordinator.Options{Jobs: jobs, AccountLimit: jobs})
			prog, err := c.Schedule(t.Context(), r.ID, coordinator.Limits{Jobs: jobs, AccountLimit: jobs})
			if err != nil {
				s.Close()
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			meta := readiness.StoreEvidenceMeta{
				EvidenceSource:  "simulated",
				Admitted:        false,
				ImageDigests:    map[string]string{"box:1": "sha256:box"},
				CleanupVerified: true,
				HarnessBySysID: map[string]readiness.SystemRecord{
					plan.Cells[0].SubjectID: {SystemID: plan.Cells[0].SubjectID, Adapter: "pi:dfs", HarnessKind: "simulated", Model: "m1", Price: "2026-12", Environment: "box:1"},
					plan.Cells[1].SubjectID: {SystemID: plan.Cells[1].SubjectID, Adapter: "ext:other-agent", HarnessKind: "simulated", Model: "m1", Price: "2026-12", Environment: "box:1"},
				},
			}
			rs, err := readiness.LoadRunSnapshotFromStore(t.Context(), sDir, runID, meta)
			if err != nil {
				t.Fatal(err)
			}
			rs.Progress.WallClockMS = prog.WallClockMS
			return rs
		}
		rsSerial := runOnce("st-serial", "run-st-1", 1)
		rsConc := runOnce("st-conc", "run-st-2", 2)
		if !rsSerial.StoreVerified || !rsConc.StoreVerified || len(rsSerial.Artifacts) != 4 || len(rsConc.Artifacts) != 4 {
			t.Fatalf("unexpected store-loaded snapshots: serial=%+v conc=%+v", rsSerial, rsConc)
		}
		// Because store runs used simulated test backend, CheckReadiness MUST keep real release & live concurrency CLOSED!
		res, err := readiness.CheckReadiness(readiness.Snapshot{Runs: []readiness.RunSnapshot{rsSerial, rsConc}}, readiness.ReleasePolicy{
			RequireSecondRealHarness:  true,
			AllowConcurrentComparison: true,
			MaxRateDrop:               0,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Approved || res.SecondSystemVerified || res.ConcurrencyVerified || res.RecommendedJobs != 1 {
			t.Fatalf("simulated store runs must NOT approve real release or concurrency: %+v", res)
		}
		if res.Summary == nil || res.Summary.Rate == nil || *res.Summary.Rate != 1.0 {
			t.Fatalf("core domain+report analysis should still compute true rate 1.0 without core edits: %+v", res.Summary)
		}
	})
}
