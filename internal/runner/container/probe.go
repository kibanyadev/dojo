package container

import (
	"context"
	"errors"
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

// Exit codes of limitsScript.
const (
	limitsBoundExit    = 0  // the write was refused: nsdelegate binds the limits
	limitsWritableExit = 10 // the write succeeded: root inside can lift its own limits
	limitsMissingExit  = 20 // pids.max is missing, unreadable or not a number: the check proves nothing
)

// limitsScript takes the cgroup directory as $1 (default /sys/fs/cgroup). Reading a numeric pids.max is the
// positive control, so a failed write after it counts as a refusal; the verdict rests on exit statuses only,
// since shells word write errors differently (dash prints "I/O error" with no errno).
const limitsScript = `d=${1:-/sys/fs/cgroup}; f=$d/pids.max
old=$(cat "$f" 2>/dev/null) || exit 20
case $old in ''|*[!0-9]*) exit 20 ;; esac
if { echo max > "$f"; } 2>/dev/null; then
  echo "$old" > "$f" 2>/dev/null
  exit 10
fi
exit 0`

var limitsBound = []string{"sh", "-c", limitsScript}

// limitsFromExit maps limitsScript's exit code to a verdict; anything unlisted (127, 137...) is an error.
func limitsFromExit(code int) (bool, error) {
	switch code {
	case limitsBoundExit:
		return true, nil
	case limitsWritableExit:
		return false, nil
	case limitsMissingExit:
		return false, errors.New("container: limits check inconclusive: the machine has no readable numeric /sys/fs/cgroup/pids.max")
	default:
		return false, fmt.Errorf("container: limits check inconclusive: the check exited %d", code)
	}
}

// Probe runs a container with a machine's exact options and fails unless its /sys/fs/cgroup reads rw, so a
// daemon that ignores writable-cgroups fails loudly instead of booting machines without systemd (R18). The
// probe leaves nothing behind.
func (b *Backend) Probe(ctx context.Context) error {
	code, err := b.probeExit(ctx, writableCgroup)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("container: the daemon did not make cgroup2 writable (exit %d): it ignores writable-cgroups, so machines cannot boot systemd", code)
	}
	return nil
}

// LimitsBound reports whether the host refuses root inside a machine writing its own pids.max (cgroup2
// nsdelegate). When false, the 10 s re-apply is the only bound on the limits (R18). An inconclusive check
// (missing pids.max, a missing shell, an unexpected failure) is an error, never "bound".
func (b *Backend) LimitsBound(ctx context.Context) (bool, error) {
	code, err := b.probeExit(ctx, limitsBound)
	if err != nil {
		return false, err
	}
	return limitsFromExit(code)
}

func (b *Backend) probeExit(ctx context.Context, cmd []string) (code int, err error) {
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
	id, err := b.provision(ctx, name, b.labels(strings.TrimPrefix(name, "dojo-m-"), "probe"), cmd, nil)
	if err != nil {
		return 0, fmt.Errorf("container: cgroup probe: %w", err)
	}
	if err := b.eng.ContainerStart(ctx, id); err != nil {
		return 0, fmt.Errorf("container: cgroup probe: %w", err)
	}
	for {
		ci, err := b.eng.ContainerInspect(ctx, name)
		if err != nil {
			return 0, fmt.Errorf("container: cgroup probe: %w", err)
		}
		if ci.State.Status == "exited" || ci.State.Status == "dead" {
			return ci.State.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("container: cgroup probe: %w", ctx.Err())
		case <-time.After(b.cfg.Poll):
		}
	}
}
