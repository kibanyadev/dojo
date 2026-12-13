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

// MachineLease is one machine row claimed by a worker task (design 3.11). State, Step and RunnerID are what
// the worker read: every result write is guarded by them.
type MachineLease struct {
	ID         pgtype.UUID
	RunnerID   pgtype.UUID
	OrgID      pgtype.UUID
	LearnerID  pgtype.UUID
	ItemID     string
	Kind       string      // lab or exam
	AttemptID  pgtype.UUID // the exam attempt of an exam row (R51), else null
	State      string
	Step       string
	EndReason  string
	InstanceID string
	PrivateIP  string
	Tries      int    // fresh machines already given up on for this start (R3)
	Detail     string // failure_detail: set while a restart waits for its destroy to succeed
	// Reclaimed is true when the row had a lease that ran out: an earlier worker took the row and never freed it
	// (a crash, or a step that failed on the API side). In step boot or setup that means a script may have run.
	Reclaimed bool
}

// leaseMachinesSQL is the lease of design 3.11: a row is due when it has no live lease, and a claim lasts
// 3 minutes (a runner call takes at most 150 s). Rows another task holds are skipped.
const leaseMachinesSQL = `
WITH due AS (
    SELECT id, lease_until IS NOT NULL AS reclaimed FROM machines
    WHERE state IN ('creating', 'preparing', 'checking', 'stopping')
      AND (lease_until IS NULL OR lease_until <= clock_timestamp())
    ORDER BY created_at, id LIMIT $1 FOR UPDATE SKIP LOCKED)
UPDATE machines m SET lease_until = clock_timestamp() + interval '3 minutes'
FROM due WHERE m.id = due.id
RETURNING m.id, m.runner_id, m.org_id, m.learner_id, coalesce(m.item_id, ''), m.kind, m.attempt_id, m.state, coalesce(m.step, ''),
    coalesce(m.end_reason, ''), coalesce(m.instance_id, ''), coalesce(host(m.private_ip), ''),
    m.tries, coalesce(m.failure_detail, ''), due.reclaimed`

