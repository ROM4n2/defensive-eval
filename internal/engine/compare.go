package engine

import (
	"slices"

	"dfs-eval/internal/infra/store"
)

// VariantSummary aggregates metrics for one variant within a run.
type VariantSummary struct {
	Variant         string `json:"variant"`
	Total           int    `json:"total"`
	Passed          int    `json:"passed"`
	Failed          int    `json:"failed"`
	Errors          int    `json:"errors"`
	Missing         int    `json:"missing"`
	PassRatePct     int    `json:"pass_rate_pct"`
	TotalCostNano   int64  `json:"total_cost_nano_usd"`
	TotalDurationMS int64  `json:"total_duration_ms"`
}

// SummarizeVariants computes per-variant matrix metrics from deduplicated trial rows.
func SummarizeVariants(snap store.RunSnapshot) []VariantSummary {
	byVar := map[string]*VariantSummary{}
	for _, tr := range snap.Trials {
		vs, ok := byVar[tr.Variant]
		if !ok {
			vs = &VariantSummary{Variant: tr.Variant}
			byVar[tr.Variant] = vs
		}
		vs.Total++
		vs.TotalDurationMS += tr.DurationMS
		if tr.CostNanoUSD != nil {
			vs.TotalCostNano += *tr.CostNanoUSD
		}
		if tr.Status == StatusPassed {
			vs.Passed++
		} else if tr.Status == StatusMissing {
			vs.Missing++
		} else if comparableTrialStatus(tr.Status) {
			vs.Failed++
		} else {
			vs.Errors++
		}
	}
	keys := make([]string, 0, len(byVar))
	for k := range byVar {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]VariantSummary, 0, len(keys))
	for _, k := range keys {
		vs := byVar[k]
		if vs.Total > 0 {
			valid := vs.Passed + vs.Failed
			if valid > 0 {
				vs.PassRatePct = (vs.Passed * 100) / valid
			}
		}
		out = append(out, *vs)
	}
	return out
}

// PairedCell compares run A and run B on the same (task, variant, repeat).
type PairedCell struct {
	TaskID        string `json:"task_id"`
	Variant       string `json:"variant"`
	Repeat        int    `json:"repeat"`
	StatusA       string `json:"status_a"`
	StatusB       string `json:"status_b"`
	Outcome       string `json:"outcome"` // "win_b" | "win_a" | "tie_pass" | "tie_fail" | "excluded"
	CostDeltaNano int64  `json:"cost_delta_nano_usd"`
}

// CompareReport captures paired win/loss/tie statistics between two runs.
type CompareReport struct {
	RunA           string         `json:"run_a"`
	RunB           string         `json:"run_b"`
	WinsA          int            `json:"wins_a"`
	WinsB          int            `json:"wins_b"`
	Ties           int            `json:"ties"`
	TotalCostANano int64          `json:"total_cost_a_nano_usd"`
	TotalCostBNano int64          `json:"total_cost_b_nano_usd"`
	FailureCountsA map[string]int `json:"failure_counts_a"`
	FailureCountsB map[string]int `json:"failure_counts_b"`
	Pairs          []PairedCell   `json:"pairs"`
}

// Compare computes paired comparison metrics across two RunSnapshots.
func Compare(a, b store.RunSnapshot) CompareReport {
	rep := CompareReport{
		RunA:           a.Run.ID,
		RunB:           b.Run.ID,
		FailureCountsA: map[string]int{},
		FailureCountsB: map[string]int{},
	}
	mapA := map[trialKey]store.TrialRecord{}
	for _, tr := range a.Trials {
		mapA[trialKey{tr.TaskID, tr.Variant, tr.Repeat}] = tr
		if tr.CostNanoUSD != nil {
			rep.TotalCostANano += *tr.CostNanoUSD
		}
		if tr.Status != StatusPassed {
			rep.FailureCountsA[tr.Status]++
		}
	}
	mapB := map[trialKey]store.TrialRecord{}
	for _, tr := range b.Trials {
		mapB[trialKey{tr.TaskID, tr.Variant, tr.Repeat}] = tr
		if tr.CostNanoUSD != nil {
			rep.TotalCostBNano += *tr.CostNanoUSD
		}
		if tr.Status != StatusPassed {
			rep.FailureCountsB[tr.Status]++
		}
	}
	for k, ta := range mapA {
		tb, ok := mapB[k]
		if !ok {
			continue
		}
		outcome := "excluded"
		if comparableTrialStatus(ta.Status) && comparableTrialStatus(tb.Status) {
			passA := ta.Status == StatusPassed
			passB := tb.Status == StatusPassed
			switch {
			case passA && passB:
				outcome = "tie_pass"
				rep.Ties++
			case !passA && !passB:
				outcome = "tie_fail"
				rep.Ties++
			case passB && !passA:
				outcome = "win_b"
				rep.WinsB++
			default:
				outcome = "win_a"
				rep.WinsA++
			}
		}
		var costA, costB int64
		if ta.CostNanoUSD != nil {
			costA = *ta.CostNanoUSD
		}
		if tb.CostNanoUSD != nil {
			costB = *tb.CostNanoUSD
		}
		rep.Pairs = append(rep.Pairs, PairedCell{
			TaskID:        k.taskID,
			Variant:       k.variant,
			Repeat:        k.repeat,
			StatusA:       ta.Status,
			StatusB:       tb.Status,
			Outcome:       outcome,
			CostDeltaNano: costB - costA,
		})
	}
	slices.SortFunc(rep.Pairs, func(x, y PairedCell) int {
		if x.TaskID != y.TaskID {
			if x.TaskID < y.TaskID {
				return -1
			}
			return 1
		}
		if x.Variant != y.Variant {
			if x.Variant < y.Variant {
				return -1
			}
			return 1
		}
		if x.Repeat < y.Repeat {
			return -1
		}
		if x.Repeat > y.Repeat {
			return 1
		}
		return 0
	})
	return rep
}

func comparableTrialStatus(status string) bool {
	switch status {
	case StatusPassed, StatusFailed, StatusTimeout, StatusBudgetExceeded, StatusGateBlocked:
		return true
	default:
		return false
	}
}

// InspectedTrial bundles a trial record with its per-request charges and rescore verdicts.
type InspectedTrial struct {
	Trial    store.TrialRecord     `json:"trial"`
	Charges  []store.ChargeRow     `json:"charges,omitempty"`
	Rescores []store.RescoreRecord `json:"rescores,omitempty"`
}

// Inspect returns detailed trial records matching optional taskID and variant filters.
func Inspect(snap store.RunSnapshot, taskID, variant string) []InspectedTrial {
	var out []InspectedTrial
	for _, tr := range snap.Trials {
		if taskID != "" && tr.TaskID != taskID {
			continue
		}
		if variant != "" && tr.Variant != variant {
			continue
		}
		item := InspectedTrial{Trial: tr}
		for _, c := range snap.Charges {
			if c.TaskID == tr.TaskID && c.Variant == tr.Variant && c.Repeat == tr.Repeat {
				item.Charges = append(item.Charges, c)
			}
		}
		for _, rc := range snap.Rescores {
			if rc.TaskID == tr.TaskID && rc.Variant == tr.Variant && rc.Repeat == tr.Repeat {
				item.Rescores = append(item.Rescores, rc)
			}
		}
		out = append(out, item)
	}
	return out
}
