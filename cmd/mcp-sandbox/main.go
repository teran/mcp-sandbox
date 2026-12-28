// Command mcp-sandbox is the composition root of the mcp-sandbox MCP server
// (Local, stdio-only). It performs local wiring only at startup (A02/N35):
// flags, config load, logger, banner, layer composition and transport start.
// No outbound/upstream calls happen here.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/teran/mcp-sandbox/application/config"
	applicationprofile "github.com/teran/mcp-sandbox/application/profile"
	"github.com/teran/mcp-sandbox/application/tools/def"
	sandboxtool "github.com/teran/mcp-sandbox/application/tools/sandbox"
	"github.com/teran/mcp-sandbox/infrastructure/backend"
	// Blank-import the concrete backends so each init() registers it into
	// backend.Default (SPEC §6.3). Without this the registry is missing those
	// backends/drivers and the capability dispatch fails with
	// ErrNoAvailableBackend (or "unknown driver" for a profile that selects
	// one).
	_ "github.com/teran/mcp-sandbox/infrastructure/backend/applecontainer"
	_ "github.com/teran/mcp-sandbox/infrastructure/backend/darwin"
	_ "github.com/teran/mcp-sandbox/infrastructure/backend/docker"
	"github.com/teran/mcp-sandbox/infrastructure/logging"
	mcpserver "github.com/teran/mcp-sandbox/infrastructure/mcp"
)

// Build metadata, embedded via ldflags (B02).
var (
	appName       = "mcp-sandbox"
	appVersion    = "dev"
	appCommitHash = "unknown"
	appTimestamp  = "unknown"
)

// exit is the process-exit function. It is a variable so tests can substitute
// it instead of terminating the test binary.
var exit = os.Exit

func main() {
	// Wire signal handling so SIGINT/SIGTERM cancel the run context. This lets
	// serve() reach its shutdown-teardown path (DestroyAll) instead of the
	// process being torn down with orphaned sandbox sessions left behind
	// (FEEDBACK: orphaned `sleep 2147483647` keep-alives).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	exit(run(ctx, os.Args[1:], os.Stderr))
}

// Process exit codes. flag.Parse mirrors the standard library's convention of
// exiting with status 2 on a usage/parse error.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// run performs the composition-root wiring and starts the stdio transport. It
// returns a process exit code. It is separated from main for testability.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet(appName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	cfg, err := config.Load()
	if err != nil {
		return fail(stderr, "%s: %v\n", appName, err)
	}
	if err := cfg.Validate(); err != nil {
		return fail(stderr, "%s: %v\n", appName, err)
	}

	logger, err := logging.New(logging.Options{
		Level:    cfg.LogLevel,
		Filename: cfg.LogFilename,
		Format:   cfg.LogFormat,
	})
	if err != nil {
		return fail(stderr, "%s: %v\n", appName, err)
	}
	defer func() { _ = logger.Close() }()

	if logger.Enabled() {
		logger.Banner(appName, appVersion, appCommitHash, appTimestamp)
		// Resolved-config summary at debug (gated behind LOG_LEVEL=debug/trace).
		// Never logs secrets or the full argv; only non-sensitive settings.
		logger.WithField("sandbox_profiles_dir", cfg.SandboxProfilesDir).
			WithField("allow_dirs_count", len(cfg.AllowDirs)).
			WithField("docker_host", cfg.DockerHost).
			Debug("config resolved")
	}

	// mcp-sandbox is stdio-only (Local): always start the stdio transport.
	return serve(ctx, logger, cfg, newStdioTransport())
}

// fail writes an error message to stderr and returns a failure exit code. The
// write error is deliberately ignored: there is nothing to do if stderr itself
// fails.
func fail(stderr io.Writer, format string, args ...any) int {
	_, _ = fmt.Fprintf(stderr, format, args...)

	return 1
}

// newStdioTransport returns the stdio transport. It is a variable so tests can
// substitute a deterministic transport.
var newStdioTransport = func() mcp.Transport { return &mcp.StdioTransport{} }

