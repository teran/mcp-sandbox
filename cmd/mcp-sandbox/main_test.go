package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/teran/mcp-sandbox/application/config"
	"github.com/teran/mcp-sandbox/application/tools/def"
	"github.com/teran/mcp-sandbox/infrastructure/backend"
	"github.com/teran/mcp-sandbox/infrastructure/logging"
)

// TestDockerBackend_Registered guards the composition root (SPEC §6.3): the
// concrete docker backend must be blank-imported so its init() registers it into
// backend.Default. Regression: without the blank import in main.go the registry
// has zero backends and every capability dispatch fails with
// ErrNoAvailableBackend ("no available backend covers the required capabilities")
// regardless of Docker availability.
func TestDockerBackend_Registered(t *testing.T) {
	f, ok := backend.Default.Get("docker")
	if !ok {
		t.Fatal("docker backend is not registered in backend.Default; missing blank import in main.go")
	}
	if !f.Capabilities.Lifecycle || !f.Capabilities.Executable || !f.Capabilities.Introspectable {
		t.Fatalf("docker backend must advertise Lifecycle+Executable+Introspectable, got %+v", f.Capabilities)
	}
}

// TestApplecontainerBackend_Registered guards the composition root (SPEC §6.3):
// the concrete applecontainer backend must be blank-imported so its init()
// registers it into backend.Default. Regression: without the blank import in
// main.go the applecontainer factory (and its driver.Default builder) is absent,
// so a profile declaring driver: applecontainer fails with "unknown driver" and
// the backend can never be selected.
func TestApplecontainerBackend_Registered(t *testing.T) {
	f, ok := backend.Default.Get("applecontainer")
	if !ok {
		t.Fatal("applecontainer backend is not registered in backend.Default; missing blank import in main.go")
	}
	// The registration key (Factory.Name) equals the driver name
	// (spec.DriverApplecontainer), so a successful Get("applecontainer") is the
	// proof that spec.DriverApplecontainer resolves at the composition root.
	if f.Name != "applecontainer" {
		t.Fatalf("factory Name = %q, want applecontainer", f.Name)
	}
	if !f.Capabilities.Lifecycle || !f.Capabilities.Executable {
		t.Fatalf("applecontainer backend must advertise Lifecycle+Executable, got %+v", f.Capabilities)
	}
	if f.Capabilities.Introspectable {
		t.Fatal("applecontainer backend must NOT advertise Introspectable (SPEC §7.12)")
	}
}

func newTestLogger(t *testing.T) *logging.Logger {
	t.Helper()
	l, err := logging.New(logging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	return l
}

// discardWriteCloser is an io.WriteCloser that discards all writes.
type discardWriteCloser struct{}

func (discardWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriteCloser) Close() error                { return nil }

// newBlockingStdioTransport returns an IOTransport whose reader blocks until
// the context is cancelled, making serve() deterministic in tests. The writer
// side is held open for the lifetime of the test via the returned closer.
func newBlockingStdioTransport() (mcp.Transport, func()) {
	pr, pw := io.Pipe()

	return &mcp.IOTransport{Reader: io.NopCloser(pr), Writer: discardWriteCloser{}}, func() { pw.Close() }
}

func TestRun_FlagParseError(t *testing.T) {
	code := run(context.Background(), []string{"-unknown-flag"}, &bytes.Buffer{})
	if code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
}

func TestRun_InvalidAllowDir(t *testing.T) {
	// ALLOW_DIRS is the KEPT host-path gate (Phase 7): a missing entry fails
	// config.Validate and the server refuses to start.
	t.Setenv("ALLOW_DIRS", "/definitely/not/a/real/allowdir")
	t.Setenv("LOG_LEVEL", "")
	code := run(context.Background(), nil, &bytes.Buffer{})
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
}

func TestRun_ConfigLoadError(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("SANDBOX_IDLE_TIMEOUT", "not-a-duration")
	code := run(context.Background(), nil, &bytes.Buffer{})
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
}

func TestRun_InvalidLogLevel(t *testing.T) {
	t.Setenv("LOG_LEVEL", "banana")
	code := run(context.Background(), nil, &bytes.Buffer{})
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
}

func TestRun_StdioServesAndBanner(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LOG_FORMAT", "text")
	logFile := filepath.Join(t.TempDir(), "server.log")
	t.Setenv("LOG_FILENAME", logFile)

	orig := newStdioTransport
	tr, closer := newBlockingStdioTransport()
	newStdioTransport = func() mcp.Transport { return tr }
	defer func() { newStdioTransport = orig; closer() }()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	var errBuf bytes.Buffer
	code := run(ctx, nil, &errBuf)
	if code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%s", code, errBuf.String())
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile log: %v", err)
	}
	if !strings.Contains(string(data), "Starting "+appName+"/") {
		t.Fatalf("banner not emitted:\n%s", data)
	}
}

