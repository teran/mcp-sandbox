// Package applecontainer pins the built-in applecontainer driver builder
// (SPEC §6.11/§7.11): buildApplecontainer decodes the opaque `options`
// yaml.Node carried in driver.Context into its own typed applecontainer options
// and produces a spec.SandboxSpec. It mirrors the docker builder (buildDocker)
// for the common projection — friendly-unit cgroup conversion (cpu_cores/
// memory_gb) with raw-value precedence, MemorySwap defaulting to Memory,
// cwd-first mount honouring cwd.mode, non-root user override of the policy user,
// and hardening always from the immutable policy — while additionally declaring
// a REDUCED-POSTURE marker: a full Linux VM does not positively enforce
// cap-drop / cgroup-quotas / no-new-privileges / tmpfs at the guest-kernel
// boundary (SPEC §7.15), so those are declared REDUCED even though the CLI emits
// flags for some of them. Unknown option keys fail closed.
package applecontainer

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/teran/mcp-sandbox/domain/sandbox/driver"
	domainprofile "github.com/teran/mcp-sandbox/domain/sandbox/profile"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
)

// applecontainerValidIsolation returns a server-enforced Isolation that
// satisfies spec.Validate (non-root user, bridge network, bounded resources,
// hardening).
func applecontainerValidIsolation() spec.Isolation {
	return spec.Isolation{
		ReadOnlyRootfs:  true,
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		Seccomp:         spec.SeccompDefault,
		User:            spec.UIDGID{UID: 1000, GID: 1000},
		PidsLimit:       512,
		Memory:          512 << 20,
		MemorySwap:      1024 << 20,
		NanoCPUs:        1e9,
		NetworkMode:     spec.NetworkBridge,
		TmpfsWorkdir:    true,
		AutoRemove:      true,
	}
}

// applecontainerCtx builds a driver.Context for the applecontainer builder from
// a raw options YAML document. The default context uses a read-only cwd, a
// "/home/user/proj" session cwd and a default bash shell.
func applecontainerCtx(t *testing.T, optsYAML string) driver.Context {
	t.Helper()

	return applecontainerCtxFull(t, optsYAML, applecontainerValidIsolation(), domainprofile.CwdConfig{Mode: "ro"})
}

// applecontainerCtxFull is applecontainerCtx with the policy and cwd config
// injectable so tests can vary the immutable policy and the cwd mount
// mode/target.
func applecontainerCtxFull(t *testing.T, optsYAML string, pol spec.Isolation, cwd domainprofile.CwdConfig) driver.Context {
	t.Helper()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(optsYAML), &n); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	return driver.Context{
		Name:        "default",
		Description: "the default profile",
		Cwd:         cwd,
		Shell:       "bash",
		Options:     driver.NewOptions(&n),
		Policy:      pol,
		Params:      domainprofile.Params{Cwd: "/home/user/proj"},
	}
}

// validApplecontainerOptions is the full applecontainer options document,
// mirroring the docker fixture for the shared projection.
const validApplecontainerOptions = `image: docker.io/library/alpine:3.20
env:
  A: "1"
mounts:
  - source: /data
    target: /data
    read_only: true
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  memory_swap: 536870912
  pids_limit: 256
  ulimits:
    - name: nofile
      soft: 1024
      hard: 1024
user:
  uid: 1000
  gid: 1000
sudo: never
`

