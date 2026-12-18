package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

type Item struct {
	ID         string     `json:"id"`
	Pool       string     `json:"pool"`
	Category   string     `json:"category"`
	Task       Task       `json:"task"`
	Assessment Assessment `json:"assessment"`
}
type Catalog []Item
type Selector struct {
	Pool       string   `json:"pool"`
	IDs        []string `json:"ids,omitempty"`
	Categories []string `json:"categories,omitempty"`
}
type SuiteSnapshot struct {
	ID    string
	Items []Item
}
type Matrix struct {
	Systems []Subject `json:"systems"`
	Only    []string  `json:"only,omitempty"`
	Models  []string  `json:"models,omitempty"`
	Binding Binding   `json:"binding"`
	Repeats int       `json:"repeats"`
	Seed    int64     `json:"seed"`
}
type Estimate struct {
	Trials     int
	MaxNanoUSD string
	DurationMS *int64
}
type Preview struct {
	Plan     Plan
	Suite    SuiteSnapshot
	Estimate Estimate
}

func ResolveSuite(catalog Catalog, selector Selector) (SuiteSnapshot, error) {
	var s SuiteSnapshot
	if selector.Pool != "dev" && selector.Pool != "regression" {
		return s, errors.New("pool not authorized")
	}
	seen := map[string]bool{}
	ids := map[string]bool{}
	cats := map[string]bool{}
	for _, item := range catalog {
		if item.ID == "" || seen[item.ID] || item.Category == "" {
			return s, errors.New("invalid catalog")
		}
		seen[item.ID] = true
		if item.Pool != selector.Pool || len(selector.IDs) > 0 && !slices.Contains(selector.IDs, item.ID) || len(selector.Categories) > 0 && !slices.Contains(selector.Categories, item.Category) {
			continue
		}
		ids[item.ID] = true
		cats[item.Category] = true
		var err error
		item.Task.Constraints, err = set(item.Task.Constraints)
		if err != nil {
			return s, err
		}
		item.Assessment.Required, err = set(item.Assessment.Required)
		if err != nil {
			return s, err
		}
		s.Items = append(s.Items, item)
	}
	if len(s.Items) == 0 || len(selector.IDs) > 0 && len(ids) != len(selector.IDs) || len(selector.Categories) > 0 && len(cats) != len(selector.Categories) {
		return s, errors.New("empty, duplicate or unavailable selection")
	}
	slices.SortFunc(s.Items, func(a, b Item) int { return strings.Compare(a.ID, b.ID) })
	id, err := identity("suite", s.Items)
	s.ID = id
	return s, err
}

func Expand(matrix Matrix, suite SuiteSnapshot) (Definition, Estimate, error) {
	var e Estimate
	d := Definition{Version: "eval/1", Seed: matrix.Seed, Repeats: matrix.Repeats, SuiteID: suite.ID}
	digest, err := identity("suite", suite.Items)
	if err != nil || digest != suite.ID || len(suite.Items) == 0 || matrix.Repeats < 1 {
		return d, e, errors.New("invalid suite or repeats")
	}
	systems := []Subject{}
	selected := map[string]bool{}
	for _, system := range matrix.Systems {
		if len(matrix.Only) == 0 || slices.Contains(matrix.Only, system.Adapter) {
			selected[system.Adapter] = true
			systems = append(systems, system)
		}
	}
	if len(systems) == 0 || len(matrix.Only) > 0 && len(selected) != len(matrix.Only) {
		return d, e, errors.New("unavailable system")
	}
	models := matrix.Models
	if len(models) == 0 {
		models = []string{""}
	} else if _, err := set(models); err != nil {
		return d, e, err
	}
	count := matrix.Repeats
	for _, size := range []int{len(suite.Items), len(systems), len(models)} {
		if count > 1000000/size {
			return d, e, errors.New("trial count exceeds limit")
		}
		count *= size
	}
	for _, item := range suite.Items {
		for _, model := range models {
			for _, s := range systems {
				if model != "" {
					if s.Model != "" && s.Model != model {
						return d, e, fmt.Errorf("incompatible model for %s", s.Adapter)
					}
					s.Model = model
				}
				d.Cells = append(d.Cells, Cell{item.Task, item.Assessment, s, matrix.Binding})
			}
		}
	}
	p, err := Compile(d)
	if err != nil {
		return d, e, err
	}
	cost, err := strconv.ParseInt(matrix.Binding.MaxNanoUSD, 10, 64)
	if err != nil || cost > math.MaxInt64/int64(count) {
		return d, e, errors.New("budget overflow")
	}
	return p.Definition, Estimate{Trials: count, MaxNanoUSD: strconv.FormatInt(cost*int64(count), 10)}, nil
}

func PreviewMatrix(raw []byte) (Preview, error) {
	var req struct {
		Version  string   `json:"schema_version"`
		Catalog  Catalog  `json:"catalog"`
		Selector Selector `json:"selector"`
		Matrix   Matrix   `json:"matrix"`
	}
	canonical, err := Canonical(raw)
	if err != nil {
		return Preview{}, err
	}
	dec := json.NewDecoder(strings.NewReader(canonical))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return Preview{}, err
	}
	if req.Version != "matrix/1" {
		return Preview{}, errors.New("unsupported matrix")
	}
	s, err := ResolveSuite(req.Catalog, req.Selector)
	if err != nil {
		return Preview{}, err
	}
	d, e, err := Expand(req.Matrix, s)
	if err != nil {
		return Preview{}, err
	}
	p, err := Compile(d)
	return Preview{p, s, e}, err
}