// TestRun_StdioLogsToolSurface pins L10/L11 at the composition root: when
// logging is enabled, the startup wiring (local only, A02/N35) emits one
// per-tool line for every statically-registered tool, each carrying
// always_present=true (all tools in this server are static/always present).
func TestRun_StdioLogsToolSurface(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LOG_FORMAT", "text")
	logFile := filepath.Join(t.TempDir(), "server.log")
	t.Setenv("LOG_FILENAME", logFile)

	orig := newStdioTransport
	tr, closer := newBlockingStdioTransport()
	newStdioTransport = func() mcp.Transport { return tr }
	defer func() { newStdioTransport = orig; closer() }()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	if code := run(ctx, nil, &bytes.Buffer{}); code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile log: %v", err)
	}
	s := string(data)

	// Every statically-registered tool must appear with the always_present=true
	// marker. profile_list is always present because buildServer always wires a
	// read-on-demand profile store.
	for _, name := range []string{
		"sandbox_list", "sandbox_info", "sandbox_stats",
		"sandbox_create", "sandbox_exec", "sandbox_destroy", "sandbox_destroy_all",
		"profile_list",
	} {
		if !strings.Contains(s, "tool="+name) {
			t.Fatalf("missing tool-surface line for %s:\n%s", name, s)
		}
	}
	if !strings.Contains(s, "always_present=true") {
		t.Fatalf("expected always_present=true marker:\n%s", s)
	}
}

// TestRun_StdioDisabledLoggingNoToolSurface pins L10/L11 at the composition
// root: when LOG_LEVEL is unset (logging disabled), no tool-surface lines are
// emitted — the log file is not even created.
func TestRun_StdioDisabledLoggingNoToolSurface(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	logFile := filepath.Join(t.TempDir(), "server.log")
	t.Setenv("LOG_FILENAME", logFile)

	orig := newStdioTransport
	tr, closer := newBlockingStdioTransport()
	newStdioTransport = func() mcp.Transport { return tr }
	defer func() { newStdioTransport = orig; closer() }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	if code := run(ctx, nil, &bytes.Buffer{}); code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if _, err := os.Stat(logFile); err == nil {
		t.Fatal("log file should not be created when logging is disabled; no tool-surface lines allowed")
	}
}

func TestRun_StdioDisabledLogging(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	logFile := filepath.Join(t.TempDir(), "server.log")
	t.Setenv("LOG_FILENAME", logFile)

	orig := newStdioTransport
	tr, closer := newBlockingStdioTransport()
	newStdioTransport = func() mcp.Transport { return tr }
	defer func() { newStdioTransport = orig; closer() }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	code := run(ctx, nil, &bytes.Buffer{})
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if _, err := os.Stat(logFile); err == nil {
		t.Fatal("log file should not be created when logging is disabled")
	}
}