// TestBuildApplecontainer_FullOptions pins the full applecontainer projection:
// image, env, cwd-first mount + profile mounts, network.mode, cgroups, non-root
// user, sudo, shell, secrets/client-session passthrough and hardening from the
// policy.
func TestBuildApplecontainer_FullOptions(t *testing.T) {
	pol := applecontainerValidIsolation()
	secrets := []spec.SecretRef{{Name: "token", Value: "topsecret"}}
	ctx := applecontainerCtxFull(t, validApplecontainerOptions, pol, domainprofile.CwdConfig{Mode: "ro"})
	ctx.Params.Secrets = secrets
	ctx.Params.ClientSessionID = "opencode-sess-9"

	sp, err := buildApplecontainer(ctx)
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}

	if sp.Driver != spec.DriverApplecontainer {
		t.Fatalf("Driver = %q, want applecontainer", sp.Driver)
	}
	if sp.Image != "docker.io/library/alpine:3.20" {
		t.Fatalf("Image = %q", sp.Image)
	}
	if sp.Env["A"] != "1" {
		t.Fatalf("Env = %+v, want profile env", sp.Env)
	}
	if sp.WorkingDir != "/home/user/proj" {
		t.Fatalf("WorkingDir = %q, want session cwd 1:1", sp.WorkingDir)
	}
	// Mounts: cwd first, then the profile mount.
	if len(sp.Mounts) != 2 {
		t.Fatalf("Mounts = %+v, want cwd + profile mount", sp.Mounts)
	}
	cwd := sp.Mounts[0]
	if cwd.Source != "/home/user/proj" || cwd.Target != "/home/user/proj" || !cwd.ReadOnly {
		t.Fatalf("cwd mount = %+v, want 1:1 read-only", cwd)
	}
	m := sp.Mounts[1]
	if m.Source != "/data" || m.Target != "/data" || !m.ReadOnly {
		t.Fatalf("profile mount = %+v", m)
	}
	if sp.Network.Mode != spec.NetworkBridge || sp.Isolation.NetworkMode != spec.NetworkBridge {
		t.Fatalf("network = %+v / isolation %q, want bridge", sp.Network, sp.Isolation.NetworkMode)
	}
	assertApplecontainerResourcesNetwork(t, &sp)
	assertApplecontainerIdentityAndPassthrough(t, &sp)
	// Hardening fields all come from the policy.
	assertApplecontainerHardeningFromPolicy(t, &sp, pol)

	if err := sp.Validate(); err != nil {
		t.Fatalf("built spec must validate: %v", err)
	}
	if err := spec.EnforceHardening(pol, &sp, []string{"/home/user/proj", "/data"}); err != nil {
		t.Fatalf("EnforceHardening: %v", err)
	}
}

// assertApplecontainerIdentityAndPassthrough asserts the non-resource fields of
// the full applecontainer projection: non-root user, sudo, shell, secrets/
// client-session passthrough and the zero Sandbox block.
func assertApplecontainerIdentityAndPassthrough(t *testing.T, sp *spec.SandboxSpec) {
	t.Helper()
	if sp.UIDGID.UID != 1000 || sp.UIDGID.GID != 1000 {
		t.Fatalf("UIDGID = %+v, want profile 1000:1000", sp.UIDGID)
	}
	if sp.Sudo != spec.SudoNever {
		t.Fatalf("Sudo = %q, want never", sp.Sudo)
	}
	if sp.Shell != "bash" {
		t.Fatalf("Shell = %q, want bash", sp.Shell)
	}
	if len(sp.Secrets) != 1 || sp.Secrets[0].Value != "topsecret" {
		t.Fatalf("Secrets = %+v, want passed through", sp.Secrets)
	}
	if sp.ClientSessionID != "opencode-sess-9" {
		t.Fatalf("ClientSessionID = %q", sp.ClientSessionID)
	}
	if sp.Profile != "default" {
		t.Fatalf("Profile = %q, want default (from driver.Context.Name)", sp.Profile)
	}
	// applecontainer emits a zero Sandbox block (like docker).
	if sp.Sandbox.SBPL != "" || len(sp.Sandbox.MachLookups) != 0 || len(sp.Sandbox.Sysctls) != 0 {
		t.Fatalf("Sandbox = %+v, want zero for applecontainer", sp.Sandbox)
	}
}

// assertApplecontainerHardeningFromPolicy verifies every immutable hardening
// field equals pol.
func assertApplecontainerHardeningFromPolicy(t *testing.T, sp *spec.SandboxSpec, pol spec.Isolation) {
	t.Helper()
	if sp.Isolation.ReadOnlyRootfs != pol.ReadOnlyRootfs {
		t.Errorf("ReadOnlyRootfs = %v, want %v (from pol)", sp.Isolation.ReadOnlyRootfs, pol.ReadOnlyRootfs)
	}
	if sp.Isolation.NoNewPrivileges != pol.NoNewPrivileges {
		t.Errorf("NoNewPrivileges = %v, want %v", sp.Isolation.NoNewPrivileges, pol.NoNewPrivileges)
	}
	if sp.Isolation.Seccomp != pol.Seccomp {
		t.Errorf("Seccomp = %q, want %q", sp.Isolation.Seccomp, pol.Seccomp)
	}
	if sp.Isolation.User != pol.User {
		t.Errorf("Isolation.User = %+v, want pol %+v", sp.Isolation.User, pol.User)
	}
	if sp.Isolation.TmpfsWorkdir != pol.TmpfsWorkdir {
		t.Errorf("TmpfsWorkdir = %v, want %v", sp.Isolation.TmpfsWorkdir, pol.TmpfsWorkdir)
	}
	if sp.Isolation.AutoRemove != pol.AutoRemove {
		t.Errorf("AutoRemove = %v, want %v", sp.Isolation.AutoRemove, pol.AutoRemove)
	}
	if !hasApplecontainerCapDropAll(sp.Isolation.CapDrop) {
		t.Errorf("CapDrop = %v, want ALL from pol", sp.Isolation.CapDrop)
	}
}

