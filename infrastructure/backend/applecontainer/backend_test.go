package applecontainer

// Tests for the portable logic of the applecontainer backend (SPEC §7.12 /
// the Apple Container runtime). The backend is macOS/arm64-only in production,
// but everything here is pure Go logic driving the package-local `containerAPI`
// interface against fakeContainerAPI (the test-only stand-in for the real
// `container` CLI / future XPC seam). No test touches the real
// /usr/local/bin/container binary, os/exec, the host shell or a live Apple
// Container runtime, so the whole suite is portable and runs in CI on any GOOS.
//
// The backend delegates to the injected containerAPI and only adds: spec
// validation on Create, namespaced-slug stripping on Destroy/Exec, a lazy
// availability predicate and capability metadata. All of that is tested here.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/teran/mcp-sandbox/domain/sandbox/exec"
	"github.com/teran/mcp-sandbox/domain/sandbox/role"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
	"github.com/teran/mcp-sandbox/infrastructure/backend"
)

// baseApplecontainerSpec returns a spec valid under spec.Validate for the
// applecontainer driver (image required, full immutable Isolation hardening,
// non-root user, bounded resources, bridge network).
func baseApplecontainerSpec() spec.SandboxSpec {
	return spec.SandboxSpec{
		Driver:     spec.DriverApplecontainer,
		Image:      "docker.io/library/alpine:3.20",
		WorkingDir: "/work",
		Isolation: spec.Isolation{
			ReadOnlyRootfs:  true,
			CapDrop:         []string{"ALL"},
			NoNewPrivileges: true,
			Seccomp:         spec.SeccompDefault,
			User:            spec.UIDGID{UID: 1000, GID: 1000},
			PidsLimit:       512,
			Memory:          512 << 20,
			MemorySwap:      512 << 20,
			NanoCPUs:        1_000_000_000,
			NetworkMode:     spec.NetworkBridge,
			TmpfsWorkdir:    true,
			AutoRemove:      true,
		},
	}
}

// newTestBackend builds a Backend over the given fake containerAPI and options.
func newTestBackend(t *testing.T, api containerAPI, opts ...Option) *Backend {
	t.Helper()

	return New(api, opts...)
}

// ---------------------------------------------------------------------------
// Backend identity
// ---------------------------------------------------------------------------

func TestBackendIdentity(t *testing.T) {
	b := newTestBackend(t, newFakeContainerAPI())
	if b.Name() != "applecontainer" {
		t.Fatalf("Name = %q, want applecontainer", b.Name())
	}
	if b.Priority() != 20 {
		t.Fatalf("Priority = %d, want 20", b.Priority())
	}
	if b.Driver() != spec.DriverApplecontainer {
		t.Fatalf("Driver = %q, want applecontainer", b.Driver())
	}
	want := role.CapabilitySet{Lifecycle: true, Executable: true, Introspectable: false}
	if got := b.Capabilities(); got != want {
		t.Fatalf("Capabilities = %+v, want %+v", got, want)
	}
	if b.Slug() != "applecontainer" {
		t.Fatalf("Slug() = %q, want applecontainer", b.Slug())
	}
}

// ---------------------------------------------------------------------------
// Available (injectable predicates)
// ---------------------------------------------------------------------------

// newAvailableBackend returns a Backend whose available predicates are fully
// injectable via options, so the availability decision is testable without a
// real OS/arch or the /usr/local/bin/container binary.
func newAvailableBackend(t *testing.T, goos, goarch string, fileExists func(string) bool, euid func() int) *Backend {
	t.Helper()

	return newTestBackend(t, newFakeContainerAPI(),
		WithGOOS(goos),
		WithGOARCH(goarch),
		WithFileExists(fileExists),
		WithEUID(euid),
	)
}

func alwaysExists(string) bool { return true }

// existsAt reports whether the probed path equals the given path. It lets the
// availability tests isolate a single candidate binary location.
func existsAt(path string) func(string) bool {
	return func(p string) bool { return p == path }
}

func TestAvailable_AllConditionsMet(t *testing.T) {
	b := newAvailableBackend(t, "darwin", "arm64", alwaysExists, func() int { return 1000 })
	if !b.Available() {
		t.Fatal("Available() = false, want true (darwin + arm64 + container + non-root)")
	}
}

// TestAvailable_HomebrewPath pins the Apple-Silicon Homebrew install location:
// availability is true when only /opt/homebrew/bin/container exists (the
// signed-pkg /usr/local path is absent), which was the reported bug.
func TestAvailable_HomebrewPath(t *testing.T) {
	b := newAvailableBackend(t, "darwin", "arm64", existsAt("/opt/homebrew/bin/container"), func() int { return 1000 })
	if !b.Available() {
		t.Fatal("Available() = false, want true when /opt/homebrew/bin/container exists (Homebrew)")
	}
}

