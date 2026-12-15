// Package container is the Backend for the local compose stack (technical design 3.11): each machine is a
// systemd container on a Docker network of its own, started through the Docker socket. It runs inside the
// runner, which joins every machine network to reach the machine over the control SSH.
package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

// A machine's limits (3.11); the reaper re-applies them every 10 s (R18).
const (
	machineMemory   = 1 << 30
	machinePids     = 512
	machineNanoCPUs = 1_000_000_000
)

const (
	maxSubnetTries = 5
	removeTimeout  = 30 * time.Second
)

// Engine is the part of the Docker client the backend uses; *docker.Client implements it.
type Engine interface {
	NetworkList(ctx context.Context) ([]docker.Network, error)
	NetworkCreate(ctx context.Context, s docker.NetworkSpec) (string, error)
	NetworkConnect(ctx context.Context, network, container string) error
	NetworkDisconnect(ctx context.Context, network, container string) error
	NetworkRemove(ctx context.Context, name string) error
	VolumeCreate(ctx context.Context, name string, labels map[string]string) error
	VolumeRemove(ctx context.Context, name string) error
	VolumeInspect(ctx context.Context, name string) (docker.Volume, error)
	VolumeList(ctx context.Context, labels ...string) ([]docker.Volume, error)
	ContainerCreate(ctx context.Context, m docker.MachineSpec) (string, error)
	CheckerCreate(ctx context.Context, s docker.CheckerSpec) (string, error)
	ContainerArchive(ctx context.Context, id, dir string, tar io.Reader) error
	ContainerStart(ctx context.Context, id string) error
	ContainerInspect(ctx context.Context, id string) (docker.ContainerInfo, error)
	ContainerRemove(ctx context.Context, id string) error
	ContainerStop(ctx context.Context, id string) error
	ContainerList(ctx context.Context, labels ...string) ([]docker.ListedContainer, error)
	ContainerUpdate(ctx context.Context, id string, u docker.Update) error
}

// Controller runs a script on a machine over the control SSH; *control.Client implements it.
type Controller interface {
	Exec(ctx context.Context, addr, machineID string, script []byte, timeout time.Duration) (control.Result, error)
	WriteFile(ctx context.Context, addr, machineID, path string, data []byte, mode os.FileMode) error
	Check(ctx context.Context, addr, checkerID string, req []byte, timeout time.Duration) (control.CheckResult, error)
	Ping(ctx context.Context, addr, id string) error
}

// Config is what the backend needs from the runner.
type Config struct {
	Scope string // the dojo.scope label value
	Image string // the lab image, dojo-lab:local
	// CheckerImage is the checker image (R73); empty means dojo-checker:local.
	CheckerImage string
	Self         string // the runner's own container name or id: it joins each machine network
	// ControlKey is the runner's control key and HostSeed seeds the per-machine host keys (R12).
	ControlKey ssh.Signer
	HostSeed   []byte
	// Waits; zero means 500 ms, 120 s, 60 s and 30 s.
	Poll, SSHWait, SystemdWait, CheckerWait time.Duration
}

// Backend implements backend.Backend on a Docker daemon. It holds a lock, so use it by pointer.
type Backend struct {
	eng Engine
	ctl Controller
	cfg Config
	pub ssh.PublicKey
	// locks serializes Create and Destroy per machine id, so a second Create for an id never sweeps what
	// the first is still building (one runner owns a scope). An entry lives only while someone holds or waits for it.
	lockMu sync.Mutex
	locks  map[uuid.UUID]*idLock
	// liveCheckers are the checkers this process is running, by name; the reaper never removes one.
	liveMu       sync.Mutex
	liveCheckers map[string]struct{}
}

type idLock struct {
	sem  chan struct{} // holds one token while the lock is taken
	refs int           // holders and waiters; the entry is deleted at zero
}

var _ backend.Backend = (*Backend)(nil)