func hasApplecontainerCapDropAll(caps []string) bool {
	for _, c := range caps {
		if strings.EqualFold(c, "ALL") {
			return true
		}
	}

	return false
}

// assertApplecontainerResourcesNetwork asserts the profile-owned resource/network
// fields of a built applecontainer spec.
func assertApplecontainerResourcesNetwork(t *testing.T, sp *spec.SandboxSpec) {
	t.Helper()
	if sp.Isolation.NanoCPUs != 1e9 ||
		sp.Isolation.Memory != 536870912 ||
		sp.Isolation.MemorySwap != 536870912 ||
		sp.Isolation.PidsLimit != 256 {
		t.Fatalf("cgroups = NanoCPUs %d Memory %d Swap %d Pids %d",
			sp.Isolation.NanoCPUs, sp.Isolation.Memory, sp.Isolation.MemorySwap, sp.Isolation.PidsLimit)
	}
	if len(sp.Isolation.Ulimits) != 1 || sp.Isolation.Ulimits[0].Soft != 1024 {
		t.Fatalf("ulimits = %+v", sp.Isolation.Ulimits)
	}
}

// TestBuildApplecontainer_FriendlyUnits pins the friendly-unit conversion:
// cpu_cores -> NanoCPUs and memory_gb -> Memory, with MemorySwap defaulted to
// Memory.
func TestBuildApplecontainer_FriendlyUnits(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  cpu_cores: 4
  memory_gb: 8
  pids_limit: 256
sudo: never
`
	sp, err := buildApplecontainer(applecontainerCtx(t, yaml))
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Isolation.NanoCPUs != int64(4*1_000_000_000) {
		t.Fatalf("NanoCPUs = %d, want %d", sp.Isolation.NanoCPUs, int64(4*1_000_000_000))
	}
	if sp.Isolation.Memory != int64(8*1024*1024*1024) {
		t.Fatalf("Memory = %d, want %d", sp.Isolation.Memory, int64(8*1024*1024*1024))
	}
	if sp.Isolation.MemorySwap != sp.Isolation.Memory {
		t.Fatalf("MemorySwap = %d, want defaulted to Memory %d", sp.Isolation.MemorySwap, sp.Isolation.Memory)
	}
	if sp.Isolation.PidsLimit != 256 {
		t.Fatalf("PidsLimit = %d, want 256", sp.Isolation.PidsLimit)
	}
	if err := sp.Validate(); err != nil {
		t.Fatalf("spec must validate: %v", err)
	}
}

// TestBuildApplecontainer_RawTakesPrecedence pins that the raw cgroup keys
// (nano_cpus/memory) take precedence over the friendly units when both are set.
func TestBuildApplecontainer_RawTakesPrecedence(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  cpu_cores: 4
  memory_gb: 8
  nano_cpus: 2000000000
  memory: 1073741824
  pids_limit: 256
sudo: never
`
	sp, err := buildApplecontainer(applecontainerCtx(t, yaml))
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Isolation.NanoCPUs != int64(2_000_000_000) {
		t.Fatalf("NanoCPUs = %d, want %d (raw precedence)", sp.Isolation.NanoCPUs, int64(2_000_000_000))
	}
	if sp.Isolation.Memory != int64(1_073_741_824) {
		t.Fatalf("Memory = %d, want %d (raw precedence)", sp.Isolation.Memory, int64(1_073_741_824))
	}
	if sp.Isolation.MemorySwap != sp.Isolation.Memory {
		t.Fatalf("MemorySwap = %d, want defaulted to Memory %d", sp.Isolation.MemorySwap, sp.Isolation.Memory)
	}
}

