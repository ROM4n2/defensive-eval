package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
)

// Group identifies an experimental arm in ADR-0001.
type Group string

const (
	GroupA Group = "A" // Native Pi without DFS
	GroupB Group = "B" // Pi + DFS suite, natural selection
	GroupC Group = "C" // Pi + DFS suite, forced entry skill
)

// Mode controls task count and quota enforcement.
type Mode string

const (
	ModeSample Mode = "sample"
	ModeFormal Mode = "formal"
)

// TaskSource identifies task provenance.
type TaskSource string

const (
	SourceOwned    TaskSource = "owned"
	SourceExternal TaskSource = "external"
)

// TaskCategory identifies task complexity bucket.
type TaskCategory string

const (
	CategoryLocalFix     TaskCategory = "local_fix"
	CategoryCrossFileFix TaskCategory = "cross_file_fix"
	CategoryCompat       TaskCategory = "compatibility"
	CategoryBoundary     TaskCategory = "boundary"
)

// ModelSpec pins model and runner versions.
type ModelSpec struct {
	Provider        string `json:"provider"`
	ModelID         string `json:"model_id"`
	ReasoningEffort string `json:"reasoning_effort"`
	PiVersion       string `json:"pi_version"`
	HarborVersion   string `json:"harbor_version"`
}

// EnvironmentSpec pins baseline sandbox, instructions, tools, and permissions.
type EnvironmentSpec struct {
	BaseImageDigest    string   `json:"base_image_digest"`
	InstructionsDigest string   `json:"instructions_digest"`
	Tools              []string `json:"tools"`
	Permissions        []string `json:"permissions"`
}

// DFSSnapshot pins the frozen DFS skill suite, CLI, and hooks.
type DFSSnapshot struct {
	SkillsVersion string `json:"skills_version"`
	SkillsDigest  string `json:"skills_digest"`
	CLIVersion    string `json:"cli_version"`
	CLIDigest     string `json:"cli_digest"`
	HooksDigest   string `json:"hooks_digest"`
}

// Budget pins time and standardized cost limits in fixed-precision nano-USD (1 USD = 1e9 nanoUSD).
type Budget struct {
	TimeoutSeconds int64 `json:"timeout_seconds"`
	MaxCostNanoUSD int64 `json:"max_cost_nano_usd"`
}

// PriceTable pins fixed-precision nano-USD prices per 1M tokens.
type PriceTable struct {
	Version                string `json:"version"`
	Currency               string `json:"currency"`
	InputPer1MNanoUSD      int64  `json:"input_per_1m_nano_usd"`
	OutputPer1MNanoUSD     int64  `json:"output_per_1m_nano_usd"`
	CacheReadPer1MNanoUSD  int64  `json:"cache_read_per_1m_nano_usd"`
	CacheWritePer1MNanoUSD int64  `json:"cache_write_per_1m_nano_usd"`
}

// VerifierSpec pins the independent verifier version and digest.
type VerifierSpec struct {
	Version string `json:"version"`
	Digest  string `json:"digest"`
}

// ApprovedContract records a pre-approved contract required for direct dfs-exec entry.
type ApprovedContract struct {
	Digest             string `json:"digest"`
	VisibleToAllGroups bool   `json:"visible_to_all_groups"`
}

// GroupOverride captures any attempted per-group customization (used to reject undeclared differences).
type GroupOverride struct {
	Model             *ModelSpec       `json:"model,omitempty"`
	Environment       *EnvironmentSpec `json:"environment,omitempty"`
	DFSEnabled        *bool            `json:"dfs_enabled,omitempty"`
	DFSSnapshot       *DFSSnapshot     `json:"dfs_snapshot,omitempty"`
	Budget            *Budget          `json:"budget,omitempty"`
	Verifier          *VerifierSpec    `json:"verifier,omitempty"`
	SkipInternalRules bool             `json:"skip_internal_rules,omitempty"`
	PromptExtra       string           `json:"prompt_extra,omitempty"`
}

