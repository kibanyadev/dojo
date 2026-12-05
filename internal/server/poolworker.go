package server

import (
	"context"
	"log/slog"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// PoolStore is the storage of the pool and queue step (design 3.11, Admission): the class 4 transaction that
// rotates expired warm rows, admits the head of the line and refills the pool. A MachineStore that also
// implements it gets the step at the start of every tick; one that does not (a test fake) skips it.
type PoolStore interface {
	BalancePool(ctx context.Context) (repo.PoolResult, error)
}

// The production store must take the pool step: a signature drift would otherwise turn off rotation, queue
// admission and refill silently.
var _ PoolStore = (*repo.Store)(nil)

// balancePool runs the pool step before the machine rows are leased, so a row it admits or creates is worked
// in the same tick. A failure is logged and never stops the machine steps.
func (w *MachineWorker) balancePool(ctx context.Context) {
	ps, ok := w.Store.(PoolStore)
	if !ok {
		return
	}
	res, err := ps.BalancePool(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("pool step failed", "error", err)
		}
		return
	}
	if res != (repo.PoolResult{}) {
		slog.Info("pool step", "rotated", res.Rotated, "admitted", res.Admitted, "refilled", res.Refilled, "exam_refilled", res.ExamRefilled)
	}
}
