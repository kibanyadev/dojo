package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kibanyadev/dojo/internal/flags"
)

// LabOpenError means the learner already holds a hosted lab for another item (R5).
type LabOpenError struct{ ItemID string }

func (e *LabOpenError) Error() string { return "lab open for " + e.ItemID }

// StartLabParams is one POST /v1/labs. Key is the validated public key of a bearer call; CLIToken is that call's token.
type StartLabParams struct {
	LearnerID pgtype.UUID
	ItemID    string
	CLIToken  pgtype.UUID
	Key       string
}

// StartLabResult is the lab and whether this call made it (202) or found it already active (200).
type StartLabResult struct {
	Lab     GetLabViewRow
	Created bool
}

// flagInt reads a numeric system flag inside the transaction; a missing, malformed or out-of-bounds one reads as 0, so a
// bad flag stops admission and never lifts a ceiling (design 3.11, Flags).
func flagInt(ctx context.Context, q *Queries, key string) int64 {
	raw, err := q.GetSystemFlag(ctx, key)
	if err != nil {
		return 0
	}
	return decodeIntFlag(key, raw)
}

// decodeIntFlag is the stored value of an integer flag, or 0 when it is not one within its bounds.
func decodeIntFlag(key string, raw []byte) int64 {
	v, ok := flags.Decode(key, raw)
	if !ok || v.Kind != flags.KindInt {
		return 0
	}
	return int64(v.Int)
}

// StartLab admits a hosted lab under advisory lock (4, 0) (R16): a repeat for the active item, a refusal,
// a row admitted at once (onto a warm machine when one is usable, R19) or a queued row. The learner's key is
// stored on the calling token only when the start is new. ticket.started follows in its own class 1
// transaction, never inside the admission one.
func (s *Store) StartLab(ctx context.Context, p StartLabParams) (StartLabResult, error) {
	res, err := s.startLab(ctx, p)
	if isActiveLabConflict(err) {
		// Another writer took the learner's one active slot without our lock: the unique index is the
		// last line of defense (R5). Answer from what is there now, never a 500.
		return activeLabResult(ctx, s.q, p)
	}
	return res, err
}

// isActiveLabConflict reports a unique violation of the one-active-lab index.
func isActiveLabConflict(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "machines_one_active_lab_idx"
}

// activeLabResult answers a start from the learner's active lab: the same item is a repeat, another is lab_open.
func activeLabResult(ctx context.Context, q *Queries, p StartLabParams) (StartLabResult, error) {
	active, err := q.GetActiveLab(ctx, p.LearnerID)
	if err != nil {
		return StartLabResult{}, err
	}
	if active.ItemID.String != p.ItemID {
		return StartLabResult{}, &LabOpenError{ItemID: active.ItemID.String}
	}
	view, err := q.GetLabView(ctx, active.ID)
	return StartLabResult{Lab: view}, err
}

// freeExamSlots is design 3.13's free exam slots: what max_exam_machines leaves after the exams in use and the
// exam pool. Lab admission counts them as taken (R51).
func freeExamSlots(slots, inUse, pool int64) int64 { return max(0, slots-inUse-pool) }

// heldWithExamSlots is held plus the free exam slots: the load a new lab machine must fit under the ceiling.
func heldWithExamSlots(ctx context.Context, q *Queries, load CountMachineLoadRow) int64 {
	return load.Held + freeExamSlots(flagInt(ctx, q, "max_exam_machines"), load.ExamsInUse, load.ExamPool)
}

// admissionRoom is the room rule of design 3.11, shared by POST and the worker's admission step: labs held
// under max_free_lab_machines, and either a usable warm row (claimed here, R19) or held, plus the free exam
// slots (R51), under max_concurrent_machines. It must run under the class 4 lock, after CountMachineLoad.
func admissionRoom(ctx context.Context, q *Queries, load CountMachineLoadRow) (warm ClaimWarmMachineRow, hasWarm, ok bool, err error) {
	if load.LabsHeld >= flagInt(ctx, q, "max_free_lab_machines") {
		return warm, false, false, nil
	}
	warm, err = q.ClaimWarmMachine(ctx)
	hasWarm = err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return warm, false, false, fmt.Errorf("claim warm: %w", err)
	}
	return warm, hasWarm, hasWarm || heldWithExamSlots(ctx, q, load) < flagInt(ctx, q, "max_concurrent_machines"), nil
}

