package repo

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ReconcileLockClass and ReconcileLockKey are the advisory lock of the machine reconciler, (4, 1) (R16). Class 4
// is the machine class; key 0 is admission and pool sizing.
const (
	ReconcileLockClass = 4
	ReconcileLockKey   = 1
)

// WithReconcileLock runs fn while one transaction holds pg_try_advisory_xact_lock(4, 1). It reports false,
// without running fn, when another task holds the lock. The transaction holds the advisory lock and nothing
// else, so fn may call the runner for as long as its own context allows; its row writes use the pool, each in
// its own short transaction. Class 1 is never taken here (R16): the caller records events after this returns.
func (s *Store) WithReconcileLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	return s.withTryLock(ctx, ReconcileLockClass, ReconcileLockKey, fn)
}

// withTryLock is WithReconcileLock for any (class, key).
func (s *Store) withTryLock(ctx context.Context, class, key int, fn func(context.Context) error) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`, class, key).Scan(&locked); err != nil {
		return false, fmt.Errorf("advisory lock (%d, %d): %w", class, key, err)
	}
	if !locked {
		return false, nil
	}
	return true, fn(ctx)
}

// OwnedRunnerIDs is every runner_id any machine row holds, in any state. An instance whose id is not in the
// set belongs to no row. The reconciler reads it after it listed the runner: a row always exists before its
// create call, so an instance in the list already has its row in this read.
func (s *Store) OwnedRunnerIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.pool.Query(ctx, `SELECT runner_id::text FROM machines WHERE runner_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("owned runner ids: %w", err)
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("owned runner ids: %w", err)
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// LostMachine is a row the reconciler moved to failed (lost).
type LostMachine struct {
	ID        pgtype.UUID
	LearnerID pgtype.UUID
	ItemID    string
}

// loseMachinesSQL is the whole rule of design 3.11 in one statement, so the checks and the write cannot drift
// apart: a held row (stopping is the worker's, it already ends with its own reason) with an instance, last
// updated over $2 seconds ago, whose runner id is not in the list, and whose lease is not live. The instance
// is already gone, so the row goes straight to failed with the ids cleared (R20). Only the runner ids in $3 are
// taken: the reconciler destroyed what the runner left for each of them (network, volume) before this write.
const loseMachinesSQL = `
UPDATE machines SET state = 'failed', end_reason = 'lost', ended_at = clock_timestamp(), failure_detail = 'instance_missing',
    runner_id = NULL, instance_id = NULL, private_ip = NULL, lease_until = NULL, updated_at = now()
WHERE state IN ('creating', 'warm', 'preparing', 'ready', 'running', 'paused', 'checking')
  AND instance_id IS NOT NULL AND runner_id IS NOT NULL
  AND NOT (runner_id::text = ANY($1::text[]))
  AND runner_id::text = ANY($3::text[])
  AND updated_at < clock_timestamp() - make_interval(secs => $2::float8)
  AND (lease_until IS NULL OR lease_until <= clock_timestamp())
RETURNING id, learner_id, coalesce(item_id, '')`

// countLostSQL counts, with the same rule as loseMachinesSQL, the rows that would be lost ($1 present ids, $2
// seconds) and the held rows that have an instance at all, the base of the mass-loss guard.
const countLostSQL = `
SELECT count(*) FILTER (WHERE NOT (runner_id::text = ANY($1::text[]))
                          AND updated_at < clock_timestamp() - make_interval(secs => $2::float8)
                          AND (lease_until IS NULL OR lease_until <= clock_timestamp())),
       count(*)
FROM machines
WHERE state IN ('creating', 'warm', 'preparing', 'ready', 'running', 'paused', 'checking')
  AND instance_id IS NOT NULL AND runner_id IS NOT NULL`

// CountLostCandidates says how many rows LoseMachines would fail now, and how many held rows have an instance.
func (s *Store) CountLostCandidates(ctx context.Context, present []string, minAge time.Duration) (candidates, held int, err error) {
	if present == nil {
		present = []string{}
	}
	if err := s.pool.QueryRow(ctx, countLostSQL, present, minAge.Seconds()).Scan(&candidates, &held); err != nil {
		return 0, 0, fmt.Errorf("count lost machines: %w", err)
	}
	return candidates, held, nil
}

// loseCandidatesSQL is the read side of loseMachinesSQL: the runner ids of the rows it would fail now.
const loseCandidatesSQL = `
SELECT runner_id::text FROM machines
WHERE state IN ('creating', 'warm', 'preparing', 'ready', 'running', 'paused', 'checking')
  AND instance_id IS NOT NULL AND runner_id IS NOT NULL
  AND NOT (runner_id::text = ANY($1::text[]))
  AND updated_at < clock_timestamp() - make_interval(secs => $2::float8)
  AND (lease_until IS NULL OR lease_until <= clock_timestamp())`

// LostRunnerIDs is the runner id of every row LoseMachines would fail now, so the reconciler can have the
// runner free what is left for each before the row lets go of its id.
func (s *Store) LostRunnerIDs(ctx context.Context, present []string, minAge time.Duration) ([]string, error) {
	if present == nil {
		present = []string{}
	}
	rows, err := s.pool.Query(ctx, loseCandidatesSQL, present, minAge.Seconds())
	if err != nil {
		return nil, fmt.Errorf("lost runner ids: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("lost runner ids: %w", err)
	}
	return ids, nil
}

// LoseMachines moves to failed (lost) every held row that has an instance, was last updated more than minAge
// ago, holds no live lease and whose runner id is not in present but is in only, and tells each owner in the
// same transaction. The rule is checked again here: a row touched since LostRunnerIDs stays as it is.
func (s *Store) LoseMachines(ctx context.Context, present []string, minAge time.Duration, only []string) ([]LostMachine, error) {
	if present == nil {
		present = []string{}
	}
	if only == nil {
		only = []string{}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, loseMachinesSQL, present, minAge.Seconds(), only)
	if err != nil {
		return nil, fmt.Errorf("lose machines: %w", err)
	}
	lost, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (LostMachine, error) {
		var m LostMachine
		return m, r.Scan(&m.ID, &m.LearnerID, &m.ItemID)
	})
	if err != nil {
		return nil, fmt.Errorf("lose machines: %w", err)
	}
	for _, m := range lost {
		if m.LearnerID.Valid {
			if err := notifyMachine(ctx, tx, m.LearnerID, m.ID, "failed"); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return lost, nil
}
