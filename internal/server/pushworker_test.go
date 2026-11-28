package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/webpush"
)

type fakePushStore struct {
	leases   []repo.PushLease
	plan     repo.PushPlan
	planErr  error
	finished []repo.PushResult
	dropped  int
	success  int
	mu       sync.Mutex
}

func (f *fakePushStore) LeasePushes(context.Context, []string, int) ([]repo.PushLease, error) {
	return f.leases, nil
}
func (f *fakePushStore) PushPlanFor(context.Context, pgtype.UUID, string) (repo.PushPlan, error) {
	return f.plan, f.planErr
}
func (f *fakePushStore) PushSucceeded(context.Context, pgtype.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.success++
	return nil
}
func (f *fakePushStore) DropPushSubscription(context.Context, pgtype.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropped++
	return nil
}
func (f *fakePushStore) FinishPush(_ context.Context, r repo.PushResult) (bool, error) {
	f.finished = append(f.finished, r)
	return true, nil
}

type fakeSender struct {
	mu   sync.Mutex
	by   map[string]webpush.Result // by endpoint
	sent []webpush.Message
}

func (f *fakeSender) Send(_ context.Context, s webpush.Subscription, m webpush.Message) webpush.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return f.by[s.Endpoint]
}

var b64 = base64.RawURLEncoding

func sub(endpoint string) repo.PushSub {
	return repo.PushSub{Endpoint: endpoint, P256dh: b64.EncodeToString(make([]byte, 65)), Auth: b64.EncodeToString(make([]byte, 16))}
}

func noon() time.Time { return time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC) }

func pushLease(tries int32, age float64) repo.PushLease {
	return repo.PushLease{Kind: "check", Ref: "a/b", Title: "Check failed", Body: "2 of 3", URL: "/t/a/b", Tries: tries, AgeSeconds: age}
}

