package applecontainer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	// bin is the resolved `container` CLI path used as argv[0] for every
	// invocation. It is fixed at construction: either the operator-configured
	// APPLE_CONTAINER_CLI override (SPEC §7.15) or the auto-detected candidate
	// path (see the factory in backend.go).
	bin string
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
// under envDir and invoking the `container` CLI at bin (argv[0]).
func newCLIAPI(r runner, envDir string, bin string) *cliAPI {
	return &cliAPI{runner: r, envDir: envDir, bin: bin}
}

// run drives one `container <sub> ...` invocation and waits for its result.
func (c *cliAPI) run(ctx context.Context, argv []string) (*Result, error) {
	proc, err := c.runner.Start(ctx, ProcessSpec{Argv: argv})
	if err != nil {
		return nil, err
	}

	return proc.Wait(ctx)
}

// runOk drives one `container <sub> ...` invocation and returns its Result only
// when the CLI exits 0. The runner's Wait surfaces a non-zero exit as a
// `Result{ExitCode: <n>, Stderr: <real error>}` with err == nil (the CLI child
// failed, e.g. `container create` returning rc=1 on a missing path), so a
// non-zero ExitCode is treated as an error carrying the CLI's trimmed stderr —
// never silently swallowed and mistaken for success. operation names the
// operation for the error message. It is used by the CLI operations that MUST
// succeed (Create/Destroy); Exec deliberately does NOT use it, because
// `container exec` propagates the inner command's exit code and that must be
// surfaced as an exec.Result, not an error (parity with the docker backend).
func (c *cliAPI) runOk(ctx context.Context, argv []string, operation string) (*Result, error) {
	res, err := c.run(ctx, argv)
	if err != nil {
		return nil, fmt.Errorf("applecontainer: %s: %w", operation, err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("applecontainer: %s: %s", operation, strings.TrimSpace(string(res.Stderr)))
	}

	return res, nil
}

// writeEnvFile writes the given env map and secret refs as a 0600 KEY=VALUE
// file directly under c.envDir (tmpfs) and returns its path. It returns "",
// nil when there is nothing to write so no --env-file is emitted. Secret
// values live only on the tmpfs file — never in argv (S02).
//
// unique is a per-sandbox-session component (the client session id on Create,
// the container id on Exec) folded into the file name so concurrent sessions
// never share an env-file path (X05): the previous fixed "envfile" name let
// concurrent sandboxes overwrite each other's file, exposing one session's
// secrets to another. The component is sanitized before it becomes a filename
// so a hostile id cannot redirect the write (S02).
func (c *cliAPI) writeEnvFile(env map[string]string, secrets []spec.SecretRef, unique string) (string, error) {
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

	path := filepath.Join(c.envDir, "envfile-"+sanitizeEnvFileComponent(unique))
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), envFileMode); err != nil {
		return "", fmt.Errorf("applecontainer: write env-file: %w", err)
	}

	return path, nil
}

// sanitizeEnvFileComponent reduces a session/container id to a safe single
// filename component: alphanumerics plus '-', '_' and '.' are kept, and
// anything else (including '/', path separators and "..") becomes '_'. This
// keeps the per-session env-file name inside c.envDir and free of traversal,
// so a hostile id cannot redirect the tmpfs write (S02/X05).
func sanitizeEnvFileComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}

	return b.String()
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

// mountFlag renders a Mount as the `container create --mount` value. The Apple
// `container` CLI expects the key=value form (type=<>,source=<>,target=<>,
// readonly) — not the docker `source:target` shorthand. Only bind mounts are
// emitted; ReadOnly appends the `readonly` keyword (rw otherwise).
func mountFlag(m spec.Mount) string {
	flag := "type=bind,source=" + m.Source + ",target=" + m.Target
	if m.ReadOnly {
		flag += ",readonly"
	}

	return flag
}

// cpusFlagValue renders Isolation.NanoCPUs (nanoseconds of CPU quota) as the
// `container create --cpus` value in whole/fractional cores (e.g. 1e9 -> "1",
// 500_000_000 -> "0.5"). It mirrors the docker cgroup mapping (SPEC §7.11).
func cpusFlagValue(nano int64) string {
	return strconv.FormatFloat(float64(nano)/float64(nanoCPUsPerCore), 'f', -1, 64)
}

// memoryFlagValue renders Isolation.Memory (bytes) as the `container create
// --memory` value using the CLI's K/M/G/T/P suffix (e.g. 536870912 -> "512M"),
// mirroring how docker maps the cgroup memory byte count. It picks the largest
// unit that divides the byte count cleanly, falling back to raw bytes below 1K.
func memoryFlagValue(mem int64) string {
	units := []struct {
		bytes  int64
		suffix string
	}{
		{1 << 50, "P"},
		{1 << 40, "T"},
		{1 << 30, "G"},
		{1 << 20, "M"},
		{1 << 10, "K"},
	}
	for _, u := range units {
		if mem >= u.bytes && mem%u.bytes == 0 {
			return strconv.FormatInt(mem/u.bytes, 10) + u.suffix
		}
	}

	return strconv.FormatInt(mem, 10)
}

