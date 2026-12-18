// Package meter provides standalone 4-protocol LLM metering, layered pricing,
// per-attempt token isolation, and local hard budget enforcement.
package meter

import "errors"

var (
	// ErrPriceMissing is returned when a paid model has no rate in any price source.
	ErrPriceMissing = errors.New("price missing for model")
	// ErrBudgetExceeded is returned when local spend reaches or exceeds the configured cap.
	ErrBudgetExceeded = errors.New("trial hard budget limit reached")
	// ErrInvalidConfig is returned when proxy or upstream configuration is malformed.
	ErrInvalidConfig = errors.New("invalid meter configuration")
	// ErrUpstreamFailed is returned when an upstream request cannot be completed.
	ErrUpstreamFailed = errors.New("upstream gateway request failed")
)
