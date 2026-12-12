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
	"github.com/jackc/pgx/v5/pgtype"
)

// CancelLabResult is the lab after a cancel; Found is false when the learner had nothing active.
type CancelLabResult struct {
	Lab   GetLabViewRow
	Found bool
}

// CancelLab ends the learner's own lab (design 3.11): a queued start ends destroyed at once (no instance,
// R20) and writes lab.stopped; any other active lab goes to stopping, and the worker destroys it and writes
// lab.stopped then. A lab already stopping is returned as it is, with no write and no event. Every row that
// changes sends `event: machine` to its owner at commit, the learners queued behind a canceled start included.
func (s *Store) CancelLab(ctx context.Context, learner pgtype.UUID) (CancelLabResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CancelLabResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	// Lock order (3.13): the learner before the machine, as delete_learner takes them (#426).
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM learners WHERE id = $1 FOR KEY SHARE`, learner).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return CancelLabResult{}, nil
	} else if err != nil {
		return CancelLabResult{}, fmt.Errorf("lock learner: %w", err)
	}

	id, changed := pgtype.UUID{}, false
	var item pgtype.Text
	var state string
	row, err := q.CancelActiveLab(ctx, learner)
	switch {
	case err == nil:
		id, item, state, changed = row.ID, row.ItemID, row.State, true
	case errors.Is(err, pgx.ErrNoRows):
		if id, err = q.GetLeavingLabID(ctx, learner); errors.Is(err, pgx.ErrNoRows) {
			return CancelLabResult{}, nil
		} else if err != nil {
			return CancelLabResult{}, fmt.Errorf("find leaving lab: %w", err)
		}
	default:
		return CancelLabResult{}, fmt.Errorf("cancel lab: %w", err)
	}
	view, err := q.GetLabView(ctx, id)
	if err != nil {
		return CancelLabResult{}, fmt.Errorf("read lab: %w", err)
	}
	if changed {
		if err := notifyMachine(ctx, tx, learner, id, state); err != nil {
			return CancelLabResult{}, err
		}
		if state == "destroyed" {
			behind, err := q.ListQueuedBehind(ctx, ListQueuedBehindParams{QueuedAt: row.QueuedAt, ID: id})
			if err != nil {
				return CancelLabResult{}, fmt.Errorf("list queue: %w", err)
			}
			for _, b := range behind {
				if err := notifyMachine(ctx, tx, b.LearnerID, b.ID, "queued"); err != nil {
					return CancelLabResult{}, err
				}
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CancelLabResult{}, fmt.Errorf("commit: %w", err)
	}
	if changed && state == "destroyed" {
		// R4, R16: a separate class 1 transaction after the machine write; a failure is logged, the cancel stands.
		payload, _ := json.Marshal(map[string]string{"item_id": item.String})
		_, err := s.RecordEvents(ctx, learner, []EventIn{{
			ClientID: pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}, Type: "lab.stopped", ItemID: item.String,
			ClientAt: time.Now().UTC(), Payload: payload,
		}})
		if err != nil {
			slog.Error("lab.stopped for a canceled hosted start was not written", "machine", uuid.UUID(id.Bytes).String(), "error", err)
		}
	}
	return CancelLabResult{Lab: view, Found: true}, nil
}
