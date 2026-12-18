package report

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/verdict"
)

type ComparisonSpec struct{}
type Totals struct {
	Planned, Terminal, Evidence, Valid, Success, Budget, Gate, Human, Infra int
	Cost, DurationMS                                                        *int64
	PerSuccess                                                              *float64
}
type Results map[string]*Totals
type Side struct {
	All, CommonSet, ByCategory Results
	Grade                      string
	Unknown                    []string
}
type PairDecision struct {
	Task, Group, Delivery, Cost, Duration, Reason string
	Repeat                                        int
}
type Comparison struct {
	Left, Right   Results
	Before, After Side
	Common        int
	Pairs         []PairDecision
	Notes         []string
}

func addMetric(dst **int64, v int64, missing bool) error {
	if missing {
		*dst = nil
		return nil
	}
	if *dst == nil {
		return nil
	}
	if v < 0 || **dst > math.MaxInt64-v {
		return fmt.Errorf("legacy metric overflow")
	}
	**dst += v
	return nil
}
func (r Results) add(s Snapshot, t manifest.TrialSpec, key string) error {
	v, ok := s.Verdicts[t.TrialKey]
	var cost, duration *int64
	if ok && !s.MissingCost[t.TrialKey] {
		cost = &v.AgentCostNanoUSD
	}
	if ok && !s.MissingTime[t.TrialKey] {
		duration = &v.AgentDurationMS
	}
	return r.record(key, v.Status, ok, s.Evidence[t.TrialKey], cost, duration)
}
func amount(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
func (r Results) record(key string, status verdict.Status, ok, evidence bool, cost, duration *int64) error {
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
		if status != verdict.StatusInfraError {
			a.Valid++
		}
		switch status {
		case verdict.StatusSuccess:
			a.Success++
		case verdict.StatusBudgetExceeded:
			a.Budget++
		case verdict.StatusGateBlocked:
			a.Gate++
		case verdict.StatusHumanRequired:
			a.Human++
		case verdict.StatusInfraError:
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

type legacyKey struct {
	Task   string
	Group  manifest.Group
	Repeat int
}

func summarize(s Snapshot) (Side, map[legacyKey]manifest.TrialSpec, error) {
	side := Side{Results{}, Results{}, Results{}, s.EvidenceGrade, s.Unknown}
	idx := map[legacyKey]manifest.TrialSpec{}
	for _, t := range s.Trials {
		idx[legacyKey{t.TaskID, t.Group, t.Repeat}] = t
		if err := side.All.add(s, t, string(t.Group)); err != nil {
			return side, nil, err
		}
		if cat := s.Categories[t.TaskID]; cat != "" {
			if err := side.ByCategory.add(s, t, cat+"/"+string(t.Group)); err != nil {
				return side, nil, err
			}
		}
	}
	return side, idx, nil
}

func Compare(left, right Snapshot, spec ComparisonSpec) (Comparison, error) {
	var c Comparison
	l, a, err := summarize(left)
	if err != nil {
		return c, err
	}
	r, b, err := summarize(right)
	if err != nil {
		return c, err
	}
	c.Before, c.After = l, r
	c.Left, c.Right = l.All, r.All
	c.Notes = []string{"Legacy evidence lacks independent per-case proof. Descriptive only; no Skill-only attribution."}
	keys := slices.Collect(maps.Keys(a))
	for _, t := range right.Trials {
		k := legacyKey{t.TaskID, t.Group, t.Repeat}
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b legacyKey) int {
		if a.Task != b.Task {
			return strings.Compare(a.Task, b.Task)
		}
		if a.Group != b.Group {
			return strings.Compare(string(a.Group), string(b.Group))
		}
		return a.Repeat - b.Repeat
	})
	for _, k := range keys {
		x, xok := a[k]
		y, yok := b[k]
		d := PairDecision{k.Task, string(k.Group), "excluded", "excluded", "excluded", "", k.Repeat}
		switch {
		case !xok || !yok:
			d.Reason = "missing counterpart"
		case x.TaskDigest != y.TaskDigest || x.Verifier != y.Verifier:
			d.Reason = "task or assessment changed"
		default:
			c.Common++
			if err := l.CommonSet.add(left, x, d.Group); err != nil {
				return c, err
			}
			if err := r.CommonSet.add(right, y, d.Group); err != nil {
				return c, err
			}
			d.Reason = "legacy evidence"
			if !reflect.DeepEqual(x.DFSSnapshot, y.DFSSnapshot) {
				d.Reason += "; DFS configuration changed"
			}
			if x.DFSSnapshot != nil && y.DFSSnapshot != nil && (x.DFSSnapshot.CLIDigest != y.DFSSnapshot.CLIDigest || x.DFSSnapshot.HooksDigest != y.DFSSnapshot.HooksDigest) {
				d.Reason += "; CLI/hooks changed"
			}
			if !reflect.DeepEqual(x.Environment, y.Environment) || x.Model != y.Model || x.Budget != y.Budget {
				d.Reason += "; environment/model/budget changed"
			}
			v, vok := left.Verdicts[x.TrialKey]
			w, wok := right.Verdicts[y.TrialKey]
			if !vok || !wok {
				d.Reason += "; missing terminal"
				break
			}
			if v.Status != verdict.StatusInfraError && w.Status != verdict.StatusInfraError {
				d.Delivery = "descriptive"
			} else {
				d.Reason += "; infrastructure failure"
			}
			if !left.MissingCost[x.TrialKey] && !right.MissingCost[y.TrialKey] && reflect.DeepEqual(x.PriceTable, y.PriceTable) {
				d.Cost = "descriptive"
			} else {
				d.Reason += "; cost missing or price changed"
			}
			if !left.MissingTime[x.TrialKey] && !right.MissingTime[y.TrialKey] {
				d.Duration = "descriptive"
			} else {
				d.Reason += "; duration missing"
			}
		}
		c.Pairs = append(c.Pairs, d)
	}
	return c, nil
}
func value(n *int64) string {
	if n == nil {
		return "unknown"
	}
	return fmt.Sprint(*n)
}
func (c Comparison) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Historical comparison\n\nCommon cells: %d. %s\n\n", c.Common, c.Notes[0])
	for i, s := range []Side{c.Before, c.After} {
		fmt.Fprintf(&b, "## Run %d · %s\n\n", i+1, s.Grade)
		for j, rows := range []Results{s.All, s.CommonSet, s.ByCategory} {
			fmt.Fprintf(&b, "### %s\n\n| Group | Success / valid | Terminal / planned | Evidence rows | Budget | Gate | Human | Infra | nanoUSD | Agent ms |\n|---|---|---|---|---|---|---|---|---|---|\n", []string{"All", "Common", "By category"}[j])
			for _, key := range slices.Sorted(maps.Keys(rows)) {
				a := rows[key]
				fmt.Fprintf(&b, "| %s | %d/%d | %d/%d | %d | %d | %d | %d | %d | %s | %s |\n", key, a.Success, a.Valid, a.Terminal, a.Planned, a.Evidence, a.Budget, a.Gate, a.Human, a.Infra, value(a.Cost), value(a.DurationMS))
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("## Pair decisions\n\n")
	for _, d := range c.Pairs {
		fmt.Fprintf(&b, "- %s / %s #%d: delivery %s, cost %s, duration %s — %s\n", d.Task, d.Group, d.Repeat, d.Delivery, d.Cost, d.Duration, d.Reason)
	}
	return b.String()
}