// New returns a Backend over an Engine and a Controller.
func New(e Engine, c Controller, cfg Config) (*Backend, error) {
	if cfg.Scope == "" || cfg.Image == "" || cfg.Self == "" || cfg.ControlKey == nil {
		return nil, errors.New("container: scope, image, self and control key are required")
	}
	if len(cfg.HostSeed) != control.SeedSize {
		return nil, fmt.Errorf("container: host seed is %d bytes, want %d", len(cfg.HostSeed), control.SeedSize)
	}
	if cfg.CheckerImage == "" {
		cfg.CheckerImage = "dojo-checker:local"
	}
	for p, d := range map[*time.Duration]time.Duration{&cfg.Poll: defaultPoll, &cfg.SSHWait: defaultSSHWait, &cfg.SystemdWait: defaultSysWait, &cfg.CheckerWait: checkerWait} {
		if *p == 0 {
			*p = d
		}
	}
	return &Backend{eng: e, ctl: c, cfg: cfg, pub: cfg.ControlKey.PublicKey(), locks: map[uuid.UUID]*idLock{}, liveCheckers: map[string]struct{}{}}, nil
}

// NewDocker returns a Backend on a Docker client, with a control client built from the same keys.
func NewDocker(d *docker.Client, cfg Config) (*Backend, error) {
	c, err := control.NewClient(cfg.ControlKey, cfg.HostSeed)
	if err != nil {
		return nil, err
	}
	return New(d, c, cfg)
}

// Name is "container".
func (*Backend) Name() string { return "container" }

func machineName(id uuid.UUID) string { return "dojo-m-" + id.String() }

func (b *Backend) labels(machine, kind string) map[string]string {
	return map[string]string{"dojo.scope": b.cfg.Scope, "dojo.machine": machine, "dojo.kind": kind}
}

// Create makes the machine for spec.ID and returns once it answers over the control SSH and systemd has
// settled. A machine already running for that id is returned as it is. A failure leaves nothing behind.
func (b *Backend) Create(ctx context.Context, spec backend.Spec) (backend.Instance, error) {
	if !backend.ValidKind(spec.Kind) || spec.ID == uuid.Nil {
		return backend.Instance{}, fmt.Errorf("container: cannot create a %q machine with id %s", spec.Kind, spec.ID)
	}
	unlock, err := b.lockCtx(ctx, spec.ID)
	if err != nil {
		return backend.Instance{}, err
	}
	defer unlock()
	name := machineName(spec.ID)
	ci, err := b.eng.ContainerInspect(ctx, name)
	switch {
	case err == nil && ci.Config.Labels["dojo.scope"] != b.cfg.Scope:
		return backend.Instance{}, errForeign(name)
	case err == nil && ci.State.Running && ci.Config.Labels["dojo.kind"] != spec.Kind:
		return backend.Instance{}, fmt.Errorf("container: %s is a %q machine, not %q: %w", name, ci.Config.Labels["dojo.kind"], spec.Kind, backend.ErrKindMismatch)
	case err == nil && ci.State.Running:
		return instance(spec.ID, ci)
	case err != nil && !errors.Is(err, docker.ErrNotFound):
		return backend.Instance{}, err
	}
	switch m, err := b.eng.VolumeInspect(ctx, markerName(name)); {
	case err == nil && !b.ownMarker(m, spec.ID):
		return backend.Instance{}, errForeign(markerName(name))
	case err == nil:
		return backend.Instance{}, fmt.Errorf("container: %s: %w", name, backend.ErrDiskDetached)
	case !errors.Is(err, docker.ErrNotFound):
		return backend.Instance{}, err
	}
	// Nothing runs under this id: sweep what an earlier attempt that died left, then build from scratch.
	if err := b.remove(ctx, name); err != nil {
		return backend.Instance{}, err
	}
	hk, err := control.DeriveHostKey(b.cfg.HostSeed, spec.ID.String())
	if err != nil {
		return backend.Instance{}, err
	}
	tarball, err := labTar(hk, b.pub)
	if err != nil {
		return backend.Instance{}, err
	}
	inst, err := b.build(ctx, spec, name, tarball)
	if err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer cancel()
		return backend.Instance{}, errors.Join(err, b.remove(cctx, name))
	}
	return inst, nil
}

