package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// PassedItem is a ticket or practice item the learner passed (design 3.13, R63).
type PassedItem struct {
	ID       string
	Title    string
	Role     string // the role slug, empty for an item with no role
	PassedAt time.Time
	Shown    bool
}

// RecordFacts is what the track record is derived from: the learner's sharing choices, their role passes and
// the items they passed. The record itself is never stored.
type RecordFacts struct {
	Shared bool
	Name   *string
	Passes map[string]time.Time // role slug to the pass's creation time
	Items  []PassedItem
}

const recordLearner = `SELECT record_shared, record_name FROM learners WHERE id = $1`

const recordRoles = `SELECT r.slug, p.created_at FROM role_passes p JOIN roles r ON r.id = p.role_id WHERE p.learner_id = $1`

// recordItems lists the items the learner passed; shown reads false until a record_items row says otherwise.
// Every join is held to the learner's org, so a row of another org never appears.
const recordItems = `SELECT i.id, i.title, coalesce(r.slug, ''), p.first_passed_at, coalesce(ri.shown, false)
FROM ticket_progress p
JOIN learners l ON l.id = p.learner_id
JOIN catalog_items i ON i.id = p.item_id AND i.org_id = l.org_id AND i.kind IN ('ticket', 'practice')
LEFT JOIN roles r ON r.id = i.role_id
LEFT JOIN record_items ri ON ri.learner_id = p.learner_id AND ri.ref = i.id AND ri.org_id = l.org_id
WHERE p.learner_id = $1 AND p.state IN ('passed', 'revisit') AND p.first_passed_at IS NOT NULL
ORDER BY p.first_passed_at DESC, i.id`

// RecordFacts reads the learner's record facts: every passed item with its shown flag, so the caller decides
// what a view lists while a role's date still counts all of them.
func (q *Queries) RecordFacts(ctx context.Context, learner pgtype.UUID) (RecordFacts, error) {
	var out RecordFacts
	var name pgtype.Text
	if err := q.db.QueryRow(ctx, recordLearner, learner).Scan(&out.Shared, &name); errors.Is(err, pgx.ErrNoRows) {
		return out, ErrLearnerGone
	} else if err != nil {
		return out, fmt.Errorf("record learner: %w", err)
	}
	if name.Valid {
		out.Name = &name.String
	}
	out.Passes = map[string]time.Time{}
	rows, err := q.db.Query(ctx, recordRoles, learner)
	if err != nil {
		return out, fmt.Errorf("record passes: %w", err)
	}
	for rows.Next() {
		var slug string
		var at time.Time
		if err := rows.Scan(&slug, &at); err != nil {
			rows.Close()
			return out, fmt.Errorf("scan pass: %w", err)
		}
		out.Passes[slug] = at
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("record passes: %w", err)
	}
	items, err := q.db.Query(ctx, recordItems, learner)
	if err != nil {
		return out, fmt.Errorf("record items: %w", err)
	}
	defer items.Close()
	for items.Next() {
		var it PassedItem
		if err := items.Scan(&it.ID, &it.Title, &it.Role, &it.PassedAt, &it.Shown); err != nil {
			return out, fmt.Errorf("scan item: %w", err)
		}
		out.Items = append(out.Items, it)
	}
	if err := items.Err(); err != nil {
		return out, fmt.Errorf("record items: %w", err)
	}
	return out, nil
}

// RecordLearnerByToken finds the learner whose shared record has this token hash; ok is false for an unknown,
// revoked or unshared token.
func (q *Queries) RecordLearnerByToken(ctx context.Context, hash []byte) (pgtype.UUID, bool, error) {
	var id pgtype.UUID
	err := q.db.QueryRow(ctx, `SELECT id FROM learners WHERE record_token_hash = $1 AND record_shared`, hash).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, false, nil
	}
	return id, err == nil, err
}

