package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kibanyadev/dojo/internal/flags"
)

// maxAdmissionsPerStep bounds one admission transaction, so a long queue never holds the class 4 lock for long;
// the next tick takes the rest.
const maxAdmissionsPerStep = 50

// PoolResult counts what one BalancePool call did.
type PoolResult struct {
	Rotated      int // warm rows past their lifetime moved to stopping
	Admitted     int // queued labs admitted from the head of the line
	Refilled     int // pool rows inserted as creating
	ExamRefilled int // exam pool rows inserted as creating (R52)
}

// poolShortfall is how many pool rows the refill inserts: warm plus creating up to size, and never past the
// machine ceiling (held counts every row that holds an instance, plus the free exam slots, R51).
func poolShortfall(warm, creating, held, size, ceiling int64) int64 {
	return max(0, min(size-warm-creating, ceiling-held))
}

const (
	rotateWarmSQL = `
UPDATE machines SET state = 'stopping', end_reason = 'rotated', lease_until = NULL, updated_at = now()
WHERE state = 'warm' AND learner_id IS NULL AND expires_at <= clock_timestamp()`

	// The head is the queued row with the smallest (queued_at, id). The lock waits for a cancel that holds the
	// row: skipping it would admit a row behind the head (R19).
	queueHeadSQL = `
SELECT id, learner_id FROM machines
WHERE kind = 'lab' AND state = 'queued'
ORDER BY queued_at, id
LIMIT 1
FOR UPDATE`

	// The head becomes preparing in place (R19): assigned now, ten minutes to get ready. A pool row's ids move in
	// afterwards with MoveInstanceToLab; without one the row gets a fresh runner id and no step yet.
	admitQueuedSQL = `
UPDATE machines SET state = 'preparing', runner_id = $2, from_pool = $3::boolean,
    step = CASE WHEN $3::boolean THEN 'boot' END, assigned_at = clock_timestamp(),
    expires_at = clock_timestamp() + interval '10 minutes', lease_until = NULL, updated_at = now()
WHERE id = $1 AND state = 'queued'`

	poolCountsSQL = `
SELECT count(*) FILTER (WHERE state = 'warm'), count(*) FILTER (WHERE state = 'creating')
FROM machines WHERE kind = $1 AND learner_id IS NULL`

	insertPoolRowSQL = `INSERT INTO machines (kind, state, runner_id) VALUES ($2, 'creating', $1)`

	stillQueuedSQL = `SELECT id, learner_id FROM machines WHERE kind = 'lab' AND state = 'queued' ORDER BY queued_at, id`
)

