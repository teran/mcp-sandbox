//go:build !darwin

package applecontainer

import (
	"context"

	"github.com/teran/mcp-sandbox/domain/sandbox/role"
)

// unavailableRunner is the non-darwin stand-in for the real os/exec runner. The
// applecontainer backend is macOS/arm64-only; on any other GOOS the factory's
// Available() returns false, so this runner is never selected or used. It
// exists only so the package compiles (and its tests run) on non-darwin
// platforms.
type unavailableRunner struct{}

// Start never succeeds: there is no /usr/local/bin/container outside macOS. It
// returns ErrCapabilityNotSupported rather than a silent no-op.
func (unavailableRunner) Start(_ context.Context, _ ProcessSpec) (Process, error) {
	return nil, role.ErrCapabilityNotSupported
}

// newRunner returns the platform runner: on non-darwin hosts this is the
// unavailable stand-in (the backend is never selected there).
func newRunner() runner { return unavailableRunner{} }
