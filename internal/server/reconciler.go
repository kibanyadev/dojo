package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	defaultReconcileSeconds = 60
	// lostAfter is how long a held row must have gone untouched before a missing instance counts as lost
	// (design 3.11): a row written moments ago may be ahead of the runner's list.
	lostAfter = 2 * time.Minute
	// maxLostPerPass is the most rows one pass may fail. More, or most of the held rows, or any with an empty
	// list, reads as a runner that lost its view (a wrong scope, a restart) rather than as instances that died.
	maxLostPerPass = 3
	// reconcileTimeout bounds one pass: every runner call has its own timeout, and this caps the sum so a pass
	// with many orphans cannot hold the lock for ever. What is left waits for the next pass.
	reconcileTimeout = 5 * time.Minute
	// reconcileWriteTimeout bounds an event written after the pass.
	reconcileWriteTimeout = 10 * time.Second
)

// ReconcileStore is the reconciler's storage.
type ReconcileStore interface {
	WithReconcileLock(ctx context.Context, fn func(context.Context) error) (bool, error)
	OwnedRunnerIDs(ctx context.Context) (map[string]struct{}, error)
	CountLostCandidates(ctx context.Context, present []string, minAge time.Duration) (candidates, held int, err error)
	LostRunnerIDs(ctx context.Context, present []string, minAge time.Duration) ([]string, error)
	LoseMachines(ctx context.Context, present []string, minAge time.Duration, only []string) ([]repo.LostMachine, error)
	RecordLabFailed(ctx context.Context, learner pgtype.UUID, item, reason, detail string) error
}

// Reconciler brings the runner's instances and the machine rows back in line (design 3.11): an instance no row
// owns is destroyed, a held row whose instance is gone is failed (lost) after the runner freed what it left
// (network, volume).
type Reconciler struct {
	Store  ReconcileStore
	Runner Runner
}

// ReconcileResult counts what one pass did.
type ReconcileResult struct {
	Skipped   bool // another task holds the lock
	Destroyed int
	Lost      int
	Blocked   bool // the mass-loss guard held the lost marking back this pass
}

// massLoss says whether failing candidates of held rows (with an instance) in one pass looks like a runner
// that lost its view. A lone loss is always believable unless the list is empty; several are not when they
// pass the bound or are over half of the held rows.
func massLoss(listed, candidates, held int) bool {
	switch {
	case candidates == 0:
		return false
	case listed == 0:
		return true
	case candidates > maxLostPerPass:
		return true
	}
	return candidates > 1 && candidates*2 > held
}

// ParseReconcile reads DOJO_RUNNER_RECONCILE_SECONDS (default 60).
func ParseReconcile(get func(string) string) (time.Duration, error) {
	secs, err := envInt(get, "DOJO_RUNNER_RECONCILE_SECONDS", defaultReconcileSeconds, 3600)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs) * time.Second, nil
}

// RunReconciler passes until ctx ends; a failed pass is logged and the next one tries again.
func RunReconciler(ctx context.Context, r *Reconciler, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := r.Reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Error("reconcile failed", "error", err)
		}
	}
}

// Reconcile runs one pass under the class 4 reconcile lock. A runner list that fails ends the pass having done
// nothing: with no list it is unknown what exists, so nothing is destroyed and nothing is lost. The rows read
// for ownership come after the list (a row exists before its create, so an instance in the list already has
// its row), and a runner id is matched exactly, as a canonical UUID.
func (r *Reconciler) Reconcile(ctx context.Context) (ReconcileResult, error) {
	pctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()
	var res ReconcileResult
	var lost []repo.LostMachine
	locked, err := r.Store.WithReconcileLock(pctx, func(ctx context.Context) error {
		listed, err := r.Runner.List(ctx)
		if err != nil {
			return err
		}
		owned, err := r.Store.OwnedRunnerIDs(ctx)
		if err != nil {
			return err
		}
		present := make([]string, 0, len(listed))
		for _, m := range listed {
			present = append(present, m.ID)
			if u, err := uuid.Parse(m.ID); err != nil || u.String() != m.ID {
				slog.Warn("reconcile: runner machine id is not a canonical UUID, left alone", "machine", m.ID)
				continue
			}
			if _, ok := owned[m.ID]; ok {
				continue
			}
			if err := r.Runner.Destroy(ctx, m.ID); err != nil {
				slog.Error("reconcile: orphan destroy failed", "machine", m.ID, "error", err)
				continue
			}
			slog.Warn("reconcile: destroyed an orphan instance", "machine", m.ID, "instance", m.InstanceID)
			res.Destroyed++
		}
		candidates, held, err := r.Store.CountLostCandidates(ctx, present, lostAfter)
		if err != nil {
			return err
		}
		if massLoss(len(listed), candidates, held) {
			res.Blocked = true
			slog.Error("reconcile: too many machines look lost, marking none this pass",
				"candidates", candidates, "held_with_instance", held, "listed", len(listed))
			return nil
		}
		ids, err := r.Store.LostRunnerIDs(ctx, present, lostAfter)
		if err != nil {
			return err
		}
		// Destroy first, then mark: the row keeps its runner id until the runner has freed the machine's network
		// and volume, so a crash or a failed destroy leaves a row the next pass finds again, never a leak. The
		// container is already gone, so this removes only what it left.
		freed := make([]string, 0, len(ids))
		for _, id := range ids {
			if err := r.Runner.Destroy(ctx, id); err != nil {
				slog.Error("reconcile: lost machine destroy failed, row kept for the next pass", "machine", id, "error", err)
				continue
			}
			freed = append(freed, id)
		}
		lost, err = r.Store.LoseMachines(ctx, present, lostAfter, freed)
		return err
	})
	res.Skipped = !locked
	res.Lost = len(lost)
	// R16: events are class 1 and never inside the class 4 transaction, so they come after the lock is released.
	wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), reconcileWriteTimeout)
	defer wcancel()
	for _, m := range lost {
		slog.Warn("reconcile: machine lost", "machine", uuidText(m.ID))
		if !m.LearnerID.Valid || m.AttemptID.Valid { // a pool row has no learner; an exam has no lab events
			continue
		}
		reason, detail := labFailure("lost", "instance_missing")
		if err := r.Store.RecordLabFailed(wctx, m.LearnerID, m.ItemID, reason, detail); err != nil {
			slog.Error("lab.failed was not written", "machine", uuidText(m.ID), "error", err)
		}
	}
	return res, err
}
