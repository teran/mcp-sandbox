package applecontainer

// Tests for the Phase-1 CLI seam (cli.go): cliAPI implements the containerAPI
// interface by building a `container` CLI argv array and driving it through the
// package-local `runner` (in production, realRunner over os/exec). These tests
// drive cliAPI against an in-memory fakeRunner that records every Start's argv,
// so they assert the exact argv contract:
//
//   - S11: the command is always an argv ARRAY (no shell string, no
//     string-interpolated single command);
//   - S02: inline `--env` is NEVER emitted — secrets/env go via a 0600
//     `--env-file` on tmpfs, and no secret VALUE ever appears in argv;
//   - the CLI never drives the `container machine` subcommand.
//
// No test touches /usr/local/bin/container or a real Apple Container runtime.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/teran/mcp-sandbox/domain/sandbox/exec"
	"github.com/teran/mcp-sandbox/domain/sandbox/role"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
)

// ---------------------------------------------------------------------------
// fake runner (records argv only)
// ---------------------------------------------------------------------------

type fakeCLIProcess struct {
	result *Result
	err    error
}

func (p *fakeCLIProcess) PGID() int                             { return 123 }
func (p *fakeCLIProcess) Wait(context.Context) (*Result, error) { return p.result, p.err }
func (p *fakeCLIProcess) KillGroup(syscall.Signal) error        { return nil }

type fakeCLIRunner struct {
	starts []ProcessSpec
	result *Result
	err    error

	// results, when non-empty, is consumed per Start (falling back to the last
	// element once exhausted) so a test can drive stop/rm with distinct results.
	results []*Result

	// failOnStart, when > 0, makes the n-th Start return err (default 0 = never).
	// It lets a test fail the `container start` invocation (the 2nd Start of a
	// Create) after the create succeeded.
	failOnStart int
}

func newFakeCLIRunner() *fakeCLIRunner {
	return &fakeCLIRunner{result: &Result{ExitCode: 0, Stdout: []byte("cont-xyz\n")}}
}

func (f *fakeCLIRunner) Start(_ context.Context, ps ProcessSpec) (Process, error) {
	if f.failOnStart > 0 {
		if len(f.starts)+1 == f.failOnStart {
			return nil, f.err
		}
	} else if f.err != nil {
		return nil, f.err
	}
	f.starts = append(f.starts, ps)

	res := f.result
	if len(f.results) > 0 {
		idx := len(f.starts) - 1
		if idx >= len(f.results) {
			idx = len(f.results) - 1
		}
		res = f.results[idx]
	}

	return &fakeCLIProcess{result: res}, nil
}

func (f *fakeCLIRunner) recordedArgvs() [][]string {
	out := make([][]string, 0, len(f.starts))
	for _, s := range f.starts {
		out = append(out, s.Argv)
	}

	return out
}

// newCLIUnderTest builds a cliAPI over the fake runner with a per-test temp
// dir as the tmpfs env-file root, driving the auto-detected `container` bin so
// the existing argv[0]==resolveContainerBin() assertions hold.
func newCLIUnderTest(t *testing.T, r *fakeCLIRunner) *cliAPI {
	t.Helper()

	return newCLIAPI(r, t.TempDir(), resolveContainerBin())
}

