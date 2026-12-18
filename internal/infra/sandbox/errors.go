// Package sandbox provides a direct 2-hop Docker CLI container runner and
// deterministic, symlink-safe unified patch extraction/application.
package sandbox

import "errors"

var (
	// ErrInvalidSpec indicates a permanent container specification or mount error.
	ErrInvalidSpec = errors.New("invalid container specification")
	// ErrTimeout indicates container execution exceeded its configured deadline.
	ErrTimeout = errors.New("container execution timed out")
	// ErrImageDrift indicates an image digest changed relative to its frozen value.
	ErrImageDrift = errors.New("container image digest drift")
	// ErrCleanupFailed indicates a container could not be force-removed or still remains.
	ErrCleanupFailed = errors.New("container cleanup failed")
	// ErrSymlinkEscape indicates a symlink was encountered inside a frozen/diffed tree.
	ErrSymlinkEscape = errors.New("symlink not allowed in sandbox workspace")
	// ErrPatchFailed indicates a patch is malformed, unsafe, or does not apply cleanly.
	ErrPatchFailed = errors.New("patch operation failed")
)
