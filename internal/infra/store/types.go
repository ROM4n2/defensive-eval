package store

import "time"

// RunRecord captures top-level metadata and frozen configuration for an evaluation run.
type RunRecord struct {
	ID              string
	Name            string
	ConfigDigest    string
	ConfigYAML      []byte
	MaxTotalNanoUSD *int64
	Status          string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// TrialRecord captures the terminal outcome of one (task, variant, repeat) cell.
type TrialRecord struct {
	RunID                string
	TaskID               string
	Variant              string
	Repeat               int
	Status               string
	FailureReason        string
	DurationMS           int64
	CostNanoUSD          *int64
	CostUnknown          bool
	PatchDigest          string
	VerifierOutputDigest string
	EnvAuditJSON         string
	AgentContainer       string
	VerifierContainer    string
	FinishedAt           time.Time
	ContractVersion      int
	TaskDigest           string
	FunctionalStatus     string
	IntegrityStatus      string
	RegressionJSON       string
	VerdictDigest        string
}

// ChargeRow captures a single metered upstream LLM call belonging to a trial.
type ChargeRow struct {
	RunID            string
	TaskID           string
	Variant          string
	Repeat           int
	LocalRequestID   string
	Protocol         string
	UpstreamID       string
	RequestedModel   string
	ServedModel      string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostNanoUSD      *int64
	StatusCode       int
	DurationMS       int64
	Error            string
	CreatedAt        time.Time
}

// RescoreRecord captures an offline re-verification verdict without mutating original trials or charges.
type RescoreRecord struct {
	ID                   int64
	RunID                string
	TaskID               string
	Variant              string
	Repeat               int
	ScorerName           string
	Status               string
	FailureReason        string
	VerifierOutputDigest string
	DurationMS           int64
	CreatedAt            time.Time
	PatchDigest          string
	ContractVersion      int
	TaskDigest           string
	FunctionalStatus     string
	IntegrityStatus      string
	RegressionJSON       string
	VerdictDigest        string
}

// RunSnapshot contains the full persisted state for a single evaluation run.
type RunSnapshot struct {
	Run      RunRecord
	Trials   []TrialRecord
	Charges  []ChargeRow
	Rescores []RescoreRecord
}

// RunSummaryRow provides aggregate counts derived directly from deduplicated trial rows.
type RunSummaryRow struct {
	Run               RunRecord
	TotalTrials       int
	PassedTrials      int
	FailedTrials      int
	ErrorTrials       int
	MissingTrials     int
	TotalCostNanoUSD  int64
	UnknownCostTrials int
}