// TaskSpec freezes a single evaluation task.
type TaskSpec struct {
	ID                 string            `json:"id"`
	Source             TaskSource        `json:"source"`
	Category           TaskCategory      `json:"category"`
	BaselineSHA        string            `json:"baseline_sha"`
	PromptDigest       string            `json:"prompt_digest"`
	ExistingTests      []string          `json:"existing_tests"`
	HiddenVerifierHash string            `json:"hidden_verifier_hash"`
	HardConstraints    []string          `json:"hard_constraints"`
	ReferenceFixDigest string            `json:"reference_fix_digest"`
	CEntry             string            `json:"c_entry"`
	ApprovedContract   *ApprovedContract `json:"approved_contract,omitempty"`
}

// Manifest is the single versioned experiment manifest input.
type Manifest struct {
	SchemaVersion  string                  `json:"schema_version"`
	Mode           Mode                    `json:"mode"`
	Seed           int64                   `json:"seed"`
	Repeats        int                     `json:"repeats"`
	Model          ModelSpec               `json:"model"`
	Environment    EnvironmentSpec         `json:"environment"`
	DFSSnapshot    DFSSnapshot             `json:"dfs_snapshot"`
	Budget         Budget                  `json:"budget"`
	PriceTable     PriceTable              `json:"price_table"`
	Verifier       VerifierSpec            `json:"verifier"`
	Tasks          []TaskSpec              `json:"tasks"`
	GroupOverrides map[Group]GroupOverride `json:"group_overrides,omitempty"`
}

// TrialSpec is the compiled, immutable specification for a single trial.
type TrialSpec struct {
	ExperimentDigest string          `json:"experiment_digest"`
	TaskDigest       string          `json:"task_digest"`
	TaskID           string          `json:"task_id"`
	Group            Group           `json:"group"`
	Repeat           int             `json:"repeat"`
	TrialKey         string          `json:"trial_key"`
	Seed             int64           `json:"seed"`
	GroupOrder       []Group         `json:"group_order"`
	OrderPosition    int             `json:"order_position"`
	SequenceIndex    int             `json:"sequence_index"`
	BaselineSHA      string          `json:"baseline_sha"`
	PromptDigest     string          `json:"prompt_digest"`
	Model            ModelSpec       `json:"model"`
	Environment      EnvironmentSpec `json:"environment"`
	DFSEnabled       bool            `json:"dfs_enabled"`
	DFSSnapshot      *DFSSnapshot    `json:"dfs_snapshot,omitempty"`
	EntrySkill       string          `json:"entry_skill,omitempty"`
	Budget           Budget          `json:"budget"`
	PriceTable       PriceTable      `json:"price_table"`
	Verifier         VerifierSpec    `json:"verifier"`
	HardConstraints  []string        `json:"hard_constraints"`
	ExistingTests    []string        `json:"existing_tests"`
}

// ParseManifest parses JSON bytes strictly into a Manifest.
func ParseManifest(data []byte) (Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Manifest{}, errors.New("parse manifest: trailing JSON tokens")
	}
	return m, nil
}