func TestServe_ServerError(t *testing.T) {
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("LOG_FILENAME", filepath.Join(t.TempDir(), "err.log"))
	t.Setenv("LOG_FORMAT", "json")

	logger := newTestLogger(t)
	cfg := &config.Config{LogLevel: "error"}
	// A reader that immediately errors makes server.Run return an error.
	pr, pw := io.Pipe()
	pw.CloseWithError(io.ErrClosedPipe)
	tr := &mcp.IOTransport{Reader: io.NopCloser(pr), Writer: discardWriteCloser{}}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	if code := serve(ctx, logger, cfg, tr); code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
}

func TestServe_CleanExit(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	logger := newTestLogger(t)
	cfg := &config.Config{}
	// A reader that returns a clean EOF makes server.Run return nil, so serve
	// exits 0 through the errCh-nil branch.
	pr, pw := io.Pipe()
	pw.Close()
	tr := &mcp.IOTransport{Reader: io.NopCloser(pr), Writer: discardWriteCloser{}}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	if code := serve(ctx, logger, cfg, tr); code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
}

func TestMain_CallsExit(t *testing.T) { // Capture the exit code instead of terminating the process.
	code := -999
	oldExit := exit
	exit = func(c int) { code = c }
	defer func() { exit = oldExit }()

	oldArgs := os.Args
	os.Args = []string{"mcp-sandbox", "-unknown-flag"}
	defer func() { os.Args = oldArgs }()

	main()
	if code != 2 {
		t.Fatalf("exit code = %d, want 2 (flag parse error)", code)
	}
}

// TestBuildServer_DoesNotLoadAtStartup pins the read-on-demand contract at the
// composition root: buildServer must NOT preload/parse profiles at startup, so
// even a broken/unparsable profiles dir still composes a working server. Errors
// surface lazily, on the first Get/List call.
func TestBuildServer_DoesNotLoadAtStartup(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.yml"), []byte("name: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SandboxProfilesDir: dir}
	server, svc := buildServer(cfg, newTestLogger(t))
	if server == nil {
		t.Fatal("buildServer returned nil server on a broken profiles dir (must not load at startup)")
	}
	if svc == nil {
		t.Fatal("buildServer returned nil service (required for shutdown teardown)")
	}
}

// TestBuildServer_WiresProfileStore pins the happy-path wiring: buildServer
// composes a server with a read-on-demand profile store rooted at the operator
// profiles dir.
func TestBuildServer_WiresProfileStore(t *testing.T) {
	dir := t.TempDir()
	prof := "name: default\nimage: docker.io/library/alpine:3.20\n" +
		"network:\n  mode: bridge\ncgroups:\n  pids_limit: 256\nsudo: never\n"
	if err := os.WriteFile(filepath.Join(dir, "default.yml"), []byte(prof), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SandboxProfilesDir: dir}
	server, svc := buildServer(cfg, newTestLogger(t))
	if server == nil {
		t.Fatal("buildServer returned nil server with a valid profiles dir")
	}
	if svc == nil {
		t.Fatal("buildServer returned nil service with a valid profiles dir")
	}
}

// ---- shutdown-teardown tests (FEEDBACK: orphaned `sleep 2147483647`) ----
//
// These tests pin the "shutdown teardown guarantee" (SPEC §6.6): whatever the
// reason serve() exits — the stdio parent died (EOF), a signal cancelled the
// context, or server.Run returned an error — the shutdown-teardown hook
// (destroyAll -> svc.DestroyAll) MUST run so live sandbox sessions are not
// orphaned. The hook is injected (mirrors newStdioTransport) so these tests
// observe the wiring without importing backend/domain types into the cmd layer
// (go-arch-lint: cmd must not depend on domain). The real DestroyAll path is
// covered by infrastructure/mcp/service_test.go and
// application/session/manager_test.go.

// withDestroyAll runs fn with the injectable destroyAll var substituted with
// fn2, so serve()'s teardown hook can be observed/forced. The original is
// restored afterwards.
func withDestroyAll(t *testing.T, fn2 func(shutdownTeardown, context.Context) error, fn func()) {
	t.Helper()
	orig := destroyAll
	destroyAll = fn2
	defer func() { destroyAll = orig }()
	fn()
}

