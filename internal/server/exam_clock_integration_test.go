//go:build integration

package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The exam clock (design 3.13, PR 12): the poll starts it for an SSH connection, the terminal route for the browser,
// the exam machine keeps its own expiry and no idle or quota timer touches it.

// readyExam starts ada's exam and makes its machine ready, as the worker would, with ready_at ago seconds in the past.
func readyExam(t *testing.T, u labUser, ago int) (attempt, machine, runner string) {
	t.Helper()
	attempt = preflightFor(t, u)
	startExam(t, u)
	asOwner(t, fmt.Sprintf("UPDATE machines SET state = 'ready', step = 'key', instance_id = 'inst-'||id, ready_at = now() - interval '%d seconds', "+
		"expires_at = now() - interval '%d seconds' + interval '30 minutes' WHERE attempt_id = '%s'", ago, ago, attempt))
	machine = dbq(t, "SELECT id FROM machines WHERE attempt_id = '"+attempt+"'")
	runner = dbq(t, "SELECT runner_id FROM machines WHERE attempt_id = '"+attempt+"'")
	return attempt, machine, runner
}

func TestExamPollOpensTheSessionAndStartsTheClock(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	asOwner(t, "UPDATE learners SET extra_time = true WHERE github_id = 1002")
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	adaS := openMachineStream(t, "ada")
	attempt, machine, runner := readyExam(t, ada, 300)
	bobAttempt, _, bobRunner := readyExam(t, bob, 300)

	first := ts(-120)
	rn := &sessionsRunner{out: []runnerapi.Session{
		{ID: runner, Sessions: 1, FirstSessionAt: first, LastActivityAt: ts(-60)},
		{ID: bobRunner, Sessions: 1, FirstSessionAt: first, LastActivityAt: ts(-60)}}}
	p := activityPoller(t, rn)
	if res, err := p.Poll(context.Background()); err != nil || res.Opened != 2 {
		t.Fatalf("poll: %+v %v", res, err)
	}
	if got := dbq(t, "SELECT state||'|'||(quota_ends_at IS NULL)||'|'||(last_activity_at IS NOT NULL) FROM machines WHERE id = '"+machine+"'"); got != "running|true|true" {
		t.Fatalf("machine: %s", got)
	}
	if got := dbq(t, "SELECT counted_as||'|'||(ended_at IS NULL)||'|'||(abs(extract(epoch FROM started_at - '"+first.UTC().Format(time.RFC3339Nano)+"'::timestamptz)) < 1) FROM hosted_sessions WHERE machine_id = '"+machine+"'"); got != "exam|true|true" {
		t.Fatalf("session: %s", got)
	}
	if got := dbq(t, "SELECT state||'|'||(abs(extract(epoch FROM started_at - '"+first.UTC().Format(time.RFC3339Nano)+"'::timestamptz)) < 1)||'|'||extract(epoch FROM deadline - started_at)::int||'|'||extract(epoch FROM (SELECT expires_at FROM machines WHERE attempt_id = a.id) - deadline)::int FROM exam_attempts a WHERE id = '"+attempt+"'"); got != "running|true|10800|3600" {
		t.Fatalf("attempt clock: %s", got)
	}
	if got := dbq(t, "SELECT extract(epoch FROM deadline - started_at)::int FROM exam_attempts WHERE id = '"+bobAttempt+"'"); got != "16200" {
		t.Fatalf("extra time deadline: %s", got)
	}

	// Another report changes neither the clock nor the session.
	before := dbq(t, "SELECT started_at||'|'||deadline FROM exam_attempts WHERE id = '"+attempt+"'")
	rn.out[0].LastActivityAt = ts(-5)
	if _, err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := dbq(t, "SELECT started_at||'|'||deadline FROM exam_attempts WHERE id = '"+attempt+"'"); got != before {
		t.Fatalf("the clock moved: %s -> %s", before, got)
	}
	if got := dbq(t, "SELECT count(*) FROM hosted_sessions WHERE machine_id = '"+machine+"'"); got != "1" {
		t.Fatalf("sessions: %s", got)
	}
	evs := streamEvents(adaS, time.Second)
	var states []string
	for _, ev := range evs {
		if ev.name == "machine" {
			t.Errorf("machine event for an exam: %s", ev.data)
		}
		if ev.name == "exam" {
			states = append(states, ev.data)
		}
	}
	if len(states) == 0 || !strings.Contains(states[len(states)-1], `"state":"running"`) || !strings.Contains(states[len(states)-1], attempt) {
		t.Fatalf("exam events: %v", states)
	}
}

