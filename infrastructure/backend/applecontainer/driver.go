// Package applecontainer implements the built-in `applecontainer` driver
// builder (SPEC §6.11/§7.11). buildApplecontainer decodes the opaque `options`
// yaml.Node carried in driver.Context into this package's typed applecontainer
// options and produces a spec.SandboxSpec. It mirrors the docker builder
// (buildDocker) for the common projection — friendly-unit cgroup conversion
// (cpu_cores/memory_gb) with raw-value precedence, MemorySwap defaulting to
// Memory, cwd-first mount honouring cwd.mode, non-root user override of the
// policy user, and hardening always from the immutable policy — while
// additionally declaring a REDUCED-POSTURE marker (SPEC §6.11 F1). It registers
// itself into the process-wide driver.Default registry via init().
package applecontainer

import (
	"fmt"
	"strings"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"

	"github.com/teran/mcp-sandbox/domain/sandbox/driver"
	"github.com/teran/mcp-sandbox/domain/sandbox/spec"
)

// applecontainerOptions is the typed projection of the applecontainer `options:`
// blob. publish/tmpfs/workdir/init are parsed (so checkKeys accepts them and no
// unknown-key error is raised) but are NOT yet projected onto any SandboxSpec
// field — they have no target field on spec.SandboxSpec and are accepted-but-
// inert for now (future work).
type applecontainerOptions struct {
	Image   string                `yaml:"image"`
	Env     map[string]string     `yaml:"env"`
	Mounts  []applecontainerMount `yaml:"mounts"`
	Network applecontainerNetwork `yaml:"network"`
	Publish []string              `yaml:"publish"`
	Cgroups applecontainerCgroups `yaml:"cgroups"`
	User    *spec.UIDGID          `yaml:"user"`
	Tmpfs   []string              `yaml:"tmpfs"`
	Workdir string                `yaml:"workdir"`
	Init    bool                  `yaml:"init"`
	Sudo    string                `yaml:"sudo"`
}

type applecontainerMount struct {
	Source   string `yaml:"source"`
	Target   string `yaml:"target"`
	ReadOnly bool   `yaml:"read_only"`
}

type applecontainerNetwork struct {
	Mode string `yaml:"mode"`
}

// applecontainerCgroups mirrors the cgroups block: either the raw values
// (nano_cpus / memory / memory_swap) or the friendly units (cpu_cores /
// memory_gb) may be used; raw values take precedence when both are present.
type applecontainerCgroups struct {
	NanoCPUs   int64         `yaml:"nano_cpus"`
	Memory     int64         `yaml:"memory"`
	MemorySwap int64         `yaml:"memory_swap"`
	PidsLimit  int64         `yaml:"pids_limit"`
	CPUCores   float64       `yaml:"cpu_cores"`
	MemoryGB   int64         `yaml:"memory_gb"`
	Ulimits    []spec.Ulimit `yaml:"ulimits"`
}

// allowedApplecontainerKeys is the set of option keys the applecontainer builder
// understands. Any other top-level key fails closed at build time (SPEC §7.11).
var allowedApplecontainerKeys = map[string]struct{}{
	"image": {}, "env": {}, "mounts": {}, "network": {}, "publish": {},
	"cgroups": {}, "user": {}, "tmpfs": {}, "workdir": {}, "init": {}, "sudo": {},
}

// Conversion constants: CPU cores → nanoseconds and GiB → bytes.
const (
	nanoCPUsPerCore = 1_000_000_000
	bytesPerGiB     = 1024 * 1024 * 1024
)

// init registers the applecontainer builder into the process-wide driver
// registry. The builder declares the schema apiVersion it supports, so the
// server can reconcile a profile's declared apiVersion against it (SPEC §7.11).
func init() {
	_ = driver.Register(spec.DriverApplecontainer,
		driver.BuildFuncWithVersion(buildApplecontainer, "applecontainer.profiles.sandbox.teran.dev/v1"))
}

// checkKeys fail-closes on an unknown top-level option key.
func checkKeys(node *yaml.Node, allowed map[string]struct{}) error {
	node = rootNode(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind == yaml.ScalarNode {
			if _, ok := allowed[key.Value]; !ok {
				return fmt.Errorf("applecontainer: unknown option key %q", key.Value)
			}
		}
	}

	return nil
}

// rootNode unwraps a yaml.Unmarshal-produced DocumentNode to its root mapping,
// so both a whole-document node (driver tests) and a bare mapping node (profile
// store) are handled identically.
func rootNode(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		return node.Content[0]
	}

	return node
}

