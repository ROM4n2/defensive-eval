// Package store provides a SQLite WAL ledger and SHA-256 content-addressed
// blob archive with cross-platform exclusive writer locking.
package store

import "errors"

var (
	// ErrOwned is returned when another process already holds the store writer lock.
	ErrOwned = errors.New("store already owned by another writer")
	// ErrNotFound is returned when a requested run or blob does not exist.
	ErrNotFound = errors.New("not found")
	// ErrBlobCorrupt is returned when a blob fails digest or length verification.
	ErrBlobCorrupt = errors.New("blob failed integrity check")
	// ErrInvalidDigest is returned when a blob digest is not 64 lowercase hex characters.
	ErrInvalidDigest = errors.New("invalid sha256 digest")
)

var ErrReadOnly = errors.New("store is read-only")
