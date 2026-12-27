//go:build darwin

package applecontainer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
)

// realRunner spawns /usr/local/bin/container children on macOS via os/exec.
// Each child is started in its own process group (Setpgid) so the backend can
// kill the whole tree with kill(-pgid, SIGKILL) (SPEC §7.12).
type realRunner struct{}

// newRunner returns the platform runner: the real os/exec wrapper on darwin.
func newRunner() runner { return realRunner{} }

// Start builds the exec.Cmd from the ProcessSpec and starts it. Output is
// captured to internal buffers (drained concurrently by os/exec on its own
// goroutines, so large outputs never deadlock the pipe) and carried in the
// Result returned by Wait.
func (realRunner) Start(_ context.Context, ps ProcessSpec) (Process, error) {
	if len(ps.Argv) == 0 {
		return nil, fmt.Errorf("applecontainer: empty argv")
	}

	cmd := &exec.Cmd{
		Path: ps.Argv[0],
		Args: ps.Argv,
		Env:  ps.Env,
		Dir:  ps.Dir,
		SysProcAttr: &syscall.SysProcAttr{
			// Start the child in its own process group so Destroy/Exec can kill
			// the whole tree with kill(-pgid, SIGKILL).
			Setpgid: true,
		},
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("applecontainer: start %q: %w", ps.Argv[0], err)
	}

	return &osProcess{
		cmd:    cmd,
		pgid:   cmd.Process.Pid,
		stdout: &stdout,
		stderr: &stderr,
	}, nil
}

// osProcess is the applecontainer Process: it tracks the exec.Cmd and its
// process group id (the leader pid), and kills/waits on the group.
type osProcess struct {
	cmd            *exec.Cmd
	pgid           int
	stdout, stderr *bytes.Buffer

	// waitOnce ensures the single cmd.Wait goroutine is started exactly once,
	// and `done`/`waitErr`/`result` are shared across all Wait callers. os/exec
	// panics with "Wait was already called" if cmd.Wait runs twice; Wait can be
	// invoked from multiple paths (the CLI run + a follow-up reap), so the
	// result is computed once and `done` closes only after waitErr/result are
	// written, establishing the happens-before needed to read them race-free.
	waitOnce sync.Once
	done     chan struct{}
	waitErr  error
	result   *Result
}

// PGID returns the process group id (the leader pid).
func (p *osProcess) PGID() int { return p.pgid }

// KillGroup signals the whole process group, idempotently: a missing group
// (ESRCH) is returned as-is so the caller can treat it as a no-op.
func (p *osProcess) KillGroup(sig syscall.Signal) error {
	return syscall.Kill(-p.pgid, sig)
}

// Wait blocks until the child exits or ctx is cancelled. On cancellation it
// SIGKILLs the whole process group, reaps it, and returns ctx.Err(). On a
// normal exit it returns the exit code and captured output. Wait is safe to
// call concurrently: cmd.Wait runs exactly once, shared by all callers.
func (p *osProcess) Wait(ctx context.Context) (*Result, error) {
	// Start the single cmd.Wait goroutine exactly once. Later Wait callers
	// reuse the shared done/waitErr/result (happens-before via close(done)).
	p.waitOnce.Do(func() {
		p.done = make(chan struct{})
		go func() {
			err := p.cmd.Wait()
			p.waitErr = err
			if err == nil {
				p.result = &Result{ExitCode: 0, Stdout: p.stdout.Bytes(), Stderr: p.stderr.Bytes()}
			} else {
				if ee, ok := errors.AsType[*exec.ExitError](err); ok {
					if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
						p.result = &Result{
							ExitCode: ws.ExitStatus(),
							Stdout:   p.stdout.Bytes(),
							Stderr:   p.stderr.Bytes(),
							Signaled: ws.Signaled(),
						}
					}
				}
			}
			close(p.done)
		}()
	})

	select {
	case <-p.done:
		if p.waitErr != nil && p.result == nil {
			return nil, p.waitErr
		}

		return p.result, nil
	case <-ctx.Done():
		// Hard-kill the whole group and reap exactly once (cmd.Wait runs once).
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
		<-p.done

		return nil, ctx.Err()
	}
}
