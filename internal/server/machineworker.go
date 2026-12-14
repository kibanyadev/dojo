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
	// detachTimeout bounds the runner's stop and detach, under the 3 minute lease.
	detachTimeout = 2 * time.Minute
)

// MachineStore is the worker's storage: a lease, guarded step writes and the reads a step needs.
type MachineStore interface {
	LeaseMachines(ctx context.Context, n int) ([]repo.MachineLease, error)
	AdvanceMachine(ctx context.Context, m repo.MachineMove) (bool, error)
	EndMachine(ctx context.Context, l repo.MachineLease) (repo.MachineEnd, error)
	DetachExam(ctx context.Context, l repo.MachineLease) (bool, error)
	LoseCheckingMachine(ctx context.Context, l repo.MachineLease) (bool, error)
	ItemBundle(ctx context.Context, org pgtype.UUID, item string) (repo.MachineBundle, error)
	ExamBundle(ctx context.Context, attempt pgtype.UUID) (repo.ExamBundleRef, error)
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

// machineKind is the runner kind of a leased row: an empty Kind is a lab.
func machineKind(l repo.MachineLease) string {
	if l.Kind == runnerapi.KindExam {
		return runnerapi.KindExam
	}
	return runnerapi.KindLab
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

// writeContext is the bound of a result write: it outlives a cancelled ctx and starts when the write does, never
// before the runner call whose result it records (a call may take minutes, a bound made earlier would be spent).
func writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), machineWriteTimeout)
}

