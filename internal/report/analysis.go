package report

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"dfs-eval/internal/core"
)

type Totals struct {
	Planned, Terminal, Evidence, Valid, Success, Budget, Gate, Human, Infra int
	Cost, DurationMS                                                        *int64
	PerSuccess                                                              *float64
}

type Results map[string]*Totals

type SubjectSummary struct {
	*Totals
	Rate, Stability *float64
}

type Analysis struct {
	Decisions []core.Decision
	Systems   map[string]SubjectSummary
	Rate      *float64
}

type tally struct{ n, wins int }

func addMetric(dst **int64, v int64, missing bool) error {
	if missing {
		*dst = nil
		return nil
	}
	if *dst == nil {
		return nil
	}
	if v < 0 || **dst > math.MaxInt64-v {
		return fmt.Errorf("metric overflow")
	}
	**dst += v
	return nil
}

func amount(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func (r Results) record(key, status string, ok, evidence bool, cost, duration *int64) error {
	a := r[key]
	if a == nil {
		a = &Totals{Cost: new(int64), DurationMS: new(int64)}
		r[key] = a
	}
	a.Planned++
	if ok {
		a.Terminal++
		if evidence {
			a.Evidence++
		}
		if status != "INFRA_ERROR" {
			a.Valid++
		}
		switch status {
		case "SUCCESS":
			a.Success++
		case "BUDGET_EXCEEDED":
			a.Budget++
		case "GATE_BLOCKED":
			a.Gate++
		case "HUMAN_REQUIRED":
			a.Human++
		case "INFRA_ERROR":
			a.Infra++
		}
	}
	if err := addMetric(&a.Cost, amount(cost), cost == nil); err != nil {
		return err
	}
	if err := addMetric(&a.DurationMS, amount(duration), duration == nil); err != nil {
		return err
	}
	a.PerSuccess = nil
	if a.Success > 0 && a.Cost != nil {
		ratio := float64(*a.Cost) / float64(a.Success)
		a.PerSuccess = &ratio
	}
	return nil
}

// Analyze counts a terminal once, reduces repeats within a task and weights
// each observed task equally. Stability is the probability of two successes
// sampled without replacement; a single repeat cannot estimate it.
func Analyze(rows []core.Decision) (Analysis, error) {
	a := Analysis{Decisions: rows, Systems: map[string]SubjectSummary{}}
	seen := map[string]bool{}
	attempts := map[string]bool{}
	tasks := map[string]map[string]tally{}
	totals := Results{}
	for _, d := range rows {
		if d.Trial == "" || d.Attempt == "" || seen[d.Trial] || attempts[d.Attempt] {
			return Analysis{}, errors.New("duplicate or missing terminal")
		}
		seen[d.Trial] = true
		attempts[d.Attempt] = true
		if tasks[d.System] == nil {
			tasks[d.System] = map[string]tally{}
		}
		key := d.Task + "\x00" + d.Rule
		t := tasks[d.System][key]
		if d.Status != "INFRA_ERROR" {
			t.n++
		}
		if d.Status == "SUCCESS" {
			t.wins++
		}
		tasks[d.System][key] = t
		if err := totals.record(d.System, d.Status, true, len(d.Evidence) > 0, d.Cost, d.Duration); err != nil {
			return Analysis{}, err
		}
	}
	var cellSum float64
	var cellCount int
	for system, byTask := range tasks {
		s := SubjectSummary{Totals: totals[system]}
		var rate, stability float64
		valid, stable := 0, 0
		for _, key := range slices.Sorted(maps.Keys(byTask)) {
			t := byTask[key]
			if t.n == 0 {
				continue
			}
			valid++
			cellRate := float64(t.wins) / float64(t.n)
			rate += cellRate
			cellSum += cellRate
			cellCount++
			if t.n >= 2 {
				stable++
				stability += float64(t.wins) * float64(t.wins-1) / (float64(t.n) * float64(t.n-1))
			}
		}
		if valid > 0 {
			rate /= float64(valid)
			s.Rate = &rate
		}
		if stable == len(byTask) && stable > 0 {
			stability /= float64(stable)
			s.Stability = &stability
		}
		a.Systems[system] = s
	}
	if cellCount > 0 {
		overall := cellSum / float64(cellCount)
		a.Rate = &overall
	}
	return a, nil
}
