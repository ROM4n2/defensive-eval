package evalproc

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const description = `{"protocol":"eval-process/1","inputs":["example.order/1"],"outputs":["example.actions/1"],"events":false}`
const requestJSON = `{"protocol":"eval-process/1","attempt":"a-07","input":{"type":"example.order/1","path":"order.json"},"output_types":["example.actions/1"],"timeout_ms":30000}`
const completed = `{"protocol":"eval-process/1","attempt":"a-07","outcome":"completed","artifacts":[{"type":"example.actions/1","path":"actions.json"}]}`
const event = `{"attempt":"a-07","producer":"subject","event_id":"e1","seq":1,"kind":"progress","payload":{}}`

// Only the test binary itself can be launched by this fixture.
func TestProcessHelper(t *testing.T) {
	args := os.Args
	if len(args) < 3 || args[len(args)-2] != "--" {
		if _, err := Describe(t.Context(), &testBox{desc: description}); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := args[len(args)-1]
	data, err := os.ReadFile(filepath.Join(dir, "request.json"))
	if err != nil || string(data) != requestJSON {
		t.Fatalf("request: %s %v", data, err)
	}
	for file, data := range map[string]string{"result.json": completed, "actions.json": "[]"} {
		if err := os.WriteFile(filepath.Join(dir, "out", file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

type testBox struct {
	t      *testing.T
	desc   string
	calls  int
	files  fstest.MapFS
	signal RunOutcome
	late   context.CancelFunc
	crash  bool
}

func (b *testBox) Describe(context.Context) ([]byte, error) { return []byte(b.desc), nil }
func (b *testBox) Verified() Capabilities {
	return Capabilities{Protocol: "eval-process/1", Inputs: []string{"example.order/1"}, Outputs: []string{"example.actions/1"}, Events: true}
}
func (b *testBox) Launch(ctx context.Context, req []byte) (Capture, error) {
	b.calls++
	if b.late != nil {
		b.late()
	}
	if b.crash {
		return Capture{}, errors.New("wrapper crashed")
	}
	if b.files != nil {
		return Capture{Files: b.files, Signal: b.signal}, nil
	}
	dir := b.t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "out"), 0700); err != nil {
		return Capture{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "request.json"), req, 0600); err != nil {
		return Capture{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return Capture{}, err
	}
	if data, err := exec.CommandContext(ctx, exe, "-test.run=^TestProcessHelper$", "--", dir).CombinedOutput(); err != nil {
		b.t.Fatalf("helper: %s %v", data, err)
	}
	return Capture{Files: os.DirFS(filepath.Join(dir, "out"))}, nil
}

func TestProcessV1Contract(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(requestJSON), &req); err != nil {
		t.Fatal(err)
	}
	b := &testBox{t: t, desc: description}
	obs, err := RunAttempt(t.Context(), b, req)
	if err != nil || obs.Outcome != OutcomeCompleted || len(obs.Digests) != 1 || b.calls != 1 {
		t.Fatalf("valid helper: %+v %v", obs, err)
	}
	for _, bad := range []string{strings.Replace(description, "/1", "/2", 1), strings.Replace(description, "order", "other", 1), strings.Replace(description, "{", `{"events":false,`, 1)} {
		b.desc = bad
		if _, err := RunAttempt(t.Context(), b, req); err == nil || b.calls != 1 {
			t.Fatal("invalid description received task")
		}
	}
	b.desc = strings.Replace(description, "false", "true", 1)
	files := func(result string) fstest.MapFS {
		return fstest.MapFS{"result.json": {Data: []byte(result)}, "actions.json": {Data: []byte("[]")}}
	}
	for _, bad := range []string{strings.Replace(completed, "a-07", "a-08", 1), strings.Replace(completed, "completed", "success", 1), strings.Replace(completed, "actions.json", "../actions.json", 1), strings.Replace(completed, "{", `{"attempt":"x",`, 1), strings.Replace(completed, "{", `{"success":true,`, 1), strings.Replace(completed, "completed", "gate_blocked", 1), strings.Repeat(" ", 1<<20) + completed} {
		b.files = files(bad)
		if o, e := RunAttempt(t.Context(), b, req); e == nil || o.Outcome != OutcomeInfraError {
			t.Fatalf("unsafe result: %v %v", o, e)
		}
	}
	b.files = files(strings.Replace(completed, `"path":"actions.json"`, `"Path":"../escape","path":"actions.json"`, 1))
	if _, e := RunAttempt(t.Context(), b, req); e == nil {
		t.Fatal("ambiguous artifact path")
	}
	b.files = files(completed)
	b.files["actions.json"].Mode = fs.ModeSymlink
	if _, e := RunAttempt(t.Context(), b, req); e == nil {
		t.Fatal("link accepted")
	}
	b.files = files(completed)
	b.files["events.jsonl"] = &fstest.MapFile{Data: []byte(event + "\n" + event)}
	if o, e := RunAttempt(t.Context(), b, req); e != nil || len(o.Events) != 1 {
		t.Fatalf("dedupe: %+v %v", o, e)
	}
	b.files["events.jsonl"].Data = []byte(event + "\n" + strings.Replace(event, "progress", "different", 1))
	if _, e := RunAttempt(t.Context(), b, req); e == nil {
		t.Fatal("conflicting event accepted")
	}
	for signal, word := range map[RunOutcome]string{OutcomeGateBlocked: "gate_blocked", OutcomeHumanRequired: "human_required", OutcomeTimeout: "completed"} {
		b.files = files(strings.Replace(completed, "completed", word, 1))
		b.signal = signal
		if o, e := RunAttempt(t.Context(), b, req); e != nil || o.Outcome != signal {
			t.Fatalf("priority %s: %+v %v", signal, o, e)
		}
	}
	b.signal = ""
	b.crash = true
	if o, e := RunAttempt(t.Context(), b, req); e == nil || o.Outcome != OutcomeInfraError {
		t.Fatal("crash hidden")
	}
	b.crash = false
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.late = cancel
	if o, _ := RunAttempt(ctx, b, req); o.Outcome != OutcomeCancelled {
		t.Fatal("late result won")
	}
}