// TestCLI_ContainerBinOverride pins that the cliAPI invokes the configured
// `container` binary as argv[0] when an override is provided (SPEC §7.15): the
// operator-supplied APPLE_CONTAINER_CLI path is used verbatim, replacing
// auto-detection. A mutation that ignores the injected bin (falling back to
// resolveContainerBin) fails here.
func TestCLI_ContainerBinOverride(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIAPI(r, t.TempDir(), "/custom/bin/container")

	if _, err := c.Create(context.Background(), baseApplecontainerSpec()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := r.starts[0].Argv[0]; got != "/custom/bin/container" {
		t.Fatalf("create argv[0] = %q, want override /custom/bin/container", got)
	}

	// The override applies to every subcommand (exec/rm/start), not just create.
	if _, err := c.Exec(context.Background(), "raw456", exec.Request{Argv: []string{"ls"}}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if err := c.Destroy(context.Background(), "raw456"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	for _, argv := range r.recordedArgvs() {
		if argv[0] != "/custom/bin/container" {
			t.Fatalf("argv[0] = %q, want override /custom/bin/container", argv[0])
		}
	}
}

// ---------------------------------------------------------------------------
// argv helpers
// ---------------------------------------------------------------------------

// containsToken reports whether argv contains the exact token tok.
func containsToken(argv []string, tok string) bool {
	return slices.Contains(argv, tok)
}

// containsPrefix reports whether any argv element has the given prefix.
func containsPrefix(argv []string, prefix string) bool {
	for _, a := range argv {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}

	return false
}

// envFileFromArgv returns the element immediately after a "--env-file" token in
// argv, or "" when absent.
func envFileFromArgv(argv []string) string {
	for i, a := range argv {
		if a == "--env-file" && i+1 < len(argv) {
			return argv[i+1]
		}
	}

	return ""
}

// anyArgvContainsMachine reports whether any recorded argv drives the
// `container machine` subcommand.
func anyArgvContainsMachine(argvs [][]string) bool {
	return slices.ContainsFunc(argvs, func(argv []string) bool {
		return slices.Contains(argv, "machine")
	})
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

func TestCLI_Create_BuildsArgvArray(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)
	s := baseApplecontainerSpec()
	s.Mounts = []spec.Mount{{Source: "/data", Target: "/data", ReadOnly: true}}

	id, err := c.Create(context.Background(), s)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if id != "cont-xyz" {
		t.Fatalf("Create id = %q, want cont-xyz (from runner stdout, trimmed)", id)
	}
	// Create emits two invocations: `create ...` then `start <id>`.
	if r.starts == nil || len(r.starts) != 2 {
		t.Fatalf("runner starts = %d, want 2 (create then start)", len(r.starts))
	}
	argv := r.starts[0].Argv
	if len(argv) < 2 || argv[0] != resolveContainerBin() || argv[1] != "create" {
		t.Fatalf("argv = %q, want [<container binary> create ...]", argv)
	}
	// The image is POSITIONAL (`container create <image> ...`) — there is NO
	// `--image` option on the Apple container CLI. A `--image` flag fails with
	// rc=64 and leaves no container behind.
	if containsToken(argv, "--image") {
		t.Fatalf("argv = %q, must not contain a --image flag (image is positional)", argv)
	}
	if !containsToken(argv, s.Image) {
		t.Fatalf("argv = %q, want the image %q as a positional argument", argv, s.Image)
	}
	if !containsToken(argv, "--mount") {
		t.Fatalf("argv = %q, want a --mount flag for the bind mount", argv)
	}
	// The mount uses the CLI's key=value form: type=bind,source=...,target=...
	// [,readonly] — not the docker `source:target` shorthand.
	mountVal := ""
	for i, a := range argv {
		if a == "--mount" && i+1 < len(argv) {
			mountVal = argv[i+1]
		}
	}
	wantMount := "type=bind,source=/data,target=/data,readonly"
	if mountVal != wantMount {
		t.Fatalf("--mount value = %q, want %q (read-only bind, key=value form)", mountVal, wantMount)
	}
	// The keep-alive init command is the trailing argv array (S11) so the
	// container stays running after `start` (BSD-portable sleep, SPEC §7.5).
	if !slices.Equal(argv[len(argv)-len(keepAliveArgv):], keepAliveArgv) {
		t.Fatalf("create argv tail = %q, want keep-alive %q", argv[len(argv)-len(keepAliveArgv):], keepAliveArgv)
	}
	// The second invocation boots the created (stopped) container by the
	// returned id so `exec` finds a running container.
	startArgv := r.starts[1].Argv
	if len(startArgv) < 3 || startArgv[0] != resolveContainerBin() || startArgv[1] != "start" {
		t.Fatalf("start argv = %q, want [<container binary> start <id>]", startArgv)
	}
	if startArgv[2] != id {
		t.Fatalf("start target = %q, want the returned id %q", startArgv[2], id)
	}
}

// TestCLI_Create_EmitsResourceAndHardeningFlags pins that Create maps the
// profile/spec resource, user and management knobs onto `container create`
// options (point 5): --cpus (from NanoCPUs), --memory (from Memory with a
// K/M/G/T/P suffix), --uid/--gid (non-root user), --read-only, --cap-drop ALL,
// --tmpfs, --rm, --workdir and --network — all emitted BEFORE the positional
// image. Flags are emitted only when the spec actually provides a value.
func TestCLI_Create_EmitsResourceAndHardeningFlags(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	if _, err := c.Create(context.Background(), baseApplecontainerSpec()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	argv := r.starts[0].Argv

	wantPairs := [][2]string{
		{"--cpus", "1"},      // NanoCPUs 1e9 -> 1 core
		{"--memory", "512M"}, // 512<<20 -> 512M
		{"--uid", "1000"},    // non-root user
		{"--gid", "1000"},
		{"--cap-drop", "ALL"},
		{"--tmpfs", "/tmp"},
		{"--workdir", "/work"},
	}
	for _, p := range wantPairs {
		if !containsAdjacent(argv, p[0], p[1]) {
			t.Fatalf("argv = %q, want %s %s", argv, p[0], p[1])
		}
	}
	// Boolean hardening flags.
	for _, flag := range []string{"--read-only", "--rm"} {
		if !containsToken(argv, flag) {
			t.Fatalf("argv = %q, want %s", argv, flag)
		}
	}
	// The base spec uses bridge networking, which the Apple container runtime
	// has NO built-in network for — the bridge-equivalent default dedicated-IP
	// network, so NO --network flag is emitted (see TestCLI_Create_NetworkMode).
	if containsToken(argv, "--network") {
		t.Fatalf("argv = %q, bridge must not emit --network on applecontainer", argv)
	}

	// All options precede the positional image; the keep-alive is the tail.
	imgIdx := slices.Index(argv, baseApplecontainerSpec().Image)
	if imgIdx == -1 {
		t.Fatalf("argv = %q, want the positional image", argv)
	}
	if slices.Index(argv, "--cpus") > imgIdx {
		t.Fatalf("argv = %q, resource options must precede the positional image", argv)
	}
}

// TestCLI_Create_NoFlagsWhenUnset pins point-5 minimalism: a spec whose
// resource/user/management fields are zero/unset emits NO --cpus/--memory/
// --uid/--gid/--read-only/--cap-drop/--tmpfs/--rm/--workdir — only the positional
// image and the keep-alive tail remain. Network is the one exception: an empty
// NetworkMode is the isolation default (none), so it still emits `--network
// none` (see TestCLI_Create_NetworkMode).
func TestCLI_Create_NoFlagsWhenUnset(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	s := spec.SandboxSpec{Image: "docker.io/library/alpine:3.20"}
	if _, err := c.Create(context.Background(), s); err != nil {
		t.Fatalf("Create: %v", err)
	}
	argv := r.starts[0].Argv
	for _, flag := range []string{
		"--cpus", "--memory", "--uid", "--gid", "--read-only",
		"--cap-drop", "--tmpfs", "--rm", "--workdir",
	} {
		if containsToken(argv, flag) {
			t.Fatalf("argv = %q, must not contain %s when unset", argv, flag)
		}
	}
	// Empty network mode is the isolation default (none) on the Apple runtime.
	if !containsAdjacent(argv, "--network", "none") {
		t.Fatalf("argv = %q, empty NetworkMode must emit --network none", argv)
	}
	if !containsToken(argv, s.Image) {
		t.Fatalf("argv = %q, want the positional image %q", argv, s.Image)
	}
	if !slices.Equal(argv[len(argv)-len(keepAliveArgv):], keepAliveArgv) {
		t.Fatalf("create argv tail = %q, want keep-alive %q", argv[len(argv)-len(keepAliveArgv):], keepAliveArgv)
	}
}

// containsAdjacent reports whether argv contains the two tokens tokA, tokB in
// that order and adjacent.
func containsAdjacent(argv []string, tokA, tokB string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == tokA && argv[i+1] == tokB {
			return true
		}
	}

	return false
}

// TestCLI_Create_NetworkMode pins the Apple-container network mapping (the
// bridge bug fix): the runtime (v1.8.0) has NO built-in network named "bridge",
// so a spec must never emit `--network bridge` — create fails with "network
// bridge not found". Instead:
//   - NetworkNone (and empty, the isolation default) → emit `--network none`;
//   - NetworkBridge → emit NO --network flag (the runtime's default
//     dedicated-IP network is the bridge equivalent on Apple container);
//   - any other mode (e.g. host, or an un-mappable user network) → error, so we
//     never emit an invalid --network that fails create.
func TestCLI_Create_NetworkMode(t *testing.T) {
	cases := []struct {
		name       string
		mode       spec.NetworkMode
		wantEmit   bool   // whether --network is expected in argv
		wantValue  string // expected --network value when emitted
		wantErrSub string // expected error substring when the mode is unsupported
	}{
		{name: "none", mode: spec.NetworkNone, wantEmit: true, wantValue: "none"},
		{name: "empty defaults to none", mode: "", wantEmit: true, wantValue: "none"},
		{name: "bridge omits flag", mode: spec.NetworkBridge, wantEmit: false},
		{name: "host unsupported", mode: spec.NetworkHost, wantErrSub: "unsupported network mode"},
		{name: "unknown unsupported", mode: spec.NetworkMode("customnet"), wantErrSub: "unsupported network mode"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			r := newFakeCLIRunner()
			c := newCLIUnderTest(t, r)
			s := baseApplecontainerSpec()
			s.Isolation.NetworkMode = testCase.mode

			id, err := c.Create(context.Background(), s)
			if testCase.wantErrSub != "" {
				if err == nil {
					t.Fatalf("Create(%q) should error for an unsupported network mode", testCase.mode)
				}
				if !strings.Contains(err.Error(), testCase.wantErrSub) {
					t.Fatalf("Create(%q) error = %q, want substring %q", testCase.mode, err.Error(), testCase.wantErrSub)
				}

				return
			}
			if err != nil {
				t.Fatalf("Create(%q): %v", testCase.mode, err)
			}
			if id != "cont-xyz" {
				t.Fatalf("Create(%q) id = %q, want cont-xyz", testCase.mode, id)
			}
			argv := r.starts[0].Argv
			if testCase.wantEmit {
				if !containsAdjacent(argv, "--network", testCase.wantValue) {
					t.Fatalf("argv = %q, want --network %s for mode %q", argv, testCase.wantValue, testCase.mode)
				}
			} else {
				if containsToken(argv, "--network") {
					t.Fatalf("argv = %q, must not contain --network for mode %q", argv, testCase.mode)
				}
			}
		})
	}
}

// TestCLI_FlagValueHelpers pins the pure create-flag renderers: cpusFlagValue
// (NanoCPUs -> fractional cores), memoryFlagValue (bytes -> K/M/G/T/P suffix,
// including the largest-clean-unit and the raw-byte fallback) and hasCapDropAll.
func TestCLI_FlagValueHelpers(t *testing.T) {
	if got := cpusFlagValue(1_000_000_000); got != "1" {
		t.Fatalf("cpusFlagValue(1e9) = %q, want 1", got)
	}
	if got := cpusFlagValue(500_000_000); got != "0.5" {
		t.Fatalf("cpusFlagValue(500e6) = %q, want 0.5", got)
	}

	cases := []struct {
		mem  int64
		want string
	}{
		{512 << 20, "512M"},
		{1 << 30, "1G"},
		{2 << 40, "2T"},
		{1 << 50, "1P"},
		{4 << 10, "4K"},
		{1500, "1500"}, // no clean unit -> raw bytes
	}
	for _, c := range cases {
		if got := memoryFlagValue(c.mem); got != c.want {
			t.Fatalf("memoryFlagValue(%d) = %q, want %q", c.mem, got, c.want)
		}
	}

	if !hasCapDropAll([]string{"ALL"}) {
		t.Fatal("hasCapDropAll([ALL]) = false, want true")
	}
	if hasCapDropAll([]string{"SYS_ADMIN"}) {
		t.Fatal("hasCapDropAll([SYS_ADMIN]) = true, want false")
	}
	if hasCapDropAll(nil) {
		t.Fatal("hasCapDropAll(nil) = true, want false")
	}
}

// TestCLI_Create_LeavesContainerRunning pins the running-container contract
// that fixes the "container not found" bug: `container create` alone leaves a
// container STOPPED, and `container exec <id>` reports it as not found unless it
// is running (SPEC §7.12). Create must therefore run `container start <id>` on
// the created container so the returned id is addressable by subsequent
// Exec/Destroy. A mutation that drops the `start` invocation (create-only, the
// original bug) fails here.
func TestCLI_Create_LeavesContainerRunning(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	id, err := c.Create(context.Background(), baseApplecontainerSpec())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	argvs := r.recordedArgvs()
	if len(argvs) != 2 {
		t.Fatalf("runner starts = %d, want 2 (create then start)", len(argvs))
	}
	if argvs[0][1] != "create" {
		t.Fatalf("first invocation = %q, want create", argvs[0])
	}
	// The created container is started by the returned id, so Exec/Destroy
	// address the same running container.
	if len(argvs[1]) < 3 || argvs[1][1] != "start" || argvs[1][2] != id {
		t.Fatalf("second invocation = %q, want start %q", argvs[1], id)
	}
}

// TestCLI_Create_StartError pins that a failure to boot the created container
// (the `container start` invocation) is surfaced from Create, so a create that
// cannot be started fails closed instead of returning an unaddressable id.
func TestCLI_Create_StartError(t *testing.T) {
	r := newFakeCLIRunner()
	r.failOnStart = 2 // fail the `container start` invocation, after create
	r.err = errors.New("start failed")
	c := newCLIUnderTest(t, r)
	if _, err := c.Create(context.Background(), baseApplecontainerSpec()); err == nil {
		t.Fatal("Create should propagate the container start error")
	}
}

// TestCLI_Create_NonZeroExit_ReturnsError pins the real bug: when the
// `container create` CLI exits non-zero (e.g. rc=1 with stderr
// "path '...' does not exist"), the runner's Wait returns
// Result{ExitCode: 1, Stderr: <real error>} with err == nil, so Create must
// treat the non-zero exit as an error and surface the CLI's stderr — NOT return
// an empty id that the session manager would silently fall back to a derived
// 64-hex id (SPEC §7.8). A mutation that ignores res.ExitCode (the original bug)
// fails here.
func TestCLI_Create_NonZeroExit_ReturnsError(t *testing.T) {
	r := newFakeCLIRunner()
	r.result = &Result{ExitCode: 1, Stderr: []byte("path '/data' does not exist\n")}
	c := newCLIUnderTest(t, r)

	id, err := c.Create(context.Background(), baseApplecontainerSpec())
	if err == nil {
		t.Fatal("Create should fail on a non-zero CLI exit")
	}
	if id != "" {
		t.Fatalf("Create returned id %q on failure, want empty (not a fallback id)", id)
	}
	if !strings.Contains(err.Error(), "path '/data' does not exist") {
		t.Fatalf("Create error = %q, want it to carry the CLI stderr", err.Error())
	}
	if !strings.Contains(err.Error(), "create") {
		t.Fatalf("Create error = %q, want the 'create' operation named", err.Error())
	}
}

// TestCLI_Create_NonZeroStartExit_ReturnsError pins that a non-zero `container
// start` exit (the create succeeded but boot failed) is surfaced from Create
// with the CLI's stderr, instead of being treated as success.
func TestCLI_Create_NonZeroStartExit_ReturnsError(t *testing.T) {
	r := newFakeCLIRunner()
	r.results = []*Result{
		{ExitCode: 0, Stdout: []byte("cont-xyz\n")},                // create succeeds
		{ExitCode: 1, Stderr: []byte("start failed: not found\n")}, // start fails
	}
	c := newCLIUnderTest(t, r)

	id, err := c.Create(context.Background(), baseApplecontainerSpec())
	if err == nil {
		t.Fatal("Create should fail on a non-zero `start` exit")
	}
	if id != "" {
		t.Fatalf("Create returned id %q on start failure, want empty", id)
	}
	if !strings.Contains(err.Error(), "start failed: not found") {
		t.Fatalf("Create error = %q, want it to carry the start CLI stderr", err.Error())
	}
}

// TestCLI_Create_NoInlineEnvPinsS02 pins that Create NEVER emits an inline
// `--env` flag; secrets/env are passed via a 0600 `--env-file` on tmpfs. A
// mutation that switches to inline --env (or inlines the value) fails here.
func TestCLI_Create_NoInlineEnvPinsS02(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)
	s := baseApplecontainerSpec()
	s.Env = map[string]string{"PATH": "/usr/bin:/bin"}
	s.Secrets = []spec.SecretRef{{Name: "TOKEN", Value: "super-secret-token-abc123"}}

	if _, err := c.Create(context.Background(), s); err != nil {
		t.Fatalf("Create: %v", err)
	}
	argv := r.starts[0].Argv

	// No inline --env flag, and no --env=KEY=VALUE element.
	if containsToken(argv, "--env") {
		t.Fatalf("argv = %q, must not contain an inline --env flag (S02)", argv)
	}
	if containsPrefix(argv, "--env=") {
		t.Fatalf("argv = %q, must not contain an inline --env=... element (S02)", argv)
	}

	// The secret VALUE must never appear in argv (S02).
	for _, a := range argv {
		if strings.Contains(a, "super-secret-token-abc123") {
			t.Fatalf("secret value leaked into argv element %q", a)
		}
	}

	// Secrets/env go via --env-file on tmpfs.
	envFile := envFileFromArgv(argv)
	if envFile == "" {
		t.Fatalf("argv = %q, want an --env-file (tmpfs env-file for secrets)", argv)
	}
	if filepath.Dir(envFile) != c.envDir {
		t.Fatalf("env-file dir = %q, want %q (tmpfs)", filepath.Dir(envFile), c.envDir)
	}

	// The env-file must be 0600 and contain the secret as KEY=VALUE.
	fi, err := os.Stat(envFile)
	if err != nil {
		t.Fatalf("env-file %q not written: %v", envFile, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("env-file mode = %v, want 0600", fi.Mode().Perm())
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read env-file: %v", err)
	}
	if !strings.Contains(string(data), "TOKEN=super-secret-token-abc123") {
		t.Fatalf("env-file contents = %q, want TOKEN=super-secret-token-abc123", data)
	}
}

// ---------------------------------------------------------------------------
// Exec
// ---------------------------------------------------------------------------

func TestCLI_Exec_BuildsArgvArray(t *testing.T) {
	r := newFakeCLIRunner()
	r.result = &Result{ExitCode: 3, Stdout: []byte("out"), Stderr: []byte("err")}
	c := newCLIUnderTest(t, r)
	req := exec.Request{Argv: []string{"bash", "-c", "echo hi"}}

	res, err := c.Exec(context.Background(), "applecontainer:raw456", req)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 3 || string(res.Stdout) != "out" || string(res.Stderr) != "err" {
		t.Fatalf("result = %+v, want exit 3 / out / err", res)
	}
	argv := r.starts[0].Argv
	if len(argv) < 3 || argv[0] != resolveContainerBin() || argv[1] != "exec" {
		t.Fatalf("argv = %q, want [<container binary> exec <id> ...]", argv)
	}
	// The id is passed as the target; the req argv is appended verbatim as an
	// array (S11), never joined into a shell string.
	if argv[2] != "raw456" {
		t.Fatalf("argv[2] = %q, want the stripped id raw456", argv[2])
	}
	want := []string{"bash", "-c", "echo hi"}
	for i, w := range want {
		if argv[len(argv)-len(want)+i] != w {
			t.Fatalf("exec argv tail = %q, want %q (req.Argv passed as array, S11)", argv[len(argv)-len(want):], want)
		}
	}
}

func TestCLI_Exec_NoInlineEnv(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)
	req := exec.Request{Argv: []string{"bash", "-c", "env"}, Env: map[string]string{"A": "1"}}

	if _, err := c.Exec(context.Background(), "raw456", req); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	argv := r.starts[0].Argv
	if containsToken(argv, "--env") || containsPrefix(argv, "--env=") {
		t.Fatalf("exec argv = %q, must not contain an inline --env (S02)", argv)
	}
}

// TestCLI_Exec_EnvFileBeforeArgvTail closes the exec-path env-file behavioral
// gap: on `container exec`, when the request carries env, the CLI MUST emit
// `--env-file <tmpfs>` on the exec argv, placed BEFORE the positional container
// id and the req.Argv tail (so the tail, e.g. `bash -c printenv SECRET`, stays
// the trailing argv array — S11), and MUST keep the env on a 0600 tmpfs file
// (S02) with no inline `--env` and no secret VALUE in any argv element. A
// mutation that drops the exec env-file (or inlines the env) fails here.
func TestCLI_Exec_EnvFileBeforeArgvTail(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)
	const secret = "super-secret-value-xyz789"
	req := exec.Request{
		Argv: []string{"bash", "-c", "printenv SECRET"},
		Env:  map[string]string{"SECRET": secret},
	}

	if _, err := c.Exec(context.Background(), "applecontainer:raw456", req); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	argv := r.starts[0].Argv

	if len(argv) < 3 || argv[0] != resolveContainerBin() || argv[1] != "exec" {
		t.Fatalf("argv = %q, want [<container binary> exec ...]", argv)
	}

	// The req.Argv tail is preserved verbatim as the trailing argv array (S11).
	wantTail := []string{"bash", "-c", "printenv SECRET"}
	gotTail := argv[len(argv)-len(wantTail):]
	if !slices.Equal(gotTail, wantTail) {
		t.Fatalf("exec argv tail = %q, want %q (req.Argv passed as array, S11)", gotTail, wantTail)
	}

	// --env-file must precede the positional container id (flag parser stops at
	// the first non-flag arg); the id is the element immediately before the tail.
	envFile := envFileFromArgv(argv)
	if envFile == "" {
		t.Fatalf("argv = %q, want an --env-file on the exec path when env is present", argv)
	}
	idIdx := len(argv) - len(wantTail) - 1
	if idIdx < 0 || argv[idIdx] != "raw456" {
		t.Fatalf("argv = %q, want the stripped id raw456 immediately before the tail", argv)
	}
	if envIdx := slices.Index(argv, "--env-file"); envIdx == -1 || envIdx > idIdx {
		t.Fatalf("argv = %q, --env-file must precede the container id", argv)
	}

	// The env-file lives under the injected tmpfs envDir (the 0600 + KEY=VALUE
	// content checks are covered by TestCLI_Create_NoInlineEnvPinsS02).
	if filepath.Dir(envFile) != c.envDir {
		t.Fatalf("env-file dir = %q, want %q (tmpfs)", filepath.Dir(envFile), c.envDir)
	}

	if containsToken(argv, "--env") || containsPrefix(argv, "--env=") {
		t.Fatalf("argv = %q, must not contain an inline --env (S02)", argv)
	}
	for _, a := range argv {
		if strings.Contains(a, secret) {
			t.Fatalf("secret value leaked into argv element %q (S02)", a)
		}
	}
}

