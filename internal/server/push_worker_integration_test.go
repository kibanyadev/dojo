//go:build integration

package server_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/hkdf"

	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/webpush"
)

// The API container's push worker ticks once an hour (compose.it.yaml), so these tests run the worker in
// process against the same database, sending to the fake-push the test reaches on the host. The test plays
// the browser: it owns the subscription keys and decrypts what arrives.

type browserKeys struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newBrowserKeys(t *testing.T) browserKeys {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return browserKeys{k, auth}
}

func fakePushURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("DOJO_FAKE_PUSH_URL")
	if u == "" {
		t.Fatal("DOJO_FAKE_PUSH_URL is not set: run `make test-integration`")
	}
	return u
}

func pushWorker(t *testing.T, store *repo.Store, now func() time.Time) *server.PushWorker {
	t.Helper()
	policy, err := webpush.NewPolicy(webpush.DefaultHosts, []string{fakePushURL(t), "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := webpush.ParseVAPID(envExample(t, "DOJO_VAPID_PRIVATE_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := webpush.NewSender(policy, v, subjectLocal(t))
	if err != nil {
		t.Fatal(err)
	}
	if now == nil {
		// Fixed at noon so a run at night does not hit the quiet hours; the TTL is the database's clock.
		now = func() time.Time { return time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC) }
	}
	return &server.PushWorker{Store: store, Sender: s, Now: now}
}

func pushTick(t *testing.T, w *server.PushWorker) int {
	t.Helper()
	n, err := w.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// pushWorkerFixture signs ada in (learner 1001) and clears the check items, so every test starts from none.
func pushWorkerFixture(t *testing.T) {
	t.Helper()
	pushFixture(t)
	clean := func() { asOwner(t, "DELETE FROM inbox_items WHERE kind = 'check'") }
	clean()
	t.Cleanup(clean)
}

func addSubscription(t *testing.T, k browserKeys, endpoint string) {
	t.Helper()
	asOwner(t, fmt.Sprintf("INSERT INTO push_subscriptions (org_id, learner_id, endpoint, p256dh, auth, device_label) "+
		"SELECT org_id, id, '%s', '%s', '%s', 'Test browser' FROM learners WHERE github_id = 1001",
		endpoint, base64.RawURLEncoding.EncodeToString(k.priv.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(k.auth)))
}

func addCheck(t *testing.T, ref string) {
	t.Helper()
	asOwner(t, fmt.Sprintf("INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at) "+
		"SELECT org_id, id, 'check', '%s', 'Check failed · %s', '2 of 3 checks still red.', '/t/%s', 'pending', now() FROM learners WHERE github_id = 1001", ref, ref, ref))
}

func checkState(t *testing.T, ref string) string {
	t.Helper()
	return asOwner(t, fmt.Sprintf("SELECT push_state || '|' || push_tries || '|' || (pushed_at IS NOT NULL) FROM inbox_items WHERE kind = 'check' AND ref = '%s'", ref))
}

type fakeRecord struct {
	Headers map[string][]string `json:"headers"`
	Body    []byte              `json:"body"`
}

func fakePushes(t *testing.T, token string) []fakeRecord {
	t.Helper()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(fakePushURL(t) + "/_fake/pushes/" + token)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out []fakeRecord
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func newToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("pw%x", b)
}

// decryptPush is the browser's side of RFC 8291 (aes128gcm, one record).
func decryptPush(t *testing.T, k browserKeys, body []byte) []byte {
	t.Helper()
	if len(body) < 86 || body[20] != 65 {
		t.Fatalf("bad header: %d bytes", len(body))
	}
	salt, asPublic, ct := body[:16], body[21:86], body[86:]
	asPub, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := k.priv.ECDH(asPub)
	if err != nil {
		t.Fatal(err)
	}
	prkKey, _ := hkdf.Extract(sha256.New, secret, k.auth)
	info := append(append([]byte("WebPush: info\x00"), k.priv.PublicKey().Bytes()...), asPublic...)
	ikm, _ := hkdf.Expand(sha256.New, prkKey, string(info), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil || len(pt) == 0 || pt[len(pt)-1] != 2 {
		t.Fatalf("decrypt: %v", err)
	}
	return pt[:len(pt)-1]
}

func TestPushWorkerSendsACheckIntegration(t *testing.T) {
	pushWorkerFixture(t)
	k, token := newBrowserKeys(t), newToken(t)
	addSubscription(t, k, fakePushURL(t)+"/push/"+token)
	addCheck(t, "foundations/disk")

	w := pushWorker(t, reviewStore(t), nil)
	if n := pushTick(t, w); n != 1 {
		t.Fatalf("wrote %d", n)
	}
	got := fakePushes(t, token)
	if len(got) != 1 {
		t.Fatalf("pushes: %d", len(got))
	}
	var p map[string]string
	if err := json.Unmarshal(decryptPush(t, k, got[0].Body), &p); err != nil {
		t.Fatal(err)
	}
	if p["title"] != "Check failed · foundations/disk" || p["body"] != "2 of 3 checks still red." || p["url"] != "/t/foundations/disk" || len(p) != 3 {
		t.Fatalf("payload: %v", p)
	}
	sum := sha256.Sum256([]byte("check:foundations/disk"))
	wantTopic := base64.RawURLEncoding.EncodeToString(sum[:])[:32]
	h := got[0].Headers
	if h["Ttl"][0] != "3600" || h["Urgency"][0] != "normal" || h["Topic"][0] != wantTopic || !strings.HasPrefix(h["Authorization"][0], "vapid t=") {
		t.Fatalf("headers: %v", h)
	}
	if s := checkState(t, "foundations/disk"); s != "sent|0|true" {
		t.Fatalf("row: %s", s)
	}
	if s := asOwner(t, "SELECT last_success_at IS NOT NULL FROM push_subscriptions WHERE endpoint LIKE '%/push/"+token+"'"); s != "t" {
		t.Fatalf("last_success_at: %s", s)
	}
	// Written once: a second tick finds nothing due.
	if n := pushTick(t, w); n != 0 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("second tick wrote %d", n)
	}
}

func TestPushWorkerSkipsIntegration(t *testing.T) {
	zone := func(z string) { asOwner(t, "UPDATE learners SET time_zone = "+z+" WHERE github_id = 1001") }
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
		now   time.Time
	}{
		{"pref off", func(t *testing.T) {
			asOwner(t, "INSERT INTO notification_prefs (org_id, learner_id, kind, push) SELECT org_id, id, 'check', false FROM learners WHERE github_id = 1001")
		}, time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)},
		{"quiet hours in UTC", func(t *testing.T) {}, time.Date(2026, 1, 15, 3, 0, 0, 0, time.UTC)},
		{"quiet hours in the learner's zone", func(t *testing.T) { zone("'Asia/Tokyo'") }, time.Date(2026, 1, 15, 14, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pushWorkerFixture(t)
			k, token := newBrowserKeys(t), newToken(t)
			addSubscription(t, k, fakePushURL(t)+"/push/"+token)
			tc.setup(t)
			addCheck(t, "foundations/skip")
			now := tc.now
			if n := pushTick(t, pushWorker(t, reviewStore(t), func() time.Time { return now })); n != 1 {
				t.Fatalf("wrote %d", n)
			}
			if s := checkState(t, "foundations/skip"); s != "skipped|0|false" {
				t.Fatalf("row: %s", s)
			}
			if len(fakePushes(t, token)) != 0 {
				t.Fatal("a skipped row was pushed")
			}
			// Not sent later either, even once the quiet hours or the pref no longer apply.
			if n := pushTick(t, pushWorker(t, reviewStore(t), nil)); n != 0 || len(fakePushes(t, token)) != 0 {
				t.Fatalf("second tick wrote %d", n)
			}
		})
	}

	t.Run("outside quiet hours in the zone it is sent", func(t *testing.T) {
		pushWorkerFixture(t)
		k, token := newBrowserKeys(t), newToken(t)
		addSubscription(t, k, fakePushURL(t)+"/push/"+token)
		zone("'Asia/Tokyo'")
		addCheck(t, "foundations/zone")
		now := time.Date(2026, 1, 15, 3, 0, 0, 0, time.UTC) // 12:00 in Tokyo
		if n := pushTick(t, pushWorker(t, reviewStore(t), func() time.Time { return now })); n != 1 || len(fakePushes(t, token)) != 1 {
			t.Fatalf("wrote %d", n)
		}
	})

	t.Run("no subscription", func(t *testing.T) {
		pushWorkerFixture(t)
		addCheck(t, "foundations/none")
		if n := pushTick(t, pushWorker(t, reviewStore(t), nil)); n != 1 {
			t.Fatalf("wrote %d", n)
		}
		if s := checkState(t, "foundations/none"); s != "skipped|0|false" {
			t.Fatalf("row: %s", s)
		}
	})

	t.Run("older than the TTL", func(t *testing.T) {
		pushWorkerFixture(t)
		k, token := newBrowserKeys(t), newToken(t)
		addSubscription(t, k, fakePushURL(t)+"/push/"+token)
		addCheck(t, "foundations/old")
		asOwner(t, "UPDATE inbox_items SET updated_at = now() - interval '2 hours' WHERE kind = 'check'")
		if n := pushTick(t, pushWorker(t, reviewStore(t), nil)); n != 1 || len(fakePushes(t, token)) != 0 {
			t.Fatalf("wrote %d", n)
		}
		if s := checkState(t, "foundations/old"); s != "skipped|0|false" {
			t.Fatalf("row: %s", s)
		}
	})
}

func TestPushWorkerDeletesAGoneEndpointIntegration(t *testing.T) {
	pushWorkerFixture(t)
	k, token, live := newBrowserKeys(t), newToken(t), newToken(t)
	addSubscription(t, k, fakePushURL(t)+"/push/"+token)
	addSubscription(t, k, fakePushURL(t)+"/push/"+live)
	if code, _ := do(t, http.MethodPost, fakePushURL(t)+"/_fake/gone/"+token); code != http.StatusNoContent {
		t.Fatalf("gone: %d", code)
	}
	addCheck(t, "foundations/gone")
	if n := pushTick(t, pushWorker(t, reviewStore(t), nil)); n != 1 {
		t.Fatalf("wrote %d", n)
	}
	if s := asOwner(t, "SELECT count(*) FROM push_subscriptions WHERE endpoint LIKE '%/push/"+token+"'"); s != "0" {
		t.Fatalf("gone subscription kept: %s", s)
	}
	if s := asOwner(t, "SELECT count(*) FROM push_subscriptions WHERE endpoint LIKE '%/push/"+live+"'"); s != "1" {
		t.Fatalf("live subscription lost: %s", s)
	}
	if s := checkState(t, "foundations/gone"); s != "sent|0|true" {
		t.Fatalf("row: %s", s)
	}

	// With only dead subscriptions left to try, the row is skipped, not failed.
	asOwner(t, "DELETE FROM push_subscriptions WHERE endpoint LIKE '%/push/"+live+"'")
	dead := newToken(t)
	addSubscription(t, k, fakePushURL(t)+"/push/"+dead)
	do(t, http.MethodPost, fakePushURL(t)+"/_fake/gone/"+dead)
	addCheck(t, "foundations/gone2")
	if n := pushTick(t, pushWorker(t, reviewStore(t), nil)); n != 1 {
		t.Fatalf("wrote %d", n)
	}
	if s := checkState(t, "foundations/gone2"); s != "skipped|0|false" {
		t.Fatalf("row: %s", s)
	}
}

func TestPushWorkerRetriesThenFailsIntegration(t *testing.T) {
	pushWorkerFixture(t)
	k := newBrowserKeys(t)
	addSubscription(t, k, "http://127.0.0.1:1/push/refused") // nothing listens: a network error
	addCheck(t, "foundations/retry")
	w := pushWorker(t, reviewStore(t), nil)
	for i, want := range []struct {
		state string
		secs  int
	}{{"pending|1|false", 60}, {"pending|2|false", 300}, {"pending|3|false", 1800}, {"failed|4|false", 0}} {
		if n := pushTick(t, w); n != 1 {
			t.Fatalf("attempt %d wrote %d", i+1, n)
		}
		if s := checkState(t, "foundations/retry"); s != want.state {
			t.Fatalf("attempt %d row: %s", i+1, s)
		}
		if want.secs > 0 {
			got := asOwner(t, "SELECT round(extract(epoch FROM push_next_at - now()))::int FROM inbox_items WHERE kind = 'check'")
			if got != fmt.Sprint(want.secs) && got != fmt.Sprint(want.secs-1) {
				t.Fatalf("attempt %d next in %ss, want %d", i+1, got, want.secs)
			}
			// Not due yet: the next tick leaves it alone until the wait is over.
			if n := pushTick(t, w); n != 0 {
				t.Fatalf("attempt %d: row picked up before its time", i+1)
			}
			asOwner(t, "UPDATE inbox_items SET push_next_at = now() WHERE kind = 'check'")
		}
	}
	if n := pushTick(t, w); n != 0 {
		t.Fatalf("a failed row was claimed again: %d", n)
	}
}

func TestPushWorkerLeaseDoesNotDoubleSendIntegration(t *testing.T) {
	pushWorkerFixture(t)
	k, token := newBrowserKeys(t), newToken(t)
	addSubscription(t, k, fakePushURL(t)+"/push/"+token)
	const rows = 8
	for i := range rows {
		addCheck(t, fmt.Sprintf("foundations/lease%d", i))
	}
	var wg sync.WaitGroup
	wrote := make([]int, 3)
	for i := range wrote {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := pushWorker(t, reviewStore(t), nil).Tick(context.Background())
			if err != nil {
				t.Error(err)
			}
			wrote[i] = n
		}()
	}
	wg.Wait()
	if total := wrote[0] + wrote[1] + wrote[2]; total != rows {
		t.Fatalf("wrote %v", wrote)
	}
	topics := map[string]bool{}
	for _, r := range fakePushes(t, token) {
		topics[r.Headers["Topic"][0]] = true
	}
	if got := len(fakePushes(t, token)); got != rows || len(topics) != rows {
		t.Fatalf("pushes %d, distinct %d, want %d", got, len(topics), rows)
	}
}

func TestPushFinishIsGuardedByUpdatedAtIntegration(t *testing.T) {
	pushWorkerFixture(t)
	addCheck(t, "foundations/guard")
	store := reviewStore(t)
	leases, err := store.LeasePushes(context.Background(), []string{"check"}, 5)
	if err != nil || len(leases) != 1 {
		t.Fatalf("lease: %v %v", leases, err)
	}
	// A newer check upsert resets the row while the worker is mid-send.
	asOwner(t, "UPDATE inbox_items SET updated_at = now() + interval '1 second', push_state = 'pending', push_tries = 0 WHERE kind = 'check'")
	ok, err := store.FinishPush(context.Background(), repo.PushResult{Lease: leases[0], State: "sent"})
	if err != nil || ok {
		t.Fatalf("stale result written: %v %v", ok, err)
	}
	if s := checkState(t, "foundations/guard"); s != "pending|0|false" {
		t.Fatalf("row: %s", s)
	}
}

func subjectLocal(t *testing.T) string {
	t.Helper()
	s, err := server.PushSubject("local", "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}
