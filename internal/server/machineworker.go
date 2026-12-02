package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	defaultMachineInterval = 1
	defaultMachineBatch    = 4
	// machineWriteTimeout bounds a result write made after the context ended: the runner call already
	// happened, so the row must still learn it.
	machineWriteTimeout = 10 * time.Second
)

// MachineStore is the worker's storage: a lease, guarded step writes and the reads a step needs.
type MachineStore interface {
	LeaseMachines(ctx context.Context, n int) ([]repo.MachineLease, error)
	AdvanceMachine(ctx context.Context, m repo.MachineMove) (bool, error)
	EndMachine(ctx context.Context, l repo.MachineLease) (repo.MachineEnd, error)
	ItemBundle(ctx context.Context, org pgtype.UUID, item string) (repo.MachineBundle, error)
	LearnerKey(ctx context.Context, learner pgtype.UUID) (string, error)
	RecordLabEvent(ctx context.Context, learner pgtype.UUID, typ, item string) error
	FailMachine(ctx context.Context, l repo.MachineLease, reason, detail string) (bool, error)
	RestartMachine(ctx context.Context, l repo.MachineLease, backoff time.Duration) (bool, error)
	MarkMachineFailure(ctx context.Context, l repo.MachineLease, detail string) (bool, error)
	RecordLabFailed(ctx context.Context, learner pgtype.UUID, item, reason, detail string) error
}

// BundleSource reads a bundle from the object store, never more than maxBytes.
type BundleSource interface {
	Get(ctx context.Context, key string, maxBytes int64) ([]byte, error)
}

// MachineWorker drives hosted machines one step per tick (design 3.11, the happy path): a pool row from
// creating to warm, a learner's row through machine, boot, setup and key to ready, and a stopping row to
// its final state.
type MachineWorker struct {
	Store   MachineStore
	Runner  Runner
	Bundles BundleSource
	Batch   int
}

// ParseMachine reads DOJO_MACHINE_INTERVAL_SECONDS (default 1) and DOJO_MACHINE_BATCH (default 4).
func ParseMachine(get func(string) string) (time.Duration, int, error) {
	secs, err := envInt(get, "DOJO_MACHINE_INTERVAL_SECONDS", defaultMachineInterval, 3600)
	if err != nil {
		return 0, 0, err
	}
	batch, err := envInt(get, "DOJO_MACHINE_BATCH", defaultMachineBatch, 50)
	if err != nil {
		return 0, 0, err
	}
	return time.Duration(secs) * time.Second, batch, nil
}

// RunMachineWorker ticks until ctx ends; a failed tick is logged and the next one tries again.
func RunMachineWorker(ctx context.Context, w *MachineWorker, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Error("machine tick failed", "error", err)
		}
	}
}

// Tick takes up to Batch rows one step each. Each row is leased right before it is worked, so a slow runner
// call on one row (up to 150 s) never runs the lease of the next one out. It returns how many rows it moved.
// A step that failed on the API side keeps its lease and is taken again when it runs out; a runner failure or a
// failed setup is handled by fail (machinefail.go).
func (w *MachineWorker) Tick(ctx context.Context) (int, error) {
	// Design 3.11: the timers run first, so an overdue row is ended before the pool step can admit or rotate it.
	moved := w.runTimers(ctx)
	w.balancePool(ctx)
	for i := 0; i < w.Batch; i++ {
		if ctx.Err() != nil {
			return moved, ctx.Err()
		}
		leases, err := w.Store.LeaseMachines(ctx, 1)
		if err != nil {
			return moved, err
		}
		if len(leases) == 0 {
			break
		}
		l := leases[0]
		ok, err := w.step(ctx, l)
		if err != nil {
			slog.Error("machine step failed", "machine", uuidText(l.ID), "state", l.State, "step", l.Step, "error", err)
			if w.fail(ctx, l, err) {
				moved++
			}
			continue
		}
		if ok {
			moved++
		}
	}
	return moved, nil
}