// Compile validates a Manifest and compiles deterministic TrialSpec items.
func Compile(m Manifest) ([]TrialSpec, error) {
	if err := validateManifest(m); err != nil {
		return nil, err
	}

	taskDigests := make([]string, len(m.Tasks))
	for i, t := range m.Tasks {
		d, err := sha256JSON(t)
		if err != nil {
			return nil, fmt.Errorf("hash task %q: %w", t.ID, err)
		}
		taskDigests[i] = d
	}

	expDigest, err := sha256JSON(struct {
		SchemaVersion string          `json:"schema_version"`
		Mode          Mode            `json:"mode"`
		Seed          int64           `json:"seed"`
		Repeats       int             `json:"repeats"`
		Model         ModelSpec       `json:"model"`
		Environment   EnvironmentSpec `json:"environment"`
		DFSSnapshot   DFSSnapshot     `json:"dfs_snapshot"`
		Budget        Budget          `json:"budget"`
		PriceTable    PriceTable      `json:"price_table"`
		Verifier      VerifierSpec    `json:"verifier"`
		TaskDigests   []string        `json:"task_digests"`
	}{
		SchemaVersion: m.SchemaVersion,
		Mode:          m.Mode,
		Seed:          m.Seed,
		Repeats:       m.Repeats,
		Model:         m.Model,
		Environment:   m.Environment,
		DFSSnapshot:   m.DFSSnapshot,
		Budget:        m.Budget,
		PriceTable:    m.PriceTable,
		Verifier:      m.Verifier,
		TaskDigests:   taskDigests,
	})
	if err != nil {
		return nil, fmt.Errorf("hash experiment: %w", err)
	}

	trials := make([]TrialSpec, 0, len(m.Tasks)*m.Repeats*3)
	seq := 0
	for repeat := 1; repeat <= m.Repeats; repeat++ {
		for idx, task := range m.Tasks {
			order := permuteGroups(m.Seed, task.ID, repeat)
			for pos, grp := range order {
				trialKey := sha256String(fmt.Sprintf("%s|%s|%s|%d", expDigest, taskDigests[idx], grp, repeat))
				spec := TrialSpec{
					ExperimentDigest: expDigest,
					TaskDigest:       taskDigests[idx],
					TaskID:           task.ID,
					Group:            grp,
					Repeat:           repeat,
					TrialKey:         trialKey,
					Seed:             m.Seed,
					GroupOrder:       append([]Group(nil), order...),
					OrderPosition:    pos,
					SequenceIndex:    seq,
					BaselineSHA:      task.BaselineSHA,
					PromptDigest:     task.PromptDigest,
					Model:            m.Model,
					Environment:      cloneEnv(m.Environment),
					Budget:           m.Budget,
					PriceTable:       m.PriceTable,
					Verifier:         m.Verifier,
					HardConstraints:  append([]string(nil), task.HardConstraints...),
					ExistingTests:    append([]string(nil), task.ExistingTests...),
				}
				if grp == GroupB || grp == GroupC {
					snap := m.DFSSnapshot
					spec.DFSEnabled = true
					spec.DFSSnapshot = &snap
				}
				if grp == GroupC {
					spec.EntrySkill = strings.TrimSpace(task.CEntry)
				}
				trials = append(trials, spec)
				seq++
			}
		}
	}
	return trials, nil
}

func validateManifest(m Manifest) error {
	if m.SchemaVersion != "v1" {
		return fmt.Errorf("unsupported schema_version %q", m.SchemaVersion)
	}
	if m.Mode != ModeSample && m.Mode != ModeFormal {
		return fmt.Errorf("invalid mode %q", m.Mode)
	}
	if m.Repeats < 1 {
		return fmt.Errorf("repeats must be >= 1, got %d", m.Repeats)
	}
	if err := validateModelAndEnv(m.Model, m.Environment, m.DFSSnapshot); err != nil {
		return err
	}
	if m.Budget.TimeoutSeconds <= 0 {
		return fmt.Errorf("budget timeout_seconds must be > 0, got %d", m.Budget.TimeoutSeconds)
	}
	if m.Budget.MaxCostNanoUSD <= 0 {
		return fmt.Errorf("budget max_cost_nano_usd must be > 0, got %d", m.Budget.MaxCostNanoUSD)
	}
	if err := validatePriceTable(m.PriceTable); err != nil {
		return err
	}
	if strings.TrimSpace(m.Verifier.Version) == "" || strings.TrimSpace(m.Verifier.Digest) == "" {
		return errors.New("verifier version and digest are required")
	}
	if err := validateGroupOverrides(m.GroupOverrides); err != nil {
		return err
	}
	return validateTasks(m.Mode, m.Tasks)
}

func validateModelAndEnv(model ModelSpec, env EnvironmentSpec, dfs DFSSnapshot) error {
	if model.Provider == "" || model.ModelID == "" || model.ReasoningEffort == "" || model.PiVersion == "" || model.HarborVersion == "" {
		return errors.New("model provider, model_id, reasoning_effort, pi_version, and harbor_version are required")
	}
	if env.BaseImageDigest == "" || env.InstructionsDigest == "" || len(env.Tools) == 0 || len(env.Permissions) == 0 {
		return errors.New("environment base_image_digest, instructions_digest, tools, and permissions are required")
	}
	if dfs.SkillsVersion == "" || dfs.SkillsDigest == "" || dfs.CLIVersion == "" || dfs.CLIDigest == "" || dfs.HooksDigest == "" {
		return errors.New("dfs_snapshot fields are required")
	}
	return nil
}

func validatePriceTable(pt PriceTable) error {
	if pt.Version == "" || pt.Currency != "USD" {
		return fmt.Errorf("price_table requires version and USD currency, got %q/%q", pt.Version, pt.Currency)
	}
	if pt.InputPer1MNanoUSD < 0 || pt.OutputPer1MNanoUSD < 0 || pt.CacheReadPer1MNanoUSD < 0 || pt.CacheWritePer1MNanoUSD < 0 {
		return errors.New("price_table rates must be >= 0")
	}
	return nil
}

