package applecontainer

// This file provides the fakeContainerAPI in-memory double for the package-local
// `containerAPI` interface (SPEC §7.12). It is the test-only stand-in for the
// real `container` CLI / future XPC seam that the applecontainer backend drives.
// All backend logic is exercised against this fake, so the tests are fully
// portable and run in CI on any GOOS — they never touch /usr/local/bin/container
// or a live Apple Container runtime (AGENTS.md security-first).
//
// The fake records every call (create specs/ids, destroyed ids, exec ids/reqs)
// and lets tests preconfigure canned errors and canned results, so the
// delegation and fail-closed paths are deterministic.

import (
	"context"

	"github.com/teran/mcp-sandbox/domain/sandbox/exec"
	"github.com/teran/mcp-sandbox/domain/sandbox/role"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
)

// fakeContainerAPI implements containerAPI in memory, recording calls so tests
// can assert on them.
type fakeContainerAPI struct {
	createCalls  int
	createSpecs  []spec.SandboxSpec
	destroyedIDs []string
	execIDs      []string
	execReqs     []exec.Request

	createErr  error
	destroyErr error
	execErr    error

	createID   string
	execResult *exec.Result
}

// newFakeContainerAPI returns an initialized fake with a canned create id and a
// clean exec result.
func newFakeContainerAPI() *fakeContainerAPI {
	return &fakeContainerAPI{
		createID:   "cont-abc123",
		execResult: &exec.Result{ExitCode: 0},
	}
}

func (f *fakeContainerAPI) Create(_ context.Context, s spec.SandboxSpec) (string, error) {
	f.createCalls++
	f.createSpecs = append(f.createSpecs, s)
	if f.createErr != nil {
		return "", f.createErr
	}

	return f.createID, nil
}

func (f *fakeContainerAPI) Destroy(_ context.Context, id string) error {
	f.destroyedIDs = append(f.destroyedIDs, id)

	return f.destroyErr
}

func (f *fakeContainerAPI) Exec(_ context.Context, id string, req exec.Request) (*exec.Result, error) {
	f.execIDs = append(f.execIDs, id)
	f.execReqs = append(f.execReqs, req)
	if f.execErr != nil {
		return nil, f.execErr
	}

	return f.execResult, nil
}

func (f *fakeContainerAPI) Info(context.Context, string) (any, error) {
	return nil, role.ErrCapabilityNotSupported
}

func (f *fakeContainerAPI) Stats(context.Context, string) (any, error) {
	return nil, role.ErrCapabilityNotSupported
}

// compile-time check that the fake satisfies the boundary interface.
var _ containerAPI = (*fakeContainerAPI)(nil)
