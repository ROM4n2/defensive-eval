package engine

import (
	"reflect"
	"testing"
)

func TestBuildTrialJobsReplaysCompleteFrozenOrder(t *testing.T) {
	spec := RunSpec{
		Tasks:    []Task{{ID: "t1", Digest: "d1"}, {ID: "t2", Digest: "d2"}},
		Variants: []VariantSpec{{Name: "A"}, {Name: "B"}}, Repeats: 1, Jobs: 1,
		Schedule: []TrialSlot{
			{TaskID: "t2", TaskDigest: "d2", Repeat: 1, Variant: "B"},
			{TaskID: "t2", TaskDigest: "d2", Repeat: 1, Variant: "A"},
			{TaskID: "t1", TaskDigest: "d1", Repeat: 1, Variant: "A"},
			{TaskID: "t1", TaskDigest: "d1", Repeat: 1, Variant: "B"},
		},
	}
	got, err := buildTrialJobs(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []trialKey{{"t2", "B", 1}, {"t2", "A", 1}, {"t1", "A", 1}, {"t1", "B", 1}}
	for i, job := range got {
		if key := (trialKey{job.task.ID, job.variant.Name, job.repeat}); key != want[i] || job.slot != i+1 {
			t.Fatalf("slot %d = %+v, want %v", i, job, want[i])
		}
	}
	completed := map[trialKey]struct{}{{"t2", "B", 1}: {}}
	spec.Resume = true
	resumed, err := buildTrialJobs(spec, completed)
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed) != 3 || resumed[0].slot != 2 || resumed[0].variant.Name != "A" {
		t.Fatalf("resume did not preserve frozen suffix: %+v", resumed)
	}
}

func TestBuildTrialJobsRejectsInvalidFrozenOrder(t *testing.T) {
	base := RunSpec{Tasks: []Task{{ID: "t", Digest: "digest"}}, Variants: []VariantSpec{{Name: "A"}, {Name: "B"}}, Repeats: 1, Jobs: 1,
		Schedule: []TrialSlot{{TaskID: "t", TaskDigest: "digest", Repeat: 1, Variant: "A"}, {TaskID: "t", TaskDigest: "digest", Repeat: 1, Variant: "B"}}}
	tests := map[string]func(*RunSpec){
		"parallel":              func(s *RunSpec) { s.Jobs = 2 },
		"digest drift":          func(s *RunSpec) { s.Schedule[0].TaskDigest = "other" },
		"duplicate and missing": func(s *RunSpec) { s.Schedule[1] = s.Schedule[0] },
		"unknown arm":           func(s *RunSpec) { s.Schedule[0].Variant = "C" },
		"wrong cardinality":     func(s *RunSpec) { s.Schedule = s.Schedule[:1] },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			spec := base
			spec.Schedule = append([]TrialSlot(nil), base.Schedule...)
			mutate(&spec)
			if _, err := buildTrialJobs(spec, nil); err == nil {
				t.Fatal("expected invalid frozen order to fail")
			}
		})
	}
	if !reflect.DeepEqual(base.Schedule[0], TrialSlot{TaskID: "t", TaskDigest: "digest", Repeat: 1, Variant: "A"}) {
		t.Fatal("test fixture mutated")
	}
}
