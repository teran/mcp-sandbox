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

	return &fakeCLIProcess{result: f.result}, nil
}

func (f *fakeCLIRunner) recordedArgvs() [][]string {
	out := make([][]string, 0, len(f.starts))
	for _, s := range f.starts {
		out = append(out, s.Argv)
	}

	return out
}

// newCLIUnderTest builds a cliAPI over the fake runner with a per-test temp
// dir as the tmpfs env-file root.
func newCLIUnderTest(t *testing.T, r *fakeCLIRunner) *cliAPI {
	t.Helper()

	return newCLIAPI(r, t.TempDir())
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
	if !containsToken(argv, "--image") || !containsToken(argv, s.Image) {
		t.Fatalf("argv = %q, want --image %q", argv, s.Image)
	}
	if !containsToken(argv, "--mount") {
		t.Fatalf("argv = %q, want a --mount flag for the bind mount", argv)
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
// `--env-file <tmpfs>` on the exec argv, placed BEFORE the req.Argv tail (so the
// tail, e.g. `bash -c printenv SECRET`, stays the trailing argv array — S11),
// and MUST keep the env on a 0600 tmpfs file (S02) with no inline `--env` and no
// secret VALUE in any argv element. A mutation that drops the exec env-file
// (or inlines the env) fails here.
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

	// Shape: [<binary> exec <id> [--env-file <tmpfs>] <req.Argv...>].
	if len(argv) < 4 || argv[0] != resolveContainerBin() || argv[1] != "exec" {
		t.Fatalf("argv = %q, want [<container binary> exec <id> ...]", argv)
	}
	if argv[2] != "raw456" {
		t.Fatalf("argv[2] = %q, want the slug-stripped id raw456", argv[2])
	}

	// The req.Argv tail is preserved verbatim as the trailing argv array (S11).
	wantTail := []string{"bash", "-c", "printenv SECRET"}
	gotTail := argv[len(argv)-len(wantTail):]
	if !slices.Equal(gotTail, wantTail) {
		t.Fatalf("exec argv tail = %q, want %q (req.Argv passed as array, S11)", gotTail, wantTail)
	}

	// --env-file must be emitted (env is present) and must PRECEDE the tail.
	envFile := envFileFromArgv(argv)
	if envFile == "" {
		t.Fatalf("argv = %q, want an --env-file on the exec path when env is present", argv)
	}
	if strings.Index(strings.Join(argv, "\x00"), "--env-file") > strings.Index(strings.Join(argv, "\x00"), wantTail[0]) {
		t.Fatalf("argv = %q, --env-file must precede the req.Argv tail", argv)
	}

	// The env-file lives under the injected tmpfs envDir, is 0600 and carries
	// the env as KEY=VALUE.
	if filepath.Dir(envFile) != c.envDir {
		t.Fatalf("env-file dir = %q, want %q (tmpfs)", filepath.Dir(envFile), c.envDir)
	}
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
	if !strings.Contains(string(data), "SECRET="+secret) {
		t.Fatalf("env-file contents = %q, want SECRET=%s", data, secret)
	}

	// No inline --env / --env= and no secret VALUE in any argv element (S02).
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
// Destroy (stop + rm) and the "no machine" invariant
// ---------------------------------------------------------------------------

func TestCLI_Destroy_StopsThenRemoves(t *testing.T) {
	r := newFakeCLIRunner()
	c := newCLIUnderTest(t, r)

	if err := c.Destroy(context.Background(), "applecontainer:raw789"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	argvs := r.recordedArgvs()
	if len(argvs) != 2 {
		t.Fatalf("runner starts = %d, want 2 (stop then rm)", len(argvs))
	}
	if argvs[0][1] != "stop" || argvs[1][1] != "rm" {
		t.Fatalf("destroy argv sequence = %q / %q, want stop then rm", argvs[0], argvs[1])
	}
	for _, argv := range argvs {
		if argv[0] != resolveContainerBin() {
			t.Fatalf("destroy argv[0] = %q, want %q", argv[0], resolveContainerBin())
		}
	}
}

// TestCLI_NeverDrivesMachineSubcommand pins S11/S02-adjacent invariant: NO
// recorded invocation — create, exec, stop or rm — ever contains the `machine`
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
	if len(argvs) != 5 { // create + start + exec + stop + rm
		t.Fatalf("runner starts = %d, want 5", len(argvs))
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
	c := newCLIAPI(r, blocked)

	if _, err := c.writeEnvFile(map[string]string{"A": "1"}, nil); err == nil {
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