// ---------------------------------------------------------------------------
// Destroy (single `rm --force`) and the "no machine" invariant
// ---------------------------------------------------------------------------

// TestCLI_Destroy_RmForce_Running pins the single-step force-remove contract:
// Destroy issues exactly ONE `container rm --force <id>` (the `delete` alias),
// whose `--force` stops a running container and removes it in one step per the
// CLI reference. This is the required shape because Create passes the immutable
// Isolation's `--rm` (AutoRemove), so a two-step stop-then-rm would find nothing
// at the rm step and fail. A mutation that regresses to a two-step stop+rm (or
// drops --force) fails here.
func TestCLI_Destroy_RmForce_Running(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	if err := c.Destroy(context.Background(), "applecontainer:raw789"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	argvs := r.recordedArgvs()
	if len(argvs) != 1 {
		t.Fatalf("runner starts = %d, want 1 (single rm --force)", len(argvs))
	}
	argv := argvs[0]
	if argv[0] != resolveContainerBin() {
		t.Fatalf("destroy argv[0] = %q, want %q", argv[0], resolveContainerBin())
	}
	// One force-remove: `rm --force <id>` (rm is the delete alias; --force
	// stops a running container and removes it in one step).
	if argv[1] != "rm" {
		t.Fatalf("destroy argv[1] = %q, want rm", argv[1])
	}
	if argv[2] != "--force" {
		t.Fatalf("destroy argv[2] = %q, want --force", argv[2])
	}
	if argv[3] != "raw789" {
		t.Fatalf("destroy target = %q, want the stripped id raw789", argv[3])
	}
}

// TestCLI_Destroy_RmForce_IdempotentOnNotFound pins the X02 idempotency fix:
// when the target container is already gone (e.g. auto-removed by the `--rm`
// flag Create passed, or never created), the CLI reports a notFound error; a
// `container rm` against it must be treated as SUCCESS — NOT an error — so the
// session is not left orphaned in the manager. A mutation that surfaces the
// not-found error (the original bug) fails here.
func TestCLI_Destroy_RmForce_IdempotentOnNotFound(t *testing.T) {
	r := newFakeCLIRunner()
	r.result = &Result{ExitCode: 1, Stderr: []byte(`Error: notFound: "container with ID raw789 not found"`)}
	c := newCLIUnderTest(t, r)

	if err := c.Destroy(context.Background(), "applecontainer:raw789"); err != nil {
		t.Fatalf("Destroy should treat a not-found rm as idempotent success, got: %v", err)
	}
	// The single force-remove was still attempted.
	argvs := r.recordedArgvs()
	if len(argvs) != 1 || argvs[0][1] != "rm" || argvs[0][2] != "--force" {
		t.Fatalf("destroy argv = %q, want a single rm --force", argvs)
	}
}

// TestCLI_Destroy_RealError_Surfaces pins that a GENUINE non-not-found failure
// (e.g. a permission error) is still surfaced from Destroy, carrying the CLI's
// stderr — it is NOT swallowed by the not-found tolerance. A mutation that
// treats every non-zero exit as idempotent success fails here.
func TestCLI_Destroy_RealError_Surfaces(t *testing.T) {
	r := newFakeCLIRunner()
	r.result = &Result{ExitCode: 1, Stderr: []byte("operation not permitted\n")}
	c := newCLIUnderTest(t, r)

	err := c.Destroy(context.Background(), "applecontainer:raw789")
	if err == nil {
		t.Fatal("Destroy should surface a genuine non-not-found CLI error")
	}
	if !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("Destroy error = %q, want it to carry the CLI stderr", err.Error())
	}
	if !strings.Contains(err.Error(), "destroy") {
		t.Fatalf("Destroy error = %q, want the 'destroy' operation named", err.Error())
	}
}

