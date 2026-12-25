// Package applecontainer implements the built-in `applecontainer` backend
// (SPEC §7.12): a macOS/arm64 runtime driven through the external
// /usr/local/bin/container CLI (the Phase-1 seam; a future XPC seam is a
// roadmap item). The portable core (this file) is compiled on every GOOS and
// delegates all operations to the package-local `containerAPI` boundary; tests
// substitute fakeContainerAPI, so the backend logic is verifiable on any
// platform while the real CLI seam lives in cli.go and the platform runner in
// runner_darwin.go / runner_other.go.
package applecontainer

import (
	"context"
	"os"
	"runtime"
	"syscall"

	"github.com/teran/mcp-sandbox/domain/sandbox/exec"
	"github.com/teran/mcp-sandbox/domain/sandbox/role"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
	domainsession "github.com/teran/mcp-sandbox/domain/session"
	"github.com/teran/mcp-sandbox/infrastructure/backend"
)

const (
	// name is the backend name.
	name = "applecontainer"
	// priority orders selection (lower preferred; docker=0 is preferred).
	priority = 20
	// containerBinPath is the fixed /usr/local/bin/container binary the
	// applecontainer backend drives (SPEC §7.12). It mirrors sandboxExec for
	// the darwin/seatbelt backend. (The test package declares its own
	// `containerBinaryPath` constant of the same value; this production
	// constant exists so `go build ./...` does not depend on a _test.go symbol.)
	containerBinPath = "/usr/local/bin/container"
)

// runner is the boundary between the portable backend/CLI logic and the OS: it
// spawns a /usr/local/bin/container child. Tests substitute a fake runner; on
// darwin the real implementation wraps os/exec with Setpgid + kill(-pgid).
type runner interface {
	Start(ctx context.Context, ps ProcessSpec) (Process, error)
}

// ProcessSpec describes a child process to start.
type ProcessSpec struct {
	Argv []string
	Env  []string
	Dir  string
}

// Process is a started child. PGID identifies the process group so the backend
// can kill the whole tree; Wait blocks for completion and KillGroup sends a
// signal to the whole group (SPEC §7.12).
type Process interface {
	PGID() int
	Wait(ctx context.Context) (*Result, error)
	KillGroup(sig syscall.Signal) error
}

// Result is the outcome of a Wait: the exit code, captured stdout/stderr and
// whether the process was terminated by a signal.
type Result struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	Signaled bool
}

// Backend implements the sandbox role interfaces (role.Backend, Lifecycle,
// Executable) over the `container` CLI (SPEC §7.12). Introspection is not
// supported (the Apple Container runtime exposes no cgroup/VM inspect surface
// through this seam): Info/Stats return ErrCapabilityNotSupported.
type Backend struct {
	api containerAPI
	cfg config
}

// config holds the resolved backend settings.
type config struct {
	goos       string
	goarch     string
	fileExists func(string) bool
	euid       func() int
}

// Option configures an applecontainer backend at construction.
type Option func(*config)

// WithGOOS overrides the GOOS used by Available (runtime.GOOS by default). It
// exists so the availability decision is testable without a real OS.
func WithGOOS(goos string) Option {
	return func(c *config) { c.goos = goos }
}

// WithGOARCH overrides the GOARCH used by Available (runtime.GOARCH by
// default). It exists so the availability decision is testable without a real
// architecture.
func WithGOARCH(goarch string) Option {
	return func(c *config) { c.goarch = goarch }
}

// WithFileExists overrides the file-existence predicate used by Available
// (os.Stat by default).
func WithFileExists(f func(string) bool) Option {
	return func(c *config) { c.fileExists = f }
}

// WithEUID overrides the effective-uid predicate used by Available (os.Geteuid
// by default).
func WithEUID(f func() int) Option {
	return func(c *config) { c.euid = f }
}

// fileExistsReal reports whether a path exists on disk (default predicate).
func fileExistsReal(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// New returns an applecontainer backend over the given containerAPI and
// options. The containerAPI is the runtime seam (in production the CLI adapter
// newCLIAPI over the platform runner; in tests fakeContainerAPI). Optional
// Options (WithGOOS/WithGOARCH/WithFileExists/WithEUID) tune the lazy
// availability predicate.
func New(api containerAPI, opts ...Option) *Backend {
	cfg := config{
		goos:       runtime.GOOS,
		goarch:     runtime.GOARCH,
		fileExists: fileExistsReal,
		euid:       os.Geteuid,
	}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}

	return &Backend{api: api, cfg: cfg}
}

// Name returns the backend name.
func (b *Backend) Name() string { return name }

// Priority returns the backend priority.
func (b *Backend) Priority() int { return priority }