func validateGroupOverrides(overrides map[Group]GroupOverride) error {
	for grp, ov := range overrides {
		if ov.SkipInternalRules {
			return fmt.Errorf("undeclared group difference: group %s cannot skip internal rules", grp)
		}
		if ov.Model != nil || ov.Environment != nil || ov.DFSEnabled != nil || ov.DFSSnapshot != nil || ov.Budget != nil || ov.Verifier != nil || ov.PromptExtra != "" {
			return fmt.Errorf("undeclared group difference for group %s", grp)
		}
	}
	return nil
}

func validateTasks(mode Mode, tasks []TaskSpec) error {
	if len(tasks) == 0 {
		return errors.New("tasks must not be empty")
	}
	seenIDs := make(map[string]bool, len(tasks))
	sourceCounts := map[TaskSource]int{}
	categoryCounts := map[TaskCategory]int{}

	for _, t := range tasks {
		if strings.TrimSpace(t.ID) == "" {
			return errors.New("task id must not be empty")
		}
		if seenIDs[t.ID] {
			return fmt.Errorf("duplicate task id %q", t.ID)
		}
		seenIDs[t.ID] = true

		if t.Source != SourceOwned && t.Source != SourceExternal {
			return fmt.Errorf("task %q has invalid source %q", t.ID, t.Source)
		}
		switch t.Category {
		case CategoryLocalFix, CategoryCrossFileFix, CategoryCompat, CategoryBoundary:
		default:
			return fmt.Errorf("task %q has invalid category %q", t.ID, t.Category)
		}
		if t.BaselineSHA == "" || t.PromptDigest == "" || t.HiddenVerifierHash == "" || t.ReferenceFixDigest == "" || len(t.ExistingTests) == 0 {
			return fmt.Errorf("task %q missing frozen baseline, prompt, verifier, reference fix, or existing tests", t.ID)
		}
		entry := strings.TrimSpace(t.CEntry)
		if entry == "" {
			return fmt.Errorf("task %q missing c_entry", t.ID)
		}
		if entry == "dfs-exec" {
			if t.ApprovedContract == nil || strings.TrimSpace(t.ApprovedContract.Digest) == "" || !t.ApprovedContract.VisibleToAllGroups {
				return fmt.Errorf("task %q forces dfs-exec without an approved contract visible to all groups", t.ID)
			}
		}
		sourceCounts[t.Source]++
		categoryCounts[t.Category]++
	}

	if mode == ModeFormal {
		if len(tasks) != 8 {
			return fmt.Errorf("formal mode requires exactly 8 tasks, got %d", len(tasks))
		}
		if sourceCounts[SourceOwned] != 4 || sourceCounts[SourceExternal] != 4 {
			return fmt.Errorf("formal mode requires 4 owned and 4 external tasks, got owned=%d external=%d", sourceCounts[SourceOwned], sourceCounts[SourceExternal])
		}
		for _, cat := range []TaskCategory{CategoryLocalFix, CategoryCrossFileFix, CategoryCompat, CategoryBoundary} {
			if categoryCounts[cat] != 2 {
				return fmt.Errorf("formal mode requires 2 tasks of category %s, got %d", cat, categoryCounts[cat])
			}
		}
	}
	return nil
}

func permuteGroups(seed int64, taskID string, repeat int) []Group {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%d", seed, taskID, repeat)))
	s1 := binary.BigEndian.Uint64(sum[0:8])
	s2 := binary.BigEndian.Uint64(sum[8:16])
	rng := rand.New(rand.NewPCG(s1, s2))
	order := []Group{GroupA, GroupB, GroupC}
	rng.Shuffle(len(order), func(i, j int) {
		order[i], order[j] = order[j], order[i]
	})
	return order
}

func cloneEnv(env EnvironmentSpec) EnvironmentSpec {
	return EnvironmentSpec{
		BaseImageDigest:    env.BaseImageDigest,
		InstructionsDigest: env.InstructionsDigest,
		Tools:              append([]string(nil), env.Tools...),
		Permissions:        append([]string(nil), env.Permissions...),
	}
}

func sha256JSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return sha256String(string(b)), nil
}

func sha256String(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}
