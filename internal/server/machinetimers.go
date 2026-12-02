package server

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// timerBatch bounds how many rows each timer moves in one tick (design 3.11); the rest wait for the next.
const timerBatch = 50

// MachineTimerStore is the timer pass (design 3.11): guarded updates that move overdue rows on, plus the two
// events a row that never reaches the worker's destroy needs. repo.Store implements it; the worker finds it on
// its Store by type, so the MachineStore interface is unchanged.
type MachineTimerStore interface {
	RunMachineTimers(ctx context.Context, limit int) ([]repo.TimerEnding, error)
	RecordLabEvent(ctx context.Context, learner pgtype.UUID, typ, item string) error
	RecordLabFailed(ctx context.Context, learner pgtype.UUID, item, reason, detail string) error
}

// The production store must run the timers: a signature drift would otherwise disable them silently.
var _ MachineTimerStore = (*repo.Store)(nil)

// runTimers runs the timer pass before the pool step and the leases and returns how many rows it moved. A failure is
// logged, never returned: the machines keep running and the next tick tries again. Rows a timer ended directly
// (a queued start has no instance, R20) get their lab event here, in their own transaction after the write (R4,
// R16); a row sent to stopping gets it from the destroy.
func (w *MachineWorker) runTimers(ctx context.Context) int {
	ts, ok := w.Store.(MachineTimerStore)
	if !ok {
		return 0
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineWriteTimeout)
	defer cancel()
	ends, err := ts.RunMachineTimers(wctx, timerBatch)
	if err != nil {
		slog.Error("machine timers failed", "error", err)
	}
	for _, e := range ends {
		switch e.State {
		case "failed":
			reason, detail := labFailure(e.EndReason, "")
			err = ts.RecordLabFailed(wctx, e.LearnerID, e.ItemID, reason, detail)
		case "destroyed":
			err = ts.RecordLabEvent(wctx, e.LearnerID, "lab.stopped", e.ItemID)
		default:
			continue
		}
		if err != nil {
			slog.Error("machine timer event was not written", "machine", uuidText(e.ID), "state", e.State, "error", err)
		}
	}
	return len(ends)
}
