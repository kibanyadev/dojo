package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// StoryLockClass is the advisory lock class of a learner's story push (design 3.8 registry, class 6).
const StoryLockClass = 6

// PushLease is one pending inbox item claimed by the push worker (design 3.10). UpdatedAt is the row's
// version: the result write is guarded by it, so a newer upsert that reset the row is never marked sent.
// AgeSeconds is the database's own clock, so the TTL never mixes two clocks.
type PushLease struct {
	ID         pgtype.UUID
	LearnerID  pgtype.UUID
	Kind       string
	Ref        string
	Title      string
	Body       string
	URL        string
	Tries      int32
	UpdatedAt  pgtype.Timestamptz
	AgeSeconds float64
}

// PushSub is one stored subscription of the learner, keys still in their stored base64url form.
type PushSub struct {
	ID       pgtype.UUID
	Endpoint string
	P256dh   string
	Auth     string
}

// PushPlan is what the worker needs to decide a row: the learner's zone ("" is UTC), whether the kind's
// push preference is on (the default when the learner never chose) and the subscriptions.
type PushPlan struct {
	TimeZone string
	PushOn   bool
	Subs     []PushSub
}

// PushResult is what a worker attempt decided. State is the new push_state: sent, skipped, failed, or
// pending (a counted attempt, retry after DelaySeconds).
type PushResult struct {
	Lease        PushLease
	State        string
	Tries        int32
	DelaySeconds float64
	// PushedAt is the pushed_at a sent result writes; zero is the database's now(). Story rows set it from the
	// worker's clock, the same clock their same-day check reads.
	PushedAt time.Time
}

// leasePushesSQL is the lease of design 3.10 on inbox_items.push_next_at, the same statement as the
// review worker's. The 5 minutes are the wait of a row whose worker dies; sends take at most 5 s.
const leasePushesSQL = `
UPDATE inbox_items SET push_next_at = now() + interval '5 minutes'
WHERE id IN (
    SELECT id FROM inbox_items
    WHERE push_state = 'pending' AND push_next_at <= now() AND kind = ANY($2::text[])
    ORDER BY push_next_at LIMIT $1 FOR UPDATE SKIP LOCKED)
RETURNING id, learner_id, kind, ref, title, body, url, push_tries::int4, updated_at,
    extract(epoch FROM now() - updated_at)::float8`