// absorbWarm moves a claimed warm row's instance into the learner's row and ends the pool row as absorbed
// (R19). The pool row goes first, with its ids cleared, so the unique indexes never see the instance twice.
func absorbWarm(ctx context.Context, q *Queries, warm ClaimWarmMachineRow, lab pgtype.UUID) error {
	if err := q.EndAbsorbedMachine(ctx, warm.ID); err != nil {
		return fmt.Errorf("end absorbed: %w", err)
	}
	if err := q.MoveInstanceToLab(ctx, MoveInstanceToLabParams{ID: lab, RunnerID: warm.RunnerID, InstanceID: warm.InstanceID, PrivateIp: warm.PrivateIp}); err != nil {
		return fmt.Errorf("absorb: %w", err)
	}
	return nil
}

func (s *Store) startLab(ctx context.Context, p StartLabParams) (StartLabResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return StartLabResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	l, err := q.GetLearnerByID(ctx, p.LearnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return StartLabResult{}, ErrLearnerGone
	}
	if err != nil {
		return StartLabResult{}, fmt.Errorf("load learner: %w", err)
	}
	item, err := q.GetLabItem(ctx, GetLabItemParams{ID: p.ItemID, OrgID: l.OrgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return StartLabResult{}, ErrUnknownItem
	}
	if err != nil {
		return StartLabResult{}, fmt.Errorf("load item: %w", err)
	}
	if err := q.LockMachineAdmission(ctx); err != nil {
		return StartLabResult{}, fmt.Errorf("lock: %w", err)
	}

	// Nothing is written on these paths: the deferred rollback ends the tx.
	if res, err := activeLabResult(ctx, q, p); err == nil || errors.As(err, new(*LabOpenError)) {
		return res, err
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return StartLabResult{}, fmt.Errorf("active lab: %w", err)
	}

	// R61: an attempt holds the learner's one machine. Read under the class 4 lock, as an exam Start reads the lab.
	if open, err := q.HasOpenExamMachineAttempt(ctx, l.ID); err != nil {
		return StartLabResult{}, fmt.Errorf("open exam: %w", err)
	} else if open {
		return StartLabResult{}, ErrExamOpen
	}

	// R34: hours are checked once at the start, after the repeat answer (a repeat is not a start) and before admission.
	if err := checkHours(ctx, tx, l.ID); err != nil {
		return StartLabResult{}, err
	}

	load, err := q.CountMachineLoad(ctx)
	if err != nil {
		return StartLabResult{}, fmt.Errorf("count machines: %w", err)
	}
	// Admission needs an empty queue and room (admissionRoom); nobody jumps the line.
	var warm ClaimWarmMachineRow
	admit, hasWarm := false, false
	if load.Queued == 0 {
		warm, hasWarm, admit, err = admissionRoom(ctx, q, load)
		if err != nil {
			return StartLabResult{}, err
		}
	}

	in := InsertLabParams{OrgID: l.OrgID, LearnerID: l.ID, ItemID: pgtype.Text{String: p.ItemID, Valid: true}, State: "queued"}
	if admit {
		in.State, in.FromPool = "preparing", hasWarm
		if !hasWarm {
			in.RunnerID = pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}
		}
	}
	id, err := q.InsertLab(ctx, in)
	if err != nil {
		return StartLabResult{}, fmt.Errorf("insert lab: %w", err)
	}
	if in.FromPool {
		if err := absorbWarm(ctx, q, warm, id); err != nil {
			return StartLabResult{}, err
		}
	}
	if p.Key != "" && p.CLIToken.Valid {
		if err := q.StoreCLIKey(ctx, StoreCLIKeyParams{ID: p.CLIToken, LearnerID: l.ID, Key: pgtype.Text{String: p.Key, Valid: true}}); err != nil {
			return StartLabResult{}, fmt.Errorf("store key: %w", err)
		}
	}
	view, err := q.GetLabView(ctx, id)
	if err != nil {
		return StartLabResult{}, fmt.Errorf("read lab: %w", err)
	}
	if err := notifyMachine(ctx, tx, l.ID, id, in.State); err != nil {
		return StartLabResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StartLabResult{}, fmt.Errorf("commit: %w", err)
	}

	// R4, R16: the event is a separate class 1 transaction after the machine write. A failure is logged and
	// not returned: the lab exists, and a retry would only find it (200, no event).
	payload, _ := json.Marshal(map[string]string{"item_id": p.ItemID, "lab": "hosted", "catalog_version": item.CatalogVersion})
	_, err = s.RecordEvents(ctx, l.ID, []EventIn{{
		ClientID: pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}, Type: "ticket.started", ItemID: p.ItemID,
		ClientAt: time.Now().UTC(), Payload: payload, Lab: "hosted",
	}})
	if err != nil {
		slog.Error("ticket.started for a hosted lab was not written", "machine", uuid.UUID(view.ID.Bytes).String(), "error", err)
	}
	return StartLabResult{Lab: view, Created: true}, nil
}
