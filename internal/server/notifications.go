package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	notificationsPath = "/v1/me/notifications"
	maxNotifBody      = 2 << 10
)

// NotificationStore reads and changes the learner's notification preferences (design 3.10).
type NotificationStore interface {
	GetNotifications(ctx context.Context, learner pgtype.UUID) (repo.Notifications, error)
	PutNotifications(ctx context.Context, learner pgtype.UUID, changes []repo.PrefChange) (repo.Notifications, error)
}

// Notifications serves /v1/me/notifications (design 3.10, S3).
type Notifications struct {
	Store NotificationStore
}

type quietHoursView struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type prefView struct {
	Kind  string `json:"kind"`
	Push  *bool  `json:"push"`
	Email *bool  `json:"email"`
}

type notificationsView struct {
	TimeZone   string         `json:"time_zone"`
	QuietHours quietHoursView `json:"quiet_hours"`
	Prefs      []prefView     `json:"prefs"`
}

func newNotificationsView(n repo.Notifications) notificationsView {
	out := notificationsView{TimeZone: n.TimeZone, QuietHours: quietHoursView{From: "22:00", To: "08:00"}, Prefs: make([]prefView, 0, len(n.Prefs))}
	for _, p := range n.Prefs {
		out.Prefs = append(out.Prefs, prefView{Kind: p.Kind, Push: p.Push, Email: p.Email})
	}
	return out
}

// notificationsFailed answers a store failure; nothing the request carried reaches the log.
func notificationsFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, repo.ErrLearnerGone) {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	pushFailed(w, r, err)
}

// get answers GET /v1/me/notifications.
func (n *Notifications) get(w http.ResponseWriter, r *http.Request) {
	st, err := n.Store.GetNotifications(r.Context(), principalLearner(r))
	if err != nil {
		notificationsFailed(w, r, err)
		return
	}
	writeNoStore(w, newNotificationsView(st))
}

type putNotificationsRequest struct {
	Prefs []struct {
		Kind  string `json:"kind"`
		Push  *bool  `json:"push"`
		Email *bool  `json:"email"`
	} `json:"prefs"`
}

// put answers PUT /v1/me/notifications: it changes only the kinds and channels it names and answers like
// the GET. A channel the kind lacks, an unknown or repeated kind, or an entry that sets nothing is
// 400 bad_request, and then nothing is written.
func (n *Notifications) put(w http.ResponseWriter, r *http.Request) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxNotifBody))
	dec.DisallowUnknownFields()
	var req putNotificationsRequest
	if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF || len(req.Prefs) < 1 || len(req.Prefs) > len(repo.PrefKinds) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	seen := make(map[string]bool, len(req.Prefs))
	changes := make([]repo.PrefChange, 0, len(req.Prefs))
	for _, e := range req.Prefs {
		k, ok := repo.PrefKindByName(e.Kind)
		if !ok || seen[e.Kind] || (e.Push == nil && e.Email == nil) || (e.Push != nil && !k.HasPush) || (e.Email != nil && !k.HasEmail) {
			writeError(w, http.StatusBadRequest, "bad_request")
			return
		}
		seen[e.Kind] = true
		changes = append(changes, repo.PrefChange{Kind: e.Kind, Push: e.Push, Email: e.Email})
	}
	st, err := n.Store.PutNotifications(context.WithoutCancel(r.Context()), principalLearner(r), changes)
	if err != nil {
		notificationsFailed(w, r, err)
		return
	}
	writeNoStore(w, newNotificationsView(st))
}