// TestAvailable_SignedPkgPath pins the signed-installer location: availability
// is true when only /usr/local/bin/container exists.
func TestAvailable_SignedPkgPath(t *testing.T) {
	b := newAvailableBackend(t, "darwin", "arm64", existsAt("/usr/local/bin/container"), func() int { return 1000 })
	if !b.Available() {
		t.Fatal("Available() = false, want true when /usr/local/bin/container exists (signed pkg)")
	}
}

func TestAvailable_NotDarwin(t *testing.T) {
	b := newAvailableBackend(t, "linux", "arm64", alwaysExists, func() int { return 1000 })
	if b.Available() {
		t.Fatal("Available() = true on non-darwin GOOS")
	}
}

func TestAvailable_NotArm64(t *testing.T) {
	b := newAvailableBackend(t, "darwin", "amd64", alwaysExists, func() int { return 1000 })
	if b.Available() {
		t.Fatal("Available() = true on non-arm64 GOARCH")
	}
}

func TestAvailable_MissingContainer(t *testing.T) {
	b := newAvailableBackend(t, "darwin", "arm64", func(string) bool { return false }, func() int { return 1000 })
	if b.Available() {
		t.Fatal("Available() = true when /usr/local/bin/container is missing")
	}
}

func TestAvailable_RootDenied(t *testing.T) {
	b := newAvailableBackend(t, "darwin", "arm64", alwaysExists, func() int { return 0 })
	if b.Available() {
		t.Fatal("Available() = true when euid == 0 (Apple Container refuses root)")
	}
}

// ---------------------------------------------------------------------------
// Lifecycle.Create
// ---------------------------------------------------------------------------

// TestCreate_ValidatesThenDelegates pins the create contract: the backend
// validates the spec FIRST, then delegates the (valid) spec to api.Create and
// returns the id unchanged.
func TestCreate_ValidatesThenDelegates(t *testing.T) {
	api := newFakeContainerAPI()
	b := newTestBackend(t, api)
	s := baseApplecontainerSpec()

	id, err := b.Create(context.Background(), s)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if id != api.createID {
		t.Fatalf("Create id = %q, want %q (passed through from api)", id, api.createID)
	}
	if api.createCalls != 1 {
		t.Fatalf("api.Create called %d times, want 1", api.createCalls)
	}
	if len(api.createSpecs) != 1 {
		t.Fatalf("api.Create specs = %d, want 1", len(api.createSpecs))
	}
}

// TestCreate_InvalidSpecDoesNotDelegate pins fail-closed: an invalid spec
// (e.g. empty image) is rejected by Validate BEFORE any api.Create call, so no
// side effect occurs.
func TestCreate_InvalidSpecDoesNotDelegate(t *testing.T) {
	api := newFakeContainerAPI()
	b := newTestBackend(t, api)
	s := baseApplecontainerSpec()
	s.Image = "" // invalid: image required for the applecontainer driver

	if _, err := b.Create(context.Background(), s); err == nil {
		t.Fatal("Create with invalid spec should error")
	}
	if api.createCalls != 0 {
		t.Fatalf("api.Create called %d times, want 0 (fail-closed before delegate)", api.createCalls)
	}
}

func TestCreate_APICreateError(t *testing.T) {
	api := newFakeContainerAPI()
	api.createErr = errors.New("create failed")
	b := newTestBackend(t, api)

	if _, err := b.Create(context.Background(), baseApplecontainerSpec()); err == nil {
		t.Fatal("Create should propagate api.Create error")
	}
}

// ---------------------------------------------------------------------------
// Lifecycle.Destroy
// ---------------------------------------------------------------------------

