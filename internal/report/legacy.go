package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/verdict"
)

type Origin string
type Snapshot struct {
	Evidence                 map[string]bool
	MissingCost, MissingTime map[string]bool
	ID                       string
	Trials                   []manifest.TrialSpec
	Verdicts                 map[string]verdict.Verdict
	Categories               map[string]string
	Unknown                  []string
	EvidenceGrade            string
}

func ReadLegacy(src fs.FS, origin Origin) (Snapshot, error) {
	s := Snapshot{MissingCost: map[string]bool{}, MissingTime: map[string]bool{}, Categories: map[string]string{}, EvidenceGrade: "legacy-declared"}
	if strings.TrimSpace(string(origin)) == "" {
		return s, errors.New("missing origin")
	}
	prefix := ""
	if _, err := fs.Stat(src, "results/trials.json"); err == nil {
		prefix = "results/"
	} else if !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	raw, err := fs.ReadFile(src, prefix+"trials.json")
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, &s.Trials); err != nil {
		return s, err
	}
	if len(s.Trials) == 0 {
		return s, errors.New("empty trial set")
	}
	exp := s.Trials[0].ExperimentDigest
	s.ID = fmt.Sprintf("legacy/%d:%s/%s", len(origin), origin, exp)
	data, err := fs.ReadFile(src, "formal-manifest.json")
	if err == nil {
		m, e := manifest.ParseManifest(data)
		if e != nil {
			return s, e
		}
		compiled, e := manifest.Compile(m)
		if e != nil {
			return s, e
		}
		if !reflect.DeepEqual(compiled, s.Trials) {
			return s, errors.New("historical manifest does not reproduce trial set")
		}
		for _, task := range m.Tasks {
			s.Categories[task.ID] = string(task.Category)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		s.Unknown = append(s.Unknown, "manifest")
	} else {
		return s, err
	}
	lines, err := fs.ReadFile(src, prefix+"verdicts.jsonl")
	if errors.Is(err, fs.ErrNotExist) {
		s.Unknown = append(s.Unknown, "verdicts")
	} else if err != nil {
		return s, err
	}
	var rows []verdict.Verdict
	for line := range bytes.Lines(lines) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var v verdict.Verdict
		if err := json.Unmarshal(line, &v); err != nil {
			return s, err
		}
		var measures struct {
			Cost *int64 `json:"agent_cost_nano_usd"`
			Time *int64 `json:"agent_duration_ms"`
		}
		if err := json.Unmarshal(line, &measures); err != nil {
			return s, err
		}
		if measures.Cost == nil {
			s.MissingCost[v.TrialKey] = true
		}
		if measures.Time == nil {
			s.MissingTime[v.TrialKey] = true
		}
		rows = append(rows, v)
	}
	s.Verdicts, err = ImportVerdicts(nil, rows)
	if err != nil {
		return s, err
	}
	index := map[string]manifest.TrialSpec{}
	type cell struct {
		task   string
		group  manifest.Group
		repeat int
	}
	seen := map[cell]bool{}
	for _, t := range s.Trials {
		k := cell{t.TaskID, t.Group, t.Repeat}
		if _, ok := index[t.TrialKey]; ok || seen[k] || t.TrialKey == "" || exp == "" || t.ExperimentDigest != exp || t.TaskDigest == "" || t.Repeat < 1 {
			return s, errors.New("ambiguous legacy trial")
		}
		seen[k] = true
		index[t.TrialKey] = t
	}
	for key, v := range s.Verdicts {
		t, ok := index[key]
		if !ok || v.ExperimentDigest != exp || v.TaskDigest != t.TaskDigest || v.Group != t.Group || v.Repeat != t.Repeat || v.TaskID != t.TaskID || v.Attempt < 1 || v.AgentCostNanoUSD < 0 || v.AgentDurationMS < 0 {
			return s, errors.New("conflicting legacy verdict identity or measurement")
		}
		switch v.Status {
		case verdict.StatusSuccess, verdict.StatusTaskFailed, verdict.StatusHumanRequired, verdict.StatusGateBlocked, verdict.StatusBudgetExceeded, verdict.StatusInfraError:
		default:
			return s, errors.New("unknown historical status")
		}
	}
	if len(index) != len(s.Verdicts) {
		s.Unknown = append(s.Unknown, "missing terminals")
	}
	s.Evidence = map[string]bool{}
	evidence, err := fs.ReadFile(src, prefix+"evidence.jsonl")
	if errors.Is(err, fs.ErrNotExist) {
		s.Unknown = append(s.Unknown, "independent evidence")
		s.EvidenceGrade = "unavailable"
	} else if err != nil {
		return s, err
	}
	for line := range bytes.Lines(evidence) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e verdict.Evidence
		if err := json.Unmarshal(line, &e); err != nil {
			return s, err
		}
		t, ok := index[e.TrialKey]
		if !ok || e.ExperimentDigest != exp || t.Group != e.Group || t.TaskID != e.TaskID {
			return s, errors.New("conflicting evidence identity")
		}
		if v, ok := s.Verdicts[e.TrialKey]; ok && v.Attempt == e.Attempt && v.LogDigest != "" && e.LogDigest == v.LogDigest && v.CandidateDigest == e.CandidateDigest {
			s.Evidence[e.TrialKey] = true
		}
	}
	return s, nil
}