// TestBuildApplecontainer_MemorySwapDefaultsToMemory pins that when only raw
// Memory is set (no memory_swap) MemorySwap defaults to Memory.
func TestBuildApplecontainer_MemorySwapDefaultsToMemory(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
`
	sp, err := buildApplecontainer(applecontainerCtx(t, yaml))
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Isolation.MemorySwap != sp.Isolation.Memory {
		t.Fatalf("MemorySwap = %d, want Memory %d", sp.Isolation.MemorySwap, sp.Isolation.Memory)
	}
	if err := sp.Validate(); err != nil {
		t.Fatalf("spec must validate: %v", err)
	}
}

// TestBuildApplecontainer_ExplicitMemorySwapPreserved pins that an explicit
// memory_swap larger than memory survives the defaulting.
func TestBuildApplecontainer_ExplicitMemorySwapPreserved(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  memory_swap: 1073741824
  pids_limit: 256
sudo: never
`
	sp, err := buildApplecontainer(applecontainerCtx(t, yaml))
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if want := int64(1_073_741_824); sp.Isolation.MemorySwap != want {
		t.Fatalf("MemorySwap = %d, want preserved %d", sp.Isolation.MemorySwap, want)
	}
}

// TestBuildApplecontainer_ProfileOverridesPolicyResources pins that
// profile-owned resources (NanoCPUs/Memory/MemorySwap/PidsLimit/Ulimits/
// NetworkMode) override the immutable policy, while hardening stays from the
// policy.
func TestBuildApplecontainer_ProfileOverridesPolicyResources(t *testing.T) {
	pol := applecontainerValidIsolation()
	pol.NanoCPUs = 1e9
	pol.Memory = 512 << 20
	pol.MemorySwap = 512 << 20
	pol.PidsLimit = 256
	pol.Ulimits = []spec.Ulimit{{Name: "nofile", Soft: 1024, Hard: 1024}}

	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: none
cgroups:
  nano_cpus: 2000000000
  memory: 1073741824
  memory_swap: 2147483648
  pids_limit: 512
  ulimits:
    - name: nofile
      soft: 2048
      hard: 2048
sudo: never
`
	ctx := applecontainerCtxFull(t, yaml, pol, domainprofile.CwdConfig{Mode: "ro"})
	sp, err := buildApplecontainer(ctx)
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Isolation.NanoCPUs != 2e9 {
		t.Fatalf("NanoCPUs = %d, want profile 2e9", sp.Isolation.NanoCPUs)
	}
	if sp.Isolation.Memory != 1<<30 {
		t.Fatalf("Memory = %d, want profile 1GiB", sp.Isolation.Memory)
	}
	if sp.Isolation.MemorySwap != 2<<30 {
		t.Fatalf("MemorySwap = %d, want profile 2GiB", sp.Isolation.MemorySwap)
	}
	if sp.Isolation.PidsLimit != 512 {
		t.Fatalf("PidsLimit = %d, want profile 512", sp.Isolation.PidsLimit)
	}
	if len(sp.Isolation.Ulimits) != 1 || sp.Isolation.Ulimits[0].Soft != 2048 {
		t.Fatalf("Ulimits = %+v, want profile ulimits", sp.Isolation.Ulimits)
	}
	if sp.Isolation.NetworkMode != spec.NetworkNone || sp.Network.Mode != spec.NetworkNone {
		t.Fatalf("network = %+v / isolation %q, want none", sp.Network, sp.Isolation.NetworkMode)
	}
	if sp.Resources.NanoCPUs != 2e9 || sp.Resources.Memory != 1<<30 || sp.Resources.PidsLimit != 512 {
		t.Fatalf("Resources = %+v, want profile values", sp.Resources)
	}
	assertApplecontainerHardeningFromPolicy(t, &sp, pol)
}

// TestBuildApplecontainer_HardeningNeverOverridden pins that a hostile options
// doc attempting to set a root user cannot weaken the enforced policy user.
func TestBuildApplecontainer_HardeningNeverOverridden(t *testing.T) {
	pol := applecontainerValidIsolation()
	pol.User = spec.UIDGID{UID: 1000, GID: 1000}

	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
user:
  uid: 0
  gid: 0
sudo: never
`
	ctx := applecontainerCtxFull(t, yaml, pol, domainprofile.CwdConfig{Mode: "ro"})
	sp, err := buildApplecontainer(ctx)
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	// The root profile user must NOT override the policy's non-root user.
	if sp.UIDGID.UID == 0 {
		t.Fatalf("UIDGID = %+v, want non-root from policy (profile root rejected)", sp.UIDGID)
	}
	if sp.UIDGID.UID != pol.User.UID || sp.UIDGID.GID != pol.User.GID {
		t.Fatalf("UIDGID = %+v, want pol user %+v", sp.UIDGID, pol.User)
	}
	if err := spec.EnforceHardening(pol, &sp, []string{"/home/user/proj"}); err != nil {
		t.Fatalf("EnforceHardening: %v", err)
	}
	assertApplecontainerHardeningFromPolicy(t, &sp, pol)
}

