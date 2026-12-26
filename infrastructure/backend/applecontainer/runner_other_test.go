//go:build !darwin

package applecontainer

// Tests for the non-darwin runner stand-in (runner_other.go). This file is
// build-tagged !darwin because unavailableRunner only exists there; on darwin
// the real os/exec runner is compiled instead. These cover the runner boundary
// on Linux so the package meets the coverage gate.

import (
	"context"
	"errors"
	"testing"

	"github.com/teran/mcp-sandbox/domain/sandbox/role"
)

// containerBinaryPath is the default /usr/local/bin/container binary path the
// applecontainer backend drives (SPEC §7.12), matching containerBinDefault /
// containerBinaryPaths[0]. It is used as an arbitrary argv[0] by the
// non-darwin runner test; cli_test asserts the real resolved path via
// resolveContainerBin().
const containerBinaryPath = "/usr/local/bin/container"

func TestNewRunner_Other(t *testing.T) {
	r := newRunner()
	if r == nil {
		t.Fatal("newRunner() = nil")
	}
}

func TestUnavailableRunner_Start(t *testing.T) {
	r := unavailableRunner{}
	_, err := r.Start(context.Background(), ProcessSpec{Argv: []string{containerBinaryPath}})
	if !errors.Is(err, role.ErrCapabilityNotSupported) {
		t.Fatalf("Start err = %v, want ErrCapabilityNotSupported", err)
	}
}
