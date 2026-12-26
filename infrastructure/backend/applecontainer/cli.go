package applecontainer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/teran/mcp-sandbox/domain/sandbox/exec"
	"github.com/teran/mcp-sandbox/domain/sandbox/role"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
)

// cliAPI implements containerAPI by building a `container` CLI argv array and
// driving it through the package-local `runner`. It is the Phase-1 CLI seam
// (SPEC §7.12):
//
//   - the command is always an argv ARRAY (S11) — never a shell string, never a
//     string-interpolated single command;
//   - env/secrets go via a 0600 `--env-file` on tmpfs (the envDir), never an
//     inline `--env` and never a secret VALUE in argv (S02);
//   - the `container machine` subcommand is never emitted.
//
// The seam is deliberately dumb: it only ever maps the spec/request onto the
// create/exec/stop/rm subcommands.
type cliAPI struct {
	runner runner
	envDir string
}

// envFileMode is the 0600 permission of the tmpfs env-file that carries
// env/secrets (S02): only the sandbox user may read it.
const envFileMode os.FileMode = 0o600

// keepAliveArgv is the keep-alive init process appended to `container create`
// so the created container, once `container start`ed, stays running and is
// addressable by `container exec`. It is the BSD-portable `sleep 2147483647`
// (SPEC §7.5/§7.12) — the Apple container runtime runs Linux containers, where
// the docker backend's GNU-ism `sleep infinity` does not apply; 2147483647
// seconds is ~68 years, so the sandbox lives for the whole session.
var keepAliveArgv = []string{"sleep", "2147483647"}

// newCLIAPI returns a cliAPI over the given runner, writing tmpfs env-files
// under envDir.
func newCLIAPI(r runner, envDir string) *cliAPI {
	return &cliAPI{runner: r, envDir: envDir}
}

// run drives one `container <sub> ...` invocation and waits for its result.
func (c *cliAPI) run(ctx context.Context, argv []string) (*Result, error) {
	proc, err := c.runner.Start(ctx, ProcessSpec{Argv: argv})
	if err != nil {
		return nil, err
	}

	return proc.Wait(ctx)
}

// writeEnvFile writes the given env map and secret refs as a 0600 KEY=VALUE
// file directly under c.envDir (tmpfs) and returns its path. It returns "",
// nil when there is nothing to write so no --env-file is emitted. Secret
// values live only on the tmpfs file — never in argv (S02).
func (c *cliAPI) writeEnvFile(env map[string]string, secrets []spec.SecretRef) (string, error) {
	if len(env) == 0 && len(secrets) == 0 {
		return "", nil
	}

	lines := make([]string, 0, len(env)+len(secrets))
	for _, k := range sortedKeys(env) {
		lines = append(lines, k+"="+env[k])
	}
	for _, s := range secrets {
		lines = append(lines, s.Name+"="+s.Value)
	}

	path := filepath.Join(c.envDir, "envfile")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), envFileMode); err != nil {
		return "", fmt.Errorf("applecontainer: write env-file: %w", err)
	}

	return path, nil
}

// sortedKeys returns the keys of env sorted for determinism.
func sortedKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}

// ---------------------------------------------------------------------------
// containerAPI
// ---------------------------------------------------------------------------

// Create builds `container create --image <image> [--env-file <tmpfs>] [--mount
// <source>:<target> ...] sleep 2147483647`, reads the container id from stdout,
// then runs `container start <id>` so the created container is left RUNNING and
// addressable by the returned id for subsequent `container exec` / `container
// stop` / `container rm`.
//
// The explicit `start` step is required by the CLI semantics: `container create`
// alone leaves the container STOPPED (SPEC §7.12), and `container exec <id>`
// reports the container as "not found" unless it is running. The BSD-portable
// keep-alive (`sleep 2147483647`) is the container's init process so that once
// started it does not immediately exit and drop back to stopped.
func (c *cliAPI) Create(ctx context.Context, s spec.SandboxSpec) (string, error) {
	argv := []string{resolveContainerBin(), "create", "--image", s.Image}

	envFile, err := c.writeEnvFile(s.Env, s.Secrets)
	if err != nil {
		return "", fmt.Errorf("applecontainer: create: %w", err)
	}
	if envFile != "" {
		argv = append(argv, "--env-file", envFile)
	}
	for _, m := range s.Mounts {
		argv = append(argv, "--mount", m.Source+":"+m.Target)
	}
	// Keep-alive init process (trailing argv array, S11) so the container stays
	// running after `start` and is addressable by `container exec`.
	argv = append(argv, keepAliveArgv...)

	res, err := c.run(ctx, argv)
	if err != nil {
		return "", fmt.Errorf("applecontainer: create: %w", err)
	}

	id := strings.TrimSpace(string(res.Stdout))

	// `container create` leaves the container stopped; boot it (detached) so the
	// returned id is a running container that Exec/Destroy can address.
	if _, err := c.run(ctx, []string{resolveContainerBin(), "start", id}); err != nil {
		return "", fmt.Errorf("applecontainer: create: start: %w", err)
	}

	return id, nil
}

// Destroy builds `container stop <id>` then `container rm <id>`. The id is
// slug-stripped (a bare id passes through unchanged).
func (c *cliAPI) Destroy(ctx context.Context, id string) error {
	target := stripSlug(id)
	for _, sub := range []string{"stop", "rm"} {
		if _, err := c.run(ctx, []string{resolveContainerBin(), sub, target}); err != nil {
			return fmt.Errorf("applecontainer: destroy %s: %w", sub, err)
		}
	}

	return nil
}

// Exec builds `container exec <id> [--env-file <tmpfs>] <req.Argv...>`, appending
// req.Argv verbatim as an array (S11) and mapping the child's result onto
// exec.Result.
func (c *cliAPI) Exec(ctx context.Context, id string, req exec.Request) (*exec.Result, error) {
	argv := []string{resolveContainerBin(), "exec", stripSlug(id)}

	envFile, err := c.writeEnvFile(req.Env, nil)
	if err != nil {
		return nil, fmt.Errorf("applecontainer: exec: %w", err)
	}
	if envFile != "" {
		argv = append(argv, "--env-file", envFile)
	}
	argv = append(argv, req.Argv...)

	res, err := c.run(ctx, argv)
	if err != nil {
		return nil, fmt.Errorf("applecontainer: exec: %w", err)
	}

	return &exec.Result{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
	}, nil
}

// Info returns ErrCapabilityNotSupported — the CLI seam has no inspect surface
// (never a stub).
func (c *cliAPI) Info(_ context.Context, _ string) (any, error) {
	return nil, role.ErrCapabilityNotSupported
}

// Stats returns ErrCapabilityNotSupported — same rationale as Info.
func (c *cliAPI) Stats(_ context.Context, _ string) (any, error) {
	return nil, role.ErrCapabilityNotSupported
}
