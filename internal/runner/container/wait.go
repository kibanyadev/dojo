package container

import (
	"bytes"
	"context"
	"fmt"
	"time"
)

const (
	attemptTimeout = 5 * time.Second // one control SSH try while waiting for sshd
	defaultPoll    = 500 * time.Millisecond
	defaultSSHWait = 120 * time.Second
	defaultSysWait = 60 * time.Second // 3.11 said 10 s; CI runners boot slower
)

// waitReady waits for the control SSH to answer with the pinned host key, then for systemd to settle on
// running or degraded (3.11 Create step 5).
func (b *Backend) waitReady(ctx context.Context, addr, id string) error {
	sshCtx, cancel := context.WithTimeout(ctx, b.cfg.SSHWait)
	defer cancel()
	var last error
	for {
		res, err := b.ctl.Exec(sshCtx, addr, id, []byte("true"), attemptTimeout)
		if err == nil && res.ExitCode == 0 {
			break
		}
		if err == nil {
			err = fmt.Errorf("exit code %d", res.ExitCode)
		}
		last = err
		select {
		case <-sshCtx.Done():
			return fmt.Errorf("container: control SSH did not answer within %s: %w", b.cfg.SSHWait, last)
		case <-time.After(b.cfg.Poll):
		}
	}
	// `is-system-running` exits non-zero for degraded, so the state is read from the output, not the exit code.
	res, err := b.ctl.Exec(ctx, addr, id, []byte("systemctl is-system-running --wait"), b.cfg.SystemdWait)
	if err != nil {
		return fmt.Errorf("container: wait for systemd: %w", err)
	}
	state := string(lastLine(res.Output))
	if state != "running" && state != "degraded" {
		return fmt.Errorf("container: systemd is %q, want running or degraded", state)
	}
	return nil
}

func lastLine(b []byte) []byte {
	b = bytes.TrimSpace(b)
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return bytes.TrimSpace(b)
}