// TestBuildApplecontainer_CwdWritableWhenModeRW pins the cwd mount honours
// cwd.mode rw.
func TestBuildApplecontainer_CwdWritableWhenModeRW(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
`
	ctx := applecontainerCtxFull(t, yaml, applecontainerValidIsolation(), domainprofile.CwdConfig{Mode: "rw"})
	sp, err := buildApplecontainer(ctx)
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Mounts[0].ReadOnly {
		t.Fatal("cwd mount must be writable when cwd.mode == rw")
	}
}

// TestBuildApplecontainer_CwdTargetHonored pins the cwd mount honours the
// declared cwd target (source stays the client path, target is the profile
// target).
func TestBuildApplecontainer_CwdTargetHonored(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
`
	ctx := applecontainerCtxFull(t, yaml, applecontainerValidIsolation(), domainprofile.CwdConfig{Target: "/work", Mode: "ro"})
	sp, err := buildApplecontainer(ctx)
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Mounts[0].Source != "/home/user/proj" || sp.Mounts[0].Target != "/work" {
		t.Fatalf("cwd mount = %+v, want source=client path, target=/work", sp.Mounts[0])
	}
	if sp.WorkingDir != "/work" {
		t.Fatalf("WorkingDir = %q, want /work", sp.WorkingDir)
	}
}

