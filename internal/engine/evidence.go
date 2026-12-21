package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dfs-eval/internal/infra/store"
)

var errEvidence = errors.New("invalid trial evidence")

// The frozen adapter emits one flat JSON object. Unmarshal alone would
// silently accept duplicate keys (including a second, conflicting status).
func stopStatus(raw string) string {
	if !json.Valid([]byte(raw)) {
		return ""
	}
	d := json.NewDecoder(strings.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	fields := map[string]string{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || (name != "status" && name != "reason") {
			return ""
		}
		if _, exists := fields[name]; exists {
			return ""
		}
		value, err := d.Token()
		text, ok := value.(string)
		if err != nil || !ok {
			return ""
		}
		fields[name] = text
	}
	return fields["status"]
}

// Keep failure reasons bounded and never persist arbitrary agent stderr.
func evidenceFailure(tr *store.TrialRecord, cause error) error {
	if !interrupted(tr.Status) {
		tr.Status = StatusInfraError
	}
	tr.FailureReason = errEvidence.Error() + ": " + cause.Error()
	return fmt.Errorf("%w: %w", errEvidence, cause)
}

// A Stop pass only permits scoring; it never substitutes for independent tests.
func applyPiStop(tr *store.TrialRecord, stderr string) error {
	const prefix = "[DFS-PI] "
	var status string
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.HasPrefix(line, "[DFS-PI]") {
			continue
		}
		raw, ok := strings.CutPrefix(line, prefix)
		parsed := stopStatus(raw)
		if !ok || status != "" || parsed == "" {
			return evidenceFailure(tr, errors.New("ambiguous Pi Stop verdict"))
		}
		status = parsed
	}
	switch status {
	case "pass":
		return nil
	case "blocked":
		tr.Status = StatusGateBlocked
		tr.FailureReason = "GATE_BLOCKED: Pi Stop blocked delivery"
		return nil
	default:
		return evidenceFailure(tr, errors.New("missing or unavailable Pi Stop verdict"))
	}
}
