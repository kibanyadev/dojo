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
var pushTTL = map[string]time.Duration{"check": time.Hour, "story": 12 * time.Hour, "exam": 24 * time.Hour}

// pushKinds are the kinds this worker claims; story rows are handled under the learner's class-6 lock.
var pushKinds = []string{"check", "story", "exam"}

// pushPrefKind is the pref that governs a row: an exam item that links to the record is a pass and follows
// role_passed (publish_attempt chose its push_state the same way); every other row follows its own kind.
func pushPrefKind(l repo.PushLease) string {
	if l.Kind == "exam" && l.URL == "/record" {
		return "role_passed"
	}
	return l.Kind
}

// storyBusyDelay is the wait of a story row whose learner's lock another task holds.
const storyBusyDelay = 5 * time.Second

// PushSendStore is the worker's storage: a lease, the learner's plan, subscription bookkeeping and a
// guarded result write.
type PushSendStore interface {
	LeasePushes(ctx context.Context, kinds []string, n int) ([]repo.PushLease, error)
	PushPlanFor(ctx context.Context, learner pgtype.UUID, kind string) (repo.PushPlan, error)
	PushSucceeded(ctx context.Context, sub pgtype.UUID) error
	DropPushSubscription(ctx context.Context, sub pgtype.UUID) error
	FinishPush(ctx context.Context, r repo.PushResult) (bool, error)
	DelayPush(ctx context.Context, l repo.PushLease, d time.Duration) error
	WithStoryLock(ctx context.Context, learner pgtype.UUID, fn func(context.Context, repo.StoryTx) (bool, error)) (bool, error)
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
		var wrote1 bool
		if l.Kind == "story" {
			wrote1 = w.runStory(ctx, l)
		} else {
			wrote1 = w.runPlain(ctx, l)
		}
		if wrote1 {
			wrote++
		}
	}
	return wrote, nil
}

// runPlain decides a row that needs no lock (check) and writes the result.
func (w *PushWorker) runPlain(ctx context.Context, l repo.PushLease) bool {
	res, send, done := w.prepare(ctx, l)
	if !done {
		return false
	}
	if send != nil {
		var ok bool
		if res, ok = w.send(ctx, l, send); !ok {
			return false
		}
	}
	return w.write(ctx, res, w.Store.FinishPush)
}

func (w *PushWorker) write(ctx context.Context, res repo.PushResult, finish func(context.Context, repo.PushResult) (bool, error)) bool {
	ok, err := finish(ctx, res)
	if err != nil {
		logStoreErr("push result not saved", err)
		return false
	}
	if ok {
		slog.Info("push attempt", "kind", res.Lease.Kind, "state", res.State)
	}
	return ok
}

// runStory handles a story row in the learner's lock transaction (design 3.10): when another task holds the
// lock the lease moves 5 s ahead; inside it the one-a-day rule is read again, then the row is sent and its
// result written before the commit. The transaction keeps a connection through the sends, at most 5 s each
// and in parallel.
func (w *PushWorker) runStory(ctx context.Context, l repo.PushLease) bool {
	res, send, done := w.prepare(ctx, l)
	if !done {
		return false
	}
	if send == nil {
		return w.write(ctx, res, w.Store.FinishPush)
	}
	wrote := false
	locked, err := w.Store.WithStoryLock(ctx, l.LearnerID, func(ctx context.Context, tx repo.StoryTx) (bool, error) {
		from, to := localDay(w.now(), send.plan.TimeZone)
		pushed, err := tx.StoryPushedBetween(ctx, l.LearnerID, l.ID, from, to)
		if err != nil {
			return false, err
		}
		if pushed {
			res = repo.PushResult{Lease: l, State: "skipped", Tries: l.Tries}
		} else {
			var ok bool
			if res, ok = w.send(ctx, l, send); !ok {
				return false, nil
			}
			if res.State == "sent" {
				res.PushedAt = w.now()
			}
		}
		wrote = w.write(ctx, res, tx.FinishPush)
		return true, nil
	})
	if err != nil {
		logStoreErr("story push failed", err)
		return false
	}
	if !locked {
		if err := w.Store.DelayPush(ctx, l, storyBusyDelay); err != nil {
			logStoreErr("story lease not moved", err)
		}
		return false
	}
	return wrote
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

// toSend is a row that passed every skip rule and waits to be sent.
type toSend struct {
	plan repo.PushPlan
	msg  webpush.Message
}

// prepare applies the skip rules that need no send. done is false when nothing is to be written (the context
// ended or the plan could not be read: the lease is the wait). A nil toSend with done is a final result.
func (w *PushWorker) prepare(ctx context.Context, l repo.PushLease) (res repo.PushResult, s *toSend, done bool) {
	skip := repo.PushResult{Lease: l, State: "skipped", Tries: l.Tries}
	ttl, known := pushTTL[l.Kind]
	if !known {
		return skip, nil, true
	}
	if time.Duration(l.AgeSeconds*float64(time.Second)) > ttl {
		return skip, nil, true
	}
	plan, err := w.Store.PushPlanFor(ctx, l.LearnerID, pushPrefKind(l))
	if err != nil {
		if !errors.Is(err, repo.ErrLearnerGone) {
			logStoreErr("push plan failed", err)
		}
		return repo.PushResult{}, nil, false
	}
	if !plan.PushOn || len(plan.Subs) == 0 || InQuietHours(w.now(), plan.TimeZone) {
		return skip, nil, true
	}
	msg, ok := pushMessage(l, ttl)
	if !ok {
		return w.failed(l, true), nil, true
	}
	return repo.PushResult{}, &toSend{plan, msg}, true
}

// send delivers to every subscription and turns the outcomes into the row's result. ok is false when the
// context ended: nothing is written.
func (w *PushWorker) send(ctx context.Context, l repo.PushLease, s *toSend) (repo.PushResult, bool) {
	d := w.deliver(ctx, s.plan.Subs, s.msg)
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
	return repo.PushResult{Lease: l, State: "skipped", Tries: l.Tries}, true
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
	h := now.In(zoneOrUTC(zone)).Hour()
	return h >= quietFrom || h < quietTo
}

func zoneOrUTC(zone string) *time.Location {
	if zone != "" {
		if l, err := time.LoadLocation(zone); err == nil {
			return l
		}
	}
	return time.UTC
}

// localDay is the learner's calendar day around now, from local midnight to the next (a 23 or 25 hour day
// on a clock change); a zone Go cannot load is UTC.
func localDay(now time.Time, zone string) (from, to time.Time) {
	loc := zoneOrUTC(zone)
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc), time.Date(y, m, d+1, 0, 0, 0, 0, loc)
}
