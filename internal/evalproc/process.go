package evalproc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/core"
)

const Protocol = "eval-process/1"

// RunOutcome classifies the process-level execution outcome.
type RunOutcome string

const (
	OutcomeCompleted     RunOutcome = "completed"
	OutcomeHumanRequired RunOutcome = "HUMAN_REQUIRED"
	OutcomeGateBlocked   RunOutcome = "GATE_BLOCKED"
	OutcomeTimeout       RunOutcome = "TIMEOUT"
	OutcomeCancelled     RunOutcome = "CANCELLED"
	OutcomeInfraError    RunOutcome = "INFRA_ERROR"
	OutcomeAbnormalExit  RunOutcome = "ABNORMAL_EXIT"
)

type Extensions map[string]json.RawMessage

type Capabilities struct {
	Protocol   string     `json:"protocol"`
	Inputs     []string   `json:"inputs"`
	Outputs    []string   `json:"outputs"`
	Events     bool       `json:"events"`
	Extensions Extensions `json:"extensions,omitempty"`
}

type Artifact struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

func (a *Artifact) UnmarshalJSON(raw []byte) error {
	type exact Artifact
	return decode(raw, (*exact)(a))
}

type Request struct {
	Protocol    string     `json:"protocol"`
	Attempt     string     `json:"attempt"`
	Input       Artifact   `json:"input"`
	OutputTypes []string   `json:"output_types"`
	TimeoutMS   int64      `json:"timeout_ms"`
	Extensions  Extensions `json:"extensions,omitempty"`
}

type Capture struct {
	Files  fs.FS
	Signal RunOutcome
}

type Launcher interface {
	Describe(context.Context) ([]byte, error)
}

// Sandbox owns isolation, input provisioning, writer shutdown and collection.
// Files must be a stable read-only view of the stopped attempt's output.
type Sandbox interface {
	Launcher
	Verified() Capabilities
	Launch(context.Context, []byte) (Capture, error)
}

type ProcessObservation struct {
	Attempt  string
	Outcome  RunOutcome
	Digests  map[string]string
	Events   []ProcessEvent
	EventGap bool
}

type ProcessEvent struct {
	Attempt  string          `json:"attempt"`
	Producer string          `json:"producer"`
	ID       string          `json:"event_id"`
	Seq      int64           `json:"seq"`
	Kind     string          `json:"kind"`
	Payload  json.RawMessage `json:"payload"`
	Actor    string          `json:"actor_id,omitempty"`
	Parent   string          `json:"parent_event_id,omitempty"`
}

func decode(data []byte, out any) error {
	if len(data) > 1<<20 {
		return errors.New("metadata exceeds limit")
	}
	c, err := core.Canonical(data)
	if err != nil {
		return err
	}
	d := json.NewDecoder(strings.NewReader(c))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for k := range fields {
		if k != strings.ToLower(k) {
			return errors.New("noncanonical control key")
		}
	}
	if raw, ok := fields["extensions"]; ok {
		var ext Extensions
		if err := json.Unmarshal(raw, &ext); err != nil {
			return err
		}
		for key := range ext {
			if !strings.Contains(key, ".") {
				return errors.New("extension missing namespace")
			}
		}
	}
	return nil
}

func Describe(ctx context.Context, launcher Launcher) (Capabilities, error) {
	var c Capabilities
	raw, err := launcher.Describe(ctx)
	if err != nil {
		return c, err
	}
	if err := decode(raw, &c); err != nil {
		return c, err
	}
	var presence struct {
		Events *bool `json:"events"`
	}
	if err := json.Unmarshal(raw, &presence); err != nil || presence.Events == nil {
		return c, errors.New("missing event capability")
	}
	if c.Protocol != Protocol || len(c.Inputs) == 0 || len(c.Outputs) == 0 {
		return c, errors.New("unsupported process description")
	}
	return c, nil
}