// TestCLI_Destroy_NonZeroExit_ReturnsError pins that a non-zero `container rm`
// exit is surfaced from Destroy when it is NOT a not-found error, carrying the
// CLI's stderr, instead of being treated as success.
func TestCLI_Destroy_NonZeroExit_ReturnsError(t *testing.T) {
	r := newFakeCLIRunner()
	r.result = &Result{ExitCode: 1, Stderr: []byte("rm failed: operation not permitted\n")}
	c := newCLIUnderTest(t, r)

	err := c.Destroy(context.Background(), "applecontainer:raw789")
	if err == nil {
		t.Fatal("Destroy should fail on a non-zero rm exit that is not a not-found")
	}
	if !strings.Contains(err.Error(), "rm failed: operation not permitted") {
		t.Fatalf("Destroy error = %q, want it to carry the CLI stderr", err.Error())
	}
}

// TestCLI_NeverDrivesMachineSubcommand pins S11/S02-adjacent invariant: NO
// recorded invocation — create, exec or rm — ever contains the `machine`
// subcommand. The CLI must never drive `container machine` (SPEC §7.12).
func TestCLI_NeverDrivesMachineSubcommand(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)
	s := baseApplecontainerSpec()
	s.Secrets = []spec.SecretRef{{Name: "TOKEN", Value: "v"}}

	if _, err := c.Create(context.Background(), s); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := c.Exec(context.Background(), "raw456", exec.Request{Argv: []string{"bash", "-c", "ls"}}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if err := c.Destroy(context.Background(), "raw456"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	argvs := r.recordedArgvs()
	if len(argvs) != 4 { // create + start + exec + rm
		t.Fatalf("runner starts = %d, want 4", len(argvs))
	}
	if anyArgvContainsMachine(argvs) {
		t.Fatal("an invocation contains the `machine` subcommand — forbidden")
	}
}

// TestCLI_InfoStats_NotSupported pins that the CLI seam cannot introspect (no
// `container machine`/inspect surface): Info/Stats return
// ErrCapabilityNotSupported, never a stub.
func TestCLI_InfoStats_NotSupported(t *testing.T) {
	c := newCLIUnderTest(t, newFakeCLIRunner())
	if _, err := c.Info(context.Background(), "id"); !errors.Is(err, role.ErrCapabilityNotSupported) {
		t.Fatalf("Info err = %v, want ErrCapabilityNotSupported", err)
	}
	if _, err := c.Stats(context.Background(), "id"); !errors.Is(err, role.ErrCapabilityNotSupported) {
		t.Fatalf("Stats err = %v, want ErrCapabilityNotSupported", err)
	}
}

// TestCLI_StartError pins that a runner.Start error is surfaced.
func TestCLI_StartError(t *testing.T) {
	r := newFakeCLIRunner()
	r.err = errors.New("spawn failed")
	c := newCLIUnderTest(t, r)
	if _, err := c.Create(context.Background(), baseApplecontainerSpec()); err == nil {
		t.Fatal("Create should propagate runner.Start error")
	}
}

// TestCLI_WriteEnvFile_Error pins the writeEnvFile os.WriteFile error branch:
// a runner whose Start succeeds but whose tmpfs env-file root cannot be written
// (here: the envDir is an existing file, so the join path cannot be created)
// surfaces the error from Create, Exec and the raw writeEnvFile helper.
func TestCLI_WriteEnvFile_Error(t *testing.T) {
	// envDir points at a regular file, so filepath.Join(envDir, "envfile")
	// cannot be created — exercising the os.WriteFile error branch.
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed blocked file: %v", err)
	}

	r := newFakeCLIRunner()
	c := newCLIAPI(r, blocked, resolveContainerBin())

	if _, err := c.writeEnvFile(map[string]string{"A": "1"}, nil, "sess-1"); err == nil {
		t.Fatal("writeEnvFile should error when the env-file root is not writable")
	}

	s := baseApplecontainerSpec()
	s.Env = map[string]string{"A": "1"}
	if _, err := c.Create(context.Background(), s); err == nil {
		t.Fatal("Create should propagate the env-file write error")
	}
	execReq := exec.Request{Argv: []string{"ls"}, Env: map[string]string{"A": "1"}}
	if _, err := c.Exec(context.Background(), "raw456", execReq); err == nil {
		t.Fatal("Exec should propagate the env-file write error")
	}
}

