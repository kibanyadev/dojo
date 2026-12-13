//go:build integration

package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/cli"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/state"
)

const (
	m6aAdaMail = "ada@example.test"
	m6aBobMail = "bob@example.test"
)

// m6aAnswers hold every required criterion id of the fixture rubrics as a whole word, so the stand-in meets them.
var m6aAnswers = map[string]string{
	"reply":   "The cause was a stuck queue.\nIf it happens next time, restart the spooler.",
	"brief":   "What does better mean, and what is the scope?\nWhen is the deadline of the campaign?",
	"update":  "The impact is web-01 only.\nThe action taken was a log cleanup; next is a bigger disk.",
	"handoff": "The state: the printer is fixed, the disk is still open.\nWatch the disk tonight.",
}

// m6aWaitDefend waits for the scoring worker to write the defend questions from the attempt's disk (R81): well inside the
// sweeper's 2-minute fallback, so the fallback did not write them.
func m6aWaitDefend(t *testing.T, attempt string) {
	t.Helper()
	eventually(t, 100*time.Second, "defend questions from the diff", func() bool {
		return m6aAttempt(t, attempt, "(defend_opened_at IS NOT NULL)::text") == "true"
	})
	if got := m6aAttempt(t, attempt, "(defend_opened_at - submitted_at < interval '110 seconds')||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id)"); got != "true|3" {
		t.Fatalf("defend of %s: %s", attempt, got)
	}
}

func m6aSQL(s string) string { return strings.ReplaceAll(s, "'", "''") }

