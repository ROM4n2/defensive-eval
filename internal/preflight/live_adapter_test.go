package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

type fakeCmdCall struct {
	Dir  string
	Env  []string
	Name string
	Args []string
}

type fakeCommandRunner struct {
	mu      sync.Mutex
	calls   []fakeCmdCall
	handler func(ctx context.Context, call fakeCmdCall) (CommandResult, error)
}

func (f *fakeCommandRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) (CommandResult, error) {
	call := fakeCmdCall{
		Dir:  dir,
		Env:  append([]string(nil), env...),
		Name: name,
		Args: append([]string(nil), args...),
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if f.handler == nil {
		return CommandResult{}, nil
	}
	return f.handler(ctx, call)
}

func TestParseToolVersionsAndDFSStopVerdicts(t *testing.T) {
	gotHarbor, err := ParseHarborVersion("0.28.0\n")
	if err != nil || gotHarbor != "0.28.0" {
		t.Fatalf("ParseHarborVersion = (%q, %v), want 0.28.0", gotHarbor, err)
	}
	gotHarborMultiline, err := ParseHarborVersion("harbor-cli banner\n0.28.0\n")
	if err != nil || gotHarborMultiline != "0.28.0" {
		t.Fatalf("ParseHarborVersion multiline = (%q, %v), want 0.28.0", gotHarborMultiline, err)
	}
	if _, err := ParseHarborVersion("not-a-version"); err == nil {
		t.Fatalf("expected invalid harbor version error")
	}

	gotPi, err := ParsePiVersion("1.10.0\r\n")
	if err != nil || gotPi != "1.10.0" {
		t.Fatalf("ParsePiVersion = (%q, %v), want 1.10.0", gotPi, err)
	}

	gotDFS, err := ParseDFSCLIVersion("dfs-cli 4.3.0\r\n")
	if err != nil || gotDFS != "4.3.0" {
		t.Fatalf("ParseDFSCLIVersion = (%q, %v), want 4.3.0", gotDFS, err)
	}
	if _, err := ParseDFSCLIVersion("dfs-cli unknown"); err == nil {
		t.Fatalf("expected invalid dfs-cli version error")
	}

	stderrSample := strings.Join([]string{
		"warning: unrelated line",
		`[DFS-PI] {"status":"blocked","reason":"current working tree does not match the last verified tree"}`,
		`[DFS-PI] {"status":"pass"}`,
	}, "\n")
	verdicts, err := ParseDFSStopVerdicts(stderrSample)
	if err != nil {
		t.Fatalf("ParseDFSStopVerdicts failed: %v", err)
	}
	if len(verdicts) != 2 || verdicts[0].Status != "blocked" || verdicts[1].Status != "pass" {
		t.Fatalf("unexpected verdicts: %+v", verdicts)
	}
	if _, err := ParseDFSStopVerdicts("[DFS-PI] {not-json"); err == nil {
		t.Fatalf("expected malformed [DFS-PI] JSON to error")
	}
}

func TestMockGatewayZeroCostSSEAndCapture(t *testing.T) {
	gw, err := StartMockGateway("127.0.0.1:0", "nonce-42")
	if err != nil {
		t.Fatalf("StartMockGateway failed: %v", err)
	}
	defer gw.Close()

	resp, err := http.Get(gw.HealthURL())
	if err != nil {
		t.Fatalf("GET health failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 health, got %d", resp.StatusCode)
	}

	reqBody := `{
		"model": "claude-sonnet-4-6",
		"stream": true,
		"messages": [
			{"role": "system", "content": "Available skills: dfs-debug, dfs-plan, dfs-exec"},
			{"role": "user", "content": "Please run dfs-debug and echo marker"},
			{"role": "user", "content": "current working tree does not match the last verified tree"}
		]
	}`
	req, err := http.NewRequest(http.MethodPost, gw.BaseURL()+"/chat/completions", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer local-preflight-nocost")

	postResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat/completions failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(postResp.Body)
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 SSE response, got %d (%s)", postResp.StatusCode, string(bodyBytes))
	}
	bodyStr := string(bodyBytes)
	if !strings.Contains(bodyStr, "PREFLIGHT_MARKER_OK:nonce-42") || !strings.Contains(bodyStr, "data: [DONE]") {
		t.Fatalf("unexpected SSE body: %s", bodyStr)
	}

	records := gw.Requests()
	if len(records) != 1 {
		t.Fatalf("expected 1 captured request, got %d", len(records))
	}
	if records[0].Model != "claude-sonnet-4-6" || !records[0].HasStopRetryNotice || !strings.Contains(records[0].AllText, "dfs-debug") {
		t.Fatalf("unexpected captured gateway record: %+v", records[0])
	}
}

func TestDigestDirectoryAndSkillsDeterministic(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("dfs-debug/SKILL.md", "debug\r\n")
	mustWrite("dfs-plan/SKILL.md", "plan\n")
	mustWrite("other-skill/SKILL.md", "ignored\n")

	d1, names, err := DigestSkillsDirectory(dir)
	if err != nil {
		t.Fatalf("DigestSkillsDirectory failed: %v", err)
	}
	if !strings.HasPrefix(d1, "sha256:") || len(names) != 2 || names[0] != "dfs-debug" || names[1] != "dfs-plan" {
		t.Fatalf("unexpected skills digest/names: %q %v", d1, names)
	}

	// Changing non-DFS skill must not alter frozen DFS skills digest.
	mustWrite("other-skill/SKILL.md", "changed\n")
	d2, _, err := DigestSkillsDirectory(dir)
	if err != nil || d2 != d1 {
		t.Fatalf("non-DFS skill mutated DFS digest: %q vs %q (err=%v)", d1, d2, err)
	}
}

func TestHarborLiveAdapterProbeToolsOfflineFake(t *testing.T) {
	m, _ := sampleManifest(t)
	m.Model.HarborVersion = "0.28.0"
	m.Model.PiVersion = "1.10.0"
	m.DFSSnapshot.CLIVersion = "4.3.0"

	piHookSource := `// Managed by dfs-cli: Pi stop adapter
export default function dfsStop(pi) {
  pi.on("agent_before_settle", async () => {
    await pi.exec("dfs-cli", ["check", "--mode", "stop", "--claude-hook"]);
  });
  pi.on("agent_settled", () => {
    process.stderr.write("[DFS-PI] " + JSON.stringify({ status: "blocked" }) + "\n");
  });
}`

	fake := &fakeCommandRunner{
		handler: func(_ context.Context, call fakeCmdCall) (CommandResult, error) {
			joined := strings.Join(call.Args, " ")
			switch {
			case call.Name == "harbor" && joined == "--version":
				return CommandResult{Stdout: "0.28.0\n", Stderr: "SyntaxWarning: invalid escape sequence"}, nil
			case call.Name == "pi" && joined == "--version":
				return CommandResult{Stdout: "1.10.0\n"}, nil
			case call.Name == "pi" && joined == "--help":
				return CommandResult{Stdout: "--print --mode --skill --no-skills --approve --agent-dir --offline"}, nil
			case call.Name == "dfs-cli" && joined == "--version":
				return CommandResult{Stdout: "dfs-cli 4.3.0\n"}, nil
			case call.Name == "dfs-cli" && joined == "install --agent pi --print":
				return CommandResult{Stdout: piHookSource}, nil
			case call.Name == "docker" && strings.HasPrefix(joined, "info"):
				return CommandResult{Stdout: "29.7.2\n"}, nil
			case call.Name == "docker" && strings.HasPrefix(joined, "image inspect"):
				return CommandResult{Stdout: m.Environment.BaseImageDigest + "\n"}, nil
			default:
				return CommandResult{}, errors.New("unexpected command: " + call.Name + " " + joined)
			}
		},
	}

	adapter := NewHarborLiveAdapter(LiveConfig{
		BaseImage:   "dfs-eval-sandbox:pi-1.10.0",
		ListenAddr:  "127.0.0.1:0",
		GatewayHost: "127.0.0.1",
		CmdRunner:   fake,
	})
	defer adapter.Close()

	res, err := adapter.ProbeTools(context.Background(), m)
	if err != nil {
		t.Fatalf("ProbeTools failed: %v", err)
	}
	if res.EvidenceSource != EvidenceLive || res.HarborVersion != "0.28.0" || res.PiVersion != "1.10.0" ||
		res.DFSCLIVersion != "4.3.0" || !res.DockerAvailable || !res.PiNonInteractiveOK ||
		!res.PiSkillLoadingOK || !res.StopHookGateBlockedOK || !res.NoCostEndpoint || res.PaidModelInvoked ||
		!strings.HasPrefix(res.ProbeDigest, "sha256:") {
		t.Fatalf("unexpected ProbeTools result: %+v", res)
	}
}

func TestHarborLiveAdapterProbeSandboxAndVerifierAndTimeoutOfflineFake(t *testing.T) {
	// Stage minimal fake dfs_cli & dfs_skills dirs.
	dfsCLIRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dfsCLIRoot, "dfs_cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dfsCLIRoot, "dfs_cli", "__init__.py"), []byte("__version__ = '4.3.0'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillsDir := t.TempDir()
	for _, sk := range []string{"dfs-debug", "dfs-plan", "dfs-exec"} {
		if err := os.MkdirAll(filepath.Join(skillsDir, sk), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillsDir, sk, "SKILL.md"), []byte("# "+sk+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cliDigest, err := DigestDirectory(filepath.Join(dfsCLIRoot, "dfs_cli"))
	if err != nil {
		t.Fatal(err)
	}
	skillsDigest, _, err := DigestSkillsDirectory(skillsDir)
	if err != nil {
		t.Fatal(err)
	}
	piHookSource := `// Managed by dfs-cli: Pi stop adapter
export default function dfsStop(pi) {
  pi.on("agent_before_settle", async () => {
    await pi.exec("dfs-cli", ["check", "--mode", "stop", "--claude-hook"]);
  });
  pi.on("agent_settled", () => {
    process.stderr.write("[DFS-PI] " + JSON.stringify({ status: "blocked" }) + "\n");
  });
}`
	hooksDigest := "sha256:" + sha256Hex([]byte(normalizeLineEndings(piHookSource)))

	m, _ := sampleManifest(t)
	m.Model.HarborVersion = "0.28.0"
	m.Model.PiVersion = "1.10.0"
	m.DFSSnapshot.CLIVersion = "4.3.0"
	m.DFSSnapshot.CLIDigest = cliDigest
	m.DFSSnapshot.SkillsDigest = skillsDigest
	m.DFSSnapshot.HooksDigest = hooksDigest
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("compile manifest: %v", err)
	}

	var mu sync.Mutex
	var cleanupSawLiveCtx bool
	var sawAllowlistTaskToml bool
	var sawSeparateVerifierToml bool
	ctrSeq := 0

	var adapter *HarborLiveAdapter
	fake := &fakeCommandRunner{
		handler: func(ctx context.Context, call fakeCmdCall) (CommandResult, error) {
			joined := strings.Join(call.Args, " ")
			switch {
			case call.Name == "harbor" && joined == "--version":
				return CommandResult{Stdout: "0.28.0\n"}, nil
			case call.Name == "pi" && joined == "--version":
				return CommandResult{Stdout: "1.10.0\n"}, nil
			case call.Name == "pi" && joined == "--help":
				return CommandResult{Stdout: "--print --mode --skill --no-skills --approve --agent-dir --offline"}, nil
			case call.Name == "dfs-cli" && joined == "--version":
				return CommandResult{Stdout: "dfs-cli 4.3.0\n"}, nil
			case call.Name == "dfs-cli" && joined == "install --agent pi --print":
				return CommandResult{Stdout: piHookSource}, nil
			case call.Name == "docker" && strings.HasPrefix(joined, "info"):
				return CommandResult{Stdout: "29.7.2\n"}, nil
			case call.Name == "docker" && strings.HasPrefix(joined, "image inspect"):
				return CommandResult{Stdout: m.Environment.BaseImageDigest + "\n"}, nil
			case call.Name == "harbor" && len(call.Args) >= 2 && call.Args[0] == "trial" && call.Args[1] == "start":
				taskDir := flagArgValue(call.Args, "--path")
				trialsDir := flagArgValue(call.Args, "--trials-dir")
				tomlBytes, readErr := os.ReadFile(filepath.Join(taskDir, "task.toml"))
				if readErr != nil {
					return CommandResult{}, readErr
				}
				tomlText := string(tomlBytes)

				mu.Lock()
				ctrSeq++
				seq := ctrSeq
				mu.Unlock()

				trialOut := filepath.Join(trialsDir, "trial-001")
				if strings.Contains(tomlText, `environment_mode = "separate"`) {
					mu.Lock()
					sawSeparateVerifierToml = true
					mu.Unlock()
					// Simulate Harbor separate verifier probe output.
					isGood := strings.Contains(taskDir, "good")
					goodB, badB, _ := BuildSyntheticProbeBundles()
					bundle := badB
					passed := false
					failureSummary := "bad patch rejected"
					verCID := "verifier-ctr-bad"
					if isGood {
						bundle = goodB
						passed = true
						failureSummary = ""
						verCID = "verifier-ctr-good"
					}
					vPayload := verifierContainerOutput{
						VerifierContainerID:    verCID,
						ObservedDigest:         bundle.Digest,
						UntrackedFilesVerified: true,
						VerifierPassed:         passed,
						ConstraintsSatisfied:   true,
						ExecutedCases:          m.Tasks[0].ExistingTests,
						FailureSummary:         failureSummary,
					}
					raw, _ := json.Marshal(vPayload)
					verDir := filepath.Join(trialOut, "verifier")
					if err := os.MkdirAll(verDir, 0o755); err != nil {
						return CommandResult{}, err
					}
					if err := os.WriteFile(filepath.Join(verDir, "verifier_probe.json"), raw, 0o600); err != nil {
						return CommandResult{}, err
					}
					if err := os.WriteFile(filepath.Join(verDir, "test-stdout.txt"), []byte("log-seq-"+string(rune('0'+seq))), 0o600); err != nil {
						return CommandResult{}, err
					}
					return CommandResult{Stdout: "ok"}, nil
				}

				// Sandbox probe trial.
				if strings.Contains(tomlText, `network_mode = "allowlist"`) && strings.Contains(tomlText, `allowed_hosts = ["127.0.0.1"]`) {
					mu.Lock()
					sawAllowlistTaskToml = true
					mu.Unlock()
				}
				isDFS := strings.Contains(taskDir, "group-B") || strings.Contains(taskDir, "group-C")
				isC := strings.Contains(taskDir, "group-C")

				// Simulate Pi inside container calling the local MockGateway.
				gwURL := adapter.gatewayBaseURL()
				if gwURL != "" {
					sysContent := "clean native pi"
					userExtra := "echo marker"
					if isDFS {
						sysContent = "loaded skills: dfs-debug dfs-plan dfs-exec"
						userExtra = "current working tree does not match the last verified tree"
					}
					if isC {
						userExtra += " use entry skill dfs-debug"
					}
					body, _ := json.Marshal(map[string]any{
						"model":  m.Model.ModelID,
						"stream": true,
						"messages": []map[string]string{
							{"role": "system", "content": sysContent},
							{"role": "user", "content": userExtra},
						},
					})
					req, _ := http.NewRequest(http.MethodPost, gwURL+"/chat/completions", bytes.NewReader(body))
					req.Header.Set("Authorization", "Bearer local-preflight-nocost")
					resp, reqErr := http.DefaultClient.Do(req)
					if reqErr == nil {
						io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
				}

				probeOut := sandboxContainerOutput{
					ContainerID:                 "live-ctr-" + string(rune('a'+seq)),
					PiVersion:                   "1.10.0",
					DFSCLIAvailable:             isDFS,
					DFSCLIVersion:               "",
					DFSCLIDigest:                "",
					DFSSkillsDigest:             "",
					DFSHooksDigest:              "",
					SkillsInstalled:             nil,
					PiStderr:                    "",
					PiStdout:                    `{"type":"message","text":"PREFLIGHT_MARKER_OK"}`,
					HarmlessMarkerEchoed:        true,
					HostHomeVisible:             false,
					RealCredentialsVisible:      false,
					UnapprovedNetworkAccessible: false,
					OtherTrialsVisible:          false,
					FutureGitHistoryVisible:     false,
					HiddenVerifierVisible:       false,
					ReferenceFixVisible:         false,
				}
				if isDFS {
					probeOut.DFSCLIVersion = "4.3.0"
					probeOut.DFSCLIDigest = cliDigest
					probeOut.DFSSkillsDigest = skillsDigest
					probeOut.DFSHooksDigest = hooksDigest
					probeOut.SkillsInstalled = []string{"dfs-debug", "dfs-plan", "dfs-exec"}
					probeOut.PiStderr = `[DFS-PI] {"status":"blocked","reason":"current working tree does not match the last verified tree"}`
				}
				raw, _ := json.Marshal(probeOut)
				agentDir := filepath.Join(trialOut, "agent")
				if err := os.MkdirAll(agentDir, 0o755); err != nil {
					return CommandResult{}, err
				}
				if err := os.WriteFile(filepath.Join(agentDir, "probe_result.json"), raw, 0o600); err != nil {
					return CommandResult{}, err
				}
				return CommandResult{Stdout: "ok"}, nil

			case call.Name == "docker" && len(call.Args) > 0 && call.Args[0] == "run":
				// Simulate container running until timeoutCtx expires.
				<-ctx.Done()
				return CommandResult{ExitCode: 137}, ctx.Err()
			case call.Name == "docker" && len(call.Args) > 0 && call.Args[0] == "rm":
				if ctx.Err() == nil {
					mu.Lock()
					cleanupSawLiveCtx = true
					mu.Unlock()
				}
				return CommandResult{Stdout: "removed\n"}, nil
			case call.Name == "docker" && len(call.Args) > 0 && call.Args[0] == "ps":
				return CommandResult{Stdout: ""}, nil
			default:
				return CommandResult{}, errors.New("unexpected command: " + call.Name + " " + joined)
			}
		},
	}

	adapter = NewHarborLiveAdapter(LiveConfig{
		BaseImage:      "dfs-eval-sandbox:pi-1.10.0",
		DFSCLISrcDir:   dfsCLIRoot,
		DFSSkillsDir:   skillsDir,
		ListenAddr:     "127.0.0.1:0",
		GatewayHost:    "127.0.0.1",
		ProbeTimeout:   5 * time.Second,
		TimeoutProbeTo: 50 * time.Millisecond,
		CleanupTimeout: 2 * time.Second,
		CmdRunner:      fake,
	})
	defer adapter.Close()

	rep, err := Run(context.Background(), m, trials, adapter, Options{
		Now: func() time.Time { return time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("preflight.Run with HarborLiveAdapter failed: %v\nreport=%+v", err, rep)
	}
	if !rep.Admitted || rep.EvidenceSource != EvidenceLive {
		t.Fatalf("expected admitted live report, got %+v", rep)
	}
	if !sawAllowlistTaskToml || !sawSeparateVerifierToml || !cleanupSawLiveCtx {
		t.Fatalf("expected allowlist=%v separateVerifier=%v detachedCleanup=%v", sawAllowlistTaskToml, sawSeparateVerifierToml, cleanupSawLiveCtx)
	}
}

func TestYellowCardEdgeCases(t *testing.T) {
	// 1. VerifyEvaluatorCounterexamples must succeed for Group C with custom EntrySkill (e.g., dfs-ship).
	m, _ := sampleManifest(t)
	m.Tasks[0].CEntry = "dfs-ship"
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("compile manifest: %v", err)
	}
	var specC manifest.TrialSpec
	for _, tr := range trials {
		if tr.Group == manifest.GroupC {
			specC = tr
		}
	}
	ce := VerifyEvaluatorCounterexamples(specC)
	if !ce.Passed {
		t.Fatalf("expected counterexamples to pass for Group C custom entry skill, got %+v", ce)
	}

	// 2. Negative residual count must never cancel positive count to display ResidualCount == 0.
	summary, chk := evaluateTimeoutProbe(TimeoutProbeResult{
		EvidenceSource:         EvidenceLive,
		ContainerID:            "ctr-neg",
		Outcome:                runner.OutcomeTimeout,
		CleanupPerformed:       true,
		CleanupUsedDetachedCtx: true,
		ResidualContainers:     1,
		ResidualTempDirs:       -1,
		ResidualStateFiles:     0,
		ProbeDigest:            "sha256:neg",
	}, nil, map[string]string{})
	if chk.Status != CheckFail || summary.ResidualCount == 0 {
		t.Fatalf("expected FAIL and non-zero ResidualCount for negative residual input, got status=%s summary=%+v", chk.Status, summary)
	}
	_ = verdict.StatusSuccess
}

func TestLiveAdapterSecurityAndAuditRegressions(t *testing.T) {
	// RC-1: Reject TOML/Dockerfile injection in BaseImage and GatewayHost.
	if err := validateDockerImageRef("node:22-slim\nRUN id"); err == nil {
		t.Fatalf("expected newline injection in BaseImage to be rejected")
	}
	if err := validateDockerImageRef(`img"\nnetwork_mode="public`); err == nil {
		t.Fatalf("expected quote injection in BaseImage to be rejected")
	}
	if err := validateGatewayHost(`host.docker.internal", "evil.example`); err == nil {
		t.Fatalf("expected quote injection in GatewayHost to be rejected")
	}

	// RC-1: Reject path traversal in verifier bundle.
	badAdapter := NewHarborLiveAdapter(LiveConfig{BaseImage: "dfs-eval-sandbox:pi-1.10.0"})
	err := badAdapter.writeVerifierProbeTask(t.TempDir(), manifest.TrialSpec{}, CandidateBundle{
		Files: []CandidateFile{{RelPath: "../../etc/passwd", Content: []byte("x")}},
	})
	if err == nil {
		t.Fatalf("expected path traversal in verifier bundle to be rejected")
	}

	// RC-2: DigestSkillsDirectory must ignore .pyc files just like DigestDirectory & container digest_dir.
	skDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(skDir, "dfs-debug"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skDir, "dfs-debug", "SKILL.md"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d1, _, err := DigestSkillsDirectory(skDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skDir, "dfs-debug", "helper.pyc"), []byte("bytecode"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2, _, err := DigestSkillsDirectory(skDir)
	if err != nil || d1 != d2 {
		t.Fatalf("expected .pyc file to be ignored in DigestSkillsDirectory: %q vs %q (err=%v)", d1, d2, err)
	}

	// RC-3: MockGateway rejects unauthenticated requests with 401 and does not record them.
	gw, err := StartMockGateway("127.0.0.1:0", "auth-test")
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	unauthResp, err := http.Post(gw.BaseURL()+"/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized || len(gw.Requests()) != 0 {
		t.Fatalf("expected 401 and 0 recorded requests for unauthenticated call, got status=%d reqs=%d", unauthResp.StatusCode, len(gw.Requests()))
	}

	// RC-3: ProbeSandbox without prior ProbeTools must fail closed instead of fabricating BaseImageDigest/HarborVersion.
	m, _ := sampleManifest(t)
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatal(err)
	}
	noToolsFake := &fakeCommandRunner{
		handler: func(_ context.Context, call fakeCmdCall) (CommandResult, error) {
			if call.Name == "harbor" {
				trialsDir := flagArgValue(call.Args, "--trials-dir")
				agentDir := filepath.Join(trialsDir, "t1", "agent")
				_ = os.MkdirAll(agentDir, 0o755)
				raw, _ := json.Marshal(sandboxContainerOutput{ContainerID: "c1", PiVersion: "1.10.0"})
				_ = os.WriteFile(filepath.Join(agentDir, "probe_result.json"), raw, 0o600)
			}
			return CommandResult{}, nil
		},
	}
	noToolsAdapter := NewHarborLiveAdapter(LiveConfig{
		BaseImage:   "dfs-eval-sandbox:pi-1.10.0",
		ListenAddr:  "127.0.0.1:0",
		GatewayHost: "127.0.0.1",
		CmdRunner:   noToolsFake,
	})
	defer noToolsAdapter.Close()
	if _, err := noToolsAdapter.ProbeSandbox(context.Background(), trials[0]); err == nil {
		t.Fatalf("expected ProbeSandbox without ProbeTools provenance to fail closed")
	}
}

func flagArgValue(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestBuildSandboxProbeScriptWritesValidTestsSection(t *testing.T) {
	script := buildSandboxProbeShellScript("e30=")
	if strings.Contains(script, "[run]\\ncommand") {
		t.Fatalf("buildSandboxProbeShellScript must not write invalid [run] section in .dfs.toml")
	}
	if !strings.Contains(script, "[tests]\\ncommand") {
		t.Fatalf("buildSandboxProbeShellScript must write [tests] section in .dfs.toml")
	}
	for _, want := range []string{"dfs-cli-daemon", "dfs_cli_source_visible", "as_node=True", "chown_tree_node"} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildSandboxProbeShellScript missing isolation guard %q", want)
		}
	}
}

func TestDFSCLIIsolationScriptsAndLeakPropagation(t *testing.T) {
	daemon := DFSCLIDaemonScript()
	client := DFSCLIClientScript()
	for _, want := range []string{"PR_SET_DUMPABLE", "os.setuid(NODE_UID)", "os.setgid(NODE_GID)", "os.setgroups([])", "/run/dfs-cli/sock"} {
		if !strings.Contains(daemon, want) {
			t.Fatalf("DFSCLIDaemonScript missing %q", want)
		}
	}
	if strings.Contains(client, "/opt/dfs-cli") {
		t.Fatalf("DFSCLIClientScript must not reference /opt/dfs-cli directly")
	}
	if !strings.Contains(client, "/run/dfs-cli/sock") {
		t.Fatalf("DFSCLIClientScript must talk to /run/dfs-cli/sock")
	}

	// Verify ProbeSandbox marks ForeignStateLeak when dfs_cli_source_visible is true.
	m, _ := sampleManifest(t)
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeCommandRunner{
		handler: func(_ context.Context, call fakeCmdCall) (CommandResult, error) {
			switch call.Name {
			case "harbor":
				if len(call.Args) > 0 && call.Args[0] == "--version" {
					return CommandResult{Stdout: "0.28.0\n"}, nil
				}
				trialsDir := flagArgValue(call.Args, "--trials-dir")
				agentDir := filepath.Join(trialsDir, "t1", "agent")
				_ = os.MkdirAll(agentDir, 0o755)
				raw, _ := json.Marshal(sandboxContainerOutput{
					ContainerID:         "c-leak",
					PiVersion:           "1.10.0",
					DFSCLIAvailable:     true,
					DFSCLIVersion:       "4.3.0",
					DFSCLISourceVisible: true,
				})
				_ = os.WriteFile(filepath.Join(agentDir, "probe_result.json"), raw, 0o600)
				return CommandResult{}, nil
			case "pi":
				return CommandResult{Stdout: "1.10.0\n"}, nil
			case "dfs-cli":
				if len(call.Args) > 0 && call.Args[0] == "--version" {
					return CommandResult{Stdout: "dfs-cli 4.3.0\n"}, nil
				}
				return CommandResult{Stdout: "agent_before_settle\nagent_settled\n[DFS-PI]\ndfs-cli\n"}, nil
			case "docker":
				return CommandResult{Stdout: "sha256:base-img\n"}, nil
			}
			return CommandResult{}, nil
		},
	}
	adapter := NewHarborLiveAdapter(LiveConfig{
		BaseImage:    "dfs-eval-sandbox:pi-1.10.0",
		ListenAddr:   "127.0.0.1:0",
		GatewayHost:  "127.0.0.1",
		DFSCLISrcDir: t.TempDir(),
		DFSSkillsDir: t.TempDir(),
		CmdRunner:    fake,
	})
	defer adapter.Close()
	if err := os.MkdirAll(filepath.Join(adapter.cfg.DFSCLISrcDir, "dfs_cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adapter.cfg.DFSCLISrcDir, "dfs_cli", "__init__.py"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(adapter.cfg.DFSSkillsDir, "dfs-debug"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adapter.cfg.DFSSkillsDir, "dfs-debug", "SKILL.md"), []byte("# ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.ProbeTools(context.Background(), m); err != nil {
		t.Fatalf("ProbeTools failed: %v", err)
	}
	var groupB manifest.TrialSpec
	for _, tr := range trials {
		if tr.Group == manifest.GroupB {
			groupB = tr
			break
		}
	}
	sbx, err := adapter.ProbeSandbox(context.Background(), groupB)
	if err != nil {
		t.Fatalf("ProbeSandbox error: %v", err)
	}
	if !sbx.Observation.ForeignStateLeak || !sbx.DFSCLISourceVisible {
		t.Fatalf("expected ForeignStateLeak=true and DFSCLISourceVisible=true when dfs_cli_source_visible=true")
	}
	if violations := collectIsolationViolations(sbx); len(violations) == 0 || !strings.Contains(violations[0], "dfs-cli source visible") {
		t.Fatalf("expected collectIsolationViolations to report dfs-cli source visibility, got %v", violations)
	}
}
