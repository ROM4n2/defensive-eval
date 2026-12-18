package claude_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/experiment"
	"dfs-eval/internal/harness/claude"
	"dfs-eval/internal/readiness"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/store"
)

func TestClaudeHarnessContract(t *testing.T) {
	t.Run("build_command_enforces_bare_isolation_budget_and_tool_guards", func(t *testing.T) {
		cfg := claude.Config{
			Model:        "claude-sonnet-4-6",
			BaseURL:      "http://127.0.0.1:3425",
			APIKey:       "sk-ant-ephemeral-test-token",
			MaxBudgetUSD: "0.50",
			Tools:        []string{"Bash", "Edit", "Read"},
		}
		req := runner.Request{
			Protocol:    "eval-process/1",
			Attempt:     "att-1",
			Input:       runner.Artifact{Type: "engineering/1", Path: "task.json"},
			OutputTypes: []string{"engineering.candidate/1"},
			TimeoutMS:   15000,
		}
		task := core.Task{
			Domain:      "engineering/1",
			Input:       "Fix add(a, b) in calc.py",
			Constraints: []string{"protect-tests"},
		}
		args, env, prompt, err := cfg.BuildCommand(req, task)
		if err != nil {
			t.Fatalf("BuildCommand failed: %v", err)
		}
		for _, wantFlag := range []string{
			"-p",
			"--bare",
			"--output-format",
			"json",
			"--no-session-persistence",
			"--dangerously-skip-permissions",
			"--disallowedTools",
			"WebSearch,WebFetch",
			"--model",
			"claude-sonnet-4-6",
			"--max-budget-usd",
			"0.50",
		} {
			if !slices.Contains(args, wantFlag) {
				t.Fatalf("missing expected flag %q in args=%v", wantFlag, args)
			}
		}
		if !strings.Contains(prompt, "Fix add(a, b) in calc.py") || !strings.Contains(prompt, "protect-tests") {
			t.Fatalf("prompt missing task input or constraint: %q", prompt)
		}
		envStr := strings.Join(env, "\n")
		if !strings.Contains(envStr, "ANTHROPIC_BASE_URL=http://127.0.0.1:3425") ||
			!strings.Contains(envStr, "ANTHROPIC_API_KEY=sk-ant-ephemeral-test-token") {
			t.Fatalf("missing Anthropic gateway env in %v", env)
		}
	})

	t.Run("parse_claude_json_rejects_errors_and_budget_stops", func(t *testing.T) {
		okOut, err := claude.ParseClaudeJSON([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"done","total_cost_usd":0.012,"duration_ms":500}`), 0)
		if err != nil || !okOut.Success {
			t.Fatalf("expected valid claude json pass, got out=%+v err=%v", okOut, err)
		}

		for _, raw := range []string{
			``,
			`not-json`,
			`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":"budget stopped"}`,
			`{"type":"result","subtype":"error_during_execution","is_error":false,"result":"failed"}`,
		} {
			res, err := claude.ParseClaudeJSON([]byte(raw), 0)
			if err == nil || res.Success {
				t.Fatalf("expected failure for claude output %q, got %+v", raw, res)
			}
		}
		if res, err := claude.ParseClaudeJSON([]byte(`{"type":"result","subtype":"success","is_error":false}`), 1); err == nil || res.Success {
			t.Fatal("non-zero exit code must never parse as success")
		}
	})

	t.Run("dockerfile_and_container_entrypoint_reject_oracle_and_invalid_refs", func(t *testing.T) {
		if _, err := claude.SandboxDockerfile("bad image;rm -rf /"); err == nil {
			t.Fatal("unsafe docker base image reference must fail closed")
		}
		df, err := claude.SandboxDockerfile("dfs-eval-sandbox:pi-1.10.0-pytest")
		if err != nil {
			t.Fatalf("SandboxDockerfile failed: %v", err)
		}
		if !strings.Contains(df, "@anthropic-ai/claude-code") || strings.Contains(df, "/solution") {
			t.Fatalf("unexpected Dockerfile template:\n%s", df)
		}

		script := claude.ContainerEntrypointScript(claude.ContainerOptions{
			Model:        "claude-sonnet-4-6",
			MaxBudgetUSD: "0.50",
		})
		for _, must := range []string{
			`"eval-process/1"`,
			"--bare",
			"--output-format",
			`"--cached"`,
			"candidate.patch",
			"result.json",
		} {
			if !strings.Contains(script, must) {
				t.Fatalf("container entrypoint missing %q", must)
			}
		}
	})

	t.Run("local_sandbox_process_v1_end_to_end_and_heterogeneous_readiness", func(t *testing.T) {
		// Stage a fake `claude` CLI helper executable (batch on Windows / sh on Unix, or Go test subprocess helper!)
		// Using the test binary itself via DFS_EVAL_FAKE_CLAUDE=1 guarantees cross-platform execution without shell quirks!
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "calc.py"), []byte("def add(a, b):\n    return a - b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "test_existing.py"), []byte("from calc import add\n\ndef test_zero():\n    assert add(0, 0) == 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		boxCfg := claude.Config{
			ClaudeBin:    exe,
			ExtraEnv:     []string{"DFS_EVAL_FAKE_CLAUDE=1"},
			Model:        "claude-sonnet-4-6",
			BaseURL:      "http://127.0.0.1:18080",
			APIKey:       "sk-ant-zero-cost-mock",
			MaxBudgetUSD: "0.10",
			BaselineRepo: repoDir,
		}
		sb := claude.NewSandbox(boxCfg)
		caps, err := runner.Describe(t.Context(), sb)
		if err != nil {
			t.Fatalf("Describe failed: %v", err)
		}
		if caps.Protocol != "eval-process/1" || !slices.Contains(caps.Outputs, "engineering.candidate/1") {
			t.Fatalf("unexpected capabilities: %+v", caps)
		}

		// Execute full attempt through runner.RunAttempt (verified Sandbox -> result.json + candidate.patch including untracked file!)
		taskBytes, _ := json.Marshal(core.Task{Domain: "engineering/1", Input: "Fix add in calc.py and add helper.py", Constraints: []string{"protect-tests"}})
		obs, err := runner.RunAttempt(t.Context(), sb, runner.Request{
			Protocol:    "eval-process/1",
			Attempt:     "att-claude-1",
			Input:       runner.Artifact{Type: "engineering/1", Path: "task.json"},
			OutputTypes: []string{"engineering.candidate/1"},
			TimeoutMS:   15000,
			Extensions:  runner.Extensions{"dfs.task_json": taskBytes},
		})
		if err != nil || obs.Outcome != runner.OutcomeCompleted {
			t.Fatalf("RunAttempt failed: obs=%+v err=%v", obs, err)
		}
		patchBytes, ok := sb.ArtifactBytes("candidate.patch")
		if !ok || !strings.Contains(string(patchBytes), "return a + b") || !strings.Contains(string(patchBytes), "helper.py") {
			t.Fatalf("candidate.patch missing expected diff or untracked file addition:\n%s", patchBytes)
		}

		// Negative checks through real subprocess: budget stop and empty diff MUST return OutcomeAbnormalExit!
		for _, mode := range []string{"budget_stop", "empty_diff", "exit_nonzero"} {
			badSB := claude.NewSandbox(claude.Config{
				ClaudeBin:    exe,
				ExtraEnv:     []string{"DFS_EVAL_FAKE_CLAUDE=1", "DFS_EVAL_FAKE_MODE=" + mode},
				Model:        "claude-sonnet-4-6",
				MaxBudgetUSD: "0.01",
				BaselineRepo: repoDir,
			})
			badObs, badErr := runner.RunAttempt(t.Context(), badSB, runner.Request{
				Protocol:    "eval-process/1",
				Attempt:     "att-" + mode,
				Input:       runner.Artifact{Type: "engineering/1", Path: "task.json"},
				OutputTypes: []string{"engineering.candidate/1"},
				TimeoutMS:   10000,
				Extensions:  runner.Extensions{"dfs.task_json": taskBytes},
			})
			if badErr != nil || badObs.Outcome != runner.OutcomeAbnormalExit {
				t.Fatalf("mode %q expected OutcomeAbnormalExit cleanly, got obs=%+v err=%v", mode, badObs, badErr)
			}
		}

		// Verify heterogeneous execution alongside a Pi adapter through Coordinator + Domain.Assess + Store + CheckReadiness (no core/domain/report edits!)
		pRaw := `{
			"schema_version":"eval/1","suite_id":"claude-m14-check","seed":5,"repeats":1,
			"cells":[
				{"task":{"domain":"state/1","input":"order-ready"},"assessment":{"rule":"state/1"},"subject":{"adapter":"pi:dfs","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":10000,"environment":"box:1","max_nano_usd":"100","price":"p1"}},
				{"task":{"domain":"state/1","input":"order-ready"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:claude-code","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":10000,"environment":"box:1","max_nano_usd":"100","price":"p1"}}
			]
		}`
		plan, err := core.Parse([]byte(pRaw))
		if err != nil {
			t.Fatal(err)
		}
		sDir := t.TempDir()
		st, err := store.OpenStore(t.Context(), sDir)
		if err != nil {
			t.Fatal(err)
		}
		be := claudeStateTestBackend{sbCfg: claude.Config{
			ClaudeBin:    exe,
			ExtraEnv:     []string{"DFS_EVAL_FAKE_CLAUDE=1"},
			Model:        "claude-sonnet-4-6",
			BaseURL:      "http://127.0.0.1:18080",
			APIKey:       "sk-ant-zero-cost-mock",
			MaxBudgetUSD: "0.10",
		}}
		runObj, err := st.CreateRunWithPolicy(t.Context(), plan, "run-hetero", store.RunPolicy{Jobs: 1, AccountLimit: 2})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		c := coordinator.New(st, be, coordinator.Options{Jobs: 1, AccountLimit: 2})
		prog, err := c.Schedule(t.Context(), runObj.ID, coordinator.Limits{Jobs: 1, AccountLimit: 2})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if prog.Done != 2 || prog.Valid != 2 || prog.SuccessRate == nil || *prog.SuccessRate != 1.0 {
			t.Fatalf("unexpected heterogeneous coordinator progress: %+v", prog)
		}

		// Controlled simulated run MUST still be rejected by M14 CheckReadiness until real live HITL runs!
		rs, err := readiness.LoadRunSnapshotFromStore(t.Context(), sDir, runObj.ID, readiness.StoreEvidenceMeta{
			EvidenceSource:  "simulated",
			Admitted:        false,
			ImageDigests:    map[string]string{"box:1": "sha256:box"},
			CleanupVerified: true,
			HarnessBySysID: map[string]readiness.SystemRecord{
				plan.Cells[0].SubjectID: {SystemID: plan.Cells[0].SubjectID, Adapter: "pi:dfs", HarnessKind: "simulated", Model: "claude-sonnet-4-6", Price: "p1", Environment: "box:1"},
				plan.Cells[1].SubjectID: {SystemID: plan.Cells[1].SubjectID, Adapter: "ext:claude-code", HarnessKind: "simulated", Model: "claude-sonnet-4-6", Price: "p1", Environment: "box:1"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := readiness.CheckReadiness(readiness.Snapshot{Runs: []readiness.RunSnapshot{rs}}, readiness.ReleasePolicy{RequireSecondRealHarness: true})
		if err != nil || res.Approved || res.RecommendedJobs != 1 {
			t.Fatalf("controlled zero-cost run must NOT approve real release: res=%+v err=%v", res, err)
		}
	})
}

func TestMain(m *testing.M) {
	if os.Getenv("DFS_EVAL_FAKE_CLAUDE") == "1" {
		runFakeClaudeCLI()
		return
	}
	os.Exit(m.Run())
}

func runFakeClaudeCLI() {
	if !slices.Contains(os.Args, "--bare") || !slices.Contains(os.Args, "--no-session-persistence") {
		os.Exit(3)
	}
	switch os.Getenv("DFS_EVAL_FAKE_MODE") {
	case "budget_stop":
		_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":"stopped at budget","total_cost_usd":0.01}`)
		os.Exit(0)
	case "empty_diff":
		_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"no changes","total_cost_usd":0.0}`)
		os.Exit(0)
	case "exit_nonzero":
		_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"ignored"}`)
		os.Exit(1)
	}
	wd, err := os.Getwd()
	if err != nil {
		os.Exit(2)
	}
	argsJoined := strings.Join(os.Args, " ")
	if strings.Contains(argsJoined, "calc.py") {
		_ = os.WriteFile(filepath.Join(wd, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o600)
		_ = os.WriteFile(filepath.Join(wd, "helper.py"), []byte("VALUE = 42\n"), 0o600)
		_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"fixed add","total_cost_usd":0.0}`)
		os.Exit(0)
	}
	_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"order-ready","total_cost_usd":0.0}`)
	os.Exit(0)
}

type claudeStateTestBackend struct {
	sbCfg claude.Config
}

func (b claudeStateTestBackend) Execute(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
	dur, cost := int64(10), int64(0)
	if req.Cell.Spec.Subject.Adapter == "pi:dfs" {
		in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 10000, Duration: &dur}
		in.Observation.Attempt = req.AttemptToken
		in.Observation.Rule = req.Cell.AssessmentID
		in.Observation.Ref = "verifier_result.json"
		in.Observation.Expected = req.Cell.Spec.Task.Input
		in.Observation.Actual = req.Cell.Spec.Task.Input
		return coordinator.ExecutionResult{
			Signal:          "completed",
			Duration:        &dur,
			Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
			CandidateDigest: "sha256:pi",
			Artifacts:       map[string][]byte{"verifier_result.json": []byte(`{"ok":true}`)},
			AssessmentInput: in,
		}, nil
	}
	sb := claude.NewSandbox(b.sbCfg)
	taskBytes, _ := json.Marshal(req.Cell.Spec.Task)
	obs, err := runner.RunAttempt(ctx, sb, runner.Request{
		Protocol:    "eval-process/1",
		Attempt:     req.AttemptToken,
		Input:       runner.Artifact{Type: req.Cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: []string{"state/1.out"},
		TimeoutMS:   req.Cell.Spec.Binding.TimeoutMS,
		Extensions:  runner.Extensions{"dfs.task_json": taskBytes},
	})
	if err != nil {
		return coordinator.ExecutionResult{Signal: "infra_error", Reason: err.Error()}, err
	}
	actualBytes, _ := sb.ArtifactBytes("state.txt")
	in := &domain.AssessmentInput{Kind: "state", Signal: "completed", Timeout: 10000, Duration: &dur}
	in.Observation.Attempt = req.AttemptToken
	in.Observation.Rule = req.Cell.AssessmentID
	in.Observation.Ref = "verifier_result.json"
	in.Observation.Expected = req.Cell.Spec.Task.Input
	in.Observation.Actual = strings.TrimSpace(string(actualBytes))
	return coordinator.ExecutionResult{
		Signal:          "completed",
		Duration:        &dur,
		Charges:         []core.Charge{{Request: "r1", Cost: &cost}},
		CandidateDigest: obs.Digests["state.txt"],
		Artifacts:       map[string][]byte{"verifier_result.json": actualBytes},
		AssessmentInput: in,
	}, nil
}

func (b claudeStateTestBackend) Cleanup(context.Context, coordinator.AttemptRequest) error {
	return nil
}

var _ = experiment.EphemeralKey{}
