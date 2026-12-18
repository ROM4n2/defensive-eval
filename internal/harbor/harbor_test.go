package harbor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/evalproc"
	"dfs-eval/internal/gateway"
	"dfs-eval/internal/subject"
)

type noopRunner struct{}

func (noopRunner) Run(context.Context, string, []string, string, ...string) (gateway.CommandResult, error) {
	return gateway.CommandResult{}, nil
}

func TestHarborVerifyAdmissionRejectsDriftAndOracle(t *testing.T) {
	plan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"q"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a"},"binding":{"timeout_ms":1000,"environment":"box:1","max_nano_usd":"0"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	h := New(Config{CmdRunner: noopRunner{}, AgentImportPath: "oracle"})
	if _, err := h.Probe(t.Context(), plan); !errors.Is(err, ErrOracleForbidden) {
		t.Fatalf("expected ErrOracleForbidden, got %v", err)
	}

	adm := Admission{
		SchemaVersion:    AdmissionSchemaVersion,
		PlanID:           plan.ID,
		HarborVersion:    "0.28.0",
		ProtocolVersion:  ProtocolVersion,
		EvidenceVersion:  EvidenceVersion,
		EvidenceSource:   EvidenceLive,
		ImageDigests:     map[string]string{"box:1": "sha256:abc"},
		Capabilities:     map[string]evalproc.Capabilities{plan.Cells[0].SubjectID: {Protocol: ProtocolVersion, Inputs: []string{"state/1"}, Outputs: []string{"state/1.out"}}},
		SeparateVerifier: true,
		NoOracleChannel:  true,
		ZeroCostEndpoint: true,
		Isolated:         true,
		TimeoutVerified:  true,
		M1M3Verified:     true,
		Admitted:         true,
	}
	digest, err := computeAdmissionDigest(adm)
	if err != nil {
		t.Fatal(err)
	}
	adm.AdmissionDigest = digest
	if err := VerifyAdmission(plan, adm); err != nil {
		t.Fatalf("valid admission rejected: %v", err)
	}

	for _, mutate := range []func(*Admission){
		func(a *Admission) { a.EvidenceSource = EvidenceSimulated },
		func(a *Admission) { a.ImageDigests = map[string]string{"box:1": "sha256:drifted"} },
		func(a *Admission) { a.HarborVersion = "" },
		func(a *Admission) {
			a.Capabilities[plan.Cells[0].SubjectID] = evalproc.Capabilities{Protocol: ProtocolVersion, Inputs: []string{"other/1"}}
		},
	} {
		bad := adm
		bad.Capabilities = map[string]evalproc.Capabilities{plan.Cells[0].SubjectID: adm.Capabilities[plan.Cells[0].SubjectID]}
		mutate(&bad)
		if err := VerifyAdmission(plan, bad); err == nil {
			t.Fatal("mutated admission accepted")
		}
	}

	if got := sanitizeTrialName("dfs-eval-exec-ABCXYZ123"); got != "dfs-eval-exec-abcxyz123" {
		t.Fatalf("expected lowercase container trial name, got %q", got)
	}

	paidPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"q"},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:a","model":"gpt-4o"},"binding":{"timeout_ms":1000,"environment":"box:1","max_nano_usd":"100","price":"p1"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	hZero := New(Config{CmdRunner: noopRunner{}, ZeroCostOnly: true, LiveAuthorized: true})
	if _, err := hZero.Probe(t.Context(), paidPlan); !errors.Is(err, ErrPaidCellRejected) {
		t.Fatalf("ZeroCostOnly probe must reject model-bound paid cell, got %v", err)
	}

	script := buildSeparateVerifierScript("e30=")
	for _, want := range []string{"dfs_observer.py", "pytest", "git", "is_protected", "candidate-diff"} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildSeparateVerifierScript missing %q", want)
		}
	}
}

type paidStubRunner struct {
	t            *testing.T
	realSecret   string
	sawAllowlist bool
	sawProxyCall bool
}