// m6aSeedFixtureExam replaces the hand-made exam rows of examUsers with the fixture catalog's Support L1 exam: its parts,
// items, messages, rubrics and defend questions, and its real bundle in the object store.
func m6aSeedFixtureExam(t *testing.T) {
	t.Helper()
	tree := os.DirFS("../catalog/testdata/catalog")
	exam, err := catalog.LoadExam(tree, "support-l1")
	if err != nil || len(exam.Variants) != 1 {
		t.Fatalf("fixture exam: %v", err)
	}
	b, err := catalog.BuildExamBundle(tree, exam.Variants[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	putExamBundle(t, b)
	j := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return m6aSQL(string(raw))
	}
	v := exam.Variants[0]
	asOwner(t, "UPDATE exam_defs SET parts = '"+j(exam.Parts)+"'::jsonb, duration_s = "+strconv.Itoa(exam.DurationS())+
		", pause_s = "+strconv.Itoa(exam.PauseS())+", pass_items = "+strconv.Itoa(exam.PassItems))
	for _, it := range exam.Items {
		asOwner(t, "UPDATE exam_items SET part = '"+it.Part+"', title = '"+m6aSQL(it.Title)+"' WHERE code = '"+it.Code+"'")
	}
	asOwner(t, "UPDATE exam_variants SET parts = '"+j(v.Parts)+"'::jsonb, rubrics = '"+j(v.Rubrics)+"'::jsonb, defend = '"+j(v.Defend)+"'::jsonb, "+
		"bundle_key = '"+b.Key()+"', bundle_sha256 = '"+b.SHA256+"', bundle_bytes = "+strconv.Itoa(len(b.Data)))
}

// m6aCLI is the real dojo command in this process, signed in with the learner's token and a key on disk.
func m6aCLI(t *testing.T, tok string) (*cli.App, context.Context, *syncBuf) {
	t.Helper()
	t.Setenv("DOJO_HOME", filepath.Join(t.TempDir(), "home"))
	sshDir := t.TempDir()
	t.Setenv("DOJO_SSH_DIR", sshDir)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), ssh.MarshalAuthorizedKey(sp), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	app := &cli.App{
		Out: out, Now: time.Now,
		HTTP:  &http.Client{Timeout: 15 * time.Second, Transport: ipTransport{newBrowser(t).ip}},
		Login: cli.LoginConfig{APIURL: apiURL(t)},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return app, ctx, out
}

// m6aTerminal opens the exam terminal through the edge as the learner's browser does.
func m6aTerminal(t *testing.T, login string) (*websocket.Conn, int, error) {
	t.Helper()
	sc := (&browser{}).sessionCookie(newBrowser(t).signIn(login, "", "", false))
	if sc == nil {
		t.Fatal("no session cookie for the terminal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(edgeURL(t), "http")+"/v1/exams/current/terminal?cols=100&rows=30", &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {server.SessionCookie + "=" + sc.Value}, "Origin": {"http://localhost:8080"}}})
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if err != nil {
		return nil, status, err
	}
	c.SetReadLimit(1 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c, status, nil
}

// m6aEcho types a command whose answer differs from its echo and waits for the answer.
func m6aEcho(t *testing.T, c *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo o''k\n")); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for !strings.Contains(got.String(), "ok\r\n") {
		mt, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read after %q: %v", got.String(), err)
		}
		if mt == websocket.MessageBinary {
			got.Write(data)
		}
	}
}

func m6aAttempt(t *testing.T, id, expr string) string {
	t.Helper()
	return dbq(t, "SELECT "+expr+" FROM exam_attempts a WHERE a.id = '"+id+"'")
}

func m6aWaitState(t *testing.T, within time.Duration, id, want string) {
	t.Helper()
	eventually(t, within, "attempt "+id+" "+want, func() bool { return m6aAttempt(t, id, "state") == want })
}

// m6aReady waits for the real worker to bring the attempt's exam machine to ready.
func m6aReady(t *testing.T, id string) (machine, runner string) {
	t.Helper()
	eventually(t, 180*time.Second, "the exam machine of "+id+" ready", func() bool {
		s := dbq(t, "SELECT state FROM machines WHERE attempt_id = '"+id+"'")
		if s == "failed" || s == "destroyed" {
			t.Fatalf("the exam machine went %s: %s", s, dbq(t, "SELECT state||'/'||coalesce(end_reason, '')||'/'||coalesce(failure_detail, '') FROM machines WHERE attempt_id = '"+id+"'"))
		}
		return s == "ready"
	})
	machine = dbq(t, "SELECT id FROM machines WHERE attempt_id = '"+id+"'")
	runner = runnerOf(t, machine)
	if !hasContainer(t, runner) {
		t.Fatalf("exam machine %s has no container dojo-m-%s", machine, runner)
	}
	return machine, runner
}

func m6aMailBody(t *testing.T, addr, subjectPart string) (subject, text string) {
	t.Helper()
	var id string
	defer func() {
		if t.Failed() {
			t.Logf("outbox: %s", asOwner(t, "SELECT kind||'|'||coalesce(to_address, '-')||'|'||coalesce(sent_at::text, 'unsent') FROM email_outbox WHERE kind IN ('E2', 'E3')"))
		}
	}()
	waitFor(t, "the mail for "+addr, func() bool {
		for _, m := range inboxOf(t, addr) {
			if strings.Contains(m.Subject, subjectPart) {
				id, subject = m.ID, m.Subject
				return true
			}
		}
		return false
	})
	var full struct{ Text string }
	mailpitGet(t, "/api/v1/message/"+id, &full)
	return subject, full.Text
}

// M6a end to end on the real stack (design 3.13, "End to end"; build order row 24): the done-line on the fixture catalog.
// The compose API's own workers run: the machine worker, the activity poll, the exam sweeper (15 s), the scoring worker
// (5 s) and the mail sender; no quiet trigger is installed. Ada passes the Support L1 ticket, runs `dojo exam check`,
// starts, opens the browser terminal (the clock starts), saves answers, pauses and resumes, submits with the CLI, answers
// the defend questions, is scored and published as a pass (pass_review_required off), gets E2, and her role pass and
// track record show it. Bob tests out, never submits: the sweeper submits at the deadline, he skips defend and gets a
// Not yet with one retry date and E3. Time moves by owner updates; the waits are bounded polls on the workers.
func TestE2EM6aTheWorkDay(t *testing.T) {
	// Registered first so it runs last, after every other cleanup: nothing of this test may outlive it. The detached
	// disks of the submitted attempts are the one thing that does (R72, R82): the teardown worker deletes them 7 days
	// after publish, so the test removes them itself through the runner, and anything else still there is a leak.
	var evidence []string // runner ids whose detached disk the stage below proved is owed
	t.Cleanup(func() {
		for _, id := range evidence {
			if err := (curlRunner{t: t}).DeleteDisk(context.Background(), id); err != nil {
				t.Errorf("delete the detached disk of %s: %v", id, err)
			}
			asOwner(t, "DELETE FROM teardown_jobs WHERE kind = 'disk' AND resource_id = '"+id+"'")
		}
		for _, c := range scopeObjects(t, "container") {
			t.Errorf("container left behind: %s", c)
			_ = exec.Command("docker", "rm", "-f", c).Run()
		}
		for _, kind := range []string{"network", "volume"} {
			for _, n := range scopeObjects(t, kind) {
				t.Errorf("%s left behind: %s", kind, n)
				if id, ok := machineIDOfObject(n); ok {
					_ = curlRunner{t: t}.Destroy(context.Background(), id)
				}
			}
		}
	})
	stage := func(name string, f func(t *testing.T)) {
		t.Helper()
		if !t.Run(name, f) {
			t.Fatalf("stage %q failed; the later stages depend on it", name)
		}
	}

	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	m6aSeedFixtureExam(t)
	// The compose API's workers must run: drop the quiet triggers examUsers installed, and give them a clean table.
	dropQuietMachines(t)()
	endLiveMachines(t)
	asOwner(t, "DELETE FROM machines")
	was := dbq(t, "SELECT value FROM system_flags WHERE key = 'pass_review_required'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '"+was+"'::jsonb WHERE key = 'pass_review_required'")
		endLiveMachines(t)
		asOwner(t, "DELETE FROM machines")
		asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'warm_pool_size'")
		asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
	})
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'warm_pool_size'")
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'exam_warm_pool_size'")
	idle(t)
	clearInbox(t)
	app, cliCtx, out := m6aCLI(t, ada.tok)

	var adaAt, bobAt, adaMachine, bobMachine, adaRunner, bobRunner string
	var adaWS *websocket.Conn

	stage("who can start", func(t *testing.T) {
		code, body := ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
		if code != 200 || reasonCodes(t, body) != "tickets_left" {
			t.Fatalf("ada before her ticket: %d %s", code, body)
		}
		if err := app.Run(cliCtx, []string{"exam", "check"}); !errors.Is(err, cli.ErrNotReady) {
			t.Fatalf("dojo exam check before the ticket: %v\n%s", err, out.String())
		}
		passTickets(t)
		seen := len(out.String())
		if err := app.Run(cliCtx, []string{"exam", "check"}); err != nil {
			t.Fatalf("dojo exam check: %v\n%s", err, out.String()[seen:])
		}
		if !strings.Contains(out.String()[seen:], "Ready. Start the exam on ") {
			t.Fatalf("check output:\n%s", out.String()[seen:])
		}
		adaAt = dbq(t, "SELECT id FROM exam_attempts WHERE learner_id = "+m6aAdaL)
		if got := m6aAttempt(t, adaAt, "state||'|'||test_out"); got != "preflight|false" {
			t.Fatalf("ada preflight: %s", got)
		}
		// Bob passed no ticket: the exam allows testing out.
		bobAt = preflightFor(t, bob)
		if got := m6aAttempt(t, bobAt, "state||'|'||test_out"); got != "preflight|true" {
			t.Fatalf("bob preflight: %s", got)
		}
	})

	stage("start and the machine prepares outside the lab ceiling", func(t *testing.T) {
		a, b := startExam(t, ada), startExam(t, bob)
		if a.ID != adaAt || b.ID != bobAt || a.State != "preparing" || a.Clock.StartedAt != nil {
			t.Fatalf("start: %+v %+v", a, b)
		}
		if got := dbq(t, "SELECT string_agg(DISTINCT kind, ',') FROM machines"); got != "exam" {
			t.Fatalf("machine kinds: %s", got)
		}
		adaMachine, adaRunner = m6aReady(t, adaAt)
		bobMachine, bobRunner = m6aReady(t, bobAt)
		code, body := ada.exam(http.MethodGet, "/v1/exams/current", nil)
		if code != 200 || !strings.Contains(body, `"machine":{"state":"ready"`) || !strings.Contains(body, `"ssh":{"host"`) {
			t.Fatalf("attempt object: %d %s", code, body)
		}
		if got := m6aAttempt(t, adaAt, "variant_id||'|'||state||'|'||(started_at IS NULL)"); got != "support-l1/day-01|preparing|true" {
			t.Fatalf("before the terminal: %s", got)
		}
	})

	stage("the terminal starts the clock", func(t *testing.T) {
		var err error
		if adaWS, _, err = m6aTerminal(t, "ada"); err != nil {
			t.Fatalf("ada terminal: %v", err)
		}
		m6aEcho(t, adaWS)
		bobWS, _, err := m6aTerminal(t, "bob")
		if err != nil {
			t.Fatalf("bob terminal: %v", err)
		}
		m6aEcho(t, bobWS)
		bobWS.CloseNow()
		for _, id := range []string{adaAt, bobAt} {
			if got := m6aAttempt(t, id, "state||'|'||extract(epoch FROM deadline - started_at)::int"); got != "running|10800" {
				t.Fatalf("clock of %s: %s", id, got)
			}
		}
		// The compose API's poll opens the exam session; it is not a lab hour.
		eventually(t, 90*time.Second, "the poll to open the exam sessions", func() bool {
			return dbq(t, "SELECT count(*) FROM hosted_sessions WHERE counted_as = 'exam' AND ended_at IS NULL") == "2"
		})
		if q := meQuota(t, ada); q["used_s"] != float64(0) {
			t.Fatalf("exam time counted as hosted hours: %v", q)
		}
	})

	stage("answers autosave, and not while paused", func(t *testing.T) {
		for _, item := range []string{"reply", "brief", "update", "handoff"} {
			if code, body := answerCode(ada, item, m6aAnswers[item]); code != 200 {
				t.Fatalf("save %s: %d %s", item, code, body)
			}
		}
		if got := dbq(t, "SELECT count(*) FROM exam_artifacts WHERE attempt_id = '"+adaAt+"'"); got != "4" {
			t.Fatalf("saved answers: %s", got)
		}
		_, body := ada.exam(http.MethodGet, "/v1/exams/current", nil)
		if !strings.Contains(body, "restart the spooler") || !strings.Contains(body, "Watch the disk tonight") {
			t.Fatalf("answers not read back: %s", body)
		}
	})

	stage("pause cuts the session, resume gives it back", func(t *testing.T) {
		before := m6aAttempt(t, adaAt, "extract(epoch FROM deadline)::bigint")
		if code, body := pauseCode(t, ada, "pause"); code != 200 || attemptOf(t, body).State != "paused" {
			t.Fatalf("pause: %d %s", code, body)
		}
		rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for {
			if _, _, err := adaWS.Read(rctx); err != nil {
				if rctx.Err() != nil {
					t.Fatal("the pause did not cut the terminal")
				}
				break
			}
		}
		if _, status, err := m6aTerminal(t, "ada"); err == nil {
			t.Fatal("a new terminal opened while paused")
		} else if status == http.StatusSwitchingProtocols {
			t.Fatalf("upgrade while paused: %v", err)
		}
		if code, body := answerCode(ada, "reply", "late edit"); code != 409 || !strings.Contains(body, "exam_not_running") {
			t.Fatalf("save while paused: %d %s", code, body)
		}
		// Move time: the learner has been paused for 90 more seconds.
		asOwner(t, "UPDATE exam_attempts SET paused_at = paused_at - interval '90 seconds' WHERE id = '"+adaAt+"'")
		if code, body := pauseCode(t, ada, "resume"); code != 200 || attemptOf(t, body).State != "running" {
			t.Fatalf("resume: %d %s", code, body)
		}
		if got := m6aAttempt(t, adaAt, "(extract(epoch FROM deadline)::bigint - "+before+") BETWEEN 90 AND 120 AND paused_s BETWEEN 90 AND 120 AND pause_used"); got != "t" {
			t.Fatalf("deadline did not move by the time paused: %s", m6aAttempt(t, adaAt, "deadline||'|'||paused_s"))
		}
		eventually(t, 60*time.Second, "access open again", func() bool { return m6aAttempt(t, adaAt, "access") == "open" })
		var err error
		if adaWS, _, err = m6aTerminal(t, "ada"); err != nil {
			t.Fatalf("terminal after resume: %v", err)
		}
		m6aEcho(t, adaWS)
		if got := dbq(t, "SELECT body FROM exam_artifacts WHERE attempt_id = '"+adaAt+"' AND item_code = 'reply'"); got != m6aAnswers["reply"] {
			t.Fatalf("answer after the pause: %q", got)
		}
	})

	stage("the sweeper submits bob at the deadline", func(t *testing.T) {
		asOwner(t, "UPDATE exam_attempts SET deadline = now() - interval '1 second' WHERE id = '"+bobAt+"'")
		m6aWaitState(t, 60*time.Second, bobAt, "submitted")
		if got := m6aAttempt(t, bobAt, "submit_reason||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id)"); got != "deadline|0" {
			t.Fatalf("bob submitted: %s", got)
		}
		waitDestroyed(t, bobMachine, "submitted", bobRunner)
	})

	stage("ada submits with the CLI", func(t *testing.T) {
		seen := len(out.String())
		if err := app.Run(cliCtx, []string{"exam", "submit", "--yes"}); err != nil {
			t.Fatalf("dojo exam submit: %v\n%s", err, out.String()[seen:])
		}
		if got := out.String()[seen:]; !strings.Contains(got, "Parts with an answer: ") || !strings.Contains(got, "Submitted. Checking your work.") {
			t.Fatalf("submit output:\n%s", got)
		}
		if got := m6aAttempt(t, adaAt, "state||'|'||submit_reason||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id)"); got != "submitted|learner|0" {
			t.Fatalf("ada submitted: %s", got)
		}
		seen = len(out.String())
		if err := app.Run(cliCtx, []string{"status"}); err != nil || !strings.Contains(out.String()[seen:], "Exam: Support L1, submitted. Checking your work.") {
			t.Fatalf("dojo status: %v\n%s", err, out.String()[seen:])
		}
		// R46: the exam machine is destroyed at submit, and the learner's terminal goes with it.
		waitDestroyed(t, adaMachine, "submitted", adaRunner)
	})

	stage("defend is answered by ada and skipped by bob", func(t *testing.T) {
		m6aWaitDefend(t, adaAt)
		m6aWaitDefend(t, bobAt)
		if code, body := defendCode(ada, "1", "The queue was stuck, a new driver would not have cleared it."); code != 200 {
			t.Fatalf("defend 1: %d %s", code, body)
		}
		if code, body := defendCode(ada, "3", "The brief is still open: I asked what better means."); code != 200 {
			t.Fatalf("defend 3: %d %s", code, body)
		}
		if code, body := ada.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": false}); code != 200 || !strings.Contains(body, `"closed":true`) {
			t.Fatalf("ada close: %d %s", code, body)
		}
		if code, body := bob.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": true}); code != 200 || !strings.Contains(body, `"closed":true`) {
			t.Fatalf("bob skip: %d %s", code, body)
		}
		if got := m6aAttempt(t, adaAt, "defend_skipped::text"); got != "false" {
			t.Fatalf("ada defend_skipped: %s", got)
		}
		if got := dbq(t, "SELECT count(*) FROM exam_defense WHERE attempt_id = '"+adaAt+"' AND answer <> ''"); got != "2" {
			t.Fatalf("ada defend answers: %s", got)
		}
		if got := m6aAttempt(t, bobAt, "defend_skipped::text"); got != "true" {
			t.Fatalf("bob defend_skipped: %s", got)
		}
	})

	stage("the scoring worker scores and the sweeper publishes", func(t *testing.T) {
		m6aWaitState(t, 90*time.Second, adaAt, "published")
		m6aWaitState(t, 90*time.Second, bobAt, "published")
		if got := m6aAttempt(t, adaAt, "result||'|'||items_passed||'|'||grade_status||'|'||(retry_after IS NULL)"); got != "passed|5|published|true" {
			t.Fatalf("ada result: %s", got)
		}
		if got := m6aAttempt(t, bobAt, "result||'|'||items_passed||'|'||grade_status||'|'||(retry_after > now())"); got != "not_yet|1|published|true" {
			t.Fatalf("bob result: %s", got)
		}
		for id, want := range map[string]string{adaAt: "brief:true,fixes:true,handoff:true,reply:true,update:true", bobAt: "brief:false,fixes:true,handoff:false,reply:false,update:false"} {
			if got := dbq(t, "SELECT string_agg(item_code||':'||passed, ',' ORDER BY item_code) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != want {
				t.Fatalf("item results of %s: %s want %s", id, got, want)
			}
		}
		if got := dbq(t, "SELECT (SELECT count(*) FROM role_passes WHERE attempt_id = '"+adaAt+"')||'|'||(SELECT count(*) FROM role_passes WHERE learner_id = "+m6aBobL+")"); got != "1|0" {
			t.Fatalf("role passes (ada|bob): %s", got)
		}
		if got := dbq(t, "SELECT count(*) FROM hosted_sessions WHERE counted_as = 'exam' AND ended_at IS NULL"); got != "0" {
			t.Fatalf("open exam sessions after the end: %s", got)
		}
		if q := meQuota(t, ada); q["used_s"] != float64(0) {
			t.Fatalf("exam time counted as hosted hours after the end: %v", q)
		}
	})

	stage("E2 and E3 reach Mailpit", func(t *testing.T) {
		subject, text := m6aMailBody(t, m6aAdaMail, "You passed")
		if !strings.Contains(subject, "Support L1") || !strings.Contains(text, "5 of 5 items held, 4 were needed") || !strings.Contains(text, "verified by Stack Dojo") {
			t.Fatalf("E2: %q %q", subject, text)
		}
		subject, text = m6aMailBody(t, m6aBobMail, "not yet")
		if !strings.Contains(subject, "Support L1") || !strings.Contains(text, "1 of 5 items held, 4 were needed") || !strings.Contains(text, "You can take it again from ") {
			t.Fatalf("E3: %q %q", subject, text)
		}
		if n := len(inboxOf(t, m6aAdaMail)); n != 1 {
			t.Fatalf("ada's mails: %d", n)
		}
	})

	stage("the role pass and the track record", func(t *testing.T) {
		for who, want := range map[string]bool{"ada": true, "bob": false} {
			u := map[string]labUser{"ada": ada, "bob": bob}[who]
			code, body := u.exam(http.MethodGet, "/v1/path", nil)
			var p struct {
				Roles []struct {
					Slug   string
					Passed bool
				}
			}
			if code != 200 || json.Unmarshal([]byte(body), &p) != nil {
				t.Fatalf("%s path: %d %s", who, code, body)
			}
			for _, r := range p.Roles {
				if r.Slug == "support-l1" && r.Passed != want {
					t.Fatalf("%s: support-l1 passed %v, want %v", who, r.Passed, want)
				}
			}
		}
		code, body := ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
		if code != 200 || !strings.Contains(body, `"passed":true`) || !strings.Contains(body, `"can_start":false`) {
			t.Fatalf("ada rules after the pass: %d %s", code, body)
		}
		code, body = bob.exam(http.MethodGet, "/v1/exams/support-l1", nil)
		if code != 200 || !strings.Contains(reasonCodes(t, body), "retry_wait") {
			t.Fatalf("bob rules after the Not yet: %d %s", code, body)
		}
		if code, body := bob.exam(http.MethodGet, "/v1/record", nil); code != 200 || strings.Contains(entryRefs(recordOf(t, body)), "verified") {
			t.Fatalf("bob record: %d %s", code, body)
		}

		code, body = ada.exam(http.MethodGet, "/v1/record", nil)
		if r := recordOf(t, body); code != 200 || r.Shared || !strings.Contains(entryRefs(r), "role:support-l1:verified") {
			t.Fatalf("ada record: %d %s", code, body)
		}
		code, body = ada.exam(http.MethodPut, "/v1/record/share", map[string]any{"shared": true})
		if code != 200 {
			t.Fatalf("share: %d %s", code, body)
		}
		tok := tokenOf(t, recordOf(t, body).URL)
		if code, body := ada.exam(http.MethodPut, "/v1/record/name", map[string]any{"name": "Ada Test"}); code != 200 {
			t.Fatalf("name: %d %s", code, body)
		}
		resp, body := edgeGet(t, "/v1/records/"+tok)
		pub := recordOf(t, body)
		if resp.StatusCode != 200 || pub.Name == nil || *pub.Name != "Ada Test" || !strings.Contains(entryRefs(pub), "role:support-l1:verified") {
			t.Fatalf("public record: %d %s", resp.StatusCode, body)
		}
		if resp, _ := edgeGet(t, "/r/"+tok); resp.StatusCode != 200 {
			t.Fatalf("/r/<token>: %d", resp.StatusCode)
		}
	})

	stage("nothing is left behind but the detached disks", func(t *testing.T) {
		if got := dbq(t, "SELECT count(*) FROM machines WHERE state NOT IN ('destroyed')"); got != "0" {
			t.Fatalf("live machines: %s", dbq(t, "SELECT string_agg(id||':'||state, ',') FROM machines"))
		}
		eventually(t, 30*time.Second, "the containers gone", func() bool { return len(scopeObjects(t, "container")) == 0 })
		// R72, R82: each submitted attempt keeps one detached disk as evidence, owned by an open teardown row.
		rows := strings.Fields(dbq(t, "SELECT resource_id||'/'||(detached_at IS NOT NULL) FROM teardown_jobs WHERE kind = 'disk' AND done_at IS NULL AND attempt_id IN ('"+adaAt+"', '"+bobAt+"') ORDER BY resource_id"))
		owned := map[string]bool{}
		for _, r := range rows {
			id, detached, _ := strings.Cut(r, "/")
			if detached != "true" {
				t.Errorf("teardown row of %s is not detached: %s", id, r)
			}
			owned[id], evidence = true, append(evidence, id)
		}
		if len(owned) != 2 || !owned[adaRunner] || !owned[bobRunner] {
			t.Fatalf("open teardown rows %v, want the disks of %s and %s", rows, adaRunner, bobRunner)
		}
		if nets := scopeObjects(t, "network"); len(nets) != 0 {
			t.Errorf("networks left behind: %v", nets)
		}
		markers := map[string]bool{}
		for _, v := range scopeObjects(t, "volume") {
			id, ok := machineIDOfObject(v)
			if !ok || !owned[id] {
				t.Errorf("volume left behind that is no detached disk of this test: %s", v)
				continue
			}
			markers[id] = markers[id] || v == "dojo-m-"+id+"-disk"
		}
		for id := range owned {
			if !markers[id] {
				t.Errorf("the detached disk of %s has no marker volume", id)
			}
		}
	})
}

const (
	m6aAdaL = "(SELECT id FROM learners WHERE github_id = 1001)"
	m6aBobL = "(SELECT id FROM learners WHERE github_id = 1002)"
)
