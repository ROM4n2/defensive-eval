package report

import (
	"dfs-eval/internal/core"
	"dfs-eval/internal/verdict"
	"errors"
	"maps"
	"slices"
)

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
		if err := totals.record(d.System, verdict.Status(d.Status), true, len(d.Evidence) > 0, d.Cost, d.Duration); err != nil {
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