func (r *paidStubRunner) Run(_ context.Context, _ string, _ []string, name string, args ...string) (gateway.CommandResult, error) {
	if name == "docker" && len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		return gateway.CommandResult{Stdout: "sha256:paid-img-1\n"}, nil
	}
	if name == "harbor" && len(args) >= 2 && args[0] == "trial" && args[1] == "start" {
		var taskDir, trialsDir, trialName string
		for i := 0; i < len(args)-1; i++ {
			switch args[i] {
			case "--path":
				taskDir = args[i+1]
			case "--trials-dir":
				trialsDir = args[i+1]
			case "--trial-name":
				trialName = args[i+1]
			}
		}
		// Verify staged files never leak the real upstream secret and enable allowlist.
		tomlBytes, err := os.ReadFile(filepath.Join(taskDir, "task.toml"))
		if err != nil {
			return gateway.CommandResult{}, err
		}
		if strings.Contains(string(tomlBytes), `network_mode = "allowlist"`) {
			r.sawAllowlist = true
		}
		gwBytes, err := os.ReadFile(filepath.Join(taskDir, "agent_input", "gateway_env.json"))
		if err != nil {
			return gateway.CommandResult{}, err
		}
		if strings.Contains(string(gwBytes), r.realSecret) {
			return gateway.CommandResult{}, errors.New("real upstream key leaked into container staging")
		}
		var gwCfg struct {
			BaseURL string `json:"base_url"`
			APIKey  string `json:"api_key"`
		}
		if err := json.Unmarshal(gwBytes, &gwCfg); err != nil {
			return gateway.CommandResult{}, err
		}
		// Simulate container hitting the MeteringProxy over Anthropic /v1/messages!
		httpReq, _ := http.NewRequest(http.MethodPost, gwCfg.BaseURL+"/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
		httpReq.Header.Set("x-api-key", gwCfg.APIKey)
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil || resp.StatusCode != http.StatusOK {
			return gateway.CommandResult{}, fmt.Errorf("proxy call failed: resp=%v err=%v", resp, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		r.sawProxyCall = true

		// Materialize eval-process/1 agent & verifier outputs.
		var procReq evalproc.Request
		reqRaw, _ := os.ReadFile(filepath.Join(taskDir, "agent_input", "request.json"))
		_ = json.Unmarshal(reqRaw, &procReq)

		trialRoot := filepath.Join(trialsDir, trialName)
		agentOut := filepath.Join(trialRoot, "agent", "out")
		verDir := filepath.Join(trialRoot, "verifier")
		_ = os.MkdirAll(agentOut, 0o700)
		_ = os.MkdirAll(verDir, 0o700)
		desc, _ := json.Marshal(subject.Capabilities())
		_ = os.WriteFile(filepath.Join(trialRoot, "agent", "describe.json"), desc, 0o600)
		_ = os.WriteFile(filepath.Join(trialRoot, "agent", "agent_container_id.txt"), []byte("agent-c1\n"), 0o600)
		_ = os.WriteFile(filepath.Join(agentOut, "state.txt"), []byte("ok"), 0o600)
		resRaw, _ := json.Marshal(map[string]any{
			"protocol":  ProtocolVersion,
			"attempt":   procReq.Attempt,
			"outcome":   "completed",
			"artifacts": []map[string]string{{"type": "state/1.out", "path": "state.txt"}},
		})
		_ = os.WriteFile(filepath.Join(agentOut, "result.json"), resRaw, 0o600)

		h := sha256.New()
		h.Write([]byte("state.txt"))
		h.Write([]byte{0})
		h.Write([]byte("ok"))
		h.Write([]byte{0})
		verRaw, _ := json.Marshal(map[string]any{
			"verifier_container_id": "ver-c2",
			"observed_digest":       fmt.Sprintf("sha256:%x", h.Sum(nil)),
			"expected":              "ok",
			"actual":                "ok",
		})
		_ = os.WriteFile(filepath.Join(verDir, "verifier_result.json"), verRaw, 0o600)
	}
	return gateway.CommandResult{}, nil
}

func TestPaidCellMeteringProxyWiringAndFailClosedGuards(t *testing.T) {
	const realSecret = "sk-real-magpie-secret-do-not-leak"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != realSecret {
			http.Error(w, "bad upstream auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_paid_1","model":"claude-sonnet-4-6","usage":{"input_tokens":500,"output_tokens":100}}`)
	}))
	defer upstream.Close()

	plan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"state/1","input":"ok"},"assessment":{"rule":"state/1"},"subject":{"adapter":"ext:claude-code","model":"claude-sonnet-4-6"},"binding":{"timeout_ms":5000,"environment":"box:paid","max_nano_usd":"5000000","price":"p-claude"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	adm := Admission{
		SchemaVersion:    AdmissionSchemaVersion,
		PlanID:           plan.ID,
		HarborVersion:    "0.28.0",
		ProtocolVersion:  ProtocolVersion,
		EvidenceVersion:  EvidenceVersion,
		EvidenceSource:   EvidenceLive,
		ImageDigests:     map[string]string{"box:paid": "sha256:paid-img-1"},
		Capabilities:     map[string]evalproc.Capabilities{plan.Cells[0].SubjectID: subject.Capabilities()},
		SeparateVerifier: true,
		NoOracleChannel:  true,
		ZeroCostEndpoint: false,
		Isolated:         true,
		TimeoutVerified:  true,
		M1M3Verified:     true,
		Admitted:         true,
	}
	adm.AdmissionDigest, _ = computeAdmissionDigest(adm)

	sr := &paidStubRunner{t: t, realSecret: realSecret}
	var observedModels []string
	h := New(Config{
		CmdRunner:      sr,
		GatewayHost:    "127.0.0.1",
		ListenAddr:     "127.0.0.1:0",
		GatewayURL:     upstream.URL,
		LiveAuthorized: true,
		ZeroCostOnly:   false,
		PriceTable: gateway.PriceTable{
			"p-claude": {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 5_000_000_000},
		},
		SubjectSpecs: map[string]subject.Spec{
			"ext:claude-code": subject.ClaudeCodePreset(subject.PresetOptions{Model: "claude-sonnet-4-6"}),
		},
		OnChargeRecord: func(_ string, rec gateway.ChargeRecord) {
			observedModels = append(observedModels, rec.Model)
		},
	})
	be, err := h.CoordinatorBackend(plan, adm)
	if err != nil {
		t.Fatal(err)
	}

	// Missing key must fail closed before launching container.
	if _, err := be.Execute(t.Context(), coordinator.AttemptRequest{TrialID: "t1", AttemptToken: "a1", Cell: plan.Cells[0]}); !errors.Is(err, ErrPaidKeyRequired) {
		t.Fatalf("expected ErrPaidKeyRequired, got %v", err)
	}

	var intents, chargesSeen int
	res, err := be.Execute(t.Context(), coordinator.AttemptRequest{
		TrialID:      "t1",
		AttemptToken: "a2",
		Cell:         plan.Cells[0],
		Key:          &coordinator.IssuedKey{KeyID: "gk1", Secret: realSecret},
		RecordIntent: func(context.Context, string, string) error { intents++; return nil },
		RecordCharge: func(context.Context, string, string, *int64, string) error { chargesSeen++; return nil },
	})
	if err != nil {
		t.Fatalf("paid execute failed: %v", err)
	}
	if !sr.sawAllowlist || !sr.sawProxyCall {
		t.Fatalf("expected allowlist=%v and proxyCall=%v", sr.sawAllowlist, sr.sawProxyCall)
	}
	// Expected cost: 500*1000 + 100*5000 = 1_000_000 nanoUSD
	if len(res.Charges) != 1 || res.Charges[0].Cost == nil || *res.Charges[0].Cost != 1_000_000 {
		t.Fatalf("unexpected charges: %+v", res.Charges)
	}
	if intents != 1 || chargesSeen != 1 {
		t.Fatalf("expected 1 intent and 1 charge callback, got intents=%d charges=%d", intents, chargesSeen)
	}
	if len(observedModels) != 1 || observedModels[0] != "claude-sonnet-4-6" {
		t.Fatalf("expected observed model claude-sonnet-4-6, got %v", observedModels)
	}

	// Probe staging regression: probe-* must stage probe calc.py repo even when BaselineFiles & SubjectSpecs are set.
	engPlan, err := core.Parse([]byte(`{"schema_version":"eval/1","seed":1,"repeats":1,"cells":[{"task":{"domain":"engineering/1","input":"fix","constraints":["protect-tests"]},"assessment":{"rule":"pytest/1","required":["test_existing.py"]},"subject":{"adapter":"ext:claude-code"},"binding":{"timeout_ms":5000,"environment":"box:eng","max_nano_usd":"0"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	hProbe := New(Config{
		CmdRunner: noopRunner{},
		BaselineFiles: map[string]string{
			"app.py":          "def f(): return 0\n",
			"test_existing.py": "from app import f\ndef test_a(): assert f() == 0\n",
		},
		SubjectSpecs: map[string]subject.Spec{
			"ext:claude-code": subject.ClaudeCodePreset(subject.PresetOptions{}),
		},
	})
	probeTaskDir := t.TempDir()
	if err := hProbe.stageTaskDir(probeTaskDir, engPlan.Cells[0], evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     "probe-good-1",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   5000,
	}, gatewayEndpoint{}, "probe-good"); err != nil {
		t.Fatalf("stageTaskDir probe-good failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(probeTaskDir, "tests", "probe_repo", "calc.py")); err != nil {
		t.Fatalf("probe-good did not stage probe calc.py repo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(probeTaskDir, "tests", "probe_repo", "app.py")); !os.IsNotExist(err) {
		t.Fatalf("probe-good erroneously staged non-probe BaselineFiles app.py")
	}

	// Non-probe TaskBaselines must stage full repo (including hidden tests) for verifier,
	// and non-hidden files only into environment/repo for agent container.
	hTask := New(Config{
		CmdRunner: noopRunner{},
		TaskBaselines: map[string]map[string]string{
			engPlan.Cells[0].TaskID: {
				"calc.py":                    "def add(a, b): return a - b\n",
				"test_existing.py":           "from calc import add\ndef test_z(): assert add(0, 0) == 0\n",
				"test_hidden.py":             "from calc import add\ndef test_h(): assert add(2, 3) == 5\n",
				"test_hidden2.py":            "def test_h2(): assert True\n",
				"hidden_test.py":             "def test_h3(): assert True\n",
				"tests/hidden/test_eval.py":  "def test_h4(): assert True\n",
			},
		},
		SubjectSpecs: map[string]subject.Spec{
			"ext:claude-code": subject.ClaudeCodePreset(subject.PresetOptions{}),
		},
	})
	execTaskDir := t.TempDir()
	if err := hTask.stageTaskDir(execTaskDir, engPlan.Cells[0], evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     "exec-1",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   5000,
	}, gatewayEndpoint{}, "exec-1"); err != nil {
		t.Fatalf("stageTaskDir exec-1 failed: %v", err)
	}
	for _, want := range []string{"calc.py", "test_existing.py", "test_hidden.py", "test_hidden2.py", "hidden_test.py", "tests/hidden/test_eval.py"} {
		if _, err := os.Stat(filepath.Join(execTaskDir, "tests", "probe_repo", filepath.FromSlash(want))); err != nil {
			t.Fatalf("verifier missing %s: %v", want, err)
		}
	}
	for _, want := range []string{"calc.py", "test_existing.py"} {
		if _, err := os.Stat(filepath.Join(execTaskDir, "environment", "repo", want)); err != nil {
			t.Fatalf("agent environment/repo missing %s: %v", want, err)
		}
	}
	for _, forbidden := range []string{"test_hidden.py", "test_hidden2.py", "hidden_test.py", "tests/hidden/test_eval.py"} {
		if _, err := os.Stat(filepath.Join(execTaskDir, "environment", "repo", filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
			t.Fatalf("agent environment/repo leaked %s", forbidden)
		}
	}
	dfBytes, err := os.ReadFile(filepath.Join(execTaskDir, "environment", "Dockerfile"))
	if err != nil || !strings.Contains(string(dfBytes), "COPY repo /workspace/repo") {
		t.Fatalf("agent Dockerfile missing COPY repo /workspace/repo: %q err=%v", string(dfBytes), err)
	}

	// Hidden-only TaskBaselines must NOT emit a dangling COPY repo /workspace/repo.
	hHiddenOnly := New(Config{
		CmdRunner: noopRunner{},
		TaskBaselines: map[string]map[string]string{
			engPlan.Cells[0].TaskID: {
				"test_hidden.py": "def test_h(): assert True\n",
			},
		},
	})
	hiddenOnlyDir := t.TempDir()
	if err := hHiddenOnly.stageTaskDir(hiddenOnlyDir, engPlan.Cells[0], evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     "exec-honly",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   5000,
	}, gatewayEndpoint{}, "exec-honly"); err != nil {
		t.Fatalf("stageTaskDir exec-honly failed: %v", err)
	}
	dfHidden, err := os.ReadFile(filepath.Join(hiddenOnlyDir, "environment", "Dockerfile"))
	if err != nil || strings.Contains(string(dfHidden), "COPY repo /workspace/repo") {
		t.Fatalf("hidden-only baseline emitted dangling COPY repo: %q err=%v", string(dfHidden), err)
	}

	// Legacy BaselineFiles remains strictly verifier-only (never staged into agent environment/repo).
	legacyDir := t.TempDir()
	if err := hProbe.stageTaskDir(legacyDir, engPlan.Cells[0], evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     "exec-legacy",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   5000,
	}, gatewayEndpoint{}, "exec-legacy"); err != nil {
		t.Fatalf("stageTaskDir exec-legacy failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(legacyDir, "tests", "probe_repo", "app.py")); err != nil {
		t.Fatalf("legacy BaselineFiles missing in verifier: %v", err)
	}
	if _, err := os.Stat(filepath.Join(legacyDir, "environment", "repo")); !os.IsNotExist(err) {
		t.Fatalf("legacy BaselineFiles leaked into agent environment/repo")
	}
}