// ShareRecord turns sharing on with the hash of a fresh token. A learner already sharing keeps the link unless
// regenerate is set; applied is false for that no-op.
func (s *Store) ShareRecord(ctx context.Context, learner pgtype.UUID, hash []byte, regenerate bool) (applied bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var shared bool
	if err := tx.QueryRow(ctx, `SELECT record_shared FROM learners WHERE id = $1 FOR NO KEY UPDATE`, learner).Scan(&shared); errors.Is(err, pgx.ErrNoRows) {
		return false, ErrLearnerGone
	} else if err != nil {
		return false, fmt.Errorf("lock learner: %w", err)
	}
	if shared && !regenerate {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE learners SET record_shared = true, record_token_hash = $2, updated_at = now() WHERE id = $1`, learner, hash); err != nil {
		return false, fmt.Errorf("share: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// UnshareRecord turns sharing off and drops the token hash, so the old link answers 404 at once.
func (s *Store) UnshareRecord(ctx context.Context, learner pgtype.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE learners SET record_shared = false, record_token_hash = NULL, updated_at = now() WHERE id = $1`, learner)
	if err != nil {
		return fmt.Errorf("unshare: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLearnerGone
	}
	return nil
}

// SetRecordName stores the display name, or clears it for nil. The API has validated it (R69).
func (s *Store) SetRecordName(ctx context.Context, learner pgtype.UUID, name *string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE learners SET record_name = $2, updated_at = now() WHERE id = $1`, learner, name)
	if err != nil {
		return fmt.Errorf("set record name: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLearnerGone
	}
	return nil
}

// SetRecordItemShown shows or hides one item on the shared record. ok is false unless the learner passed a
// ticket or practice item of their own org with this id.
func (s *Store) SetRecordItemShown(ctx context.Context, learner pgtype.UUID, ref string, shown bool) (ok bool, err error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO record_items (org_id, learner_id, ref, shown)
SELECT l.org_id, l.id, i.id, $3
FROM learners l
JOIN ticket_progress p ON p.learner_id = l.id AND p.state IN ('passed', 'revisit')
JOIN catalog_items i ON i.id = p.item_id AND i.org_id = l.org_id AND i.kind IN ('ticket', 'practice')
WHERE l.id = $1 AND i.id = $2
ON CONFLICT (learner_id, ref) DO UPDATE SET shown = EXCLUDED.shown, updated_at = now()`, learner, ref, shown)
	if err != nil {
		return false, fmt.Errorf("set shown: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetLearnerExtraTime turns the extra-time setting on or off (design 3.13) and returns the learner.
func (q *Queries) SetLearnerExtraTime(ctx context.Context, id pgtype.UUID, on bool) (Learner, error) {
	tag, err := q.db.Exec(ctx, `UPDATE learners SET extra_time = $2, updated_at = now() WHERE id = $1`, id, on)
	if err != nil {
		return Learner{}, fmt.Errorf("set extra time: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Learner{}, ErrLearnerGone
	}
	return q.GetLearnerByID(ctx, id)
}

// ListLearnerRolePasses lists the slugs of the roles the learner passed by exam.
func (q *Queries) ListLearnerRolePasses(ctx context.Context, learner pgtype.UUID) ([]string, error) {
	rows, err := q.db.Query(ctx, `SELECT r.slug FROM role_passes p JOIN roles r ON r.id = p.role_id WHERE p.learner_id = $1`, learner)
	if err != nil {
		return nil, fmt.Errorf("role passes: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, fmt.Errorf("scan role pass: %w", err)
		}
		out = append(out, slug)
	}
	return out, rows.Err()
}

// RecordFacts reads the learner's record facts on the pool.
func (s *Store) RecordFacts(ctx context.Context, learner pgtype.UUID) (RecordFacts, error) {
	return s.q.RecordFacts(ctx, learner)
}

// RecordLearnerByToken finds the learner of a share token hash on the pool.
func (s *Store) RecordLearnerByToken(ctx context.Context, hash []byte) (pgtype.UUID, bool, error) {
	return s.q.RecordLearnerByToken(ctx, hash)
}