// TestCLI_EnvFile_PerSessionUniquePath pins the per-session env-file path fix
// (X05): the tmpfs env-file root is shared across every sandbox session (the
// factory uses os.TempDir()), so a FIXED "envfile" name would let concurrent
// sessions overwrite each other's 0600 file — leaking one session's secrets to
// another. writeEnvFile must fold the per-session component (the client session
// id on Create, the container id on Exec) into the file name so two different
// sessions never share a path. A mutation that reverts to the fixed "envfile"
// name (the original bug) fails here.
func TestCLI_EnvFile_PerSessionUniquePath(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	path1, err := c.writeEnvFile(map[string]string{"A": "1"}, nil, "session-one")
	if err != nil {
		t.Fatalf("writeEnvFile(session-one): %v", err)
	}
	path2, err := c.writeEnvFile(map[string]string{"B": "2"}, nil, "session-two")
	if err != nil {
		t.Fatalf("writeEnvFile(session-two): %v", err)
	}
	if path1 == path2 {
		t.Fatalf("env-file paths must be unique per session, got both %q (shared fixed name)", path1)
	}
	// Each path stays inside the tmpfs envDir.
	if filepath.Dir(path1) != c.envDir || filepath.Dir(path2) != c.envDir {
		t.Fatalf("env-file dirs = %q / %q, want both %q (tmpfs)", filepath.Dir(path1), filepath.Dir(path2), c.envDir)
	}
}

