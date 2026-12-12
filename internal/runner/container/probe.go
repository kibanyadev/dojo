package container

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const probeTimeout = 60 * time.Second

// writableCgroup exits 0 when /sys/fs/cgroup is a cgroup2 mount that reads rw. The field after the mount point is its options.
var writableCgroup = []string{"grep", "-Eq", cgroupPattern, "/proc/self/mountinfo"}

// cgroupPattern matches the mount point exactly (not a sub-path), per-mount rw, type cgroup2 and a superblock that is rw too.
const cgroupPattern = ` /sys/fs/cgroup rw(,[^ ]*)? ([^ ]+ )*- cgroup2 [^ ]+ rw(,|$)`

// Probe runs a container with a machine's exact options and fails unless its /sys/fs/cgroup reads rw, so a
// daemon that ignores writable-cgroups fails loudly instead of booting machines without systemd (R18). The
// probe leaves nothing behind.
func (b *Backend) Probe(ctx context.Context) (err error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	name := "dojo-m-probe-" + uuid.NewString()[:8]
	defer func() {
		cctx, c := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer c()
		if e := b.remove(cctx, name); err == nil {
			err = e
		}
	}()
	id, err := b.provision(ctx, name, b.labels(strings.TrimPrefix(name, "dojo-m-"), "probe"), writableCgroup, nil)
	if err != nil {
		return fmt.Errorf("container: cgroup probe: %w", err)
	}
	if err := b.eng.ContainerStart(ctx, id); err != nil {
		return fmt.Errorf("container: cgroup probe: %w", err)
	}
	for {
		ci, err := b.eng.ContainerInspect(ctx, name)
		if err != nil {
			return fmt.Errorf("container: cgroup probe: %w", err)
		}
		if ci.State.Status == "exited" || ci.State.Status == "dead" {
			if ci.State.ExitCode != 0 {
				return fmt.Errorf("container: the daemon did not make cgroup2 writable (exit %d): it ignores writable-cgroups, so machines cannot boot systemd", ci.State.ExitCode)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("container: cgroup probe: %w", ctx.Err())
		case <-time.After(b.cfg.Poll):
		}
	}
}
