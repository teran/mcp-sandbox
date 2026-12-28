package docker

// TOCTOU-integrity tests for the docker backend's host-path verification
// (Slice 4, SPEC §6.11 G / §7.2 / S04). The ALLOW_DIRS *containment* decision
// moved up to EnforceHardening at the Service level, but the backend RETAINS
// its EvalSymlinks + open-then-verify TOCTOU integrity: a host path must still
// resolve, and its post-open identity must match what EvalSymlinks reported.
// These tests pin that retained behaviour so a future refactor cannot strip it.

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestVerifyHostPath_NonExistentRejected pins that EvalSymlinks still runs: a
// source that does not exist cannot resolve and is rejected before any mount is
// produced.
func TestVerifyHostPath_NonExistentRejected(t *testing.T) {
	b := newBackend(newFakeClient())
	if err := b.verifyHostPath(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("non-existent host path must be rejected (EvalSymlinks)")
	}
}

// TestVerifyHostPath_EmptyRejected pins the empty-path guard is retained.
func TestVerifyHostPath_EmptyRejected(t *testing.T) {
	b := newBackend(newFakeClient())
	if err := b.verifyHostPath("   "); err == nil {
		t.Fatal("empty/blank host path must be rejected")
	}
}

// TestVerifyHostPath_ExistingDirAccepted pins that an existing host directory
// passes verification even though the backend no longer enforces an ALLOW_DIRS
// root set (containment is at the Service level now).
func TestVerifyHostPath_ExistingDirAccepted(t *testing.T) {
	b := newBackend(newFakeClient())
	dir := t.TempDir()
	if err := b.verifyHostPath(dir); err != nil {
		t.Fatalf("existing dir must pass host-path verification: %v", err)
	}
}

// TestVerifyHostPath_SymlinkOpenThenVerify pins the open-then-verify step: a
// symlink resolving to an existing target passes the identity check (the opened
// file re-resolves to the same real path EvalSymlinks reported).
func TestVerifyHostPath_SymlinkOpenThenVerify(t *testing.T) {
	b := newBackend(newFakeClient())

	realDir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	if err := b.verifyHostPath(link); err != nil {
		t.Fatalf("symlink resolving to an existing target must pass open-then-verify: %v", err)
	}
}

// TestVerifyHostPath_AllowSymlinksFastPath pins the allowSymlinks=true
// fast-path (SPEC §7.2): when the operator opts into following symlinks, the
// backend returns after EvalSymlinks confirms the path resolves and skips
// open-then-verify.
func TestVerifyHostPath_AllowSymlinksFastPath(t *testing.T) {
	b := newBackend(newFakeClient(), WithAllowSymlinks(true))

	realDir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	if err := b.verifyHostPath(link); err != nil {
		t.Fatalf("allowSymlinks=true must accept a symlink path: %v", err)
	}
	if err := b.verifyHostPath(realDir); err != nil {
		t.Fatalf("allowSymlinks=true must accept a real dir: %v", err)
	}
}

// TestOpenNoFollow_RejectsSymlink pins the O_NOFOLLOW behaviour (S04, SPEC
// §7.2): a path whose final component is a symlink must be rejected (ELOOP)
// instead of silently followed — this is what defeats the TOCTOU swap.
func TestOpenNoFollow_RejectsSymlink(t *testing.T) {
	realDir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	f, err := openNoFollow(link)
	if err == nil {
		f.Close()
		t.Fatal("openNoFollow must reject a symlink final component (O_NOFOLLOW)")
	}
}

// TestOpenNoFollow_AcceptsDir pins the directory edge case: mount sources are
// directories, and O_NOFOLLOW must NOT reject a real directory — only a symlink
// final component is refused.
func TestOpenNoFollow_AcceptsDir(t *testing.T) {
	dir := t.TempDir()
	f, err := openNoFollow(dir)
	if err != nil {
		t.Fatalf("openNoFollow must accept a real directory: %v", err)
	}
	defer f.Close()
}

// TestVerifyIdentity_SameFile pins the identity happy path: an opened fd and a
// stat of the same path share (dev, ino), so verification passes.
func TestVerifyIdentity_SameFile(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := verifyIdentity(f, dir); err != nil {
		t.Fatalf("same object must match identity: %v", err)
	}
}

// TestVerifyIdentity_DifferentObject pins the TOCTOU mismatch branch: when the
// opened fd and the post-open stat of the path refer to DIFFERENT objects the
// (dev, ino) identity differs and verification rejects — the check that defeats
// a path swap between open and verify.
func TestVerifyIdentity_DifferentObject(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()

	f, err := os.Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := verifyIdentity(f, b); err == nil {
		t.Fatal("opened fd and a different path must fail identity verification (TOCTOU)")
	}
}

// TestSameIdentity covers the pure identity predicate exhaustively so a
// mutation of the boolean logic (&& -> ||, or a dropped operand) is caught.
func TestSameIdentity(t *testing.T) {
	base := &syscall.Stat_t{Dev: 10, Ino: 100}

	cases := []struct {
		name string
		fst  *syscall.Stat_t
		sst  *syscall.Stat_t
		want bool
	}{
		{"identical", base, base, true},
		{"same dev diff ino", base, &syscall.Stat_t{Dev: 10, Ino: 200}, false},
		{"diff dev same ino", base, &syscall.Stat_t{Dev: 20, Ino: 100}, false},
		{"diff dev diff ino", base, &syscall.Stat_t{Dev: 20, Ino: 200}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameIdentity(tc.fst, tc.sst); got != tc.want {
				t.Fatalf("sameIdentity(%+v, %+v) = %v, want %v", tc.fst, tc.sst, got, tc.want)
			}
		})
	}
}