// newService constructs the sandbox MCP service: lazy backend selection +
// session manager, plus the read-on-demand operator-authored profile store
// (Phase 7). It is a variable so tests can substitute it (mirrors
// newStdioTransport). The store reads + parses + validates the profiles
// directory fresh on every Get/List call, so there is NO startup preload here
// (A02/N35): even a broken/unparsable profiles dir composes a working server,
// and errors surface lazily on the first profile tool call.
var newService = func(cfg *config.Config, _ *logging.Logger) *mcpserver.Service {
	svc := mcpserver.NewService(backend.Default, backend.Config{
		DockerHost:        cfg.DockerHost,
		DockerConfig:      cfg.DockerConfig,
		AppleContainerCLI: cfg.AppleContainerCLI,
		AllowDirs:         cfg.AllowDirs,
		AllowSymlinks:     cfg.AllowSymlinks,
	})
	svc.SetProfileStore(applicationprofile.New(cfg.SandboxProfilesDir))

	return svc
}

// buildServer composes the sandbox service (lazy backend selection + session
// manager), the declarative tool definitions, the handler-wrapper dependencies
// and the go-sdk MCP server. It performs local wiring only — no outbound calls
// happen here (A02/N35); the backend is selected lazily on the first tool call.
// It also returns the service so the caller can own the shutdown-teardown hook
// (DestroyAll) — the go-sdk mcp.Server has no Close/Shutdown, only Run.
func buildServer(cfg *config.Config, logger *logging.Logger) (*mcp.Server, *mcpserver.Service) {
	svc := newService(cfg, logger)
	deps := mcpserver.HandlerDependencies(logger)

	// Compute the statically-registered tool surface once and log it (L10/L11):
	// every tool is static/always present. No-op when logging is disabled (L02).
	// Local wiring only — no outbound request (A02/N35).
	tools := mcpserver.BuildTools(svc, sandboxtool.WithLoggingEnabled(logger.Enabled()))

	// Map the application-layer ToolDefs to the minimal logging surface view
	// (Name+Title) so infrastructure/logging does not depend on application
	// (SPEC §6.1) — the composition root (cmd) owns this cross-layer mapping.
	logger.LogToolSurface(toToolSurface(tools))

	return mcpserver.NewServer(
		&mcp.Implementation{Name: appName, Version: appVersion},
		logger,
		tools,
		deps,
	), svc
}

// toToolSurface maps the application-layer tool definitions onto the logging
// layer's minimal surface identity (SPEC §6.1: infrastructure must not import
// application). Only Name+Title are needed for the L10/L11 startup surface log.
func toToolSurface(tools []*def.ToolDef) []logging.ToolSurface {
	entries := make([]logging.ToolSurface, 0, len(tools))
	for _, tool := range tools {
		entries = append(entries, logging.ToolSurface{Name: tool.Name, Title: tool.Title})
	}

	return entries
}

// shutdownTeardown is the minimal sandbox-service capability serve needs at
// shutdown: destroy every live session. It is a parameter (not a return value)
// so go-arch-lint's layer edges hold and it stays testable via injection.
type shutdownTeardown interface {
	DestroyAll(ctx context.Context) error
}

// destroyAll tears down every sandbox session. It is a variable so tests can
// observe/substitute the teardown hook (mirrors newStdioTransport) without
// importing backend/domain types into the cmd layer.
var destroyAll = func(svc shutdownTeardown, ctx context.Context) error {
	return svc.DestroyAll(ctx)
}

// serve starts the MCP server over the given transport and blocks until the
// context is cancelled or the transport ends. On every exit path it invokes the
// shutdown-teardown hook (DestroyAll) so live sandbox sessions are not orphaned
// when the process stops (FEEDBACK: orphaned `sleep 2147483647` keep-alives).
func serve(ctx context.Context, logger *logging.Logger, cfg *config.Config, transport mcp.Transport) (code int) {
	server, svc := buildServer(cfg, logger)

	// Shutdown-teardown guarantee: destroy every sandbox session on ALL exit
	// paths — clean transport end, server error, or context cancellation
	// (signal). context.WithoutCancel keeps the teardown running even when the
	// parent context was cancelled by a signal. A teardown that fails to clean
	// up would leave orphaned sessions behind, so it surfaces as a non-zero
	// exit code (code = 1) instead of being silently swallowed.
	defer func() {
		if err := destroyAll(svc, context.WithoutCancel(ctx)); err != nil {
			logger.WithField("error", err).Error("shutdown teardown failed")
			code = 1
		}
	}()

	err := server.Run(ctx, transport)
	// Clean exits: nil error (clean transport end), or the context being
	// cancelled/timing out (signal, our own deadline). Anything else is a
	// server failure.
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 0
	}
	logger.WithField("error", err).Error("server terminated")

	return 1
}
