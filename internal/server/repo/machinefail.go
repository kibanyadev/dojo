package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// MaxMachineTries is how many fresh machines one start may use (R3): the first and one restart.
const MaxMachineTries = 2

// guardedMachine runs one guarded update on the row a worker read (state, step and runner_id unchanged) and
// sends the owner's event in the same transaction: `event: machine` for a lab, `event: exam` for an exam machine.
// It reports whether the guard held. An update that ends an exam machine (ends) locks the attempt first, the order
// of every exam transaction (attempt, then machine), and puts an attempt that was preparing back to preflight in the
// same transaction (R50): the clock never started, so nothing counts.
func (s *Store) guardedMachine(ctx context.Context, l MachineLease, sql string, newState string, ends bool, args ...any) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	attemptState := "preparing"
	if ends && l.AttemptID.Valid {
		err := tx.QueryRow(ctx, `SELECT state FROM exam_attempts WHERE id = $1 FOR UPDATE`, l.AttemptID).Scan(&attemptState)
		if errors.Is(err, pgx.ErrNoRows) {
			attemptState = "" // a canceled attempt: its row is gone and the machine row is all that is left
		} else if err != nil {
			return false, fmt.Errorf("lock attempt: %w", err)
		}
	}
	var owner pgtype.UUID
	err = tx.QueryRow(ctx, sql, append([]any{l.ID, l.State, l.Step, l.RunnerID}, args...)...).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("machine write: %w", err)
	}
	if ends && attemptState == "preparing" && l.AttemptID.Valid {
		if _, err := tx.Exec(ctx, `UPDATE exam_attempts SET state = 'preflight', updated_at = now() WHERE id = $1 AND state = 'preparing'`, l.AttemptID); err != nil {
			return false, fmt.Errorf("back to preflight: %w", err)
		}
		attemptState = "preflight"
	}
	if owner.Valid && newState != "" {
		if err := notifyMachineOwner(ctx, tx, owner, l.ID, l.Kind, newState, l.AttemptID, attemptState); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// $1 id, $2 state, $3 step, $4 runner_id: the guard every write here shares.
const machineGuard = `WHERE id = $1 AND state = $2 AND step IS NOT DISTINCT FROM nullif($3::text, '') AND runner_id IS NOT DISTINCT FROM $4::uuid`

const failMachineSQL = `
UPDATE machines SET state = 'stopping', end_reason = $5::text, failure_detail = nullif($6::text, ''),
    lease_until = NULL, updated_at = now() ` + machineGuard + ` AND state IN ('creating', 'preparing')
RETURNING learner_id`

// FailMachine moves a creating or preparing row to stopping with the reason that ends it (setup or
// start_failed) and the sanitized detail; the destroy then writes the final state (R20). Guarded like every
// worker write, so a stop that landed meanwhile keeps its own reason.
func (s *Store) FailMachine(ctx context.Context, l MachineLease, reason, detail string) (bool, error) {
	return s.guardedMachine(ctx, l, failMachineSQL, "stopping", true, reason, detail)
}

// restartMachineSQL is step 2 of the restart sequence (R3): a fresh runner_id, tries plus one, the old
// instance's ids cleared, step machine. The row stays preparing and so stays held. lease_until backs the
// next try off so a broken runner is not hammered.
const restartMachineSQL = `
UPDATE machines SET tries = tries + 1, runner_id = $5::uuid, instance_id = NULL, private_ip = NULL,
    step = 'machine', step_at = clock_timestamp(), from_pool = false, key_authorized = false, failure_detail = NULL,
    lease_until = clock_timestamp() + make_interval(secs => $6::float8), updated_at = now() ` + machineGuard + `
    AND state = 'preparing' AND tries < $7::int
RETURNING learner_id`

// RestartMachine writes step 2 of the restart sequence once the old instance's destroy returned 204. It
// refuses (false) when the row has no tries left: the caller ends it start_failed instead.
func (s *Store) RestartMachine(ctx context.Context, l MachineLease, backoff time.Duration) (bool, error) {
	fresh, err := uuid.NewV7()
	if err != nil {
		return false, fmt.Errorf("runner id: %w", err)
	}
	return s.guardedMachine(ctx, l, restartMachineSQL, "preparing", false, pgtype.UUID{Bytes: fresh, Valid: true}, backoff.Seconds(), MaxMachineTries-1)
}

const markMachineSQL = `UPDATE machines SET failure_detail = nullif($5::text, ''), updated_at = now() ` + machineGuard + `
    AND state = 'preparing'
RETURNING learner_id`

// MarkMachineFailure records the runner's error code on a preparing row whose destroy failed, and leaves the
// lease alone: the next lease sees the mark and goes on from the destroy instead of resuming the step.
func (s *Store) MarkMachineFailure(ctx context.Context, l MachineLease, detail string) (bool, error) {
	return s.guardedMachine(ctx, l, markMachineSQL, "", false, detail)
}

// RecordLabFailed writes the server-made lab.failed event (R4) in its own class 1 transaction, like
// RecordLabEvent. The caller caps detail at 512 characters.
func (s *Store) RecordLabFailed(ctx context.Context, learner pgtype.UUID, item, reason, detail string) error {
	p := map[string]string{"item_id": item, "reason": reason}
	if detail != "" {
		p["detail"] = detail
	}
	payload, _ := json.Marshal(p)
	_, err := s.RecordEvents(ctx, learner, []EventIn{{
		ClientID: pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}, Type: "lab.failed", ItemID: item,
		ClientAt: time.Now().UTC(), Payload: payload,
	}})
	return err
}