// step works one row outside any transaction and writes the result under a guard.
func (w *MachineWorker) step(ctx context.Context, l repo.MachineLease) (bool, error) {
	rid := uuidText(l.RunnerID)
	switch {
	case l.State == "creating":
		inst, err := w.Runner.Create(ctx, rid, machineKind(l))
		if err != nil {
			return false, runnerFailure{err}
		}
		wctx, cancel := writeContext(ctx)
		defer cancel()
		return w.Store.AdvanceMachine(wctx, repo.MachineMove{Lease: l, State: "warm", InstanceID: inst.InstanceID, PrivateIP: inst.PrivateIP})
	case l.State == "checking":
		return w.detach(ctx, l, rid)
	case l.State == "stopping":
		return w.stop(ctx, l, rid)
	case l.State != "preparing":
		return false, nil
	}
	if code := resumeCode(l); code != "" { // R3: never resume setup or key
		return w.restart(ctx, l, code), nil
	}
	move := repo.MachineMove{Lease: l, State: "preparing"}
	switch l.Step {
	case "": // "Finding a machine": the row already holds a fresh runner id
		move.Step = "machine"
	case "machine": // "Starting it"
		inst, err := w.Runner.Create(ctx, rid, machineKind(l))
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
	wctx, cancel := writeContext(ctx) // after the runner calls above, which may have used the whole step
	defer cancel()
	ok, err := w.Store.AdvanceMachine(wctx, move)
	if err != nil || !ok {
		return false, err
	}
	if move.State == "ready" && machineKind(l) == runnerapi.KindLab { // R4, R16: after the machine write commits, in its own transaction
		if err := w.Store.RecordLabEvent(wctx, l.LearnerID, "lab.started", l.ItemID); err != nil {
			slog.Error("lab.started was not written", "machine", uuidText(l.ID), "error", err)
		}
	}
	return true, nil
}

// setupScript reads setup.sh from the verified bundle in memory (R9): a ticket's, or for an exam machine the one the
// attempt's snapshot names, under its recorded size and hash (R67).
func (w *MachineWorker) setupScript(ctx context.Context, l repo.MachineLease) ([]byte, runnerapi.Owner, error) {
	owner := runnerapi.Owner{LearnerID: uuidText(l.LearnerID)}
	var opened *catalog.Opened
	if machineKind(l) == runnerapi.KindExam {
		ref, err := w.Store.ExamBundle(ctx, l.AttemptID)
		if err != nil {
			return nil, owner, err
		}
		data, err := w.Bundles.Get(ctx, ref.Key, ref.Bytes)
		if err != nil {
			return nil, owner, err
		}
		if int64(len(data)) != ref.Bytes {
			return nil, owner, errors.New("exam bundle is not the size its snapshot recorded")
		}
		if opened, err = catalog.ReadExamBundle(data, ref.SHA256); err != nil {
			return nil, owner, err
		}
		owner.AttemptID = uuidText(l.AttemptID)
	} else {
		ref, err := w.Store.ItemBundle(ctx, l.OrgID, l.ItemID)
		if err != nil {
			return nil, owner, err
		}
		data, err := w.Bundles.Get(ctx, ref.Key, catalog.MaxBundleBytes)
		if err != nil {
			return nil, owner, err
		}
		if opened, err = catalog.ReadBundle(data, ref.SHA256); err != nil {
			return nil, owner, err
		}
		owner.ItemID = l.ItemID
	}
	script, ok := opened.File("setup.sh")
	if !ok {
		return nil, owner, errors.New("bundle has no setup.sh")
	}
	return script, owner, nil
}

// setup assigns the machine and runs the setup.sh of its bundle.
func (w *MachineWorker) setup(ctx context.Context, l repo.MachineLease, rid string) error {
	script, owner, err := w.setupScript(ctx, l)
	if err != nil {
		return err
	}
	if err := w.Runner.Assign(ctx, rid, owner); err != nil {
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
func (w *MachineWorker) stop(ctx context.Context, l repo.MachineLease, rid string) (bool, error) {
	if l.RunnerID.Valid {
		if err := w.Runner.Destroy(ctx, rid); err != nil {
			return false, err
		}
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	end, err := w.Store.EndMachine(wctx, l)
	if err != nil || !end.Ended {
		return false, err
	}
	if machineKind(l) == runnerapi.KindExam { // the exam's events are its own (design 3.13): no lab.stopped, no lab.failed
		return true, nil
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

// detach is the evidence step of a submitted exam machine (R71): the runner stops it and detaches its disk, then one
// transaction records it. The teardown row predates the call (the submit inserted it), so a failure here strands
// nothing. A machine the runner no longer has ends lost (lostChecking, R78); any other failure retries when the lease runs out.
func (w *MachineWorker) detach(ctx context.Context, l repo.MachineLease, rid string) (bool, error) {
	if !l.RunnerID.Valid {
		return false, nil
	}
	dctx, cancel := context.WithTimeout(ctx, detachTimeout)
	defer cancel()
	_, err := w.Runner.Detach(dctx, rid)
	switch {
	case errors.Is(err, runnerapi.ErrNotFound):
		return w.lostChecking(ctx, l, rid)
	case err != nil:
		return false, err
	}
	wctx, wcancel := writeContext(ctx) // the detach may have used its whole bound: the write gets its own
	defer wcancel()
	return w.Store.DetachExam(wctx, l)
}

// lostChecking ends a checking machine the runner no longer has (R71, R78). Detach answers 404 only when there is no
// container (an existing one is stopped and its disk marked, idempotently, however often asked), so the instance is
// gone; a detach whose answer was lost and whose container the reaper removed later lands here too, and the teardown
// row then deletes that disk. The reconciler cannot take this row when the runner lists nothing (its mass-loss
// guard), so the evidence step ends it: the runner frees what the container left, then the row is failed as lost, and
// the sweeper's step 7 loses the attempt. A failed destroy keeps the lease and retries.
func (w *MachineWorker) lostChecking(ctx context.Context, l repo.MachineLease, rid string) (bool, error) {
	slog.Warn("exam machine to detach is gone, ending it lost", "machine", uuidText(l.ID))
	if err := w.Runner.Destroy(ctx, rid); err != nil {
		return false, err
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	return w.Store.LoseCheckingMachine(wctx, l)
}