func TestExamPollKeepsARunningClockAndIgnoresAPausedOne(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, machine, runner := readyExam(t, ada, 60)
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now() - interval '10 minutes', deadline = now() + interval '170 minutes' WHERE id = '"+attempt+"'")
	before := dbq(t, "SELECT started_at||'|'||deadline FROM exam_attempts WHERE id = '"+attempt+"'")
	rn := &sessionsRunner{out: []runnerapi.Session{{ID: runner, Sessions: 1, FirstSessionAt: ts(-30), LastActivityAt: ts(-30)}}}
	if _, err := activityPoller(t, rn).Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := dbq(t, "SELECT state FROM machines WHERE id = '"+machine+"'"); got != "running" {
		t.Fatalf("machine: %s", got)
	}
	if got := dbq(t, "SELECT started_at||'|'||deadline FROM exam_attempts WHERE id = '"+attempt+"'"); got != before {
		t.Fatalf("a connection moved a running clock: %s -> %s", before, got)
	}
}

// R55: no idle stop, no quota end, no hours counted, no E4 for an exam session.
func TestExamMachineIsNeverStoppedForIdleOrQuota(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	_, machine, runner := readyExam(t, ada, 60)
	was := dbq(t, "SELECT value FROM system_flags WHERE key = 'free_hosted_h'")
	asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'free_hosted_h'")
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '"+was+"'::jsonb WHERE key = 'free_hosted_h'") })
	rn := &sessionsRunner{out: []runnerapi.Session{{ID: runner, Sessions: 1, FirstSessionAt: ts(-30), LastActivityAt: ts(-30)}}}
	p := activityPoller(t, rn)
	if _, err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	asOwner(t, "UPDATE machines SET last_activity_at = now() - interval '2 hours' WHERE id = '"+machine+"'")
	asOwner(t, "UPDATE hosted_sessions SET started_at = now() - interval '5 hours' WHERE machine_id = '"+machine+"'")
	rn.out = nil
	res, err := p.Poll(context.Background())
	if err != nil || res.Idle != 0 {
		t.Fatalf("idle: %+v %v", res, err)
	}
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr12-timers")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if ends, err := store.RunMachineTimers(context.Background(), 50); err != nil || len(ends) != 0 {
		t.Fatalf("timers: %v %v", ends, err)
	}
	if got := dbq(t, "SELECT state||'|'||(quota_ends_at IS NULL) FROM machines WHERE id = '"+machine+"'"); got != "running|true" {
		t.Fatalf("machine: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM email_outbox WHERE kind = 'E4'"); got != "0" {
		t.Fatalf("mail queued for an exam session: %s", got)
	}
}