// hasCapDropAll reports whether iso.CapDrop drops every capability (spec.Validate
// enforces this server-side); used to decide whether to emit `--cap-drop ALL`.
func hasCapDropAll(caps []string) bool {
	for _, c := range caps {
		if strings.EqualFold(c, "ALL") {
			return true
		}
	}

	return false
}

// tmpfsWorkdirPath is the writable tmpfs mount emitted when
// Isolation.TmpfsWorkdir is set. With a read-only rootfs the sandbox needs a
// writable location to compile/run (the AGENTS.md platform note); /tmp is the
// conventional writable tmpfs, matching the docker backend's tmpfsTmpDir.
const tmpfsWorkdirPath = "/tmp"

// createFlags appends the resource/user/management `container create` options
// that the profile/spec actually provides a value for. It mirrors how the docker
// backend maps the immutable Isolation and the profile-owned fields onto the
// runtime, emitting only flags whose values are set/non-default. The forced
// hardening flags that ARE expressible via the CLI (--read-only, --cap-drop ALL,
// --rm, non-root --uid/--gid, --tmpfs, --cpus, --memory) are emitted here and
// therefore claimed applied; the one hardening knob with no CLI option
// (no-new-privileges) stays in the spec's REDUCED-POSTURE marker (driver.go).
func createFlags(s spec.SandboxSpec, argv []string) ([]string, error) {
	iso := s.Isolation

	if iso.NanoCPUs > 0 {
		argv = append(argv, "--cpus", cpusFlagValue(iso.NanoCPUs))
	}
	if iso.Memory > 0 {
		argv = append(argv, "--memory", memoryFlagValue(iso.Memory))
	}
	if iso.User.UID != 0 {
		argv = append(argv, "--uid", strconv.FormatUint(uint64(iso.User.UID), 10))
	}
	if iso.User.GID != 0 {
		argv = append(argv, "--gid", strconv.FormatUint(uint64(iso.User.GID), 10))
	}
	if iso.ReadOnlyRootfs {
		argv = append(argv, "--read-only")
	}
	if hasCapDropAll(iso.CapDrop) {
		argv = append(argv, "--cap-drop", "ALL")
	}
	if iso.TmpfsWorkdir {
		argv = append(argv, "--tmpfs", tmpfsWorkdirPath)
	}
	if iso.AutoRemove {
		argv = append(argv, "--rm")
	}
	if s.WorkingDir != "" {
		argv = append(argv, "--workdir", s.WorkingDir)
	}
	value, emit, err := networkFlag(iso.NetworkMode)
	if err != nil {
		return nil, err
	}
	if emit {
		argv = append(argv, "--network", value)
	}

	return argv, nil
}

// networkFlag maps a spec.NetworkMode onto the Apple `container` CLI's network
// handling. The Apple container runtime (v1.8.0) has NO built-in network named
// "bridge", so docker-style network modes do not map 1:1 — emitting
// `--network bridge` fails create with "network bridge not found". Instead:
//
//   - NetworkNone (and the empty mode — the design defaults the network to none
//     for isolation) → emit `--network none`;
//   - NetworkBridge → emit NO --network flag: the container uses the runtime's
//     default dedicated-IP network (e.g. 192.168.64.5/24), the bridge equivalent
//     on Apple container;
//   - any other mode (e.g. NetworkHost, which a VM has no host-network namespace
//     for) → error, so we NEVER emit an invalid --network that fails create.
//
// It returns the flag value to emit, whether a --network flag should be emitted
// at all, and an error for modes the runtime cannot honour.
func networkFlag(mode spec.NetworkMode) (value string, emit bool, err error) {
	switch mode {
	case spec.NetworkNone, "":
		return "none", true, nil
	case spec.NetworkBridge:
		return "", false, nil
	default:
		return "", false, fmt.Errorf("applecontainer: unsupported network mode %q on applecontainer", mode)
	}
}

// ---------------------------------------------------------------------------
// containerAPI
// ---------------------------------------------------------------------------

