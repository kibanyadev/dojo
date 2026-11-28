package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/webpush"
)

const (
	defaultPushInterval = 5
	pushBatch           = 20
	maxPushTries        = 4
	maxPushPayload      = 3000
	// pushSendTimeout bounds one send; the sender's client has the same limit.
	pushSendTimeout = 5 * time.Second
	// Quiet hours are fixed at 22:00 to 08:00 in the learner's zone (design 3.10).
	quietFrom, quietTo = 22, 8
)

// pushDelays is the wait after the n-th failed attempt (design 3.10): 1, 5 and 30 minutes.
var pushDelays = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// pushTTL is how long a push of each kind is still worth sending, and the TTL header of the message.
// PR 31 adds story (12 hours).
var pushTTL = map[string]time.Duration{"check": time.Hour}

// pushKinds are the kinds this worker claims. Story rows need the class-6 lock and join in PR 31.
var pushKinds = []string{"check"}

// PushSendStore is the worker's storage: a lease, the learner's plan, subscription bookkeeping and a
// guarded result write.
type PushSendStore interface {
	LeasePushes(ctx context.Context, kinds []string, n int) ([]repo.PushLease, error)
	PushPlanFor(ctx context.Context, learner pgtype.UUID, kind string) (repo.PushPlan, error)
	PushSucceeded(ctx context.Context, sub pgtype.UUID) error
	DropPushSubscription(ctx context.Context, sub pgtype.UUID) error
	FinishPush(ctx context.Context, r repo.PushResult) (bool, error)
}

// PushSender sends one message to one subscription; *webpush.Sender is the real one.
type PushSender interface {
	Send(ctx context.Context, sub webpush.Subscription, m webpush.Message) webpush.Result
}

// PushWorker sends the pending push of inbox items (design 3.10).
type PushWorker struct {
	Store  PushSendStore
	Sender PushSender
	// Now is the clock of the quiet hours; nil is time.Now.
	Now func() time.Time
}

// ParsePushInterval reads DOJO_PUSH_INTERVAL_SECONDS (default 5).
func ParsePushInterval(get func(string) string) (time.Duration, error) {
	secs, err := envInt(get, "DOJO_PUSH_INTERVAL_SECONDS", defaultPushInterval, 3600)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs) * time.Second, nil
}

// PushSubject is the VAPID subject: mailto:hello@<domain>. Only local falls back to dojo.test; pre and pro
// must name their domain, so push services always get a contact that reaches someone.
func PushSubject(env, domain string) (string, error) {
	if domain == "" {
		if env != "local" {
			return "", errors.New("DOJO_EMAIL_DOMAIN is required outside local")
		}
		domain = "dojo.test"
	}
	return "mailto:hello@" + domain, nil
}

// RunPushWorker ticks until ctx ends; a failed tick is logged and the next one tries again.
func RunPushWorker(ctx context.Context, w *PushWorker, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Error("push tick failed")
		}
	}
}

// Tick claims a batch and decides each row once. It returns how many rows it wrote.
func (w *PushWorker) Tick(ctx context.Context) (int, error) {
	leases, err := w.Store.LeasePushes(ctx, pushKinds, pushBatch)
	if err != nil {
		return 0, err
	}
	wrote := 0
	for _, l := range leases {
		if ctx.Err() != nil {
			return wrote, ctx.Err()
		}
		res, write := w.handle(ctx, l)
		if !write {
			continue
		}
		ok, err := w.Store.FinishPush(ctx, res)
		if err != nil {
			logStoreErr("push result not saved", err)
			continue
		}
		if ok {
			wrote++
			slog.Info("push attempt", "kind", l.Kind, "state", res.State)
		}
	}
	return wrote, nil
}

func logStoreErr(msg string, err error) {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		slog.Error(msg, "code", pg.Code)
		return
	}
	slog.Error(msg)
}