// LeasePushes claims up to n due pending items of the given kinds for 5 minutes. Rows another task holds
// are skipped.
func (s *Store) LeasePushes(ctx context.Context, kinds []string, n int) ([]PushLease, error) {
	rows, err := s.pool.Query(ctx, leasePushesSQL, n, kinds)
	if err != nil {
		return nil, fmt.Errorf("lease pushes: %w", err)
	}
	defer rows.Close()
	var out []PushLease
	for rows.Next() {
		var l PushLease
		if err := rows.Scan(&l.ID, &l.LearnerID, &l.Kind, &l.Ref, &l.Title, &l.Body, &l.URL, &l.Tries, &l.UpdatedAt, &l.AgeSeconds); err != nil {
			return nil, fmt.Errorf("lease pushes: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const listPushSubsSQL = `
SELECT id, endpoint, p256dh, auth FROM push_subscriptions WHERE learner_id = $1 ORDER BY created_at, id`

// PushPlanFor reads the learner's zone, the push preference of the kind and the subscriptions. A learner
// that no longer exists is ErrLearnerGone.
func (s *Store) PushPlanFor(ctx context.Context, learner pgtype.UUID, kind string) (PushPlan, error) {
	k, ok := PrefKindByName(kind)
	if !ok || !k.HasPush {
		return PushPlan{}, errors.New("push plan: kind has no push channel")
	}
	n, err := readNotifications(ctx, s.q, learner)
	if err != nil {
		return PushPlan{}, err
	}
	plan := PushPlan{TimeZone: n.TimeZone}
	for _, v := range n.Prefs {
		if v.Kind == kind && v.Push != nil {
			plan.PushOn = *v.Push
		}
	}
	rows, err := s.pool.Query(ctx, listPushSubsSQL, learner)
	if err != nil {
		return PushPlan{}, fmt.Errorf("list push subscriptions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p PushSub
		if err := rows.Scan(&p.ID, &p.Endpoint, &p.P256dh, &p.Auth); err != nil {
			return PushPlan{}, fmt.Errorf("list push subscriptions: %w", err)
		}
		plan.Subs = append(plan.Subs, p)
	}
	return plan, rows.Err()
}

// PushSucceeded records a delivery on the subscription.
func (s *Store) PushSucceeded(ctx context.Context, sub pgtype.UUID) error {
	if _, err := s.pool.Exec(ctx, `UPDATE push_subscriptions SET last_success_at = now(), updated_at = now() WHERE id = $1`, sub); err != nil {
		return fmt.Errorf("push success: %w", err)
	}
	return nil
}

// DropPushSubscription deletes a subscription the push service answered 404 or 410 for.
func (s *Store) DropPushSubscription(ctx context.Context, sub pgtype.UUID) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM push_subscriptions WHERE id = $1`, sub); err != nil {
		return fmt.Errorf("drop subscription: %w", err)
	}
	return nil
}

// finishPushSQL writes the result only while the row is the one that was claimed: still pending and at the
// updated_at that was read. updated_at itself is never written, so the inbox order does not move.
const finishPushSQL = `
UPDATE inbox_items SET push_state = $3::text, push_tries = $4,
    push_next_at = CASE WHEN $3::text = 'pending' THEN now() + make_interval(secs => $5::float8) ELSE push_next_at END,
    pushed_at = CASE WHEN $3::text = 'sent' THEN COALESCE($6::timestamptz, now()) ELSE pushed_at END
WHERE id = $1 AND push_state = 'pending' AND updated_at = $2`

// FinishPush records the attempt. It reports whether the row was updated.
func (s *Store) FinishPush(ctx context.Context, r PushResult) (bool, error) {
	return finishPush(ctx, s.pool, r)
}

type pushExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func finishPush(ctx context.Context, db pushExecer, r PushResult) (bool, error) {
	l := r.Lease
	var at any
	if !r.PushedAt.IsZero() {
		at = r.PushedAt
	}
	tag, err := db.Exec(ctx, finishPushSQL, l.ID, l.UpdatedAt, r.State, r.Tries, r.DelaySeconds, at)
	if err != nil {
		return false, fmt.Errorf("finish push: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// DelayPush moves a claimed row's lease to now plus d, so the row comes due again soon. Guarded like
// FinishPush: a row that was reset or decided meanwhile is left alone.
func (s *Store) DelayPush(ctx context.Context, l PushLease, d time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE inbox_items SET push_next_at = now() + make_interval(secs => $3::float8)
WHERE id = $1 AND push_state = 'pending' AND updated_at = $2`, l.ID, l.UpdatedAt, d.Seconds())
	if err != nil {
		return fmt.Errorf("delay push: %w", err)
	}
	return nil
}

// StoryTx is what the worker may do inside a learner's story lock (design 3.10).
type StoryTx interface {
	// StoryPushedBetween reports whether another story row of the learner was pushed in [from, to).
	StoryPushedBetween(ctx context.Context, learner, except pgtype.UUID, from, to time.Time) (bool, error)
	// FinishPush writes the row's result in the lock's transaction.
	FinishPush(ctx context.Context, r PushResult) (bool, error)
}

type storyTx struct{ tx pgx.Tx }

func (t storyTx) StoryPushedBetween(ctx context.Context, learner, except pgtype.UUID, from, to time.Time) (bool, error) {
	var found bool
	err := t.tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_items
WHERE learner_id = $1 AND kind = 'story' AND id <> $2 AND pushed_at >= $3 AND pushed_at < $4)`,
		learner, except, from, to).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("story pushed today: %w", err)
	}
	return found, nil
}

func (t storyTx) FinishPush(ctx context.Context, r PushResult) (bool, error) {
	return finishPush(ctx, t.tx, r)
}

// WithStoryLock runs fn in one transaction that holds pg_try_advisory_xact_lock(6, hashtext(learner)). It
// reports false, without running fn, when another task holds the lock. fn returns whether to commit; an
// error or false rolls back. The transaction holds a connection for as long as fn runs, which includes the
// network sends, so fn must stay bounded.
func (s *Store) WithStoryLock(ctx context.Context, learner pgtype.UUID, fn func(context.Context, StoryTx) (bool, error)) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2::uuid::text))`, StoryLockClass, learner).Scan(&locked); err != nil {
		return false, fmt.Errorf("story lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	commit, err := fn(ctx, storyTx{tx})
	if err != nil || !commit {
		return true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return true, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}
