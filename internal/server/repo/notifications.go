package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// PrefKind is one notification kind: which channels it has and what a learner who never chose gets
// (design 3.10).
type PrefKind struct {
	Kind         string
	HasPush      bool
	HasEmail     bool
	DefaultPush  bool
	DefaultEmail bool
}

// PrefKinds are the six kinds, in the order GET /v1/me/notifications lists them.
var PrefKinds = []PrefKind{
	{Kind: "check", HasPush: true, DefaultPush: true},
	{Kind: "story", HasPush: true, DefaultPush: true},
	{Kind: "role_passed", HasPush: true, HasEmail: true, DefaultPush: true, DefaultEmail: true},
	{Kind: "exam", HasPush: true, DefaultPush: true},
	{Kind: "weekly", HasEmail: true, DefaultEmail: true},
	{Kind: "news", HasEmail: true},
}

// PrefKindByName finds a kind; ok is false for a name that is not one of the six.
func PrefKindByName(name string) (PrefKind, bool) {
	for _, k := range PrefKinds {
		if k.Kind == name {
			return k, true
		}
	}
	return PrefKind{}, false
}

// PrefChange is one validated entry of PUT /v1/me/notifications; a nil channel is left as it is.
type PrefChange struct {
	Kind  string
	Push  *bool
	Email *bool
}

// PrefView is one kind as the learner sees it; a nil channel is one the kind does not have.
type PrefView struct {
	Kind  string
	Push  *bool
	Email *bool
}

// Notifications is the learner's zone and the effective preference of every kind.
type Notifications struct {
	TimeZone string
	Prefs    []PrefView
}

// GetNotifications answers the zone (UTC while none is set) and every kind with the learner's choice or
// the default.
func (s *Store) GetNotifications(ctx context.Context, learner pgtype.UUID) (Notifications, error) {
	return readNotifications(ctx, s.q, learner)
}

type notificationsReader interface {
	GetLearnerTimeZone(ctx context.Context, learnerID pgtype.UUID) (pgtype.Text, error)
	ListNotificationPrefs(ctx context.Context, learnerID pgtype.UUID) ([]ListNotificationPrefsRow, error)
}

func readNotifications(ctx context.Context, q notificationsReader, learner pgtype.UUID) (Notifications, error) {
	zone, err := q.GetLearnerTimeZone(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return Notifications{}, ErrLearnerGone
	}
	if err != nil {
		return Notifications{}, fmt.Errorf("get time zone: %w", err)
	}
	rows, err := q.ListNotificationPrefs(ctx, learner)
	if err != nil {
		return Notifications{}, fmt.Errorf("list prefs: %w", err)
	}
	saved := make(map[string]ListNotificationPrefsRow, len(rows))
	for _, r := range rows {
		saved[r.Kind] = r
	}
	out := Notifications{TimeZone: "UTC", Prefs: make([]PrefView, 0, len(PrefKinds))}
	if zone.Valid {
		out.TimeZone = zone.String
	}
	for _, k := range PrefKinds {
		v := PrefView{Kind: k.Kind}
		r := saved[k.Kind]
		if k.HasPush {
			v.Push = choice(r.Push, k.DefaultPush)
		}
		if k.HasEmail {
			v.Email = choice(r.Email, k.DefaultEmail)
		}
		out.Prefs = append(out.Prefs, v)
	}
	return out, nil
}

func choice(saved pgtype.Bool, def bool) *bool {
	if saved.Valid {
		return &saved.Bool
	}
	return &def
}

// PutNotifications upserts the given kinds in one transaction and answers the new state. The kinds go in
// the order of PrefKinds, so two racing requests lock rows in the same order.
func (s *Store) PutNotifications(ctx context.Context, learner pgtype.UUID, changes []PrefChange) (Notifications, error) {
	sorted := slices.Clone(changes)
	slices.SortFunc(sorted, func(a, b PrefChange) int { return kindIndex(a.Kind) - kindIndex(b.Kind) })
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Notifications{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	for _, c := range sorted {
		n, err := q.UpsertNotificationPref(ctx, UpsertNotificationPrefParams{LearnerID: learner, Kind: c.Kind, Push: boolOf(c.Push), Email: boolOf(c.Email)})
		if err != nil {
			return Notifications{}, fmt.Errorf("upsert pref: %w", err)
		}
		if n == 0 {
			return Notifications{}, ErrLearnerGone
		}
	}
	out, err := readNotifications(ctx, q, learner)
	if err != nil {
		return Notifications{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Notifications{}, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

func kindIndex(kind string) int {
	return slices.IndexFunc(PrefKinds, func(k PrefKind) bool { return k.Kind == kind })
}

func boolOf(b *bool) pgtype.Bool {
	if b == nil {
		return pgtype.Bool{}
	}
	return pgtype.Bool{Bool: *b, Valid: true}
}

// CheckTimeZone answers ErrBadTimeZone when Postgres refuses the name, so a caller can refuse a request
// before it writes anything.
func (q *Queries) CheckTimeZone(ctx context.Context, zone string) error {
	return checkTimeZone(ctx, q.db, zone)
}

// UpdateLearnerTimeZone sets the learner's zone after Postgres accepts the name (design 3.10) and answers
// the learner. ErrBadTimeZone is a name Postgres refuses; ErrLearnerGone, a learner that no longer exists.
func (q *Queries) UpdateLearnerTimeZone(ctx context.Context, learner pgtype.UUID, zone string) (Learner, error) {
	if err := checkTimeZone(ctx, q.db, zone); err != nil {
		return Learner{}, err
	}
	l, err := q.SetTimeZone(ctx, SetTimeZoneParams{TimeZone: pgtype.Text{String: zone, Valid: true}, LearnerID: learner})
	if errors.Is(err, pgx.ErrNoRows) {
		return Learner{}, ErrLearnerGone
	}
	if err != nil {
		return Learner{}, fmt.Errorf("set time zone: %w", err)
	}
	return l, nil
}