// TestBuildApplecontainer_ShellDefaultBash pins the shell defaulting to bash.
func TestBuildApplecontainer_ShellDefaultBash(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
`
	ctx := applecontainerCtx(t, yaml)
	ctx.Shell = ""
	sp, err := buildApplecontainer(ctx)
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if sp.Shell != "bash" {
		t.Fatalf("Shell = %q, want default bash", sp.Shell)
	}
}

// TestBuildApplecontainer_UnknownOptionKey_Error pins that an unknown key in the
// opaque options fails closed at build time.
func TestBuildApplecontainer_UnknownOptionKey_Error(t *testing.T) {
	const yaml = `image: docker.io/library/alpine:3.20
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
totally_bogus_key: true
`
	if _, err := buildApplecontainer(applecontainerCtx(t, yaml)); err == nil {
		t.Fatal("expected error for unknown option key")
	}
}

// TestApplecontainerBuilder_DeclaresSchemaVersion pins that the applecontainer
// builder, registered in init() into the process-wide driver registry, declares
// the applecontainer profile schema apiVersion it supports (SPEC §7.11).
func TestApplecontainerBuilder_DeclaresSchemaVersion(t *testing.T) {
	b, err := driver.Default.Get(spec.DriverApplecontainer)
	if err != nil {
		t.Fatalf("Get(applecontainer): %v", err)
	}
	ver, ok := b.(driver.APIVersioner)
	if !ok {
		t.Fatal("applecontainer builder must implement APIVersioner")
	}
	if want := "applecontainer.profiles.sandbox.teran.dev/v1"; ver.APIVersion() != want {
		t.Fatalf("APIVersion() = %q, want %q", ver.APIVersion(), want)
	}
	// Reconcile against its own declared version succeeds; a different version
	// fails closed.
	if err := driver.Reconcile(ver.APIVersion(), b); err != nil {
		t.Fatalf("Reconcile(own) = %v, want nil", err)
	}
	if err := driver.Reconcile("applecontainer.profiles.sandbox.teran.dev/v99", b); err == nil {
		t.Fatal("Reconcile(wrong version) must fail")
	}
}

// TestBuildApplecontainer_ImageRequired_Error pins that an empty/missing image
// is rejected at build time (parse-only validation, mirroring docker).
func TestBuildApplecontainer_ImageRequired_Error(t *testing.T) {
	const yaml = `network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
`
	if _, err := buildApplecontainer(applecontainerCtx(t, yaml)); err == nil {
		t.Fatal("expected error for missing image")
	}
}

// TestBuildApplecontainer_InvalidImage_Error pins that a malformed image is
// rejected at build time (parse-only validation).
func TestBuildApplecontainer_InvalidImage_Error(t *testing.T) {
	const yaml = `image: "::::invalid"
network:
  mode: bridge
cgroups:
  nano_cpus: 1000000000
  memory: 536870912
  pids_limit: 256
sudo: never
`
	if _, err := buildApplecontainer(applecontainerCtx(t, yaml)); err == nil {
		t.Fatal("expected error for malformed image")
	}
}

// TestBuildApplecontainer_ReducedPosture pins the REDUCED-POSTURE marker: the
// builder declares exactly the isolation guarantees a full Linux VM cannot
// positively enforce at the guest-kernel boundary — cap-drop, cgroup-quotas,
// no-new-privileges and tmpfs (SPEC §6.11 F1 / §7.15). "Emitted ≠ enforced" for
// a VM, so even the CLI-emitted knobs (--cap-drop ALL, --cpus/--memory, --tmpfs)
// are honestly declared REDUCED, not claimed applied. The guarantees the VM
// genuinely enforces (readonly-rootfs, non-root, network-isolation, autoremove)
// are re-asserted via EnforceHardening and not listed.
func TestBuildApplecontainer_ReducedPosture(t *testing.T) {
	sp, err := buildApplecontainer(applecontainerCtx(t, validApplecontainerOptions))
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	want := []string{"cap-drop", "cgroup-quotas", "no-new-privileges", "tmpfs"}
	if len(sp.ReducedPosture) != len(want) {
		t.Fatalf("ReducedPosture = %v, want %d values", sp.ReducedPosture, len(want))
	}
	for i, w := range want {
		if sp.ReducedPosture[i] != w {
			t.Errorf("ReducedPosture[%d] = %q, want %q", i, sp.ReducedPosture[i], w)
		}
	}
}

// TestBuildApplecontainer_ResultEnforceHardening pins the choke-point contract:
// a built spec, even one whose profile tries to weaken hardening, ends up with
// the policy's hardening after EnforceHardening and validates.
func TestBuildApplecontainer_ResultEnforceHardening(t *testing.T) {
	pol := applecontainerValidIsolation()
	const yaml = validApplecontainerOptions
	sp, err := buildApplecontainer(applecontainerCtxFull(t, yaml, pol, domainprofile.CwdConfig{Mode: "ro"}))
	if err != nil {
		t.Fatalf("buildApplecontainer: %v", err)
	}
	if err := spec.EnforceHardening(pol, &sp, []string{"/home/user/proj", "/data"}); err != nil {
		t.Fatalf("EnforceHardening: %v", err)
	}
	assertApplecontainerHardeningFromPolicy(t, &sp, pol)
	if err := sp.Validate(); err != nil {
		t.Fatalf("post-hardening spec must validate: %v", err)
	}
}

// TestCheckKeys_NonMappingAndNil pins the checkKeys guard: a nil node, a
// DocumentNode and a non-mapping node all pass without error (there are no keys
// to check).
func TestCheckKeys_NonMappingAndNil(t *testing.T) {
	if err := checkKeys(nil, allowedApplecontainerKeys); err != nil {
		t.Fatalf("checkKeys(nil) = %v, want nil", err)
	}
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("- a\n- b\n"), &n); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if err := checkKeys(&n, allowedApplecontainerKeys); err != nil {
		t.Fatalf("checkKeys(non-mapping) = %v, want nil", err)
	}
}

// TestBuildApplecontainer_DecodeError pins that an options document which fails
// to decode into applecontainerOptions (here a scalar where a mapping is
// expected) is rejected at build time.
func TestBuildApplecontainer_DecodeError(t *testing.T) {
	if _, err := buildApplecontainer(applecontainerCtx(t, "just-a-scalar")); err == nil {
		t.Fatal("expected decode error for a scalar options document")
	}
}