// BalancePool is the worker's pool and queue step (design 3.11, Admission), one transaction under the class 4
// lock (R16): warm rows past expires_at go to stopping (rotated, R20) and the refill replaces them; then the
// head of the line is admitted for as long as there is room, and the first time there is none the step stops,
// so nobody behind the head is ever admitted first. The pool is refilled last, so a waiting learner has the
// capacity before a spare machine does, and only while hosted labs are open.
//
// Admission writes no event (ticket.started came with the POST). Every learner whose row changed, and every
// learner still queued behind an admission, gets `event: machine` at commit.
func (s *Store) BalancePool(ctx context.Context) (PoolResult, error) {
	var res PoolResult
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if err := q.LockMachineAdmission(ctx); err != nil {
		return res, fmt.Errorf("lock: %w", err)
	}

	tag, err := tx.Exec(ctx, rotateWarmSQL)
	if err != nil {
		return res, fmt.Errorf("rotate warm: %w", err)
	}
	res.Rotated = int(tag.RowsAffected())

	admitted, err := admitQueueHeads(ctx, tx, q)
	if err != nil {
		return res, err
	}
	res.Admitted = admitted

	if flagTrue(ctx, q, "hosted_labs_open") {
		if res.Refilled, err = refillPool(ctx, tx, q); err != nil {
			return res, err
		}
	}
	if res.ExamRefilled, err = refillExamPool(ctx, tx, q); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// flagTrue reads a boolean system flag inside the transaction; anything but a stored true reads as closed.
func flagTrue(ctx context.Context, q *Queries, key string) bool {
	raw, err := q.GetSystemFlag(ctx, key)
	return err == nil && decodeBoolFlag(key, raw)
}

func decodeBoolFlag(key string, raw []byte) bool {
	v, ok := flags.Decode(key, raw)
	return ok && v.Kind == flags.KindBool && v.Bool
}

// admitQueueHeads admits the head of the line while there is room (the rule POST uses) and notifies the
// admitted learners and the ones still waiting. It returns how many it admitted.
func admitQueueHeads(ctx context.Context, tx pgx.Tx, q *Queries) (int, error) {
	admitted := 0
	for admitted < maxAdmissionsPerStep {
		var id, learner pgtype.UUID
		err := tx.QueryRow(ctx, queueHeadSQL).Scan(&id, &learner)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return admitted, fmt.Errorf("queue head: %w", err)
		}
		load, err := q.CountMachineLoad(ctx)
		if err != nil {
			return admitted, fmt.Errorf("count machines: %w", err)
		}
		warm, hasWarm, ok, err := admissionRoom(ctx, q, load)
		if err != nil {
			return admitted, err
		}
		if !ok {
			break
		}
		runner := pgtype.UUID{}
		if !hasWarm {
			runner = pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}
		}
		if _, err := tx.Exec(ctx, admitQueuedSQL, id, runner, hasWarm); err != nil {
			return admitted, fmt.Errorf("admit head: %w", err)
		}
		if hasWarm {
			if err := absorbWarm(ctx, q, warm, id); err != nil {
				return admitted, err
			}
		}
		if err := notifyMachine(ctx, tx, learner, id, "preparing"); err != nil {
			return admitted, err
		}
		admitted++
	}
	if admitted == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, stillQueuedSQL)
	if err != nil {
		return admitted, fmt.Errorf("list queue: %w", err)
	}
	type waiting struct{ id, learner pgtype.UUID }
	var behind []waiting
	for rows.Next() {
		var w waiting
		if err := rows.Scan(&w.id, &w.learner); err != nil {
			rows.Close()
			return admitted, fmt.Errorf("list queue: %w", err)
		}
		behind = append(behind, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return admitted, fmt.Errorf("list queue: %w", err)
	}
	for _, w := range behind {
		if err := notifyMachine(ctx, tx, w.learner, w.id, "queued"); err != nil {
			return admitted, err
		}
	}
	return admitted, nil
}

// refillPool inserts creating lab rows until warm plus creating reach warm_pool_size, within the machine ceiling.
func refillPool(ctx context.Context, tx pgx.Tx, q *Queries) (int, error) {
	return fillPool(ctx, tx, q, "lab", flagInt(ctx, q, "warm_pool_size"))
}

// refillExamPool does the same for exam rows (R52): up to min(exam_warm_pool_size, max_exam_machines), and the
// free exam slots bound it, so the pool never passes max_exam_machines minus the exams in use.
func refillExamPool(ctx context.Context, tx pgx.Tx, q *Queries) (int, error) {
	slots := flagInt(ctx, q, "max_exam_machines")
	return fillPool(ctx, tx, q, "exam", min(flagInt(ctx, q, "exam_warm_pool_size"), slots))
}

func fillPool(ctx context.Context, tx pgx.Tx, q *Queries, kind string, size int64) (int, error) {
	if size == 0 {
		return 0, nil
	}
	load, err := q.CountMachineLoad(ctx)
	if err != nil {
		return 0, fmt.Errorf("count machines: %w", err)
	}
	var warm, creating int64
	if err := tx.QueryRow(ctx, poolCountsSQL, kind).Scan(&warm, &creating); err != nil {
		return 0, fmt.Errorf("count pool: %w", err)
	}
	held, ceiling := heldWithExamSlots(ctx, q, load), flagInt(ctx, q, "max_concurrent_machines")
	free := ceiling
	if kind == "exam" {
		slots := flagInt(ctx, q, "max_exam_machines")
		held, free = load.Held, freeExamSlots(slots, load.ExamsInUse, load.ExamPool)
	}
	n := min(poolShortfall(warm, creating, held, size, ceiling), free)
	for i := int64(0); i < n; i++ {
		if _, err := tx.Exec(ctx, insertPoolRowSQL, pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}, kind); err != nil {
			return int(i), fmt.Errorf("insert pool row: %w", err)
		}
	}
	return int(n), nil
}