func (b *Backend) build(ctx context.Context, spec backend.Spec, name string, tarball []byte) (backend.Instance, error) {
	id, err := b.provision(ctx, name, b.labels(spec.ID.String(), spec.Kind), nil, tarball)
	if err != nil {
		return backend.Instance{}, err
	}
	if err := b.eng.ContainerStart(ctx, id); err != nil {
		return backend.Instance{}, err
	}
	ci, err := b.eng.ContainerInspect(ctx, name)
	if err != nil {
		return backend.Instance{}, err
	}
	inst, err := instance(spec.ID, ci)
	if err != nil {
		return backend.Instance{}, err
	}
	if err := b.waitReady(ctx, net.JoinHostPort(inst.PrivateIP, "22"), spec.ID.String()); err != nil {
		return backend.Instance{}, err
	}
	return inst, nil
}

// provision makes the network, joins the runner to it, makes the state volumes (R70) and creates (does not start)
// the container, uploading tarball first when there is one. cmd is set only for the cgroup probe.
func (b *Backend) provision(ctx context.Context, name string, labels map[string]string, cmd []string, tarball []byte) (string, error) {
	if err := b.network(ctx, name, labels); err != nil {
		return "", err
	}
	if err := b.eng.NetworkConnect(ctx, name, b.cfg.Self); err != nil {
		return "", err
	}
	vols := make([]docker.VolumeMount, 0, len(docker.StatePaths))
	for _, p := range docker.StatePaths {
		vol := volumeName(name, p)
		if err := b.eng.VolumeCreate(ctx, vol, withPath(labels, p)); err != nil {
			return "", err
		}
		vols = append(vols, docker.VolumeMount{Name: vol, Path: p})
	}
	id, err := b.eng.ContainerCreate(ctx, docker.MachineSpec{Name: name, Image: b.cfg.Image, Network: name, Volumes: vols,
		Memory: machineMemory, PidsLimit: machinePids, NanoCPUs: machineNanoCPUs, Labels: labels, Cmd: cmd})
	if err != nil {
		return "", err
	}
	if tarball != nil {
		if err := b.eng.ContainerArchive(ctx, id, labDir, bytes.NewReader(tarball)); err != nil {
			return "", err
		}
	}
	return id, nil
}

// network creates the machine's network on the lowest free /29 of the pool; a subnet another lane took
// first (an overlap answer) moves on to the next one, at most maxSubnetTries times.
func (b *Backend) network(ctx context.Context, name string, labels map[string]string) error {
	skip := map[netip.Prefix]bool{}
	var last error
	for range maxSubnetTries {
		nets, err := b.eng.NetworkList(ctx)
		if err != nil {
			return err
		}
		subnet, err := nextSubnet(nets, skip)
		if err != nil {
			return err
		}
		_, err = b.eng.NetworkCreate(ctx, docker.NetworkSpec{Name: name, Subnet: subnet, Labels: labels})
		if !docker.IsPoolOverlap(err) {
			return err
		}
		skip[netip.MustParsePrefix(subnet)] = true
		last = err
	}
	return fmt.Errorf("container: no free subnet after %d tries: %w", maxSubnetTries, last)
}

func instance(id uuid.UUID, ci docker.ContainerInfo) (backend.Instance, error) {
	ip := ci.NetworkSettings.Networks[machineName(id)].IPAddress
	if ip == "" {
		return backend.Instance{}, fmt.Errorf("container: %s has no address on its network", machineName(id))
	}
	created, _ := time.Parse(time.RFC3339Nano, ci.Created)
	return backend.Instance{MachineID: id, InstanceID: ci.ID, PrivateIP: ip, Kind: ci.Config.Labels["dojo.kind"], CreatedAt: created}, nil
}

// Assign is a no-op: a container has no tags to set.
func (*Backend) Assign(context.Context, backend.Instance, backend.Owner) error { return nil }