// TestCLI_EnvFile_SanitizesComponent pins that a hostile per-session component
// (e.g. a path-traversal id like "../../etc") is sanitized into a safe single
// filename component, so it can never redirect the tmpfs env-file write outside
// c.envDir (S02/X05). A mutation that joins the raw id into the path fails here.
func TestCLI_EnvFile_SanitizesComponent(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	p, err := c.writeEnvFile(map[string]string{"A": "1"}, nil, "../../etc/passwd")
	if err != nil {
		t.Fatalf("writeEnvFile(hostile id): %v", err)
	}
	if filepath.Dir(p) != c.envDir {
		t.Fatalf("env-file dir = %q, want %q (hostile id must not escape envDir)", filepath.Dir(p), c.envDir)
	}
	if filepath.Base(p) != "envfile-.._.._etc_passwd" {
		t.Fatalf(
			"env-file base = %q, want %q (slashes sanitized, dots kept within a single component)",
			filepath.Base(p), "envfile-.._.._etc_passwd",
		)
	}
}

// TestCLI_EnvFile_PathIsFixedConstant confirms the production seam still writes
// under a stable, deterministic prefix so the per-session component is the only
// differentiator (this also guards the "envfile-" base used by
// TestCLI_EnvFile_SanitizesComponent).
func TestCLI_EnvFile_PathIsFixedConstant(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)
	p, err := c.writeEnvFile(map[string]string{"A": "1"}, nil, "sess")
	if err != nil {
		t.Fatalf("writeEnvFile: %v", err)
	}
	if filepath.Base(p) != "envfile-sess" {
		t.Fatalf("env-file base = %q, want %q", filepath.Base(p), "envfile-sess")
	}
}

// TestCLI_Destroy_RunnerError pins that a runner.Start error is surfaced from
// Destroy (both the stop and rm invocations share the same run path).
func TestCLI_Destroy_RunnerError(t *testing.T) {
	r := newFakeCLIRunner()
	r.err = errors.New("stop failed")
	c := newCLIUnderTest(t, r)
	if err := c.Destroy(context.Background(), "raw789"); err == nil {
		t.Fatal("Destroy should propagate runner.Start error")
	}
}

// TestCLI_Exec_RunnerError pins that a runner.Start error is surfaced from Exec.
func TestCLI_Exec_RunnerError(t *testing.T) {
	r := newFakeCLIRunner()
	r.err = errors.New("exec spawn failed")
	c := newCLIUnderTest(t, r)
	if _, err := c.Exec(context.Background(), "raw456", exec.Request{Argv: []string{"ls"}}); err == nil {
		t.Fatal("Exec should propagate runner.Start error")
	}
}