func (w *PushWorker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// handle decides one lease. It reports no write when the context ended or the plan could not be read: the
// lease is the wait.
func (w *PushWorker) handle(ctx context.Context, l repo.PushLease) (repo.PushResult, bool) {
	skip := repo.PushResult{Lease: l, State: "skipped", Tries: l.Tries}
	ttl, known := pushTTL[l.Kind]
	if !known {
		return skip, true
	}
	if time.Duration(l.AgeSeconds*float64(time.Second)) > ttl {
		return skip, true
	}
	plan, err := w.Store.PushPlanFor(ctx, l.LearnerID, l.Kind)
	if err != nil {
		if !errors.Is(err, repo.ErrLearnerGone) {
			logStoreErr("push plan failed", err)
		}
		return repo.PushResult{}, false
	}
	if !plan.PushOn || len(plan.Subs) == 0 || InQuietHours(w.now(), plan.TimeZone) {
		return skip, true
	}
	msg, ok := pushMessage(l, ttl)
	if !ok {
		return w.failed(l, true), true
	}
	d := w.deliver(ctx, plan.Subs, msg)
	if ctx.Err() != nil {
		return repo.PushResult{}, false
	}
	switch {
	case d.delivered > 0:
		return repo.PushResult{Lease: l, State: "sent", Tries: l.Tries}, true
	case d.retry > 0:
		return w.failed(l, false), true
	case d.rejected > 0:
		return w.failed(l, true), true
	}
	// Every subscription was gone: nothing is left to deliver to, as with no subscription.
	return skip, true
}

// failed counts one attempt: a retry after the delay, or failed on the fourth (or at once when final).
func (w *PushWorker) failed(l repo.PushLease, final bool) repo.PushResult {
	tries := l.Tries + 1
	if final || tries >= maxPushTries {
		return repo.PushResult{Lease: l, State: "failed", Tries: min(tries, maxPushTries)}
	}
	return repo.PushResult{Lease: l, State: "pending", Tries: tries, DelaySeconds: pushDelays[tries-1].Seconds()}
}

type delivery struct{ delivered, retry, rejected int }

// deliver sends to every subscription in parallel and applies the subscription bookkeeping: a delivery sets
// last_success_at, a 404 or 410 deletes the subscription, any other refusal is logged by status only.
func (w *PushWorker) deliver(ctx context.Context, subs []repo.PushSub, m webpush.Message) delivery {
	var (
		mu sync.Mutex
		d  delivery
		wg sync.WaitGroup
	)
	for _, s := range subs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out := w.sendOne(ctx, s, m)
			mu.Lock()
			defer mu.Unlock()
			switch out {
			case webpush.Delivered:
				d.delivered++
			case webpush.Retry:
				d.retry++
			case webpush.Rejected:
				d.rejected++
			}
		}()
	}
	wg.Wait()
	return d
}

func (w *PushWorker) sendOne(ctx context.Context, s repo.PushSub, m webpush.Message) webpush.Outcome {
	p256dh, err1 := base64.RawURLEncoding.DecodeString(s.P256dh)
	auth, err2 := base64.RawURLEncoding.DecodeString(s.Auth)
	if err1 != nil || err2 != nil {
		slog.Warn("push subscription keys unreadable")
		return webpush.Rejected
	}
	cctx, cancel := context.WithTimeout(ctx, pushSendTimeout)
	defer cancel()
	res := w.Sender.Send(cctx, webpush.Subscription{Endpoint: s.Endpoint, P256dh: p256dh, Auth: auth}, m)
	switch res.Outcome {
	case webpush.Delivered:
		if err := w.Store.PushSucceeded(ctx, s.ID); err != nil {
			logStoreErr("push success not saved", err)
		}
	case webpush.Gone:
		if err := w.Store.DropPushSubscription(ctx, s.ID); err != nil {
			logStoreErr("push subscription not deleted", err)
		}
	case webpush.Retry:
		slog.Warn("push send failed", "status", res.Status)
	case webpush.Rejected:
		slog.Warn("push send refused", "status", res.Status)
	}
	return res.Outcome
}

// pushMessage builds the payload {title, body, url} (at most 3,000 bytes, the body is cut to fit), the
// topic (so a newer item replaces an undelivered older one) and the TTL.
func pushMessage(l repo.PushLease, ttl time.Duration) (webpush.Message, bool) {
	p := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		URL   string `json:"url"`
	}{l.Title, l.Body, l.URL}
	raw, _ := json.Marshal(p) // plain strings: cannot fail
	for len(raw) > maxPushPayload && p.Body != "" {
		r := []rune(p.Body)
		p.Body = string(r[:len(r)/2])
		raw, _ = json.Marshal(p)
	}
	if len(raw) > maxPushPayload || !utf8.Valid(raw) {
		return webpush.Message{}, false
	}
	sum := sha256.Sum256([]byte(l.Kind + ":" + l.Ref))
	topic := base64.RawURLEncoding.EncodeToString(sum[:])[:32]
	return webpush.Message{Payload: raw, TTL: ttl, Topic: topic}, true
}

// InQuietHours reports whether now falls in 22:00 to 08:00 in the zone; "" or a name Go cannot load is UTC.
func InQuietHours(now time.Time, zone string) bool {
	loc := time.UTC
	if zone != "" {
		if l, err := time.LoadLocation(zone); err == nil {
			loc = l
		}
	}
	h := now.In(loc).Hour()
	return h >= quietFrom || h < quietTo
}
