package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

const (
	kindChecker = "checker"
	checkerWait = 30 * time.Second // the control SSH of a new checker, polled every checkerPoll
	checkerPoll = 250 * time.Millisecond
)

// CheckDisk reads a detached disk on a one-use checker (R73): its own network shared only with the runner,
// the disk's seven volumes read-only under /evidence, and the runner's key forced to dojo-check. The checker,
// its network and its keys volume are removed before it returns, error or not; a failed removal is an error.
func (b *Backend) CheckDisk(ctx context.Context, d backend.Disk, req backend.CheckRequest) (res backend.CheckResult, err error) {
	start := time.Now()
	diskID, err := uuid.Parse(d.ID)
	if err != nil {
		return res, fmt.Errorf("container: disk id %q: %w", d.ID, backend.ErrNotFound)
	}
	if len(req.Spec) == 0 || len(req.Spec) > backend.MaxCheckSpec {
		return res, fmt.Errorf("container: check request of %d bytes", len(req.Spec))
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = backend.CheckTimeout
	}
	timeout = min(timeout, backend.MaxCheckTimeout)
	// The disk's lock is held from reading the evidence until the checker container exists, so a DeleteDisk
	// either finishes first (the evidence is then gone: ErrNotFound) or finds the volumes in use.
	release := sync.OnceFunc(b.lock(diskID))
	defer release()
	evidence, err := b.evidence(ctx, diskID)
	if err != nil {
		return res, err
	}
	cid := uuid.New()
	name := machineName(cid)
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer cancel()
		if rerr := b.removeChecker(cctx, name); rerr != nil {
			res, err = backend.CheckResult{}, errors.Join(err, fmt.Errorf("container: remove checker %s: %w", name, rerr))
		}
	}()
	addr, err := b.startChecker(ctx, diskID, cid, evidence, release)
	if err != nil {
		return res, err
	}
	r, err := b.ctl.Check(ctx, addr, cid.String(), req.Spec, timeout)
	switch {
	case err != nil:
		return res, fmt.Errorf("container: check: %w", err)
	case r.ExitCode != 0:
		return res, fmt.Errorf("container: dojo-check exited %d: %q", r.ExitCode, r.Stderr)
	case r.Over:
		return res, fmt.Errorf("container: dojo-check answer over %d bytes", control.MaxAnswer)
	case len(r.Stderr) != 0:
		// dojo-check writes stderr only on paths that exit non-zero, so anything there is not dojo-check's answer.
		return res, fmt.Errorf("container: dojo-check wrote to stderr on exit 0: %q", r.Stderr)
	case len(r.Answer) == 0:
		return res, errors.New("container: dojo-check printed nothing")
	}
	return backend.CheckResult{Output: r.Answer, Duration: time.Since(start)}, nil
}

// evidence returns the disk's seven volumes once its marker and each volume are this scope's and this
// disk's. A volume that is gone is backend.ErrNotFound: Docker would create an empty one on mount.
func (b *Backend) evidence(ctx context.Context, diskID uuid.UUID) ([]docker.VolumeMount, error) {
	disk := machineName(diskID)
	m, err := b.eng.VolumeInspect(ctx, markerName(disk))
	switch {
	case err != nil:
		return nil, mapMissing(err)
	case m.Labels["dojo.scope"] != b.cfg.Scope:
		return nil, errForeign(markerName(disk))
	}
	out := make([]docker.VolumeMount, 0, len(docker.StatePaths))
	for _, p := range docker.StatePaths {
		v, err := b.eng.VolumeInspect(ctx, volumeName(disk, p))
		switch {
		case err != nil:
			return nil, fmt.Errorf("container: disk %s, volume %s: %w", diskID, p, mapMissing(err))
		case v.Labels["dojo.scope"] != b.cfg.Scope || v.Labels["dojo.machine"] != diskID.String() || v.Labels["dojo.path"] != p:
			return nil, fmt.Errorf("container: volume %s is not disk %s's %s", v.Name, diskID, p)
		}
		out = append(out, docker.VolumeMount{Name: volumeName(disk, p), Path: p})
	}
	return out, nil
}

// startChecker makes and starts the checker and returns its control address once it answers. The caller holds
// the disk's lock; startChecker calls release once the container exists.
func (b *Backend) startChecker(ctx context.Context, diskID, cid uuid.UUID, evidence []docker.VolumeMount, release func()) (string, error) {
	name := machineName(cid)
	labels := b.labels(cid.String(), kindChecker)
	labels["dojo.disk"] = diskID.String()
	hk, err := control.DeriveHostKey(b.cfg.HostSeed, cid.String())
	if err != nil {
		return "", err
	}
	tarball, err := checkerTar(hk, b.pub)
	if err != nil {
		return "", err
	}
	if err := b.network(ctx, name, labels); err != nil {
		return "", err
	}
	if err := b.eng.NetworkConnect(ctx, name, b.cfg.Self); err != nil {
		return "", err
	}
	if err := b.eng.VolumeCreate(ctx, name+"-keys", labels); err != nil {
		return "", err
	}
	id, err := b.eng.CheckerCreate(ctx, docker.CheckerSpec{Name: name, Image: b.cfg.CheckerImage, Network: name, Keys: name + "-keys",
		Evidence: evidence, Labels: labels})
	if err != nil {
		return "", err
	}
	release()
	if err := b.eng.ContainerArchive(ctx, id, docker.CheckerDir, bytes.NewReader(tarball)); err != nil {
		return "", err
	}
	if err := b.eng.ContainerStart(ctx, id); err != nil {
		return "", err
	}
	ci, err := b.eng.ContainerInspect(ctx, name)
	if err != nil {
		return "", err
	}
	ip := ci.NetworkSettings.Networks[name].IPAddress
	if ip == "" {
		return "", fmt.Errorf("container: checker %s has no address", name)
	}
	addr := net.JoinHostPort(ip, "22")
	return addr, b.waitChecker(ctx, addr, cid.String())
}

// waitChecker polls the checker's control SSH (handshake and login only, nothing runs) until it answers.
func (b *Backend) waitChecker(ctx context.Context, addr, id string) error {
	wctx, cancel := context.WithTimeout(ctx, b.cfg.CheckerWait)
	defer cancel()
	for {
		actx, acancel := context.WithTimeout(wctx, attemptTimeout)
		err := b.ctl.Ping(actx, addr, id)
		acancel()
		if err == nil {
			return nil
		}
		select {
		case <-wctx.Done():
			return fmt.Errorf("container: checker did not answer within %s: %w", b.cfg.CheckerWait, err)
		case <-time.After(checkerPoll):
		}
	}
}

// removeChecker removes a checker's container, network and keys volume; a missing one counts as done.
func (b *Backend) removeChecker(ctx context.Context, name string) error {
	switch ci, err := b.eng.ContainerInspect(ctx, name); {
	case err == nil && (ci.Config.Labels["dojo.scope"] != b.cfg.Scope || ci.Config.Labels["dojo.kind"] != kindChecker):
		return errForeign(name)
	case err != nil && !errors.Is(err, docker.ErrNotFound):
		return err
	}
	_ = b.eng.NetworkDisconnect(ctx, name, b.cfg.Self)
	return errors.Join(
		ignoreMissing(b.eng.ContainerRemove(ctx, name)),
		ignoreMissing(b.eng.NetworkRemove(ctx, name)),
		ignoreMissing(b.eng.VolumeRemove(ctx, name+"-keys")),
	)
}