func TestDestroy_DelegatesWithStrippedSlug(t *testing.T) {
	api := newFakeContainerAPI()
	b := newTestBackend(t, api)

	if err := b.Destroy(context.Background(), "applecontainer:raw123"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(api.destroyedIDs) != 1 || api.destroyedIDs[0] != "raw123" {
		t.Fatalf("api.Destroy ids = %v, want exactly [raw123] (slug stripped)", api.destroyedIDs)
	}
}

func TestDestroy_DelegatesBareID(t *testing.T) {
	api := newFakeContainerAPI()
	b := newTestBackend(t, api)

	if err := b.Destroy(context.Background(), "raw123"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(api.destroyedIDs) != 1 || api.destroyedIDs[0] != "raw123" {
		t.Fatalf("api.Destroy ids = %v, want exactly [raw123] (bare id passed through)", api.destroyedIDs)
	}
}

func TestDestroy_APIDestroyError(t *testing.T) {
	api := newFakeContainerAPI()
	api.destroyErr = errors.New("destroy failed")
	b := newTestBackend(t, api)

	if err := b.Destroy(context.Background(), "applecontainer:raw123"); err == nil {
		t.Fatal("Destroy should propagate api.Destroy error")
	}
}

// ---------------------------------------------------------------------------
// Executable.Exec
// ---------------------------------------------------------------------------

func TestExec_DelegatesWithStrippedSlug(t *testing.T) {
	api := newFakeContainerAPI()
	b := newTestBackend(t, api)
	req := exec.Request{Argv: []string{"echo", "hi"}}

	res, err := b.Exec(context.Background(), "applecontainer:raw456", req)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res != api.execResult {
		t.Fatalf("Exec result = %+v, want the api result %+v", res, api.execResult)
	}
	if len(api.execIDs) != 1 || api.execIDs[0] != "raw456" {
		t.Fatalf("api.Exec ids = %v, want exactly [raw456] (slug stripped)", api.execIDs)
	}
	if len(api.execReqs) != 1 {
		t.Fatalf("api.Exec reqs = %d, want 1", len(api.execReqs))
	}
}

func TestExec_APICreateExecError(t *testing.T) {
	api := newFakeContainerAPI()
	api.execErr = errors.New("exec failed")
	b := newTestBackend(t, api)

	if _, err := b.Exec(context.Background(), "applecontainer:raw456", exec.Request{Argv: []string{"x"}}); err == nil {
		t.Fatal("Exec should propagate api.Exec error")
	}
}

// ---------------------------------------------------------------------------
// Introspectable (not supported)
// ---------------------------------------------------------------------------

func TestIntrospectable_NotSupported(t *testing.T) {
	b := newTestBackend(t, newFakeContainerAPI())

	if _, err := b.Info(context.Background(), "id"); !errors.Is(err, role.ErrCapabilityNotSupported) {
		t.Fatalf("Info err = %v, want ErrCapabilityNotSupported", err)
	}
	if _, err := b.Stats(context.Background(), "id"); !errors.Is(err, role.ErrCapabilityNotSupported) {
		t.Fatalf("Stats err = %v, want ErrCapabilityNotSupported", err)
	}
}

// ---------------------------------------------------------------------------
// Registration (SPEC §6.3) — via a fresh registry so the shared Default is
// untouched.
// ---------------------------------------------------------------------------

func TestFactoryMetadata(t *testing.T) {
	f := factory()
	if f.Name != "applecontainer" {
		t.Fatalf("factory Name = %q, want applecontainer", f.Name)
	}
	if f.Priority != 20 {
		t.Fatalf("factory Priority = %d, want 20", f.Priority)
	}
	if f.Driver != spec.DriverApplecontainer {
		t.Fatalf("factory Driver = %q, want applecontainer", f.Driver)
	}
	want := role.CapabilitySet{Lifecycle: true, Executable: true, Introspectable: false}
	if f.Capabilities != want {
		t.Fatalf("factory Capabilities = %+v, want %+v", f.Capabilities, want)
	}
	if f.Available == nil {
		t.Fatal("factory Available must be non-nil")
	}
	if f.New == nil {
		t.Fatal("factory New must be non-nil")
	}
	// The real (non-injectable) predicate must be callable without panicking.
	_ = f.Available()
}

func TestSelect_ApplecontainerBackend(t *testing.T) {
	reg := backend.NewRegistry()
	f := factory()
	// Override availability so selection is deterministic on any GOOS/GOARCH
	// (the real predicate is platform-dependent).
	f.Available = func() bool { return true }
	if err := reg.Register(f); err != nil {
		t.Fatalf("Register: %v", err)
	}
	got, err := reg.Select(context.Background(), role.CapabilitySet{Lifecycle: true, Executable: true}, spec.DriverApplecontainer)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.Name != "applecontainer" {
		t.Fatalf("Select = %q, want applecontainer", got.Name)
	}
}

func TestSelect_ApplecontainerExposesNoIntrospect(t *testing.T) {
	reg := backend.NewRegistry()
	f := factory()
	f.Available = func() bool { return true }
	if err := reg.Register(f); err != nil {
		t.Fatalf("Register: %v", err)
	}
	_, err := reg.Select(context.Background(), role.CapabilitySet{Introspectable: true}, spec.DriverApplecontainer)
	if !errors.Is(err, backend.ErrNoAvailableBackend) {
		t.Fatalf("Select(introspectable) err = %v, want ErrNoAvailableBackend", err)
	}
}

// ---------------------------------------------------------------------------
// Session id slug round-trip
// ---------------------------------------------------------------------------

// TestStripSlug_NamespacedAndBare pins stripSlug: a `applecontainer:<internal>`
// id yields the raw internal id; a bare (non-namespaced) id is passed through
// unchanged.
func TestStripSlug_NamespacedAndBare(t *testing.T) {
	if got := stripSlug("applecontainer:abc123"); got != "abc123" {
		t.Fatalf("stripSlug(namespaced) = %q, want abc123", got)
	}
	if got := stripSlug("abc123"); got != "abc123" {
		t.Fatalf("stripSlug(bare) = %q, want abc123", got)
	}
}

// ---------------------------------------------------------------------------
// fileExistsReal (the default, non-injectable availability predicate)
// ---------------------------------------------------------------------------

// TestFileExistsReal pins the default os.Stat-based predicate: it reports true
// for a path that exists and false for one that does not.
func TestFileExistsReal(t *testing.T) {
	dir := t.TempDir()
	if !fileExistsReal(dir) {
		t.Fatalf("fileExistsReal(%q) = false, want true (existing dir)", dir)
	}
	missing := dir + "/does-not-exist"
	if fileExistsReal(missing) {
		t.Fatalf("fileExistsReal(%q) = true, want false (missing path)", missing)
	}
}

// TestFirstExisting pins firstExisting: it returns the first path the predicate
// accepts, or "" when none do (including an empty candidate list).
func TestFirstExisting(t *testing.T) {
	exists := func(p string) bool { return p == "/b" }
	if got := firstExisting([]string{"/a", "/b", "/c"}, exists); got != "/b" {
		t.Fatalf("firstExisting = %q, want /b (first match)", got)
	}
	if got := firstExisting([]string{"/a", "/c"}, exists); got != "" {
		t.Fatalf("firstExisting = %q, want \"\" (no match)", got)
	}
	if got := firstExisting(nil, exists); got != "" {
		t.Fatalf("firstExisting(nil) = %q, want \"\"", got)
	}
}

// TestAnyPathExists pins anyPathExists: true when any candidate path exists
// (e.g. the Homebrew path), false when none do.
func TestAnyPathExists(t *testing.T) {
	homebrew := existsAt("/opt/homebrew/bin/container")
	if !anyPathExists(containerBinaryPaths, homebrew) {
		t.Fatal("anyPathExists = false, want true (Homebrew candidate present)")
	}
	if anyPathExists(containerBinaryPaths, func(string) bool { return false }) {
		t.Fatal("anyPathExists = true, want false (no candidate present)")
	}
}

// TestResolveContainerBin pins resolveContainerBin: it always returns a
// non-empty path and it is always one of the candidate locations (a real
// installed binary when present, else containerBinDefault).
func TestResolveContainerBin(t *testing.T) {
	got := resolveContainerBin()
	if got == "" {
		t.Fatal("resolveContainerBin() = \"\", want a non-empty path")
	}
	if !slices.Contains(containerBinaryPaths, got) {
		t.Fatalf("resolveContainerBin() = %q, want one of %v", got, containerBinaryPaths)
	}
}

// TestFactoryNew_ConstructsBackend pins that the factory's New closure builds a
// backend over the real CLI seam without error. It only constructs the Backend
// (no child process is spawned, no /usr/local/bin/container is touched), so it
// is safe on any platform.
func TestFactoryNew_ConstructsBackend(t *testing.T) {
	b, err := factory().New(backend.Config{})
	if err != nil {
		t.Fatalf("factory().New: %v", err)
	}
	if b.Driver() != spec.DriverApplecontainer {
		t.Fatalf("factory-built backend Driver() = %q, want applecontainer", b.Driver())
	}
	if b.Name() != "applecontainer" {
		t.Fatalf("factory-built backend Name() = %q, want applecontainer", b.Name())
	}
}

// TestFactoryNew_ThreadsAppleContainerCLI pins that the factory wires the
// server-level APPLE_CONTAINER_CLI override (SPEC §7.15) from backend.Config
// into the constructed CLI seam: New(cfg) builds a backend whose cliAPI.bin
// equals the configured path, so Create/Exec/Destroy invoke it as argv[0]
// (auto-detect is only the fallback when the override is empty). A mutation
// that drops the config threading (ignoring cfg.AppleContainerCLI) fails here.
func TestFactoryNew_ThreadsAppleContainerCLI(t *testing.T) {
	b, err := factory().New(backend.Config{AppleContainerCLI: "/custom/bin/container"})
	if err != nil {
		t.Fatalf("factory().New: %v", err)
	}
	backend, ok := b.(*Backend)
	if !ok {
		t.Fatalf("factory-built backend is %T, want *Backend", b)
	}
	api, ok := backend.api.(*cliAPI)
	if !ok {
		t.Fatalf("factory-built backend api is %T, want *cliAPI", backend.api)
	}
	if api.bin != "/custom/bin/container" {
		t.Fatalf("cliAPI.bin = %q, want the configured APPLE_CONTAINER_CLI override", api.bin)
	}
}