// Create builds `container create [--env-file <tmpfs>] [--mount
// type=bind,source=<s>,target=<t>[,readonly] ...] [--cpus] [--memory]
// [--uid] [--gid] [--read-only] [--cap-drop ALL] [--tmpfs /tmp] [--rm]
// [--workdir] [--network] <image> sleep 2147483647`, reads the container id from
// stdout, then runs `container start <id>` so the created container is left
// RUNNING and addressable by the returned id for subsequent `container exec` /
// `container stop` / `container rm`.
//
// The image is a POSITIONAL argument (`container create <image> ...`) — the
// Apple `container` CLI has no `--image` option; passing `--image` fails with
// rc=64 ("Unknown option '--image'") and leaves no container behind. The
// explicit `start` step is required by the CLI semantics: `container create`
// alone leaves the container STOPPED (SPEC §7.12), and `container exec <id>`
// reports the container as "not found" unless it is running. The BSD-portable
// keep-alive (`sleep 2147483647`) is the container's init process so that once
// started it does not immediately exit and drop back to stopped. It is passed
// as TRAILING ARGS (the container's command/arguments), which is the right
// keep-alive for the node/linux base image (no ENTRYPOINT that overrides it);
// if a future image carried a conflicting ENTRYPOINT the alternative would be
// `--entrypoint /bin/sh ... -c 'sleep infinity'`.
func (c *cliAPI) Create(ctx context.Context, s spec.SandboxSpec) (string, error) {
	argv := []string{c.bin, "create"}

	envFile, err := c.writeEnvFile(s.Env, s.Secrets, s.ClientSessionID)
	if err != nil {
		return "", fmt.Errorf("applecontainer: create: %w", err)
	}
	if envFile != "" {
		argv = append(argv, "--env-file", envFile)
	}
	for _, m := range s.Mounts {
		argv = append(argv, "--mount", mountFlag(m))
	}
	// Resource/user/management options (only those with a set/non-default value),
	// emitted BEFORE the positional image.
	argv, err = createFlags(s, argv)
	if err != nil {
		return "", fmt.Errorf("applecontainer: create: %w", err)
	}
	// The image is positional (no --image); the keep-alive init process is the
	// trailing argv array (S11), so `container start <id>` leaves a running,
	// addressable container.
	argv = append(argv, s.Image)
	// Keep-alive init process (trailing argv array, S11) so the container stays
	// running after `start` and is addressable by `container exec`.
	argv = append(argv, keepAliveArgv...)

	res, err := c.runOk(ctx, argv, "create")
	if err != nil {
		return "", err
	}

	id := strings.TrimSpace(string(res.Stdout))

	// `container create` leaves the container stopped; boot it (detached) so the
	// returned id is a running container that Exec/Destroy can address.
	if _, err := c.runOk(ctx, []string{c.bin, "start", id}, "create: start"); err != nil {
		return "", err
	}

	return id, nil
}

// Destroy removes the container idempotently. It issues a single
// `container rm --force <id>` (the `delete` alias) — `--force` stops a running
// container and removes it in one step, per the CLI reference — so a running
// container is torn down in a single invocation. The one-step force-remove is
// required, not cosmetic: Create passes the immutable Isolation's `--rm`
// (AutoRemove), so a created container is AUTO-REMOVED the instant
// `container stop <id>` succeeds; a two-step stop-then-rm would find nothing
// at the rm step and (after the error-propagation fix) fail, orphaning the
// session. A "not found" failure is therefore treated as SUCCESS (X02
// idempotency): the container is already gone (e.g. auto-removed by `--rm`, or
// never created). Any genuine non-not-found failure still surfaces. The id is
// slug-stripped (a bare id passes through unchanged).
func (c *cliAPI) Destroy(ctx context.Context, id string) error {
	target := stripSlug(id)
	argv := []string{c.bin, "rm", "--force", target}

	res, err := c.run(ctx, argv)
	if err != nil {
		return fmt.Errorf("applecontainer: destroy: %w", err)
	}
	if res.ExitCode != 0 {
		stderr := strings.TrimSpace(string(res.Stderr))
		if isNotFound(stderr) {
			// The container is already gone (auto-removed by `--rm`, or never
			// created) — idempotent success (X02), not an error.
			return nil
		}

		return fmt.Errorf("applecontainer: destroy: %s", stderr)
	}

	return nil
}

// isNotFound reports whether the CLI's stderr indicates the target container
// does not exist — the runtime's notFound error, e.g. `Error: notFound:
// "container with ID ... not found"`. Destroy maps this onto idempotent
// success (X02): the container is already gone, so there is nothing to remove.
func isNotFound(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "not found")
}

// Exec builds `container exec [--env-file <tmpfs>] <id> <req.Argv...>`, appending
// req.Argv verbatim as an array (S11) and mapping the child's result onto
// exec.Result. The `--env-file` option must PRECEDE the positional container id
// (the CLI's flag parser stops at the first non-flag argument), so the exec
// argv is `exec [--env-file <f>] <id> <argv...>`.
func (c *cliAPI) Exec(ctx context.Context, id string, req exec.Request) (*exec.Result, error) {
	argv := []string{c.bin, "exec"}

	envFile, err := c.writeEnvFile(req.Env, nil, stripSlug(id))
	if err != nil {
		return nil, fmt.Errorf("applecontainer: exec: %w", err)
	}
	if envFile != "" {
		argv = append(argv, "--env-file", envFile)
	}
	argv = append(argv, stripSlug(id))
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
