package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	defaultActivitySeconds = 30
	// activityPassTimeout bounds one pass: the runner call has its own 10 s and each write is one short statement.
	activityPassTimeout = time.Minute
)

// ActivityStore is the activity poll's storage (design 3.12, R30 to R32, R36).
type ActivityStore interface {
	WithActivityLock(ctx context.Context, fn func(context.Context) error) (bool, error)
	OpenHostedSession(ctx context.Context, runnerID string, first, last time.Time) (bool, error)
	TouchMachineActivity(ctx context.Context, runnerID string, last time.Time) error
	StopIdleMachines(ctx context.Context, limit int) ([]repo.TimerEnding, error)
	QueueHoursMail(ctx context.Context) error
}

var _ ActivityStore = (*repo.Store)(nil)

// ActivityPoller reads the runner's connections and turns them into sessions, activity times and idle stops.
type ActivityPoller struct {
	Store  ActivityStore
	Runner Runner
}

// ActivityResult counts what one pass did.
type ActivityResult struct {
	Skipped bool // another task holds the lock
	Opened  int
	Idle    int
}

// ParseActivity reads DOJO_MACHINE_ACTIVITY_SECONDS (default 30, 5 to 300).
func ParseActivity(get func(string) string) (time.Duration, error) {
	secs, err := envInt(get, "DOJO_MACHINE_ACTIVITY_SECONDS", defaultActivitySeconds, 300)
	if err != nil {
		return 0, err
	}
	if secs < 5 {
		return 0, fmt.Errorf("DOJO_MACHINE_ACTIVITY_SECONDS must be a whole number from 5 to 300, got %d", secs)
	}
	return time.Duration(secs) * time.Second, nil
}

// RunActivityPoller passes until ctx ends; a failed pass is logged and the next one tries again.
func RunActivityPoller(ctx context.Context, p *ActivityPoller, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := p.Poll(ctx); err != nil && ctx.Err() == nil {
			slog.Error("activity poll failed", "error", err)
		}
	}
}

// Poll runs one pass under the class 4 lock (4, 2) (R30). A failed runner call, or any failed write, ends the pass
// before the idle stop: an idle decision is only made after a report that was read and written in full, so an
// unreachable runner never stops a learner who is typing.
func (p *ActivityPoller) Poll(ctx context.Context) (ActivityResult, error) {
	pctx, cancel := context.WithTimeout(ctx, activityPassTimeout)
	defer cancel()
	var res ActivityResult
	locked, err := p.Store.WithActivityLock(pctx, func(ctx context.Context) error {
		sessions, err := p.Runner.Sessions(ctx)
		if err != nil {
			return fmt.Errorf("runner sessions: %w", err)
		}
		for _, s := range sessions {
			if err := p.apply(ctx, s, &res); err != nil {
				return err
			}
		}
		ends, err := p.Store.StopIdleMachines(ctx, timerBatch)
		res.Idle = len(ends)
		if err != nil {
			return fmt.Errorf("idle stop: %w", err)
		}
		for _, e := range ends {
			slog.Info("lab stopped as idle", "machine", uuidText(e.ID))
		}
		return p.Store.QueueHoursMail(ctx)
	})
	res.Skipped = err == nil && !locked
	return res, err
}

// apply writes one runner report: a ready lab opens its session, a running one moves its activity time; ids no row
// holds, and ids that are not canonical UUIDs, are ignored.
func (p *ActivityPoller) apply(ctx context.Context, s runnerapi.Session, res *ActivityResult) error {
	if u, err := uuid.Parse(s.ID); err != nil || u.String() != s.ID {
		return nil
	}
	opened, err := p.Store.OpenHostedSession(ctx, s.ID, s.FirstSessionAt, s.LastActivityAt)
	if err != nil {
		return fmt.Errorf("open session %s: %w", s.ID, err)
	}
	if opened {
		res.Opened++
		return nil
	}
	if err := p.Store.TouchMachineActivity(ctx, s.ID, s.LastActivityAt); err != nil {
		return fmt.Errorf("touch %s: %w", s.ID, err)
	}
	return nil
}