func TestExamTerminalStartsTheClockOnce(t *testing.T) {
	ctx := context.Background()
	ada := examUsers(t, "ada")["ada"]
	store, err := repo.Open(ctx, apiDBURL(t)+"&application_name=pr12-terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	learner := func() pgtype.UUID {
		return pgtype.UUID{Bytes: uuid.MustParse(dbq(t, "SELECT id FROM learners WHERE github_id = 1001")), Valid: true}
	}

	if _, err := store.ExamTerminal(ctx, learner()); !errors.Is(err, repo.ErrExamTerminalNone) {
		t.Fatalf("no attempt: %v", err)
	}
	attempt := preflightFor(t, ada)
	if _, err := store.ExamTerminal(ctx, learner()); !errors.Is(err, repo.ErrExamTerminalNone) {
		t.Fatalf("preflight: %v", err)
	}
	startExam(t, ada)
	if _, err := store.ExamTerminal(ctx, learner()); !errors.Is(err, repo.ErrExamNotReady) {
		t.Fatalf("preparing machine: %v", err)
	}
	if got := dbq(t, "SELECT state||'|'||(started_at IS NULL) FROM exam_attempts WHERE id = '"+attempt+"'"); got != "preparing|true" {
		t.Fatalf("a refused open started the clock: %s", got)
	}
	asOwner(t, "UPDATE machines SET state = 'ready', step = 'key', instance_id = 'inst-'||id, ready_at = now() WHERE attempt_id = '"+attempt+"'")
	runner := dbq(t, "SELECT runner_id FROM machines WHERE attempt_id = '"+attempt+"'")

	got, err := store.ExamTerminal(ctx, learner())
	if err != nil || got.RunnerID != runner || uuid.UUID(got.AttemptID.Bytes).String() != attempt {
		t.Fatalf("open: %+v %v", got, err)
	}
	clock := "SELECT state||'|'||extract(epoch FROM deadline - started_at)::int||'|'||(abs(extract(epoch FROM now() - started_at)) < 5)||'|'||" +
		"extract(epoch FROM (SELECT expires_at FROM machines WHERE attempt_id = a.id) - deadline)::int FROM exam_attempts a WHERE id = '" + attempt + "'"
	if g := dbq(t, clock); g != "running|10800|true|3600" {
		t.Fatalf("clock: %s", g)
	}
	before := dbq(t, "SELECT started_at||'|'||deadline FROM exam_attempts WHERE id = '"+attempt+"'")
	if _, err := store.ExamTerminal(ctx, learner()); err != nil {
		t.Fatalf("second open: %v", err)
	}
	if after := dbq(t, "SELECT started_at||'|'||deadline FROM exam_attempts WHERE id = '"+attempt+"'"); after != before {
		t.Fatalf("a second open moved the clock: %s -> %s", before, after)
	}

	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '"+attempt+"'")
	if _, err := store.ExamTerminal(ctx, learner()); !errors.Is(err, repo.ErrExamPaused) {
		t.Fatalf("paused: %v", err)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'running', paused_at = NULL WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'lost' WHERE attempt_id = '"+attempt+"'")
	if _, err := store.ExamTerminal(ctx, learner()); !errors.Is(err, repo.ErrExamNotReady) {
		t.Fatalf("ending machine: %v", err)
	}
	asOwner(t, "UPDATE machines SET state = 'failed', ended_at = now(), runner_id = NULL WHERE attempt_id = '"+attempt+"'")
}

func TestExamTerminalRouteRefusals(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	sc := (&browser{}).sessionCookie(newBrowser(t).signIn("ada", "", "", false))
	if sc == nil {
		t.Fatal("no session cookie")
	}
	open := func() int {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(edgeURL(t), "http")+"/v1/exams/current/terminal?cols=100&rows=30", &websocket.DialOptions{
			HTTPHeader: http.Header{"Cookie": {server.SessionCookie + "=" + sc.Value}, "Origin": {"http://localhost:8080"}}})
		if err == nil || resp == nil {
			t.Fatalf("dial: %v", err)
		}
		return resp.StatusCode
	}
	if code := open(); code != 404 {
		t.Fatalf("no attempt: %d", code)
	}
	attempt := preflightFor(t, ada)
	startExam(t, ada)
	if code := open(); code != 409 {
		t.Fatalf("preparing machine: %d", code)
	}
	asOwner(t, "UPDATE machines SET state = 'ready', step = 'key', instance_id = 'inst-'||id, ready_at = now() WHERE attempt_id = '"+attempt+"'")
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now(), deadline = now() + interval '3 hours' WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '"+attempt+"'")
	if code := open(); code != 409 {
		t.Fatalf("paused: %d", code)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'running', paused_at = NULL WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'failed', ended_at = now(), end_reason = 'lost', runner_id = NULL WHERE attempt_id = '"+attempt+"'")
}

// A real exam machine and a real browser terminal through the edge: opening it starts the clock before the upgrade, the
// attempt object carries the machine block with the gateway, and the poll opens the exam session.
func TestExamBrowserTerminalOnARealMachine(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	b, err := catalog.BuildExamBundle(os.DirFS("../catalog/testdata/catalog"), "support-l1/day-01")
	if err != nil {
		t.Fatal(err)
	}
	putExamBundle(t, b)
	asOwner(t, "UPDATE exam_variants SET bundle_key = '"+b.Key()+"', bundle_sha256 = '"+b.SHA256+"', bundle_bytes = "+strconv.Itoa(len(b.Data)))
	dropQuietMachines(t)()
	endLiveMachines(t)
	asOwner(t, "DELETE FROM machines")
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'warm_pool_size'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'warm_pool_size'")
		endLiveMachines(t)
		asOwner(t, "DELETE FROM machines")
	})
	id := preflightFor(t, ada)
	startExam(t, ada)
	for end := time.Now().Add(180 * time.Second); dbq(t, "SELECT state FROM machines WHERE attempt_id = '"+id+"'") != "ready"; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not ready: %s", dbq(t, "SELECT state, step, failure_detail FROM machines WHERE attempt_id = '"+id+"'"))
		}
	}
	code, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
	a := attemptOf(t, out)
	if code != 200 || !strings.Contains(out, `"machine":{"state":"ready"`) || !strings.Contains(out, `"ssh":{"host"`) || !strings.Contains(out, `"user":"`+dbq(t, "SELECT runner_id FROM machines WHERE attempt_id = '"+id+"'")+`"`) {
		t.Fatalf("attempt object: %d %s", code, out)
	}
	if a.State != "preparing" || a.Clock.StartedAt != nil {
		t.Fatalf("clock before the terminal: %+v", a)
	}

	sc := (&browser{}).sessionCookie(newBrowser(t).signIn("ada", "", "", false))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(edgeURL(t), "http")+"/v1/exams/current/terminal?cols=100&rows=30", &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {server.SessionCookie + "=" + sc.Value}, "Origin": {"http://localhost:8080"}}})
	if err != nil {
		t.Fatalf("terminal dial: %v", err)
	}
	defer c.CloseNow()
	if got := dbq(t, "SELECT state||'|'||extract(epoch FROM deadline - started_at)::int FROM exam_attempts WHERE id = '"+id+"'"); got != "running|10800" {
		t.Fatalf("clock after the terminal opened: %s", got)
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo exam-ok\n")); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(120 * time.Second); dbq(t, "SELECT count(*) FROM hosted_sessions WHERE counted_as = 'exam' AND ended_at IS NULL") != "1"; time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatalf("the exam session never opened: %s", dbq(t, "SELECT state FROM machines WHERE attempt_id = '"+id+"'"))
		}
	}
	if got := dbq(t, "SELECT state FROM machines WHERE attempt_id = '"+id+"'"); got != "running" {
		t.Fatalf("machine: %s", got)
	}
}