// LeaseMachines claims up to n due machine rows for 3 minutes, oldest first.
func (s *Store) LeaseMachines(ctx context.Context, n int) ([]MachineLease, error) {
	rows, err := s.pool.Query(ctx, leaseMachinesSQL, n)
	if err != nil {
		return nil, fmt.Errorf("lease machines: %w", err)
	}
	defer rows.Close()
	var out []MachineLease
	for rows.Next() {
		var l MachineLease
		if err := rows.Scan(&l.ID, &l.RunnerID, &l.OrgID, &l.LearnerID, &l.ItemID, &l.Kind, &l.AttemptID, &l.State, &l.Step, &l.EndReason, &l.InstanceID, &l.PrivateIP, &l.Tries, &l.Detail, &l.Reclaimed); err != nil {
			return nil, fmt.Errorf("lease machines: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// MachineMove is one step of a machine: the row goes to State and Step (empty is null). InstanceID and
// PrivateIP are set when non-empty; KeyAuthorized says the key step wrote a learner key.
type MachineMove struct {
	Lease         MachineLease
	State         string
	Step          string
	InstanceID    string
	PrivateIP     string
	KeyAuthorized bool
}

// advanceMachineSQL writes one step with a guard on the state, step and runner_id the worker read, so a
// stop that landed meanwhile is never overwritten. It frees the lease so the next tick takes the next step.
// warm gets ready_at and a 1 hour lifetime (R7); ready gets ready_at and the 90 minute cap (R6), or 30 minutes for an exam (R55).
const advanceMachineSQL = `
UPDATE machines SET
    state = $4::text, step = nullif($5::text, ''), step_at = clock_timestamp(), lease_until = NULL, updated_at = now(),
    instance_id = coalesce(nullif($6::text, ''), instance_id),
    private_ip = coalesce(nullif($7::text, '')::inet, private_ip),
    key_authorized = $8::boolean,
    ready_at = CASE WHEN $4::text IN ('warm', 'ready') THEN statement_timestamp() ELSE ready_at END,
    expires_at = CASE $4::text WHEN 'warm' THEN statement_timestamp() + interval '1 hour'
                               WHEN 'ready' THEN statement_timestamp() + CASE kind WHEN 'exam' THEN interval '30 minutes' ELSE interval '90 minutes' END
                               ELSE expires_at END
WHERE id = $1 AND state = $2 AND step IS NOT DISTINCT FROM nullif($3::text, '') AND runner_id IS NOT DISTINCT FROM $9::uuid
RETURNING learner_id, kind, attempt_id, (SELECT a.state FROM exam_attempts a WHERE a.id = machines.attempt_id)`

// AdvanceMachine writes one step and sends `event: machine` to the row's owner in the same transaction, so
// it reaches the stream at commit. A pool row has no owner and notifies nobody. It reports whether the row
// moved: false means it changed under the worker and nothing was written.
func (s *Store) AdvanceMachine(ctx context.Context, m MachineMove) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	l := m.Lease
	var owner, attempt pgtype.UUID
	var kind string
	var attemptState pgtype.Text
	err = tx.QueryRow(ctx, advanceMachineSQL, l.ID, l.State, l.Step, m.State, m.Step, m.InstanceID, m.PrivateIP, m.KeyAuthorized, l.RunnerID).Scan(&owner, &kind, &attempt, &attemptState)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("advance machine: %w", err)
	}
	if err := notifyMachineOwner(ctx, tx, owner, l.ID, kind, m.State, attempt, attemptState.String); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// notifyMachineOwner tells a row's owner what changed, routed by the row's kind: `event: machine` for a lab,
// `event: exam` with the attempt's state for an exam machine (design 3.13). An exam row whose attempt is gone
// (canceled) and a pool row with no owner notify nobody.
func notifyMachineOwner(ctx context.Context, tx pgx.Tx, owner, machine pgtype.UUID, kind, machineState string, attempt pgtype.UUID, attemptState string) error {
	switch {
	case !owner.Valid:
		return nil
	case kind == "exam":
		if !attempt.Valid || attemptState == "" {
			return nil
		}
		return notifyExam(ctx, tx, owner, attempt, attemptState)
	}
	return notifyMachine(ctx, tx, owner, machine, machineState)
}

// endMachineSQL writes the final state of R20 once the instance is gone: failed for the reasons that fail,
// destroyed for every other, with the instance ids cleared.
const endMachineSQL = `
UPDATE machines SET
    state = CASE WHEN end_reason IN ('setup', 'start_failed', 'queue_timeout', 'lost') THEN 'failed' ELSE 'destroyed' END,
    ended_at = clock_timestamp(), runner_id = NULL, instance_id = NULL, private_ip = NULL, lease_until = NULL, updated_at = now()
WHERE id = $1 AND state = 'stopping' AND runner_id IS NOT DISTINCT FROM $2::uuid
RETURNING learner_id, coalesce(item_id, ''), state, end_reason, coalesce(failure_detail, ''), attempt_id, kind,
    (SELECT a.state FROM exam_attempts a WHERE a.id = machines.attempt_id)`

// MachineEnd is the result of EndMachine.
type MachineEnd struct {
	Ended     bool
	LearnerID pgtype.UUID
	ItemID    string
	State     string
	EndReason string
	Detail    string // failure_detail as stored, already sanitized
	AttemptID pgtype.UUID
	Kind      string
}

// EndMachine writes the final state of a stopping row after its destroy was confirmed, and tells its owner.
// A lab with a learner that ends destroyed writes lab.stopped after commit (R4, R16); a row that is not
// stopping any more is left as it is.
func (s *Store) EndMachine(ctx context.Context, l MachineLease) (MachineEnd, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return MachineEnd{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var end MachineEnd
	var attemptState pgtype.Text
	err = tx.QueryRow(ctx, endMachineSQL, l.ID, l.RunnerID).Scan(&end.LearnerID, &end.ItemID, &end.State, &end.EndReason, &end.Detail, &end.AttemptID, &end.Kind, &attemptState)
	if errors.Is(err, pgx.ErrNoRows) {
		return MachineEnd{}, nil
	}
	if err != nil {
		return MachineEnd{}, fmt.Errorf("end machine: %w", err)
	}
	end.Ended = true
	if err := notifyMachineOwner(ctx, tx, end.LearnerID, l.ID, end.Kind, end.State, end.AttemptID, attemptState.String); err != nil {
		return MachineEnd{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return MachineEnd{}, fmt.Errorf("commit: %w", err)
	}
	return end, nil
}

// MachineBundle is where an item's bundle lives and the hash it must have.
type MachineBundle struct {
	Key    string
	SHA256 string
}

// ItemBundle reads the bundle reference of a ticket or practice item.
func (s *Store) ItemBundle(ctx context.Context, org pgtype.UUID, item string) (MachineBundle, error) {
	var b MachineBundle
	err := s.pool.QueryRow(ctx, `SELECT bundle_key, bundle_sha256 FROM catalog_items
		WHERE id = $1 AND org_id = $2 AND kind IN ('ticket', 'practice') AND bundle_key IS NOT NULL`, item, org).Scan(&b.Key, &b.SHA256)
	if err != nil {
		return MachineBundle{}, fmt.Errorf("item bundle: %w", err)
	}
	return b, nil
}

// ExamBundleRef is where an exam variant's bundle lives and the size and hash it must have, as the attempt's
// snapshot recorded them (R67).
type ExamBundleRef struct {
	Key    string
	SHA256 string
	Bytes  int64
}

// ExamBundle reads the bundle reference from the attempt's snapshot, never from the live variant: a catalog load
// may have changed or retired the variant since Start.
func (s *Store) ExamBundle(ctx context.Context, attempt pgtype.UUID) (ExamBundleRef, error) {
	var b ExamBundleRef
	err := s.pool.QueryRow(ctx, `SELECT def_snapshot->'variant'->>'bundle_key', def_snapshot->'variant'->>'bundle_sha256',
		(def_snapshot->'variant'->>'bundle_bytes')::bigint FROM exam_attempts WHERE id = $1 AND def_snapshot IS NOT NULL`, attempt).Scan(&b.Key, &b.SHA256, &b.Bytes)
	if err != nil {
		return ExamBundleRef{}, fmt.Errorf("exam bundle: %w", err)
	}
	return b, nil
}

// LearnerKey is the public key of the learner's newest non-revoked CLI token that has one (R10); "" when
// none, which is not an error: the key step is skipped.
func (s *Store) LearnerKey(ctx context.Context, learner pgtype.UUID) (string, error) {
	var key string
	err := s.pool.QueryRow(ctx, `SELECT ssh_public_key FROM cli_tokens
		WHERE learner_id = $1 AND revoked_at IS NULL AND ssh_public_key IS NOT NULL
		ORDER BY created_at DESC, id DESC LIMIT 1`, learner).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("learner key: %w", err)
	}
	return key, nil
}

// RecordLabEvent writes a server-made lab event (R4) in its own class 1 transaction, with a fresh UUIDv7 id
// and the server's time. The caller logs a failure: the machine write already committed.
func (s *Store) RecordLabEvent(ctx context.Context, learner pgtype.UUID, typ, item string) error {
	payload, _ := json.Marshal(map[string]string{"item_id": item})
	_, err := s.RecordEvents(ctx, learner, []EventIn{{
		ClientID: pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}, Type: typ, ItemID: item,
		ClientAt: time.Now().UTC(), Payload: payload,
	}})
	return err
}