func TestInQuietHours(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time
		zone string
		want bool
	}{
		{"noon UTC", noon(), "", false},
		{"22:00 UTC starts", time.Date(2026, 1, 15, 22, 0, 0, 0, time.UTC), "", true},
		{"21:59 UTC", time.Date(2026, 1, 15, 21, 59, 0, 0, time.UTC), "", false},
		{"midnight", time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), "UTC", true},
		{"07:59 ends at 08", time.Date(2026, 1, 15, 7, 59, 0, 0, time.UTC), "", true},
		{"08:00", time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC), "", false},
		{"Madrid 23:00 local is 22 UTC", time.Date(2026, 1, 15, 22, 0, 0, 0, time.UTC), "Europe/Madrid", true},
		{"Madrid 21:00 UTC is 22 local", time.Date(2026, 1, 15, 21, 0, 0, 0, time.UTC), "Europe/Madrid", true},
		{"Madrid 06:30 UTC is 07:30 local", time.Date(2026, 1, 15, 6, 30, 0, 0, time.UTC), "Europe/Madrid", true},
		{"Madrid 07:00 UTC is 08 local", time.Date(2026, 1, 15, 7, 0, 0, 0, time.UTC), "Europe/Madrid", false},
		{"Tokyo noon UTC is 21 local", noon(), "Asia/Tokyo", false},
		{"Tokyo 13 UTC is 22 local", time.Date(2026, 1, 15, 13, 0, 0, 0, time.UTC), "Asia/Tokyo", true},
		{"New York 03 UTC is 22 local", time.Date(2026, 1, 15, 3, 0, 0, 0, time.UTC), "America/New_York", true},
		{"unknown zone is UTC", time.Date(2026, 1, 15, 23, 0, 0, 0, time.UTC), "Nowhere/Land", true},
	} {
		if got := InQuietHours(tc.at, tc.zone); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestPushWorkerOutcomes(t *testing.T) {
	ok := webpush.Result{Outcome: webpush.Delivered, Status: 201}
	gone := webpush.Result{Outcome: webpush.Gone, Status: 410}
	retry := webpush.Result{Outcome: webpush.Retry, Status: 503}
	refused := webpush.Result{Outcome: webpush.Rejected, Status: 400}
	two := []repo.PushSub{sub("https://a"), sub("https://b")}
	for _, tc := range []struct {
		name      string
		lease     repo.PushLease
		plan      repo.PushPlan
		results   map[string]webpush.Result
		now       time.Time
		wantState string
		wantTries int32
		wantDelay time.Duration
		wantSent  int
		wantDrop  int
		wantOK    int
	}{
		{"sent", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": ok}, noon(), "sent", 0, 0, 1, 0, 1},
		{"pref off", pushLease(0, 1), repo.PushPlan{PushOn: false, Subs: two[:1]}, nil, noon(), "skipped", 0, 0, 0, 0, 0},
		{"no subscription", pushLease(0, 1), repo.PushPlan{PushOn: true}, nil, noon(), "skipped", 0, 0, 0, 0, 0},
		{"quiet hours", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, nil, time.Date(2026, 1, 15, 23, 0, 0, 0, time.UTC), "skipped", 0, 0, 0, 0, 0},
		{"older than the TTL", pushLease(0, 3601), repo.PushPlan{PushOn: true, Subs: two[:1]}, nil, noon(), "skipped", 0, 0, 0, 0, 0},
		{"just inside the TTL", pushLease(0, 3599), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": ok}, noon(), "sent", 0, 0, 1, 0, 1},
		{"one delivers, one gone", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two}, map[string]webpush.Result{"https://a": ok, "https://b": gone}, noon(), "sent", 0, 0, 2, 1, 1},
		{"one delivers, one transient", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two}, map[string]webpush.Result{"https://a": ok, "https://b": retry}, noon(), "sent", 0, 0, 2, 0, 1},
		{"all gone", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two}, map[string]webpush.Result{"https://a": gone, "https://b": gone}, noon(), "skipped", 0, 0, 2, 2, 0},
		{"first failure", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": retry}, noon(), "pending", 1, time.Minute, 1, 0, 0},
		{"second failure", pushLease(1, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": retry}, noon(), "pending", 2, 5 * time.Minute, 1, 0, 0},
		{"third failure", pushLease(2, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": retry}, noon(), "pending", 3, 30 * time.Minute, 1, 0, 0},
		{"fourth failure is final", pushLease(3, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": retry}, noon(), "failed", 4, 0, 1, 0, 0},
		{"other 4xx is not retried", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two[:1]}, map[string]webpush.Result{"https://a": refused}, noon(), "failed", 1, 0, 1, 0, 0},
		{"retry beats a refusal", pushLease(0, 1), repo.PushPlan{PushOn: true, Subs: two}, map[string]webpush.Result{"https://a": retry, "https://b": refused}, noon(), "pending", 1, time.Minute, 2, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakePushStore{leases: []repo.PushLease{tc.lease}, plan: tc.plan}
			sd := &fakeSender{by: tc.results}
			now := tc.now
			w := &PushWorker{Store: st, Sender: sd, Now: func() time.Time { return now }}
			n, err := w.Tick(context.Background())
			if err != nil || n != 1 || len(st.finished) != 1 {
				t.Fatalf("tick: %d %v %v", n, err, st.finished)
			}
			r := st.finished[0]
			if r.State != tc.wantState || r.Tries != tc.wantTries || time.Duration(r.DelaySeconds*float64(time.Second)) != tc.wantDelay {
				t.Fatalf("result: %+v", r)
			}
			if len(sd.sent) != tc.wantSent || st.dropped != tc.wantDrop || st.success != tc.wantOK {
				t.Fatalf("sent %d dropped %d success %d", len(sd.sent), st.dropped, st.success)
			}
		})
	}
}

func TestPushWorkerWritesNothingWhenThePlanCannotBeRead(t *testing.T) {
	st := &fakePushStore{leases: []repo.PushLease{pushLease(0, 1)}, planErr: repo.ErrLearnerGone}
	w := &PushWorker{Store: st, Sender: &fakeSender{}, Now: noon}
	if n, err := w.Tick(context.Background()); err != nil || n != 0 || len(st.finished) != 0 {
		t.Fatalf("tick: %d %v %v", n, err, st.finished)
	}
}

func TestPushWorkerStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &fakePushStore{leases: []repo.PushLease{pushLease(0, 1)}, plan: repo.PushPlan{PushOn: true, Subs: []repo.PushSub{sub("https://a")}}}
	w := &PushWorker{Store: st, Sender: cancelSender{cancel}, Now: noon}
	if _, err := w.Tick(ctx); err == nil && len(st.finished) != 0 {
		t.Fatalf("wrote after the context ended: %v", st.finished)
	}
}

type cancelSender struct{ cancel func() }

func (c cancelSender) Send(context.Context, webpush.Subscription, webpush.Message) webpush.Result {
	c.cancel()
	return webpush.Result{Outcome: webpush.Retry}
}

func TestPushMessage(t *testing.T) {
	l := pushLease(0, 1)
	m, ok := pushMessage(l, time.Hour)
	if !ok || m.TTL != time.Hour || len(m.Topic) != 32 {
		t.Fatalf("message: %+v %v", m, ok)
	}
	var p map[string]string
	if err := json.Unmarshal(m.Payload, &p); err != nil || p["title"] != "Check failed" || p["body"] != "2 of 3" || p["url"] != "/t/a/b" || len(p) != 3 {
		t.Fatalf("payload: %s", m.Payload)
	}
	m2, _ := pushMessage(l, time.Hour)
	other := l
	other.Ref = "a/c"
	m3, _ := pushMessage(other, time.Hour)
	if m.Topic != m2.Topic || m.Topic == m3.Topic {
		t.Fatalf("topics: %q %q %q", m.Topic, m2.Topic, m3.Topic)
	}
	big := l
	big.Body = strings.Repeat("é", 4000)
	mb, ok := pushMessage(big, time.Hour)
	if !ok || len(mb.Payload) > maxPushPayload {
		t.Fatalf("big payload: %d %v", len(mb.Payload), ok)
	}
}

func TestParsePushInterval(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if d, err := ParsePushInterval(get(nil)); err != nil || d != 5*time.Second {
		t.Fatalf("default: %v %v", d, err)
	}
	if d, err := ParsePushInterval(get(map[string]string{"DOJO_PUSH_INTERVAL_SECONDS": "3600"})); err != nil || d != time.Hour {
		t.Fatalf("set: %v %v", d, err)
	}
	for _, bad := range []string{"0", "3601", "x"} {
		if _, err := ParsePushInterval(get(map[string]string{"DOJO_PUSH_INTERVAL_SECONDS": bad})); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if s, err := PushSubject("local", ""); err != nil || s != "mailto:hello@dojo.test" {
		t.Fatalf("local default: %q %v", s, err)
	}
	if s, err := PushSubject("pro", "kibanya.dev"); err != nil || s != "mailto:hello@kibanya.dev" {
		t.Fatalf("named domain: %q %v", s, err)
	}
	for _, env := range []string{"pre", "pro"} {
		if _, err := PushSubject(env, ""); err == nil {
			t.Fatalf("%s accepted no domain", env)
		}
	}
}