func RunAttempt(ctx context.Context, box Sandbox, req Request) (ProcessObservation, error) {
	o := ProcessObservation{Attempt: req.Attempt, Outcome: OutcomeInfraError}
	if req.Protocol != Protocol || req.Attempt == "" || req.TimeoutMS < 1 || req.TimeoutMS > int64((1<<63-1)/time.Millisecond) || !safePath(req.Input.Path) || req.Input.Type == "" || len(req.OutputTypes) == 0 {
		return o, errors.New("invalid request")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
	defer cancel()
	if ctx.Err() != nil {
		return stopped(o, ctx.Err())
	}
	c, err := Describe(ctx, box)
	if ctx.Err() != nil {
		return stopped(o, ctx.Err())
	}
	if err != nil {
		return o, err
	}
	verified := box.Verified()
	for _, caps := range []Capabilities{c, verified} {
		if caps.Protocol != Protocol || !slices.Contains(caps.Inputs, req.Input.Type) {
			return o, errors.New("unsupported input")
		}
		for _, typ := range req.OutputTypes {
			if typ == "" || !slices.Contains(caps.Outputs, typ) {
				return o, errors.New("unsupported output")
			}
		}
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return o, err
	}
	if err := decode(raw, &Request{}); err != nil {
		return o, err
	}
	if ctx.Err() != nil {
		return stopped(o, ctx.Err())
	}
	capture, err := box.Launch(ctx, raw)
	if ctx.Err() != nil {
		return stopped(o, ctx.Err())
	}
	switch capture.Signal {
	case OutcomeCancelled, OutcomeTimeout, OutcomeAbnormalExit, OutcomeHumanRequired, OutcomeGateBlocked:
		o.Outcome = capture.Signal
		return o, nil
	case "":
	default:
		return o, errors.New("unknown backend observation")
	}
	if err != nil {
		return o, err
	}
	if capture.Files == nil {
		return o, errors.New("missing output")
	}
	files, err := collectOutput(capture.Files)
	if err != nil {
		return o, err
	}
	var result struct {
		Protocol   string     `json:"protocol"`
		Attempt    string     `json:"attempt"`
		Outcome    string     `json:"outcome"`
		Artifacts  []Artifact `json:"artifacts"`
		Extensions Extensions `json:"extensions,omitempty"`
	}
	if err := decode(files["result.json"], &result); err != nil {
		return o, err
	}
	if result.Protocol != Protocol || result.Attempt != req.Attempt || result.Artifacts == nil {
		return o, errors.New("invalid result identity or artifacts")
	}
	delete(files, "result.json")
	if data, ok := files["events.jsonl"]; ok {
		if !c.Events || !verified.Events {
			return o, errors.New("undeclared events")
		}
		if err := o.readEvents(data); err != nil {
			return o, err
		}
		delete(files, "events.jsonl")
	}
	o.Digests = map[string]string{}
	for _, a := range result.Artifacts {
		data, ok := files[a.Path]
		if !ok || !slices.Contains(req.OutputTypes, a.Type) {
			return o, errors.New("missing, duplicate or undeclared artifact")
		}
		o.Digests[a.Path] = fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		delete(files, a.Path)
	}
	if len(files) != 0 {
		return o, errors.New("unclaimed output")
	}
	if ctx.Err() != nil {
		return stopped(o, ctx.Err())
	}
	switch result.Outcome {
	case "completed":
		o.Outcome = OutcomeCompleted
	case "failed":
		o.Outcome = OutcomeAbnormalExit
	default:
		return o, errors.New("unsupported or uncorroborated outcome")
	}
	return o, nil
}

func stopped(o ProcessObservation, err error) (ProcessObservation, error) {
	o.Outcome = OutcomeCancelled
	if errors.Is(err, context.DeadlineExceeded) {
		o.Outcome = OutcomeTimeout
	}
	return o, err
}

func safePath(p string) bool {
	if p == "." || !fs.ValidPath(p) || !filepath.IsLocal(p) || strings.ContainsAny(p, "\\:") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.TrimRight(part, " .") != part {
			return false
		}
	}
	return true
}

func collectOutput(src fs.FS) (map[string][]byte, error) {
	files := map[string][]byte{}
	seen := map[string]bool{}
	remaining := int64(16 << 20)
	err := fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." && d.IsDir() {
			return nil
		}
		key := strings.ToLower(p)
		if !safePath(p) || seen[key] || len(seen) >= 128 {
			return errors.New("unsafe output path, collision or count")
		}
		seen[key] = true
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("non-regular output")
		}
		f, err := src.Open(p)
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(f, remaining+1))
		if err := errors.Join(readErr, f.Close()); err != nil {
			return err
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return errors.New("output limit exceeded")
		}
		files[p] = data
		return nil
	})
	return files, err
}

func (o *ProcessObservation) readEvents(data []byte) error {
	seen := map[string][32]byte{}
	var seq int64
	for line := range bytes.Lines(data) {
		line = bytes.TrimSuffix(line, []byte("\n"))
		if len(line) > 64<<10 {
			return errors.New("event too large")
		}
		var e ProcessEvent
		if err := decode(line, &e); err != nil {
			return err
		}
		if e.Attempt != o.Attempt || e.ID == "" || e.Producer != "subject" || e.Kind == "" || len(e.Payload) == 0 {
			return errors.New("event channel mismatch")
		}
		digest := sha256.Sum256(line)
		if prior, ok := seen[e.ID]; ok {
			if prior != digest {
				return errors.New("conflicting event")
			}
			continue
		}
		if e.Seq <= seq {
			return errors.New("out of order event")
		}
		if e.Seq != seq+1 {
			o.EventGap = true
		}
		seq = e.Seq
		seen[e.ID] = digest
		o.Events = append(o.Events, e)
	}
	return nil
}
