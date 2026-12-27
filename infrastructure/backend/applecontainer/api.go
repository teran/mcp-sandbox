package applecontainer

import (
	"context"

	"github.com/teran/mcp-sandbox/domain/sandbox/exec"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
)

// containerAPI is the boundary between the applecontainer backend and the
// container runtime (SPEC §7.12): in production the CLI seam (cliAPI) drives
// the /usr/local/bin/container binary; tests substitute fakeContainerAPI. It
// mirrors the docker backend's dockerAPI seam so the portable backend logic is
// fully testable without a live Apple Container runtime.
type containerAPI interface {
	Create(ctx context.Context, s spec.SandboxSpec) (string, error)
	Destroy(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, req exec.Request) (*exec.Result, error)
	Info(ctx context.Context, id string) (any, error)
	Stats(ctx context.Context, id string) (any, error)
}