// buildApplecontainer builds an applecontainer SandboxSpec from the driver
// Context: it decodes the opaque options, applies friendly-unit cgroup
// conversion with raw precedence and MemorySwap defaulting to Memory, mounts the
// cwd first, and overrides the profile-owned resource/network fields while
// keeping the immutable hardening fields from the Policy.
func buildApplecontainer(ctx driver.Context) (spec.SandboxSpec, error) {
	node := rootNode(ctx.Options.Node())
	var o applecontainerOptions
	if node != nil {
		if err := checkKeys(node, allowedApplecontainerKeys); err != nil {
			return spec.SandboxSpec{}, err
		}
		if err := node.Decode(&o); err != nil {
			return spec.SandboxSpec{}, fmt.Errorf("applecontainer: decode options: %w", err)
		}
	}
	// Image validation is parse-only: any valid reference from any registry is
	// accepted; only empty or malformed references are rejected.
	if _, err := reference.ParseNormalizedNamed(strings.TrimSpace(o.Image)); err != nil {
		return spec.SandboxSpec{}, fmt.Errorf("applecontainer: invalid image %q: %w", o.Image, err)
	}

	nano, mem, swap, pids, ulims := resolveResources(o)

	// Immutable hardening comes from the Policy; only resource/network fields
	// are overridden by the profile-owned options.
	iso := ctx.Policy
	iso.NanoCPUs = nano
	iso.Memory = mem
	iso.MemorySwap = swap
	iso.PidsLimit = pids
	iso.Ulimits = ulims
	iso.NetworkMode = spec.NetworkMode(o.Network.Mode)

	// The enforced non-root user from the Policy is never weakened. A profile
	// may substitute a different non-root user; a nil or root profile user
	// falls back to the policy user.
	uidgid := ctx.Policy.User
	if o.User != nil && o.User.UID != 0 {
		uidgid = *o.User
	}

	cwdTarget := cwdTarget(ctx)
	mounts := []spec.Mount{{Source: ctx.Params.Cwd, Target: cwdTarget, ReadOnly: ctx.Cwd.Mode != "rw"}}
	for _, m := range o.Mounts {
		mounts = append(mounts, spec.Mount{Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}

	return spec.SandboxSpec{
		Driver:          spec.DriverApplecontainer,
		Image:           o.Image,
		WorkingDir:      cwdTarget,
		Env:             o.Env,
		Mounts:          mounts,
		Shell:           defaultShell(ctx.Shell),
		Resources:       spec.Resources{NanoCPUs: nano, Memory: mem, MemorySwap: swap, PidsLimit: pids, Ulimits: ulims},
		Network:         spec.Network{Mode: iso.NetworkMode},
		UIDGID:          uidgid,
		Sudo:            spec.SudoPolicy(o.Sudo),
		Secrets:         ctx.Params.Secrets,
		ReadOnlyRoot:    true,
		Isolation:       iso,
		ClientSessionID: ctx.Params.ClientSessionID,
		Profile:         ctx.Name,
		// REDUCED-POSTURE marker (SPEC §6.11 F1 / §7.15): a full Linux VM does
		// not enforce container-style cap-drop / cgroup-quotas /
		// no-new-privileges / tmpfs semantics at the guest-kernel boundary the
		// way a Docker container does. Even though the `container create` CLI
		// *emits* --cap-drop ALL, --cpus/--memory and --tmpfs (createFlags in
		// cli.go), "emitted ≠ enforced" for a VM — so those guarantees are
		// declared REDUCED here honestly rather than claimed applied. The
		// guarantees the VM genuinely enforces (readonly-rootfs, non-root,
		// network-isolation, autoremove) are re-asserted via EnforceHardening
		// and not listed.
		ReducedPosture: []string{"cap-drop", "cgroup-quotas", "no-new-privileges", "tmpfs"},
	}, nil
}

// resolveResources applies the friendly-unit cgroup conversion with raw-value
// precedence and MemorySwap defaulting to Memory (SPEC §7.11).
func resolveResources(o applecontainerOptions) (nano, mem, swap, pids int64, ulims []spec.Ulimit) {
	nano = o.Cgroups.NanoCPUs
	if nano == 0 && o.Cgroups.CPUCores > 0 {
		nano = int64(o.Cgroups.CPUCores * nanoCPUsPerCore)
	}
	mem = o.Cgroups.Memory
	if mem == 0 && o.Cgroups.MemoryGB > 0 {
		mem = o.Cgroups.MemoryGB * bytesPerGiB
	}
	swap = o.Cgroups.MemorySwap
	if mem > 0 && swap == 0 {
		swap = mem
	}
	pids = o.Cgroups.PidsLimit
	ulims = o.Cgroups.Ulimits

	return
}

// cwdTarget returns the container target for the session cwd mount: the
// profile-declared target, or the client path 1:1 when unset.
func cwdTarget(ctx driver.Context) string {
	if ctx.Cwd.Target != "" {
		return ctx.Cwd.Target
	}

	return ctx.Params.Cwd
}

// defaultShell returns the shell to build the sandbox_exec wrapper, defaulting
// to "bash" when unset (SPEC §7.10).
func defaultShell(shell string) string {
	if strings.TrimSpace(shell) == "" {
		return "bash"
	}

	return shell
}
