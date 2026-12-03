package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/state"
)

const testPub = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqemB1Z1Y2X9Zk3cC2y8mT0Qk8d3n1l1gJk9g3m7P learner@laptop"

// hostedAPI fakes /v1/me and the labs routes. labs is the list of GET /v1/labs/current answers,
// the last one repeating; post is the answer to POST /v1/labs.
type fakeHosted struct {
	mu       sync.Mutex
	open     bool
	postCode int
	postBody string
	postHdr  map[string]string
	labs     []string
	polls    int
	posted   map[string]string
	deleted  int
	// pollCodes scripts the status of each GET /v1/labs/current (0 = the normal answer); pollHdr
	// is sent with every scripted one; delCode overrides the DELETE answer.
	pollCodes []int
	pollHdr   map[string]string
	delCode   int
	onPost    func() // runs when the start is posted
	other     int
	meExtra   string // extra JSON members of the /v1/me answer, such as a quota
	meCode    int    // status of /v1/me when not 0
}

func (f *fakeHosted) serve(t *testing.T) string {
	bundle := testBundle(t, testCatalog, "white/a")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/me":
			if f.meCode != 0 {
				w.WriteHeader(f.meCode)
				return
			}
			fmt.Fprintf(w, `{"hosted_default":true,"hosted_open":%v%s}`, f.open, f.meExtra)
		case "POST /v1/labs":
			if f.onPost != nil {
				f.onPost()
			}
			b, _ := io.ReadAll(r.Body)
			f.posted = map[string]string{}
			_ = json.Unmarshal(b, &f.posted)
			for k, v := range f.postHdr {
				w.Header().Set(k, v)
			}
			w.WriteHeader(f.postCode)
			_, _ = w.Write([]byte(f.postBody))
		case "GET /v1/labs/current":
			i := min(f.polls, len(f.labs)-1)
			n := f.polls
			f.polls++
			if n < len(f.pollCodes) && f.pollCodes[n] != 0 {
				for k, v := range f.pollHdr {
					w.Header().Set(k, v)
				}
				w.WriteHeader(f.pollCodes[n])
				return
			}
			_, _ = w.Write([]byte(f.labs[i]))
		case "GET /v1/tickets/white/a/bundle", "GET /dl/white/a":
			serveBundle(w, r, bundle, "v1", "http://"+r.Host+"/dl/white/a")
		case "DELETE /v1/labs/current":
			f.deleted++
			if f.delCode != 0 {
				w.WriteHeader(f.delCode)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"lab":{"state":"stopping"}}`))
		default:
			f.other++
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func labJSON(state string, extra string) string {
	return `{"lab":{"id":"L1","item_id":"white/a","item_title":"A","state":"` + state + `"` + extra + `}}`
}

func steps(states ...string) string {
	ids := []string{"machine", "boot", "setup", "key"}
	var parts []string
	for i, s := range states {
		parts = append(parts, fmt.Sprintf(`{"id":%q,"state":%q}`, ids[i], s))
	}
	return `,"from_pool":true,"steps":[` + strings.Join(parts, ",") + `]`
}

func hostedEnv(t *testing.T, f *fakeHosted) *env {
	t.Helper()
	e := newEnv(t)
	e.app.Getenv = func(string) string { return "" }
	e.app.Login = LoginConfig{APIURL: f.serve(t)}
	e.app.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	if err := state.SaveToken("tok"); err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("DOJO_SSH_DIR")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519.pub"), []byte(testPub+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestHostedStartFollowsTheStepsToReady(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("queued", `,"queue_position":2`),
		labs: []string{
			labJSON("queued", `,"queue_position":1`),
			labJSON("preparing", `,"from_pool":false,"steps":[{"id":"machine","state":"done"},{"id":"boot","state":"active"}]`),
			labJSON("ready", steps("done", "done", "done", "skipped")+`,"expires_at":"2026-11-16T14:32:00Z"`),
		}}
	e := hostedEnv(t, f)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
		t.Fatalf("err %v\n%s", err, e.out)
	}
	out := e.out.String()
	for _, want := range []string{"number 1 in line", "Starting a new machine, this can take up to a minute and a half.", "Found a machine.", "Machine started.", "Server broken on purpose.", hostedNoKey, "Your hosted machine is ready. It stops at "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "Found a machine.") != 1 {
		t.Errorf("a step printed twice:\n%s", out)
	}
	st, _ := state.Load()
	if st.HostedLab == nil || st.HostedLab.ID != "L1" {
		t.Errorf("hosted_lab = %+v", st.HostedLab)
	}
}

func TestHostedStartSendsTheResolvedPublicKey(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("ready", steps("done", "done", "done", "done")), labs: []string{labJSON("ready", steps("done", "done", "done", "done"))}}
	e := hostedEnv(t, f)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
		t.Fatal(err)
	}
	if f.posted["ssh_public_key"] != testPub || f.posted["item_id"] != "white/a" {
		t.Errorf("posted %v", f.posted)
	}
}

func TestHostedStartWithoutAKeyOmitsIt(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("ready", steps("done", "done", "done", "skipped")), labs: []string{labJSON("ready", "")}}
	e := hostedEnv(t, f)
	_ = os.Remove(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "id_ed25519.pub"))
	_ = os.Remove(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "id_ed25519"))
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.posted["ssh_public_key"]; ok {
		t.Errorf("a key was sent: %v", f.posted)
	}
	if err := e.run(t, "start", "--hosted", "--key", "/nope/key", "white/a"); err == nil {
		t.Error("a chosen key that cannot be used must stop the start")
	}
}

func TestHostedStartClosedDoesNotPost(t *testing.T) {
	f := &fakeHosted{open: false}
	e := hostedEnv(t, f)
	err := e.run(t, "start", "--hosted", "white/a")
	if !errors.Is(err, ErrNotReady) || !strings.HasPrefix(e.out.String(), hostedSoon) || f.posted != nil {
		t.Fatalf("err %v out %q posted %v", err, e.out, f.posted)
	}
}

func TestHostedStartErrorMessages(t *testing.T) {
	for _, c := range []struct {
		code int
		body string
		hdr  map[string]string
		want string
	}{
		{409, `{"error":"lab_open","item_id":"red/b"}`, nil, "red/b is still running: run dojo stop first"},
		{400, `{"error":"invalid_key"}`, nil, "did not accept your SSH key"},
		{429, `{"error":"rate_limited"}`, map[string]string{"Retry-After": "90"}, "try again in 1m30s"},
		{403, `{"error":"hosted_closed"}`, nil, ""},
		{404, `{"error":"not_found"}`, nil, "not a ticket that can run"},
	} {
		f := &fakeHosted{open: true, postCode: c.code, postBody: c.body, postHdr: c.hdr}
		e := hostedEnv(t, f)
		err := e.run(t, "start", "--hosted", "white/a")
		got := fmt.Sprint(err) + e.out.String()
		if err == nil || !strings.Contains(got, c.want) {
			t.Errorf("%d: err %v out %q, want %q", c.code, err, e.out, c.want)
		}
		if c.code == 403 && !strings.Contains(e.out.String(), hostedSoon) {
			t.Errorf("hosted_closed copy: %q", e.out)
		}
	}
}

func TestHostedFailureAndCtrlC(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""),
		labs: []string{labJSON("failed", `,"end_reason":"setup"`)}}
	e := hostedEnv(t, f)
	err := e.run(t, "start", "--hosted", "white/a")
	if !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), "setup failed on our side") {
		t.Errorf("failed: %v %q", err, e.out)
	}
	if st, _ := state.Load(); st.HostedLab != nil {
		t.Error("hosted_lab kept after failure")
	}

	f2 := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")}}
	e2 := hostedEnv(t, f2)
	ctx, cancel := context.WithCancel(context.Background())
	e2.app.Sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }
	err = e2.app.Run(ctx, []string{"start", "--hosted", "white/a"})
	if !errors.Is(err, ErrNotReady) || !strings.Contains(e2.out.String(), "dojo stop ends it") || f2.deleted != 0 {
		t.Errorf("ctrl-c: %v %q deleted %d", err, e2.out, f2.deleted)
	}
	if st, _ := state.Load(); st.HostedLab == nil {
		t.Error("hosted_lab dropped on Ctrl-C")
	}
}

func TestHostedStopAndStatus(t *testing.T) {
	f := &fakeHosted{open: true, labs: []string{labJSON("ready", steps("done", "done", "done", "done")+`,"expires_at":"2026-11-16T14:32:00Z"`)}}
	e := hostedEnv(t, f)
	if err := (&state.State{HostedLab: &state.HostedLab{ID: "L1", ItemID: "white/a"}}).Save(); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "status"); err != nil || !strings.Contains(e.out.String(), "Hosted lab: ready (white/a), stops at ") {
		t.Fatalf("status: %v\n%s", err, e.out)
	}
	if err := e.run(t, "stop"); err != nil || f.deleted != 1 || !strings.Contains(e.out.String(), "Stopping your hosted machine. Your work in the repo is safe.") {
		t.Fatalf("stop: %v deleted %d\n%s", err, f.deleted, e.out)
	}
	if st, _ := state.Load(); st.HostedLab != nil || e.lab.has("delete") {
		t.Errorf("state %+v lab %v", st.HostedLab, e.lab.calls)
	}
}

func TestLocalStartAndStopIgnoreTheHostedFlow(t *testing.T) {
	f := &fakeHosted{open: true}
	e := hostedEnv(t, f)
	e.app.Login = LoginConfig{} // no API: the plain local path
	e.app.Getenv = func(k string) string { return map[string]string{"DOJO_API_URL": ""}[k] }
	if err := e.run(t, "stop"); err != nil || !e.lab.has("delete") || f.deleted != 0 {
		t.Errorf("stop: %v lab %v deleted %d", err, e.lab.calls, f.deleted)
	}
}

func codes(code, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = code
	}
	return out
}

// recordSleeps replaces the sleep with one that records its durations and never blocks.
func recordSleeps(e *env) *[]time.Duration {
	var got []time.Duration
	e.app.Sleep = func(ctx context.Context, d time.Duration) error { got = append(got, d); return ctx.Err() }
	return &got
}

func TestHostedFollowGivesUpAfterFiveFailedPolls(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""),
		labs: []string{labJSON("preparing", "")}, pollCodes: codes(500, 100)}
	e := hostedEnv(t, f)
	sleeps := recordSleeps(e)
	err := e.run(t, "start", "--hosted", "white/a")
	if err == nil || !strings.Contains(err.Error(), "lost contact") || f.polls != hostedMaxErrors || len(*sleeps) != hostedMaxErrors-1 {
		t.Fatalf("err %v polls %d sleeps %d", err, f.polls, len(*sleeps))
	}
	if st, _ := state.Load(); st.HostedLab == nil {
		t.Error("hosted_lab dropped though the lab may still run")
	}
}

func TestHostedFollowGivesUpOnNetworkErrors(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")}}
	e := hostedEnv(t, f)
	polls := 0
	e.app.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/labs/current" {
			polls++
			return nil, errors.New("connection reset")
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	recordSleeps(e)
	err := e.run(t, "start", "--hosted", "white/a")
	if err == nil || !strings.Contains(err.Error(), "lost contact") || polls != hostedMaxErrors {
		t.Fatalf("err %v polls %d", err, polls)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHostedFollowErrorThenSuccessResetsTheCounter(t *testing.T) {
	// Four failures, a success, four more failures, then ready: never five in a row.
	pc := append(append(codes(500, 4), 0), codes(500, 4)...)
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""),
		labs: []string{labJSON("preparing", ""), labJSON("preparing", ""), labJSON("preparing", ""), labJSON("preparing", ""), labJSON("preparing", ""),
			labJSON("preparing", ""), labJSON("preparing", ""), labJSON("preparing", ""), labJSON("preparing", ""), labJSON("ready", steps("done", "done", "done", "done"))},
		pollCodes: pc}
	e := hostedEnv(t, f)
	recordSleeps(e)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil || !strings.Contains(e.out.String(), "is ready") {
		t.Fatalf("err %v\n%s", err, e.out)
	}
}

func TestHostedFollowHonorsRetryAfterAndBoundsIt(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""),
		labs: []string{labJSON("ready", steps("done", "done", "done", "done"))}, pollCodes: []int{429, 0}, pollHdr: map[string]string{"Retry-After": "42"}}
	e := hostedEnv(t, f)
	sleeps := recordSleeps(e)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil || len(*sleeps) < 1 || (*sleeps)[0] != 42*time.Second {
		t.Fatalf("err %v sleeps %v", err, *sleeps)
	}

	f2 := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")},
		pollCodes: codes(429, 1000), pollHdr: map[string]string{"Retry-After": "1"}}
	e2 := hostedEnv(t, f2)
	recordSleeps(e2)
	err := e2.run(t, "start", "--hosted", "white/a")
	if err == nil || !strings.Contains(err.Error(), "keeps asking") || f2.polls != hostedMax429 {
		t.Fatalf("429 forever: err %v polls %d", err, f2.polls)
	}
}

func TestHostedFollowStopsAtTheCap(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")}}
	e := hostedEnv(t, f)
	e.app.hostedCap = time.Minute // 20 polls of 3 s, in place of the real 15 minutes
	// A broken cap must fail the assertions, not hang: the wait is canceled after 200 sleeps.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got []time.Duration
	e.app.Sleep = func(ctx context.Context, d time.Duration) error {
		if got = append(got, d); len(got) >= 200 {
			cancel()
		}
		return ctx.Err()
	}
	sleeps := &got
	err := e.app.Run(ctx, []string{"start", "--hosted", "white/a"})
	var total time.Duration
	for _, d := range *sleeps {
		total += d
	}
	if !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), "Stopped waiting after 15 minutes") || !strings.Contains(e.out.String(), "dojo status") || total > time.Minute || len(*sleeps) == 0 {
		t.Fatalf("err %v total %v\n%s", err, total, e.out)
	}
	if st, _ := state.Load(); st.HostedLab == nil {
		t.Error("hosted_lab dropped though the lab goes on")
	}
}

func TestHostedFollowStopsWhenTheTokenIsGone(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")}}
	e := hostedEnv(t, f)
	f.onPost = func() {
		_ = state.RemoveToken()
	}
	sleeps := recordSleeps(e)
	err := e.run(t, "start", "--hosted", "white/a")
	if err == nil || !strings.Contains(err.Error(), "run dojo login") || len(*sleeps) != 0 || f.polls != 0 {
		t.Fatalf("err %v sleeps %d polls %d", err, len(*sleeps), f.polls)
	}
}

func TestHostedFollowCancelDuringTheRequestIsCtrlC(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")}}
	e := hostedEnv(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	e.app.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/labs/current" {
			cancel()
			return nil, r.Context().Err()
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	e.app.Sleep = func(context.Context, time.Duration) error { return nil } // only the request's own cancel may stop the wait
	err := e.app.Run(ctx, []string{"start", "--hosted", "white/a"})
	if !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), "keeps starting") || strings.Contains(e.out.String(), "lost contact") {
		t.Fatalf("err %v\n%s", err, e.out)
	}
}

func TestHostedStopAndPollAnswers(t *testing.T) {
	save := func() {
		if err := (&state.State{HostedLab: &state.HostedLab{ID: "L1", ItemID: "white/a"}}).Save(); err != nil {
			t.Fatal(err)
		}
	}
	// 204: nothing was running.
	f := &fakeHosted{open: true, delCode: 204}
	e := hostedEnv(t, f)
	save()
	if err := e.run(t, "stop"); err != nil || !strings.Contains(e.out.String(), "No hosted lab is running.") || strings.Contains(e.out.String(), "Stopping") {
		t.Fatalf("204: %v\n%s", err, e.out)
	}
	if st, _ := state.Load(); st.HostedLab != nil {
		t.Error("hosted_lab kept after 204")
	}
	// 401 on stop.
	f = &fakeHosted{open: true, delCode: 401}
	e = hostedEnv(t, f)
	save()
	if err := e.run(t, "stop"); err == nil || !strings.Contains(err.Error(), errLoginText) {
		t.Fatalf("stop 401: %v", err)
	}
	// 401 on a poll.
	f = &fakeHosted{open: true, postCode: 202, postBody: labJSON("preparing", ""), labs: []string{labJSON("preparing", "")}, pollCodes: codes(401, 3)}
	e = hostedEnv(t, f)
	recordSleeps(e)
	if err := e.run(t, "start", "--hosted", "white/a"); err == nil || !strings.Contains(err.Error(), errLoginText) || f.polls != 1 {
		t.Fatalf("poll 401: %v polls %d", err, f.polls)
	}
}
