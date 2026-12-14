package docker

import (
	"context"
	"fmt"
	"net/url"
	"slices"
)

// CheckerDir is where a checker's keys volume is mounted and EvidenceRoot where the disk's volumes are (R73).
const (
	CheckerDir   = "/usr/local/lib/dojo"
	EvidenceRoot = "/evidence"
)

// The checker's fixed limits and capabilities (R73).
const (
	checkerMemory = 256 << 20
	checkerPids   = 64
	checkerCPUs   = 1_000_000_000
)

var checkerCaps = []string{"SETUID", "SETGID", "SYS_CHROOT", "NET_BIND_SERVICE", "DAC_READ_SEARCH"}

// CheckerSpec is everything a caller may choose about a one-use checker (R73): its names, the keys volume and
// the disk's seven volumes. Every option is fixed in CheckerCreate; the evidence is always read-only.
type CheckerSpec struct {
	Name, Image string
	Network     string        // the checker's own network, dojo-m-*
	Keys        string        // the keys volume, dojo-m-*, mounted writable at CheckerDir
	Evidence    []VolumeMount // exactly one per StatePaths entry, mounted at EvidenceRoot + Path
	Labels      map[string]string
}

type checkerMount struct {
	Type, Source, Target string
	ReadOnly             bool                   `json:",omitempty"`
	VolumeOptions        *struct{ NoCopy bool } `json:",omitempty"`
}

// CheckerCreate creates (does not start) a checker container and returns its id.
func (c *Client) CheckerCreate(ctx context.Context, s CheckerSpec) (string, error) {
	for _, e := range []error{validName(machineRE, "name", s.Name), validName(machineRE, "network", s.Network),
		validName(machineRE, "keys volume", s.Keys), validImage(s.Image), needScope(s.Labels)} {
		if e != nil {
			return "", e
		}
	}
	if len(s.Evidence) != len(StatePaths) {
		return "", fmt.Errorf("%w: %d evidence volumes, want %d", ErrInvalid, len(s.Evidence), len(StatePaths))
	}
	mounts := []checkerMount{{Type: "volume", Source: s.Keys, Target: CheckerDir}}
	seen := map[string]bool{}
	for _, v := range s.Evidence {
		if err := validName(machineRE, "volume", v.Name); err != nil {
			return "", err
		}
		if v.Name == s.Keys || !slices.Contains(StatePaths, v.Path) || seen[v.Path] {
			return "", fmt.Errorf("%w: evidence mount %q at %q", ErrInvalid, v.Name, v.Path)
		}
		seen[v.Path] = true
		mounts = append(mounts, checkerMount{Type: "volume", Source: v.Name, Target: EvidenceRoot + v.Path, ReadOnly: true,
			VolumeOptions: &struct{ NoCopy bool }{true}})
	}
	type host struct {
		NetworkMode          string
		ReadonlyRootfs       bool
		CapDrop, CapAdd      []string
		SecurityOpt          []string
		Tmpfs                map[string]string
		Mounts               []checkerMount
		PidsLimit, Memory    int64
		MemorySwap, NanoCpus int64
	}
	b := struct {
		Image      string
		Labels     map[string]string
		HostConfig host
	}{s.Image, s.Labels, host{
		NetworkMode: s.Network, ReadonlyRootfs: true, CapDrop: []string{"ALL"}, CapAdd: checkerCaps,
		SecurityOpt: []string{"no-new-privileges"},
		Tmpfs: map[string]string{"/run": "rw,nosuid,nodev,noexec", "/run/sshd": "rw,nosuid,nodev,noexec,mode=755",
			"/tmp": "rw,nosuid,nodev,noexec"},
		Mounts:    mounts,
		PidsLimit: checkerPids, Memory: checkerMemory, MemorySwap: checkerMemory, NanoCpus: checkerCPUs}}
	var r struct{ Id string }
	err := c.do(ctx, ctrCreate, "", url.Values{"name": {s.Name}}, js(b), &r)
	return r.Id, err
}
