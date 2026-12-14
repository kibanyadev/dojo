package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	// teardownEvery and teardownBatch are the worker's pass of design 3.14 (R82): every 60 seconds, 10 rows.
	teardownEvery = time.Minute
	teardownBatch = 10
	// teardownSweepEvery is the orphan sweep's period and orphanAge the age a listed disk needs before it is adopted.
	teardownSweepEvery  = time.Hour
	orphanAge           = time.Hour
	teardownCallTimeout = 90 * time.Second
)

// teardownDelays is the wait after the n-th failure; later failures wait the last one, so a row is never given up.
var teardownDelays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// TeardownStore is the worker's storage; *repo.Queries is one.
type TeardownStore interface {
	LeaseTeardownJobs(ctx context.Context, batch int32) ([]repo.LeaseTeardownJobsRow, error)
	FinishTeardownJob(ctx context.Context, id pgtype.UUID) (int64, error)
	FailTeardownJob(ctx context.Context, arg repo.FailTeardownJobParams) (int64, error)
	AdoptOrphanDisk(ctx context.Context, resourceID string) (int64, error)
}

// DiskRunner is the part of the runner the worker calls.
type DiskRunner interface {
	DeleteDisk(ctx context.Context, id string) error
	ListDisks(ctx context.Context) ([]runnerapi.Disk, error)
}

// TeardownWorker deletes the disks of due teardown_jobs rows and adopts orphan disks (design 3.14, R82).
type TeardownWorker struct {
	Store  TeardownStore
	Runner DiskRunner
	// Now is the clock of the orphan age; time.Now when nil.
	Now func() time.Time
}

// RunTeardownWorker ticks every minute and sweeps for orphans every hour until ctx ends; a failure is logged and retried.
func RunTeardownWorker(ctx context.Context, w *TeardownWorker) {
	t := time.NewTicker(teardownEvery)
	defer t.Stop()
	var lastSweep time.Time
	for {
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Error("teardown tick failed", "error", oneLineErr(err))
		}
		if time.Since(lastSweep) >= teardownSweepEvery {
			if err := w.Sweep(ctx); err != nil && ctx.Err() == nil {
				slog.Error("teardown sweep failed", "error", oneLineErr(err))
			} else if err == nil {
				lastSweep = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick leases due rows and deletes each disk outside every lock. It returns how many rows it marked done.
func (w *TeardownWorker) Tick(ctx context.Context) (int, error) {
	rows, err := w.Store.LeaseTeardownJobs(ctx, teardownBatch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, r := range rows {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		callCtx, cancel := context.WithTimeout(ctx, teardownCallTimeout)
		err := w.Runner.DeleteDisk(callCtx, r.ResourceID)
		cancel()
		if err == nil || errors.Is(err, runnerapi.ErrNotFound) {
			if _, err := w.Store.FinishTeardownJob(ctx, r.ID); err != nil {
				return done, err
			}
			done++
			continue
		}
		slog.Warn("disk teardown failed", "resource", r.ResourceID, "tries", r.Tries+1, "error", oneLineErr(err))
		msg := err.Error()
		if errors.Is(err, runnerapi.ErrInUse) {
			msg = "the disk's machine still exists"
		}
		if _, err := w.Store.FailTeardownJob(ctx, repo.FailTeardownJobParams{ID: r.ID, LastError: oneLine(msg), DelaySeconds: teardownDelay(r.Tries).Seconds()}); err != nil {
			return done, err
		}
	}
	return done, nil
}

// Sweep lists the runner's disks and gives every one detached more than an hour ago a due row (R82). A disk with an open row is left alone.
func (w *TeardownWorker) Sweep(ctx context.Context) error {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	disks, err := w.Runner.ListDisks(ctx)
	if err != nil {
		return err
	}
	for _, d := range disks {
		if d.DetachedAt.IsZero() || now().Sub(d.DetachedAt) < orphanAge {
			continue
		}
		n, err := w.Store.AdoptOrphanDisk(ctx, d.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.Warn("orphan disk adopted", "resource", d.ID)
		}
	}
	return nil
}

// teardownDelay is the wait after a failure that follows tries earlier ones.
func teardownDelay(tries int32) time.Duration {
	if tries < 0 || int(tries) >= len(teardownDelays) {
		return teardownDelays[len(teardownDelays)-1]
	}
	return teardownDelays[tries]
}

// oneLine keeps the first 500 characters of s on one line, for last_error.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 500 {
		return string(r[:500])
	}
	return s
}

func oneLineErr(err error) string { return oneLine(err.Error()) }
