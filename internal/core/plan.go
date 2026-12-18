package core

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

type Task struct {
	Domain      string   `json:"domain"`
	Input       string   `json:"input"`
	Constraints []string `json:"constraints,omitempty"`
}
type Assessment struct {
	Rule     string   `json:"rule"`
	Required []string `json:"required,omitempty"`
}
type Subject struct {
	Adapter string   `json:"adapter"`
	Roles   []string `json:"roles,omitempty"`
	Model   string   `json:"model,omitempty"`
	Tools   []string `json:"tools,omitempty"`
}
type Binding struct {
	Entry       string `json:"entry,omitempty"`
	TimeoutMS   int64  `json:"timeout_ms"`
	Environment string `json:"environment"`
	MaxNanoUSD  string `json:"max_nano_usd"`
	Price       string `json:"price,omitempty"`
}
type Cell struct {
	Task       Task       `json:"task"`
	Assessment Assessment `json:"assessment"`
	Subject    Subject    `json:"subject"`
	Binding    Binding    `json:"binding"`
}
type Definition struct {
	SuiteID  string   `json:"suite_id,omitempty"`
	Version  string   `json:"schema_version"`
	Seed     int64    `json:"seed"`
	Repeats  int      `json:"repeats"`
	Cells    []Cell   `json:"cells"`
	Controls []string `json:"controls,omitempty"`
	Allowed  []string `json:"allowed,omitempty"`
}
type FrozenCell struct {
	ID, TaskID, AssessmentID, SubjectID string
	Spec                                Cell
}
type Plan struct {
	ID         string
	Cells      []FrozenCell
	Definition Definition
}
type RunID string
type Trial struct {
	ID, CellID string
	Repeat     int
}
type Run struct {
	ID     RunID
	PlanID string
	Trials []Trial
}

func set(values []string) ([]string, error) {
	out := slices.Sorted(slices.Values(values))
	for i, v := range out {
		if strings.TrimSpace(v) == "" || i > 0 && v == out[i-1] {
			return nil, errors.New("empty or duplicate set member")
		}
	}
	return out, nil
}

func freeze(c Cell) (FrozenCell, error) {
	var f FrozenCell
	n, err := strconv.ParseInt(c.Binding.MaxNanoUSD, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != c.Binding.MaxNanoUSD || c.Binding.TimeoutMS < 1 || c.Task.Domain == "" || c.Task.Input == "" || c.Assessment.Rule == "" || c.Subject.Adapter == "" || c.Binding.Environment == "" || c.Subject.Model != "" && c.Binding.Price == "" {
		return f, errors.New("invalid cell or budget")
	}
	for _, list := range []*[]string{&c.Task.Constraints, &c.Assessment.Required, &c.Subject.Roles, &c.Subject.Tools} {
		*list, err = set(*list)
		if err != nil {
			return f, err
		}
	}
	f.Spec = c
	if f.TaskID, err = identity("task", c.Task); err != nil {
		return f, err
	}
	if f.AssessmentID, err = identity("assessment", c.Assessment); err != nil {
		return f, err
	}
	if f.SubjectID, err = identity("subject", c.Subject); err != nil {
		return f, err
	}
	f.ID, err = identity("cell", c)
	return f, err
}

func Compile(def Definition) (Plan, error) {
	var p Plan
	if def.Version != "eval/1" || len(def.Cells) == 0 || def.Repeats < 1 || def.Repeats > 1000000/len(def.Cells) {
		return p, errors.New("unsupported definition or size")
	}
	var err error
	def.Controls, err = set(def.Controls)
	if err != nil {
		return p, err
	}
	def.Allowed, err = set(def.Allowed)
	if err != nil {
		return p, err
	}
	for _, v := range def.Allowed {
		if slices.Contains(def.Controls, v) {
			return p, errors.New("contradictory controls")
		}
	}
	def.Cells = slices.Clone(def.Cells)
	seen := map[string]bool{}
	for i, c := range def.Cells {
		f, err := freeze(c)
		if err != nil {
			return Plan{}, err
		}
		if seen[f.ID] {
			return Plan{}, errors.New("duplicate cell")
		}
		seen[f.ID] = true
		p.Cells = append(p.Cells, f)
		def.Cells[i] = f.Spec
	}
	p.Definition = def
	p.ID, err = identity("plan", def)
	return p, err
}

func Parse(data []byte) (Plan, error) {
	canonical, err := Canonical(data)
	if err != nil {
		return Plan{}, err
	}
	d := json.NewDecoder(strings.NewReader(canonical))
	d.DisallowUnknownFields()
	var def Definition
	if err := d.Decode(&def); err != nil {
		return Plan{}, err
	}
	return Compile(def)
}
func NewRun(plan Plan, id RunID) (Run, error) {
	p, err := Compile(plan.Definition)
	if err != nil || p.ID != plan.ID || !reflect.DeepEqual(p.Cells, plan.Cells) || strings.TrimSpace(string(id)) == "" {
		return Run{}, errors.New("invalid run or modified plan")
	}
	r := Run{ID: id, PlanID: p.ID}
	for n := 1; n <= p.Definition.Repeats; n++ {
		for _, cell := range p.Cells {
			key, err := identity("trial", []any{id, cell.ID, n})
			if err != nil {
				return Run{}, err
			}
			r.Trials = append(r.Trials, Trial{key, cell.ID, n})
		}
	}
	return r, nil
}