// Exec runs a script as root over the control SSH.
func (b *Backend) Exec(ctx context.Context, inst backend.Instance, req backend.ExecRequest) (backend.ExecResult, error) {
	r, err := b.ctl.Exec(ctx, net.JoinHostPort(inst.PrivateIP, "22"), inst.MachineID.String(), req.Script, req.Timeout)
	if err != nil {
		return backend.ExecResult{}, err
	}
	return backend.ExecResult{ExitCode: r.ExitCode, Output: r.Output, Duration: r.Duration}, nil
}

// WriteFile replaces path on the machine over the control SSH (control.WriteFile lists the paths it allows).
func (b *Backend) WriteFile(ctx context.Context, inst backend.Instance, path string, data []byte, mode os.FileMode) error {
	return b.ctl.WriteFile(ctx, net.JoinHostPort(inst.PrivateIP, "22"), inst.MachineID.String(), path, data, mode)
}

// ReapplyLimits sets the memory, pids and CPU limits back on every machine of this scope (R18): systemd with
// writable cgroups lets root inside lift them. A machine that vanished meanwhile is skipped.
func (b *Backend) ReapplyLimits(ctx context.Context) error {
	l, err := b.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range l {
		err := b.eng.ContainerUpdate(ctx, m.InstanceID, docker.Update{Memory: machineMemory, PidsLimit: machinePids, NanoCPUs: machineNanoCPUs})
		if err != nil && !errors.Is(err, docker.ErrNotFound) {
			errs = append(errs, fmt.Errorf("machine %s: %w", m.MachineID, err))
		}
	}
	return errors.Join(errs...)
}

// Stop shuts the machine down, forced off after backend.StopGrace; a stopped machine is success.
func (b *Backend) Stop(ctx context.Context, inst backend.Instance) error {
	unlock, err := b.lockCtx(ctx, inst.MachineID)
	if err != nil {
		return err
	}
	defer unlock()
	name := machineName(inst.MachineID)
	if _, err := b.inspectOwn(ctx, name); err != nil {
		return err
	}
	return mapMissing(b.eng.ContainerStop(ctx, name))
}

// inspectOwn inspects a machine container of this scope; a missing one is backend.ErrNotFound.
func (b *Backend) inspectOwn(ctx context.Context, name string) (docker.ContainerInfo, error) {
	ci, err := b.eng.ContainerInspect(ctx, name)
	switch {
	case err != nil:
		return ci, mapMissing(err)
	case ci.Config.Labels["dojo.scope"] != b.cfg.Scope:
		return ci, errForeign(name)
	}
	return ci, nil
}

func mapMissing(err error) error {
	if errors.Is(err, docker.ErrNotFound) {
		return backend.ErrNotFound
	}
	return err
}

// DetachDisk records the detach of a stopped exam machine as the marker volume (R72), so Destroy keeps the
// state volumes. A second call returns the same disk.
func (b *Backend) DetachDisk(ctx context.Context, inst backend.Instance) (backend.Disk, error) {
	unlock, err := b.lockCtx(ctx, inst.MachineID)
	if err != nil {
		return backend.Disk{}, err
	}
	defer unlock()
	name := machineName(inst.MachineID)
	ci, err := b.inspectOwn(ctx, name)
	switch {
	case err != nil:
		return backend.Disk{}, err
	case ci.Config.Labels["dojo.kind"] != backend.KindExam:
		return backend.Disk{}, fmt.Errorf("container: %s is not an exam machine: %w", name, backend.ErrKindMismatch)
	case ci.State.Running:
		return backend.Disk{}, backend.ErrNotStopped
	}
	m, err := b.eng.VolumeInspect(ctx, markerName(name))
	if errors.Is(err, docker.ErrNotFound) {
		l := b.labels(inst.MachineID.String(), backend.KindExam)
		delete(l, "dojo.kind")
		l["dojo.disk"] = "detached"
		if err = b.eng.VolumeCreate(ctx, markerName(name), l); err == nil {
			m, err = b.eng.VolumeInspect(ctx, markerName(name))
		}
	}
	if err != nil {
		return backend.Disk{}, err
	}
	return diskOf(inst.MachineID.String(), m), nil
}