// Capabilities advertises that applecontainer implements Lifecycle and
// Executable but not Introspectable (SPEC §7.12).
func (b *Backend) Capabilities() role.CapabilitySet {
	return role.CapabilitySet{
		Lifecycle:      true,
		Executable:     true,
		Introspectable: false,
	}
}

// Driver reports the backend driver.
func (b *Backend) Driver() spec.Driver { return spec.DriverApplecontainer }

// Slug returns the namespacing slug of the backend's session ids (§7.8).
func (b *Backend) Slug() string { return "applecontainer" }

// Available reports whether the applecontainer backend is usable right now:
// GOOS must be darwin, GOARCH must be arm64, /usr/local/bin/container must
// exist, and the process must not run as root (the Apple Container runtime
// refuses uid 0, SPEC §7.12). It is evaluated lazily during backend selection,
// never at startup (A02/N35).
func (b *Backend) Available() bool {
	return b.cfg.goos == "darwin" && b.cfg.goarch == "arm64" &&
		b.cfg.fileExists(containerBinPath) && b.cfg.euid() != 0
}

// compile-time checks that Backend satisfies the role interfaces it advertises.
var (
	_ role.Backend        = (*Backend)(nil)
	_ role.Lifecycle      = (*Backend)(nil)
	_ role.Executable     = (*Backend)(nil)
	_ role.Introspectable = (*Backend)(nil)
)

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

// Create validates the spec fail-closed FIRST, then delegates the (valid) spec
// to api.Create and returns its id unchanged. An invalid spec (e.g. an empty
// image) is rejected by Validate before any side effect occurs.
func (b *Backend) Create(ctx context.Context, s spec.SandboxSpec) (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}

	return b.api.Create(ctx, s)
}

// Destroy strips the namespaced slug from the session id and delegates to
// api.Destroy. A bare (non-namespaced) id is passed through unchanged.
func (b *Backend) Destroy(ctx context.Context, id string) error {
	return b.api.Destroy(ctx, stripSlug(id))
}

// ---------------------------------------------------------------------------
// Executable
// ---------------------------------------------------------------------------

// Exec strips the namespaced slug from the session id and delegates to
// api.Exec, returning the result unchanged.
func (b *Backend) Exec(ctx context.Context, id string, req exec.Request) (*exec.Result, error) {
	return b.api.Exec(ctx, stripSlug(id), req)
}

// ---------------------------------------------------------------------------
// Introspectable (not supported)
// ---------------------------------------------------------------------------

// Info returns ErrCapabilityNotSupported — the applecontainer backend does not
// implement live introspection (SPEC §7.12). Never a stub.
func (b *Backend) Info(_ context.Context, _ string) (any, error) {
	return nil, role.ErrCapabilityNotSupported
}

// Stats returns ErrCapabilityNotSupported — same rationale as Info.
func (b *Backend) Stats(_ context.Context, _ string) (any, error) {
	return nil, role.ErrCapabilityNotSupported
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// stripSlug extracts the raw backend id from a session id. Under the
// namespaced-sandbox-id design (§7.8) the session id is `slug:internalID`
// (e.g. "applecontainer:<internal>"); the backend keys its operations by the
// raw internal id, so the "applecontainer:" slug is stripped before the
// delegation. A bare (non-namespaced) id is passed through unchanged.
func stripSlug(id string) string {
	if n, err := domainsession.ParseNamespacedID(id); err == nil {
		return n.Internal
	}

	return id
}

// ---------------------------------------------------------------------------
// Registration (SPEC §6.3)
// ---------------------------------------------------------------------------

// platformAvailable is the real, non-injectable availability predicate used by
// the factory. It is evaluated lazily during backend selection, never at
// startup (A02/N35).
func platformAvailable() bool {
	return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" &&
		fileExistsReal(containerBinPath) && os.Geteuid() != 0
}

// factory returns the backend.Factory for the applecontainer backend.
// Available uses the real platform predicate; New constructs a backend over the
// CLI seam (newCLIAPI) driven by the platform runner (newRunner,
// build-tag-selected), writing tmpfs env-files under os.TempDir().
func factory() backend.Factory {
	return backend.Factory{
		Name:         name,
		Priority:     priority,
		Driver:       spec.DriverApplecontainer,
		Capabilities: role.CapabilitySet{Lifecycle: true, Executable: true, Introspectable: false},
		Available:    platformAvailable,
		New: func(_ backend.Config) (role.Backend, error) {
			return New(newCLIAPI(newRunner(), os.TempDir())), nil
		},
	}
}

// init registers the applecontainer backend into the shared registry (SPEC
// §6.3). The backend is blank-imported in cmd/mcp-sandbox so this runs on
// startup.
func init() {
	_ = backend.Register(factory())
}
