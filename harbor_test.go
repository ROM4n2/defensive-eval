package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"dfs-eval/internal/core"
	"dfs-eval/internal/harbor"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/store"
)

type fakeHarborCall struct {
	Dir  string
	Env  []string
	Name string
	Args []string
}

type fakeHarborRunner struct {
	mu      sync.Mutex
	calls   []fakeHarborCall
	handler func(ctx context.Context, call fakeHarborCall) (preflight.CommandResult, error)
}

func (f *fakeHarborRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) (preflight.CommandResult, error) {
	c := fakeHarborCall{
		Dir:  dir,
		Env:  append([]string(nil), env...),
		Name: name,
		Args: append([]string(nil), args...),
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if f.handler != nil {
		return f.handler(ctx, c)
	}
	return preflight.CommandResult{}, nil
}

func (f *fakeHarborRunner) hasOracleCall() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		for i := 0; i < len(c.Args)-1; i++ {
			if (c.Args[i] == "--agent" || c.Args[i] == "-a") && strings.EqualFold(c.Args[i+1], "oracle") {
				return true
			}
		}
	}
	return false
}

func TestCLIHarborAdmission(t *testing.T) {
	planRaw := `{"schema_version":"eval/1","suite_id":"suite-1","seed":1,"repeats":1,"cells":[
		{"task":{"domain":"engineering/1","input":"fix-1","constraints":["protect-tests"]},"assessment":{"rule":"pytest/1","required":["a.py"]},"subject":{"adapter":"prog-a","tools":["bash"]},"binding":{"timeout_ms":5000,"environment":"dfs-eval-sandbox:pi-1.10.0","max_nano_usd":"0"}},
		{"task":{"domain":"engineering/1","input":"fix-1","constraints":["protect-tests"]},"assessment":{"rule":"pytest/1","required":["a.py"]},"subject":{"adapter":"prog-b","tools":["bash"]},"binding":{"timeout_ms":5000,"environment":"dfs-eval-sandbox:pi-1.10.0","max_nano_usd":"0"}}
	]}`
	plan, err := core.Parse([]byte(planRaw))
	if err != nil {
		t.Fatal(err)
	}

	newFake := func(fault string) (*fakeHarborRunner, *harbor.Harbor) {
		fr := &fakeHarborRunner{}
		fr.handler = func(ctx context.Context, call fakeHarborCall) (preflight.CommandResult, error) {
			if call.Name == "harbor" && len(call.Args) > 0 && call.Args[0] == "--version" {
				return preflight.CommandResult{Stdout: "0.28.0\n"}, nil
			}
			if call.Name == "docker" && len(call.Args) >= 3 && call.Args[0] == "image" && call.Args[1] == "inspect" {
				if fault == "image_drift" {
					return preflight.CommandResult{Stdout: "sha256:drifted-image\n"}, nil
				}
				return preflight.CommandResult{Stdout: "sha256:img-pinned-1\n"}, nil
			}
			if call.Name == "docker" && len(call.Args) > 0 && call.Args[0] == "rm" {
				return preflight.CommandResult{}, nil
			}
			if call.Name == "docker" && len(call.Args) > 0 && call.Args[0] == "ps" {
				if fault == "residual_container" {
					return preflight.CommandResult{Stdout: "deadbeef1234\n"}, nil
				}
				return preflight.CommandResult{}, nil
			}
			if call.Name == "harbor" && len(call.Args) >= 2 && call.Args[0] == "trial" && call.Args[1] == "start" {
				var trialsDir, taskDir, agentKwarg string
				for i := 0; i < len(call.Args)-1; i++ {
					switch call.Args[i] {
					case "--trials-dir":
						trialsDir = call.Args[i+1]
					case "--path":
						taskDir = call.Args[i+1]
					case "--agent-kwarg":
						agentKwarg = call.Args[i+1]
					case "--agent", "-a":
						if strings.EqualFold(call.Args[i+1], "oracle") {
							return preflight.CommandResult{}, errors.New("forbidden oracle agent")
						}
					}
				}
				if agentKwarg != "task_dir="+taskDir {
					return preflight.CommandResult{}, fmt.Errorf("missing task_dir agent kwarg: %q", agentKwarg)
				}
				if _, statErr := os.Stat(filepath.Join(taskDir, "solution")); !errors.Is(statErr, os.ErrNotExist) {
					return preflight.CommandResult{}, errors.New("forbidden solution directory staged")
				}
				testSh, statErr := os.ReadFile(filepath.Join(taskDir, "tests", "test.sh"))
				if statErr != nil {
					return preflight.CommandResult{}, fmt.Errorf("missing tests/test.sh: %w", statErr)
				}
				if !strings.Contains(string(testSh), "verifier_result.json") || !strings.Contains(string(testSh), "/agent_io/out") || !strings.Contains(string(testSh), "dfs_observer.py") || !strings.Contains(string(testSh), "is_protected") {
					return preflight.CommandResult{}, errors.New("tests/test.sh lacks real observer or protect-tests verifier logic")
				}
				tomlRaw, err := os.ReadFile(filepath.Join(taskDir, "task.toml"))
				if err != nil {
					return preflight.CommandResult{}, err
				}
				tomlStr := string(tomlRaw)
				if !strings.Contains(tomlStr, "[[artifacts]]") || !strings.Contains(tomlStr, `environment_mode = "separate"`) {
					return preflight.CommandResult{}, errors.New("task.toml missing separate verifier or artifacts config")
				}
				if strings.Contains(filepath.Base(taskDir), "task-exec-") && !strings.Contains(tomlStr, `network_mode = "no-network"`) {
					return preflight.CommandResult{}, errors.New("execute task.toml did not lock network_mode=no-network")
				}

				if strings.Contains(filepath.Base(taskDir), "task-timeout") {
					if fault == "timeout_no_fail" {
						return preflight.CommandResult{ExitCode: 0, Stdout: "finished early without timeout"}, nil
					}
					if fault == "harbor_agent_timeout_exit0" {
						trialOut := filepath.Join(trialsDir, "trial-timeout")
						_ = os.MkdirAll(trialOut, 0o755)
						_ = os.WriteFile(filepath.Join(trialOut, "result.json"), []byte(`{"exception_info":{"exception_type":"AgentTimeoutError"}}`), 0o600)
						return preflight.CommandResult{ExitCode: 0, Stdout: "Error: AgentTimeoutError"}, nil
					}
					return preflight.CommandResult{ExitCode: 124}, context.DeadlineExceeded
				}
				if fault == "timeout" {
					return preflight.CommandResult{ExitCode: 124}, context.DeadlineExceeded
				}
				if gwRaw, err := os.ReadFile(filepath.Join(taskDir, "agent_input", "probe_env.json")); err == nil {
					var gwCfg struct {
						GatewayURL string `json:"gateway_url"`
						APIKey     string `json:"api_key"`
					}
					if json.Unmarshal(gwRaw, &gwCfg) == nil && gwCfg.GatewayURL != "" {
						targetURL := strings.Replace(gwCfg.GatewayURL, "host.docker.internal", "127.0.0.1", 1)
						reqBody := `{"model":"m1","messages":[{"role":"user","content":"probe"}]}`
						hReq, _ := http.NewRequest(http.MethodPost, targetURL+"/chat/completions", strings.NewReader(reqBody))
						hReq.Header.Set("Content-Type", "application/json")
						hReq.Header.Set("Authorization", "Bearer "+gwCfg.APIKey)
						if resp, gErr := http.DefaultClient.Do(hReq); gErr == nil {
							resp.Body.Close()
						}
					}
				}

				trialOut := filepath.Join(trialsDir, "trial-1")
				_ = os.MkdirAll(filepath.Join(trialOut, "agent", "out"), 0o755)
				_ = os.MkdirAll(filepath.Join(trialOut, "verifier"), 0o755)

				caps := runner.Capabilities{
					Protocol: "eval-process/1",
					Inputs:   []string{"engineering/1"},
					Outputs:  []string{"engineering.candidate/1"},
					Events:   false,
				}
				capsB, _ := json.Marshal(caps)
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "describe.json"), capsB, 0o600)

				reqBytes, _ := os.ReadFile(filepath.Join(taskDir, "agent_input", "request.json"))
				var req runner.Request
				_ = json.Unmarshal(reqBytes, &req)
				attID := req.Attempt
				if attID == "" {
					attID = "probe-attempt"
				}

				resObj := map[string]any{
					"protocol": "eval-process/1",
					"attempt":  attID,
					"outcome":  "completed",
					"artifacts": []map[string]string{
						{"type": "engineering.candidate/1", "path": "candidate.patch"},
					},
				}
				resB, _ := json.Marshal(resObj)
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "result.json"), resB, 0o600)
				candData := []byte("diff --git a/x b/x\n+ok\n")
				if strings.Contains(taskDir, "bad") {
					candData = []byte("diff --git a/x b/x\n+bad\n")
				}
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "candidate.patch"), candData, 0o600)
				agentCID := "agent-ctr-1"
				verCID := "ver-ctr-1"
				if fault == "shared_container" {
					verCID = agentCID
				}
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "agent_container_id.txt"), []byte(agentCID+"\n"), 0o600)
				if fault == "forged_sidecar" {
					_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "agent_container_id.txt"), []byte("forged-agent-id\n"), 0o600)
				}

				hSum := sha256.New()
				hSum.Write([]byte("candidate.patch"))
				hSum.Write([]byte{0})
				hSum.Write(candData)
				hSum.Write([]byte{0})
				candDigest := fmt.Sprintf("sha256:%x", hSum.Sum(nil))
				if fault == "candidate_drift" {
					candDigest = "sha256:tampered"
				}

				existingRep := map[string]string{"a.py::test_target": "passed"}
				hiddenRep := map[string]string{"a.py::test_target": "passed"}
				collected := []string{"a.py::test_target"}
				hiddenExit := 0
				if strings.Contains(taskDir, "bad") {
					hiddenRep["a.py::test_target"] = "failed"
					hiddenExit = 1
				}
				switch fault {
				case "empty_run":
					collected = nil
					existingRep = map[string]string{}
					hiddenRep = map[string]string{}
				case "skipped_case":
					existingRep["a.py::test_target"] = "skipped"
					hiddenRep["a.py::test_target"] = "skipped"
				}

				constraintsObs := map[string]any{
					"protect-tests": map[string]any{"status": "satisfied", "source": "candidate-diff"},
				}
				if fault == "missing_constraint" {
					constraintsObs = map[string]any{}
				}

				verOut := map[string]any{
					"verifier_container_id": verCID,
					"observed_digest":       candDigest,
					"existing": map[string]any{
						"exit":      0,
						"collected": collected,
						"reports":   existingRep,
					},
					"hidden": map[string]any{
						"exit":      hiddenExit,
						"collected": collected,
						"reports":   hiddenRep,
					},
					"constraints": constraintsObs,
				}
				if fault == "isolation_leak" {
					verOut["hidden_verifier_visible"] = true
				}
				verB, _ := json.Marshal(verOut)
				_ = os.WriteFile(filepath.Join(trialOut, "verifier", "verifier_result.json"), verB, 0o600)
				return preflight.CommandResult{Stdout: "ok"}, nil
			}
			return preflight.CommandResult{}, nil
		}
		h := harbor.New(harbor.Config{
			CmdRunner:             fr,
			GatewayHost:           "127.0.0.1",
			LiveAuthorized:        true,
			ZeroCostOnly:          true,
			RequireGatewayTraffic: true,
		})
		return fr, h
	}

	t.Run("offline_preflight_cannot_grant_live_admission", func(t *testing.T) {
		dir := t.TempDir()
		planPath := filepath.Join(dir, "plan.json")
		admPath := filepath.Join(dir, "admission.json")
		if err := os.WriteFile(planPath, []byte(planRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		err := run([]string{"preflight", "--out", admPath, planPath}, &out, &errBuf)
		if err == nil {
			t.Fatal("offline preflight without --live must fail closed and refuse admission")
		}
		simAdm := harbor.Admission{
			SchemaVersion:    "admission/1",
			PlanID:           plan.ID,
			SuiteID:          plan.Definition.SuiteID,
			HarborVersion:    "0.28.0",
			ProtocolVersion:  "eval-process/1",
			EvidenceVersion:  "observed/1",
			EvidenceSource:   "simulated",
			ImageDigests:     map[string]string{"dfs-eval-sandbox:pi-1.10.0": "sha256:img1"},
			SeparateVerifier: true,
			NoOracleChannel:  true,
			ZeroCostEndpoint: true,
			Isolated:         true,
			TimeoutVerified:  true,
			M1M3Verified:     true,
			Admitted:         true,
		}
		rawSim, _ := json.Marshal(simAdm)
		if err := os.WriteFile(admPath, rawSim, 0o600); err != nil {
			t.Fatal(err)
		}
		storeDir := filepath.Join(dir, "store")
		if err := runWithDeps([]string{"run", "--store", storeDir, "--admission", admPath, planPath}, &bytes.Buffer{}, &bytes.Buffer{}, cliDeps{}); err == nil {
			t.Fatal("run accepted simulated offline admission")
		}
	})

	t.Run("rejects_oracle_channel_and_offline_probe_cannot_mint_live_admission", func(t *testing.T) {
		fr, _ := newFake("")
		hOracle := harbor.New(harbor.Config{
			CmdRunner:       fr,
			AgentImportPath: "oracle",
			LiveAuthorized:  false,
		})
		if _, err := hOracle.Probe(t.Context(), plan); !errors.Is(err, harbor.ErrOracleForbidden) {
			t.Fatalf("expected ErrOracleForbidden, got %v", err)
		}

		// Full probe sequence succeeds up to the LiveAuthorized==false gate -> must return ErrLiveRequired!
		hSim := harbor.New(harbor.Config{
			CmdRunner:      fr,
			LiveAuthorized: false,
			ZeroCostOnly:   true,
		})
		adm, err := hSim.Probe(t.Context(), plan)
		if !errors.Is(err, harbor.ErrLiveRequired) || adm.Admitted || adm.EvidenceSource != "simulated" {
			t.Fatalf("fake/offline probe must return ErrLiveRequired with Admitted=false: adm=%+v err=%v", adm, err)
		}
		if fr.hasOracleCall() {
			t.Fatal("new Harbor bridge invoked --agent oracle")
		}
	})

	t.Run("negative_probes_and_single_attempt_execute_with_fake_commands", func(t *testing.T) {
		frOK, hOK := newFake("")
		adm, err := hOK.Probe(t.Context(), plan)
		if err != nil || !adm.Admitted || !adm.NoOracleChannel || !adm.SeparateVerifier || !adm.M1M3Verified || !adm.TimeoutVerified {
			t.Fatalf("expected valid probe admission, got adm=%+v err=%v", adm, err)
		}
		if frOK.hasOracleCall() {
			t.Fatal("Harbor.Probe used forbidden oracle channel")
		}
		if err := harbor.VerifyAdmission(plan, adm); err != nil {
			t.Fatalf("VerifyAdmission rejected valid admission: %v", err)
		}

		// Harbor 0.28.0 exit-0 AgentTimeoutError result.json must be recognized as valid timeout probe!
		_, hExit0Timeout := newFake("harbor_agent_timeout_exit0")
		if admT, err := hExit0Timeout.Probe(t.Context(), plan); err != nil || !admT.TimeoutVerified {
			t.Fatalf("Harbor exit-0 AgentTimeoutError must pass timeout probe: adm=%+v err=%v", admT, err)
		}

		// Negative probes: including timeout_no_fail and forged_sidecar (untrusted output cannot forge bridge sidecars!).
		for _, fault := range []string{"empty_run", "skipped_case", "missing_constraint", "candidate_drift", "shared_container", "forged_sidecar", "isolation_leak", "timeout", "timeout_no_fail", "residual_container"} {
			_, hBad := newFake(fault)
			badAdm, pErr := hBad.Probe(t.Context(), plan)
			if pErr == nil || badAdm.Admitted {
				t.Fatalf("fault %q must fail Probe admission: adm=%+v err=%v", fault, badAdm, pErr)
			}
		}

		s, err := store.OpenStore(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CreateRunWithPolicy(t.Context(), plan, "run-exec", store.RunPolicy{Jobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		lease, err := s.ClaimAttempt(t.Context(), store.ClaimRequest{RunID: r.ID, TrialID: r.Trials[0].ID}, "default")
		if err != nil {
			t.Fatal(err)
		}
		cellIDRaw, _ := json.Marshal(plan.Cells[1].ID)
		req := runner.Request{
			Protocol:    "eval-process/1",
			Attempt:     lease.Token,
			Input:       runner.Artifact{Type: "engineering/1", Path: "task.json"},
			OutputTypes: []string{"engineering.candidate/1"},
			TimeoutMS:   5000,
			Extensions:  runner.Extensions{"dfs.cell_id": cellIDRaw},
		}

		// Image drift between Probe and Execute MUST reject BEFORE launching Harbor!
		frDrift, hDrift := newFake("image_drift")
		if err := hDrift.BindAdmission(plan, adm); err != nil {
			t.Fatal(err)
		}
		if _, err := hDrift.Execute(t.Context(), lease, req); err == nil {
			t.Fatal("Execute must reject image drift before invoking harbor trial start")
		}
		for _, call := range frDrift.calls {
			if call.Name == "harbor" && len(call.Args) > 0 && call.Args[0] == "trial" {
				t.Fatal("harbor trial start was invoked despite image drift")
			}
		}

		// Ambiguous multi-cell Execute without dfs.cell_id must reject instead of silently dispatching Cell 0!
		if err := hOK.BindAdmission(plan, adm); err != nil {
			t.Fatal(err)
		}
		ambigReq := req
		ambigReq.Extensions = nil
		if _, err := hOK.Execute(t.Context(), lease, ambigReq); err == nil {
			t.Fatal("ambiguous multi-cell Execute must fail closed")
		}

		// Single-attempt Execute with explicit dfs.cell_id succeeds and does NOT use oracle.
		obs, err := hOK.Execute(t.Context(), lease, req)
		if err != nil || obs.Process.Outcome != runner.OutcomeCompleted || obs.AgentContainerID == obs.VerifierContainerID || obs.CandidateDigest == "" {
			t.Fatalf("expected valid Execute observation: %+v err=%v", obs, err)
		}
		if frOK.hasOracleCall() {
			t.Fatal("Harbor.Execute used forbidden oracle channel")
		}
	})

	t.Run("cli_preflight_and_run_with_fake_harbor_and_tamper_rejection", func(t *testing.T) {
		dir := t.TempDir()
		planPath := filepath.Join(dir, "plan.json")
		admPath := filepath.Join(dir, "admission.json")
		storeDir := filepath.Join(dir, "store")
		if err := os.WriteFile(planPath, []byte(planRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		fr, _ := newFake("")

		var pOut bytes.Buffer
		if err := runWithDeps([]string{"preflight", "--live", "--out", admPath, planPath}, &pOut, &bytes.Buffer{}, cliDeps{harborCmdRunner: fr}); err != nil {
			t.Fatalf("preflight --live with injected fake runner failed: %v", err)
		}

		rawAdm, err := os.ReadFile(admPath)
		if err != nil {
			t.Fatal(err)
		}
		var adm harbor.Admission
		if err := json.Unmarshal(rawAdm, &adm); err != nil {
			t.Fatal(err)
		}
		tampered := adm
		tampered.EvidenceVersion = "observed/999"
		tamperedB, _ := json.Marshal(tampered)
		badAdmPath := filepath.Join(dir, "bad-adm.json")
		_ = os.WriteFile(badAdmPath, tamperedB, 0o600)
		if err := runWithDeps([]string{"run", "--store", storeDir, "--admission", badAdmPath, planPath}, &bytes.Buffer{}, &bytes.Buffer{}, cliDeps{harborCmdRunner: fr}); err == nil {
			t.Fatal("tampered admission accepted")
		}

		var rOut bytes.Buffer
		if err := runWithDeps([]string{"run", "--store", storeDir, "--admission", admPath, planPath}, &rOut, &bytes.Buffer{}, cliDeps{harborCmdRunner: fr}); err != nil {
			t.Fatalf("run --store --admission failed: %v", err)
		}
		var prog struct {
			RunID string `json:"run_id"`
			Done  int
			Valid int
		}
		if err := json.Unmarshal(rOut.Bytes(), &prog); err != nil || prog.Done != 2 || prog.Valid != 2 || prog.RunID == "" {
			t.Fatalf("expected 2 valid done trials, got %s %v", rOut.String(), err)
		}
		// Resume with --admission must succeed cleanly as a no-op with preserved progress.
		var resOut bytes.Buffer
		if err := runWithDeps([]string{"resume", "--store", storeDir, "--admission", admPath, prog.RunID}, &resOut, &bytes.Buffer{}, cliDeps{harborCmdRunner: fr}); err != nil {
			t.Fatalf("resume --admission failed: %v", err)
		}
		if fr.hasOracleCall() {
			t.Fatal("CLI run invoked forbidden oracle channel")
		}
	})

	t.Run("non_engineering_state_domain_probe_and_execute", func(t *testing.T) {
		statePlanRaw := `{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[
			{"task":{"domain":"state/1","input":"order-paid"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:order"},"binding":{"timeout_ms":5000,"environment":"dfs-eval-sandbox:pi-1.10.0","max_nano_usd":"0"}}
		]}`
		statePlan, err := core.Parse([]byte(statePlanRaw))
		if err != nil {
			t.Fatal(err)
		}
		emitTimeout := false
		fr := &fakeHarborRunner{}
		fr.handler = func(ctx context.Context, call fakeHarborCall) (preflight.CommandResult, error) {
			if call.Name == "harbor" && len(call.Args) > 0 && call.Args[0] == "--version" {
				return preflight.CommandResult{Stdout: "0.28.0\n"}, nil
			}
			if call.Name == "docker" && len(call.Args) >= 3 && call.Args[0] == "image" && call.Args[1] == "inspect" {
				return preflight.CommandResult{Stdout: "sha256:img-state\n"}, nil
			}
			if call.Name == "harbor" && len(call.Args) >= 2 && call.Args[0] == "trial" && call.Args[1] == "start" {
				var trialsDir, taskDir string
				for i := 0; i < len(call.Args)-1; i++ {
					if call.Args[i] == "--trials-dir" {
						trialsDir = call.Args[i+1]
					}
					if call.Args[i] == "--path" {
						taskDir = call.Args[i+1]
					}
				}
				if strings.Contains(filepath.Base(taskDir), "task-timeout") {
					if emitTimeout {
						trialOut := filepath.Join(trialsDir, "trial-timeout")
						_ = os.MkdirAll(trialOut, 0o755)
						_ = os.WriteFile(filepath.Join(trialOut, "result.json"), []byte(`{"exception_info":{"exception_type":"AgentTimeoutError"}}`), 0o600)
					}
					return preflight.CommandResult{ExitCode: 0}, nil
				}
				if gwRaw, err := os.ReadFile(filepath.Join(taskDir, "agent_input", "probe_env.json")); err == nil {
					var gwCfg struct {
						GatewayURL string `json:"gateway_url"`
						APIKey     string `json:"api_key"`
					}
					if json.Unmarshal(gwRaw, &gwCfg) == nil && gwCfg.GatewayURL != "" {
						hReq, _ := http.NewRequest(http.MethodPost, gwCfg.GatewayURL+"/chat/completions", strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"probe"}]}`))
						hReq.Header.Set("Content-Type", "application/json")
						hReq.Header.Set("Authorization", "Bearer "+gwCfg.APIKey)
						if resp, gErr := http.DefaultClient.Do(hReq); gErr == nil {
							resp.Body.Close()
						}
					}
				}
				trialOut := filepath.Join(trialsDir, "trial-1")
				_ = os.MkdirAll(filepath.Join(trialOut, "agent", "out"), 0o755)
				_ = os.MkdirAll(filepath.Join(trialOut, "verifier"), 0o755)
				capsB, _ := json.Marshal(runner.Capabilities{Protocol: "eval-process/1", Inputs: []string{"state/1"}, Outputs: []string{"state/1.out"}})
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "describe.json"), capsB, 0o600)
				reqBytes, _ := os.ReadFile(filepath.Join(taskDir, "agent_input", "request.json"))
				var req runner.Request
				_ = json.Unmarshal(reqBytes, &req)
				resB, _ := json.Marshal(map[string]any{
					"protocol": "eval-process/1", "attempt": req.Attempt, "outcome": "completed",
					"artifacts": []map[string]string{{"type": "state/1.out", "path": "state.txt"}},
				})
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "result.json"), resB, 0o600)
				actual := "order-paid"
				if strings.Contains(taskDir, "bad") {
					actual = "order-unpaid"
				}
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "out", "state.txt"), []byte(actual), 0o600)
				_ = os.WriteFile(filepath.Join(trialOut, "agent", "agent_container_id.txt"), []byte("agent-state-1\n"), 0o600)
				hSum := sha256.New()
				hSum.Write([]byte("state.txt"))
				hSum.Write([]byte{0})
				hSum.Write([]byte(actual))
				hSum.Write([]byte{0})
				verB, _ := json.Marshal(map[string]any{
					"verifier_container_id": "ver-state-1",
					"observed_digest":       fmt.Sprintf("sha256:%x", hSum.Sum(nil)),
					"expected":              "order-paid",
					"actual":                actual,
				})
				_ = os.WriteFile(filepath.Join(trialOut, "verifier", "verifier_result.json"), verB, 0o600)
			}
			return preflight.CommandResult{}, nil
		}
		// Notice fake returns exit 0 on task-timeout without AgentTimeoutError first -> verify fails,
		// then we switch task-timeout to emit AgentTimeoutError -> Probe passes!
		h := harbor.New(harbor.Config{CmdRunner: fr, GatewayHost: "127.0.0.1", LiveAuthorized: true, RequireGatewayTraffic: true})
		if _, err := h.Probe(t.Context(), statePlan); err == nil {
			t.Fatal("expected timeout probe failure without AgentTimeoutError")
		}
		// Switch task-timeout to emit AgentTimeoutError -> Probe passes!
		emitTimeout = true
		adm, err := h.Probe(t.Context(), statePlan)
		if err != nil || !adm.Admitted {
			t.Fatalf("state/1 Probe failed: adm=%+v err=%v", adm, err)
		}
		dir := t.TempDir()
		var out bytes.Buffer
		pPath := filepath.Join(dir, "state-plan.json")
		admPath := filepath.Join(dir, "state-adm.json")
		_ = os.WriteFile(pPath, []byte(statePlanRaw), 0o600)
		admB, _ := json.Marshal(adm)
		_ = os.WriteFile(admPath, admB, 0o600)
		if err := runWithDeps([]string{"run", "--store", filepath.Join(dir, "cli-store"), "--admission", admPath, pPath}, &out, &bytes.Buffer{}, cliDeps{harborCmdRunner: fr}); err != nil {
			t.Fatalf("state/1 CLI run failed: %v", err)
		}
		var prog struct{ Done, Valid int }
		if err := json.Unmarshal(out.Bytes(), &prog); err != nil || prog.Done != 1 || prog.Valid != 1 {
			t.Fatalf("expected 1 valid done trial for state/1, got %s %v", out.String(), err)
		}
	})
}