func diskOf(id string, m docker.Volume) backend.Disk {
	t, _ := time.Parse(time.RFC3339Nano, m.CreatedAt)
	return backend.Disk{ID: id, DetachedAt: t}
}

// DeleteDisk removes the machine's state volumes and then its marker; it refuses while the container exists.
func (b *Backend) DeleteDisk(ctx context.Context, d backend.Disk) error {
	id, err := uuid.Parse(d.ID)
	if err != nil {
		return fmt.Errorf("container: disk id %q: %w", d.ID, backend.ErrNotFound)
	}
	unlock, err := b.lockCtx(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	name := machineName(id)
	switch _, err := b.inspectOwn(ctx, name); {
	case err == nil:
		return backend.ErrInUse
	case !errors.Is(err, backend.ErrNotFound):
		return err
	}
	switch m, err := b.eng.VolumeInspect(ctx, markerName(name)); {
	case err == nil && !b.ownMarker(m, id):
		return errForeign(markerName(name))
	case err != nil && !errors.Is(err, docker.ErrNotFound):
		return err
	}
	if err := b.removeVolumes(ctx, name); err != nil {
		if errors.Is(err, docker.ErrConflict) {
			return backend.ErrInUse
		}
		return err
	}
	return ignoreMissing(b.eng.VolumeRemove(ctx, markerName(name)))
}

// ListDisks returns the detached disks of this scope, from their marker volumes.
func (b *Backend) ListDisks(ctx context.Context) ([]backend.Disk, error) {
	l, err := b.eng.VolumeList(ctx, "dojo.scope="+b.cfg.Scope, "dojo.disk=detached")
	if err != nil {
		return nil, err
	}
	var out []backend.Disk
	for _, m := range l {
		if id, perr := uuid.Parse(m.Labels["dojo.machine"]); perr == nil {
			out = append(out, diskOf(id.String(), m))
		}
	}
	return out, nil
}

// Destroy removes the machine's container, volume and network, whatever of them is left.
func (b *Backend) Destroy(ctx context.Context, inst backend.Instance) error {
	unlock, err := b.lockCtx(ctx, inst.MachineID)
	if err != nil {
		return err
	}
	defer unlock()
	return b.remove(ctx, machineName(inst.MachineID))
}

// remove detaches the runner first (a network with an endpoint cannot be removed), then removes the
// container, the network and the volume. A missing object counts as done; any other failure is returned
// after the rest were tried. The disconnect is best effort: when the runner was never joined, the network
// removal that follows is the real test.
func (b *Backend) remove(ctx context.Context, name string) error {
	// Only this scope's machines are removed: a container of another scope under this name is an error, and
	// nothing is touched. Not found is fine: the network and volume may still be left from a died attempt.
	switch ci, err := b.eng.ContainerInspect(ctx, name); {
	case err == nil && ci.Config.Labels["dojo.scope"] != b.cfg.Scope:
		return errForeign(name)
	case err != nil && !errors.Is(err, docker.ErrNotFound):
		return err
	}
	_ = b.eng.NetworkDisconnect(ctx, name, b.cfg.Self)
	return errors.Join(
		ignoreMissing(b.eng.ContainerRemove(ctx, name)),
		ignoreMissing(b.eng.NetworkRemove(ctx, name)),
		b.keepOrRemoveVolumes(ctx, name),
	)
}

// keepOrRemoveVolumes removes the state volumes unless the machine's disk is detached (R72).
func (b *Backend) keepOrRemoveVolumes(ctx context.Context, name string) error {
	switch m, err := b.eng.VolumeInspect(ctx, markerName(name)); {
	case err == nil && m.Labels["dojo.scope"] != b.cfg.Scope:
		return errForeign(markerName(name))
	case err == nil:
		return nil
	case !errors.Is(err, docker.ErrNotFound):
		return err
	}
	return b.removeVolumes(ctx, name)
}

// removeVolumes removes the seven state volumes and the M5a single one, each missing one counting as done.
// Every one that exists must carry this scope, this machine and its path, or nothing is removed.
func (b *Backend) removeVolumes(ctx context.Context, name string) error {
	machine := strings.TrimPrefix(name, "dojo-m-")
	names := []string{name + "-state"}
	for _, p := range docker.StatePaths {
		names = append(names, volumeName(name, p))
	}
	for i, n := range names {
		switch v, err := b.eng.VolumeInspect(ctx, n); {
		case errors.Is(err, docker.ErrNotFound):
		case err != nil:
			return err
		case v.Labels["dojo.scope"] != b.cfg.Scope || v.Labels["dojo.machine"] != machine || (i > 0 && v.Labels["dojo.path"] != docker.StatePaths[i-1]):
			return fmt.Errorf("container: volume %s is not disk %s's: %w", n, machine, ErrForeign)
		}
	}
	errs := make([]error, 0, len(names))
	for _, n := range names {
		errs = append(errs, ignoreMissing(b.eng.VolumeRemove(ctx, n)))
	}
	return errors.Join(errs...)
}

// ownMarker reports whether m is the detach marker of this scope's machine id.
func (b *Backend) ownMarker(m docker.Volume, id uuid.UUID) bool {
	return m.Labels["dojo.scope"] == b.cfg.Scope && m.Labels["dojo.machine"] == id.String()
}

// volumeName is dojo-m-<id>-<suffix>: etc, var, srv, home, root, opt, usr-local (R70).
func volumeName(machine, path string) string {
	return machine + "-" + strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", "-")
}

func markerName(machine string) string { return machine + "-disk" }

func withPath(labels map[string]string, path string) map[string]string {
	l := maps.Clone(labels)
	l["dojo.path"] = path
	return l
}

// ErrForeign is returned when an object under a disk's or machine's name is not that machine's in this scope.
var ErrForeign = errors.New("container: object belongs to another scope or machine")

func errForeign(name string) error {
	return fmt.Errorf("container: %s belongs to another scope: %w", name, ErrForeign)
}

// lockCtx takes id's lock, or returns ctx's error if ctx ends while it waits.
func (b *Backend) lockCtx(ctx context.Context, id uuid.UUID) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.lockMu.Lock()
	l := b.locks[id]
	if l == nil {
		l = &idLock{sem: make(chan struct{}, 1)}
		b.locks[id] = l
	}
	l.refs++ // counted before waiting, so the entry cannot be deleted under a waiter
	b.lockMu.Unlock()
	drop := func() {
		b.lockMu.Lock()
		if l.refs--; l.refs == 0 {
			delete(b.locks, id)
		}
		b.lockMu.Unlock()
	}
	select {
	case l.sem <- struct{}{}:
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
	unlock = func() {
		<-l.sem
		drop()
	}
	if err := ctx.Err(); err != nil { // select picks at random when both were ready
		unlock()
		return nil, err
	}
	return unlock, nil
}

func ignoreMissing(err error) error {
	if errors.Is(err, docker.ErrNotFound) {
		return nil
	}
	return err
}

// List returns the lab and exam machines of this runner's scope.
func (b *Backend) List(ctx context.Context) ([]backend.Instance, error) {
	l, err := b.eng.ContainerList(ctx, "dojo.scope="+b.cfg.Scope)
	if err != nil {
		return nil, err
	}
	var out []backend.Instance
	for _, c := range l {
		id, perr := uuid.Parse(c.Labels["dojo.machine"])
		kind := c.Labels["dojo.kind"]
		if !backend.ValidKind(kind) || perr != nil {
			continue
		}
		out = append(out, backend.Instance{MachineID: id, InstanceID: c.ID, PrivateIP: c.NetworkSettings.Networks[machineName(id)].IPAddress,
			Kind: kind, CreatedAt: time.Unix(c.Created, 0).UTC()})
	}
	return out, nil
}