// step works one row outside any transaction and writes the result under a guard.
func (w *MachineWorker) step(ctx context.Context, l repo.MachineLease) (bool, error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineWriteTimeout)
	defer cancel()
	rid := uuidText(l.RunnerID)
	switch {
	case l.State == "creating":
		inst, err := w.Runner.Create(ctx, rid)
		if err != nil {
			return false, runnerFailure{err}
		}
		return w.Store.AdvanceMachine(wctx, repo.MachineMove{Lease: l, State: "warm", InstanceID: inst.InstanceID, PrivateIP: inst.PrivateIP})
	case l.State == "stopping":
		return w.stop(ctx, wctx, l, rid)
	case l.State != "preparing":
		return false, nil
	}
	if code := resumeCode(l); code != "" { // R3: never resume setup or key
		return w.restart(ctx, wctx, l, code), nil
	}
	move := repo.MachineMove{Lease: l, State: "preparing"}
	switch l.Step {
	case "": // "Finding a machine": the row already holds a fresh runner id
		move.Step = "machine"
	case "machine": // "Starting it"
		inst, err := w.Runner.Create(ctx, rid)
		if err != nil {
			return false, runnerFailure{err}
		}
		move.Step, move.InstanceID, move.PrivateIP = "boot", inst.InstanceID, inst.PrivateIP
	case "boot": // "Breaking the server on purpose"
		if err := w.setup(ctx, l, rid); err != nil {
			return false, err
		}
		move.Step = "setup"
	case "setup": // "Adding your key", then ready
		key, err := w.Store.LearnerKey(ctx, l.LearnerID)
		if err != nil {
			return false, err
		}
		keys := []string{}
		if key != "" {
			keys = append(keys, key)
		}
		if err := w.Runner.SetKeys(ctx, rid, keys); err != nil {
			return false, runnerFailure{err}
		}
		move.State, move.Step, move.KeyAuthorized = "ready", "key", key != ""
	default:
		return false, nil
	}
	ok, err := w.Store.AdvanceMachine(wctx, move)
	if err != nil || !ok {
		return false, err
	}
	if move.State == "ready" { // R4, R16: after the machine write commits, in its own transaction
		if err := w.Store.RecordLabEvent(wctx, l.LearnerID, "lab.started", l.ItemID); err != nil {
			slog.Error("lab.started was not written", "machine", uuidText(l.ID), "error", err)
		}
	}
	return true, nil
}

// setup assigns the machine and runs the item's setup.sh, read from the verified bundle in memory (R9).
func (w *MachineWorker) setup(ctx context.Context, l repo.MachineLease, rid string) error {
	ref, err := w.Store.ItemBundle(ctx, l.OrgID, l.ItemID)
	if err != nil {
		return err
	}
	data, err := w.Bundles.Get(ctx, ref.Key, catalog.MaxBundleBytes)
	if err != nil {
		return err
	}
	opened, err := catalog.ReadBundle(data, ref.SHA256)
	if err != nil {
		return err
	}
	script, ok := opened.File("setup.sh")
	if !ok {
		return errors.New("bundle has no setup.sh")
	}
	if err := w.Runner.Assign(ctx, rid, runnerapi.Owner{LearnerID: uuidText(l.LearnerID), ItemID: l.ItemID}); err != nil {
		return runnerFailure{err}
	}
	res, err := w.Runner.Setup(ctx, rid, script)
	if err != nil {
		return runnerFailure{err}
	}
	if res.ExitCode != 0 {
		return setupFailure{code: res.ExitCode, output: res.Output}
	}
	return nil
}

// stop destroys the instance, then writes the final state; a failed destroy leaves the row stopping.
func (w *MachineWorker) stop(ctx, wctx context.Context, l repo.MachineLease, rid string) (bool, error) {
	if l.RunnerID.Valid {
		if err := w.Runner.Destroy(ctx, rid); err != nil {
			return false, err
		}
	}
	end, err := w.Store.EndMachine(wctx, l)
	if err != nil || !end.Ended {
		return false, err
	}
	if end.State == "failed" {
		w.recordLabFailed(wctx, l, end)
	}
	if end.State == "destroyed" && end.LearnerID.Valid {
		if err := w.Store.RecordLabEvent(wctx, end.LearnerID, "lab.stopped", end.ItemID); err != nil {
			slog.Error("lab.stopped was not written", "machine", uuidText(l.ID), "error", err)
		}
	}
	return true, nil
}