// eofTransport returns an IOTransport whose reader yields a clean EOF, so
// server.Run returns nil (the "stdio parent died" path).
func eofTransport() mcp.Transport {
	pr, pw := io.Pipe()
	pw.Close()

	return &mcp.IOTransport{Reader: io.NopCloser(pr), Writer: discardWriteCloser{}}
}

// TestServe_DestroysAllOnExit pins the primary orphan fix: when the stdio parent
// disappears (EOF on stdin), serve() exits 0 and invokes the shutdown-teardown
// hook on its way out.
func TestServe_DestroysAllOnExit(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	logger := newTestLogger(t)
	cfg := &config.Config{}

	called := false
	withDestroyAll(t, func(svc shutdownTeardown, _ context.Context) error {
		called = true
		if svc == nil {
			t.Error("destroyAll called with nil service")
		}

		return nil
	}, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if code := serve(ctx, logger, cfg, eofTransport()); code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
	})

	if !called {
		t.Fatal("serve did not invoke the shutdown-teardown hook on EOF exit")
	}
}

// TestServe_ShutdownTeardownFailure pins the teardown ERROR branch: a teardown
// that fails must surface as a non-zero exit code (a shutdown that fails to
// clean up is a failure) and be logged. Survives a mutation that drops the
// `code = 1` in the teardown.
func TestServe_ShutdownTeardownFailure(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "teardown.log")
	logger, err := logging.New(logging.Options{Level: "error", Filename: logFile, Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	cfg := &config.Config{}

	withDestroyAll(t, func(shutdownTeardown, context.Context) error {
		return errors.New("boom")
	}, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if code := serve(ctx, logger, cfg, eofTransport()); code != 1 {
			t.Fatalf("code = %d, want 1 (teardown failure must surface)", code)
		}
	})

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile log: %v", err)
	}
	if !strings.Contains(string(data), "shutdown teardown failed") {
		t.Fatalf("expected teardown failure log:\n%s", data)
	}
}

// TestServe_ContextCancelled pins the signal/cancellation exit path: when the
// run context is cancelled (SIGINT/SIGTERM via signal.NotifyContext in main),
// server.Run returns context.Canceled and serve must exit cleanly (0) after
// running the teardown hook. The context is cancelled BEFORE serve() so the
// outcome is deterministic (no real signal, no timer).
func TestServe_ContextCancelled(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	logger := newTestLogger(t)
	cfg := &config.Config{}

	called := false
	withDestroyAll(t, func(shutdownTeardown, context.Context) error {
		called = true

		return nil
	}, func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // cancelled before serve -> Run returns context.Canceled
		if code := serve(ctx, logger, cfg, eofTransport()); code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
	})

	if !called {
		t.Fatal("serve did not invoke the shutdown-teardown hook on context cancellation")
	}
}

// TestToToolSurface pins the def.ToolDef -> logging.ToolSurface mapping: both
// Name and Title must be carried through (SPEC §6.1: infrastructure must not
// import application, so the composition root owns the mapping).
func TestToToolSurface(t *testing.T) {
	got := toToolSurface([]*def.ToolDef{
		{Name: "sandbox_list", Title: "List sandbox sessions"},
		{Name: "sandbox_create", Title: "Create a sandbox"},
	})
	if len(got) != 2 {
		t.Fatalf("toToolSurface len = %d, want 2", len(got))
	}
	if got[0].Name != "sandbox_list" || got[0].Title != "List sandbox sessions" {
		t.Fatalf("entry[0] = %+v, want sandbox_list/List sandbox sessions", got[0])
	}
	if got[1].Name != "sandbox_create" || got[1].Title != "Create a sandbox" {
		t.Fatalf("entry[1] = %+v, want sandbox_create/Create a sandbox", got[1])
	}
}
