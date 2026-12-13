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
)

// fakeExam fakes /v1/me and the exam routes. rules and attempts are raw JSON; attempts is the list of
// GET /v1/exams/current answers, the last one repeating.
type fakeExam struct {
	mu         sync.Mutex
	rules      string
	attemptsCd int
	attemptsBd string
	current    []string
	polls      int
	preflight  map[string]any
	preCode    int
	preBody    string
	submitCode int
	submitBody string
	submitted  int
	attempted  map[string]bool
	examOpen   bool
}

const rulesOK = `{"role":"support-l1","title":"Support L1","duration_s":10800,"time_factor":1,"can_start":true,"reasons":[],"current":null}`

func (f *fakeExam) serve(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		reply := func(code int, body string) { w.WriteHeader(code); _, _ = w.Write([]byte(body)) }
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/me":
			fmt.Fprintf(w, `{"exam_open":%v}`, f.examOpen)
		case "GET /v1/exams/support-l1":
			_, _ = w.Write([]byte(f.rules))
		case "POST /v1/exams/support-l1/attempts":
			b, _ := io.ReadAll(r.Body)
			f.attempted = map[string]bool{}
			_ = json.Unmarshal(b, &f.attempted)
			code := f.attemptsCd
			if code == 0 {
				code = 201
			}
			reply(code, f.attemptsBd)
		case "PUT /v1/exams/current/preflight":
			b, _ := io.ReadAll(r.Body)
			f.preflight = map[string]any{}
			_ = json.Unmarshal(b, &f.preflight)
			reply(max(f.preCode, 200), f.preBody)
		case "GET /v1/exams/current":
			i := min(f.polls, len(f.current)-1)
			f.polls++
			_, _ = w.Write([]byte(f.current[i]))
		case "POST /v1/exams/current/submit":
			f.submitted++
			reply(max(f.submitCode, 200), f.submitBody)
		default:
			reply(404, `{"error":"not_found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func examEnv(t *testing.T, f *fakeExam) *env {
	t.Helper()
	e := hostedEnv(t, &fakeHosted{})
	e.app.Login = LoginConfig{APIURL: f.serve(t)}
	return e
}

func att(state, extra string) string {
	return `{"attempt":{"role":"support-l1","role_title":"Support L1","state":"` + state + `","server_now":"2027-02-14T10:00:00Z"` + extra + `}}`
}

const preflightAll = `,"preflight":[{"id":"rules","status":"ok"},{"id":"hosted_lab","status":"ok"},{"id":"exam_slot","status":"ok"},{"id":"cli_version","status":"ok","version":"0.9.0"},{"id":"ssh","status":"skipped"},{"id":"local_lab","status":"warn"}]`

func TestExamCheckReportsAndPrintsLines(t *testing.T) {
	f := &fakeExam{rules: rulesOK, attemptsBd: att("preflight", ""), preBody: att("preflight", preflightAll)}
	e := examEnv(t, f)
	if err := e.run(t, "exam", "check", "--test-out"); err != nil {
		t.Fatal(err)
	}
	want := "Rules: you can take this exam.\nNo hosted lab is running.\nAn exam machine is free.\ndojo 0.9.0 is up to date.\n" +
		"ssh to the exam machine is checked when you connect. The terminal on the exam page needs no ssh.\n" +
		"A local lab is running. Run dojo stop to free your computer.\n" +
		"Ready. Start the exam on " + e.app.Login.APIURL + "/app/exam/support-l1 when you have 3 free hours.\n"
	if e.out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", e.out, want)
	}
	if !f.attempted["test_out"] || f.preflight["local_lab"] != true || f.preflight["ssh_public_key"] != testPub {
		t.Errorf("sent %v %v", f.attempted, f.preflight)
	}
	if v := f.preflight["ssh"]; v != "skipped" && v != "failed" {
		t.Errorf("ssh = %v", v)
	}
}

func TestExamCheckExtraTimeHours(t *testing.T) {
	f := &fakeExam{rules: strings.Replace(rulesOK, `"time_factor":1`, `"time_factor":1.5`, 1), attemptsBd: att("preflight", ""), preBody: att("preflight", preflightAll)}
	e := examEnv(t, f)
	if err := e.run(t, "exam", "check", "support-l1"); err != nil || !strings.Contains(e.out.String(), "when you have 4 h 30 min free.") {
		t.Errorf("%v\n%s", err, e.out)
	}
}

func TestExamCheckUnmetRules(t *testing.T) {
	f := &fakeExam{rules: `{"title":"Support L1","can_start":false,"reasons":[{"code":"tickets_left","count":3},{"code":"retry_wait","retry_after":"2027-02-21T10:00:00Z"}]}`}
	e := examEnv(t, f)
	t.Setenv("TZ", "UTC")
	err := e.run(t, "exam", "check")
	if !errors.Is(err, ErrNotReady) || e.out.String() != "3 Support L1 tickets left to pass.\nYou can take it again from 21 February.\n" {
		t.Errorf("%v\n%s", err, e.out)
	}
	if f.preflight != nil || f.attempted != nil {
		t.Error("an attempt was created")
	}
}

func TestExamCheckServerRefusalAndFailedLine(t *testing.T) {
	f := &fakeExam{rules: rulesOK, attemptsCd: 403, attemptsBd: `{"error":"exam_not_eligible","reasons":[{"code":"passed"}]}`}
	e := examEnv(t, f)
	if err := e.run(t, "exam", "check"); !errors.Is(err, ErrNotReady) || e.out.String() != "You already passed Support L1.\n" {
		t.Errorf("%v\n%s", err, e.out)
	}
	f = &fakeExam{rules: rulesOK, attemptsBd: att("preflight", ""),
		preBody: att("preflight", `,"preflight":[{"id":"rules","status":"ok"},{"id":"hosted_lab","status":"failed"}]`)}
	e = examEnv(t, f)
	err := e.run(t, "exam", "check")
	if !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), "A hosted lab is running. Run dojo stop first.\nNot ready yet.") {
		t.Errorf("%v\n%s", err, e.out)
	}
}

func TestExamCheckErrors(t *testing.T) {
	e := examEnv(t, &fakeExam{rules: rulesOK})
	if err := e.run(t, "exam", "check", "nope"); err == nil || !strings.Contains(err.Error(), `no exam for "nope"`) {
		t.Errorf("%v", err)
	}
	if err := e.run(t, "exam", "check", "a", "b"); err == nil {
		t.Error("two roles accepted")
	}
	if err := e.run(t, "exam", "bogus"); err == nil {
		t.Error("unknown subcommand accepted")
	}
	e = examEnv(t, &fakeExam{})
	_ = os.Remove(filepath.Join(os.Getenv("DOJO_HOME"), "token"))
	if err := e.run(t, "exam", "check"); err == nil || !strings.Contains(err.Error(), "dojo login") {
		t.Errorf("logged out: %v", err)
	}
}

func TestExamCheckOpenStatesBlock(t *testing.T) {
	for _, state := range []string{"preparing", "running", "paused", "submitted", "grade_pending"} {
		f := &fakeExam{rules: strings.Replace(rulesOK, `"current":null`, `"current":{"state":"`+state+`"}`, 1)}
		e := examEnv(t, f)
		if err := e.run(t, "exam", "check"); err != nil || !strings.Contains(e.out.String(), "already have an exam open") || f.attempted != nil {
			t.Errorf("%s: %v %s", state, err, e.out)
		}
	}
}

func TestExamCheckEndedStatesDoNotBlock(t *testing.T) {
	for _, state := range []string{"appealed", "published", "voided", "lost"} {
		f := &fakeExam{rules: strings.Replace(rulesOK, `"current":null`, `"current":{"state":"`+state+`"}`, 1), attemptsBd: att("preflight", ""), preBody: att("preflight", preflightAll)}
		e := examEnv(t, f)
		if err := e.run(t, "exam", "check"); err != nil || strings.Contains(e.out.String(), "already have an exam open") || f.attempted == nil {
			t.Errorf("%s: %v %s", state, err, e.out)
		}
	}
}

func TestExamCheckEndedStateKeepsTheRulesReasons(t *testing.T) {
	f := &fakeExam{rules: `{"title":"Support L1","can_start":false,"reasons":[{"code":"retry_wait","retry_after":"2027-02-21T10:00:00Z"}],"current":{"state":"published"}}`}
	e := examEnv(t, f)
	t.Setenv("TZ", "UTC")
	if err := e.run(t, "exam", "check"); !errors.Is(err, ErrNotReady) || e.out.String() != "You can take it again from 21 February.\n" || f.attempted != nil {
		t.Errorf("%v\n%s", err, e.out)
	}
}

func machineJSON(user string) string {
	return `,"clock":{"deadline":"2027-02-14T12:41:00Z"},"machine":{"state":"running","ssh":{"host":"localhost","port":2222,"user":"` + user + `","host_key":"` + gwKey + `"}}`
}

func TestExamConnectWritesTheEntryAndRunsSSH(t *testing.T) {
	for _, c := range []struct{ state, want string }{
		{"running", "Exam machine (no internet, no AI, no hints). The clock is running: 2 h 41 min left.\n"},
		{"preparing", "Exam machine (no internet, no AI, no hints). Connecting starts the clock.\n"},
	} {
		f := &fakeExam{current: []string{att(c.state, machineJSON(gwUser))}}
		e := examEnv(t, f)
		exe, _ := os.Executable()
		old := hostedSSHBin
		hostedSSHBin = exe
		t.Cleanup(func() { hostedSSHBin = old })
		t.Setenv("DOJO_FAKE_SSH", "1")
		t.Setenv("DOJO_FAKE_SSH_OUT", "")
		if err := e.run(t, "exam"); err != nil || e.out.String() != c.want {
			t.Errorf("%s: %v\n%q", c.state, err, e.out)
		}
		cfg, err := os.ReadFile(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "dojo_config"))
		if err != nil || !strings.Contains(string(cfg), "Host exam\n") || !strings.Contains(string(cfg), "User "+gwUser) {
			t.Errorf("entry: %v %s", err, cfg)
		}
		kh, _ := os.ReadFile(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "dojo_known_hosts"))
		if !strings.Contains(string(kh), "[localhost]:2222 "+gwKey) {
			t.Errorf("known hosts %q", kh)
		}
	}
}

func TestExamConnectRefusals(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"none", `{"attempt":null}`, examNone},
		{"lost", att("lost", ""), examLost},
		{"paused", att("paused", ""), examPaused},
		{"preparing, no machine yet", att("preparing", `,"machine":{"state":"preparing"}`), examNotReady},
		{"submitted", att("submitted", ""), "Your exam is over. dojo status shows where it is."},
		{"voided", att("voided", ""), "This attempt was voided. You can start again: run dojo exam check."},
	} {
		e := examEnv(t, &fakeExam{current: []string{c.body}})
		if err := e.run(t, "exam"); !errors.Is(err, ErrNotReady) || e.out.String() != c.want+"\n" {
			t.Errorf("%s: %v %q", c.name, err, e.out)
		}
		if _, err := os.Stat(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "dojo_config")); err == nil {
			t.Errorf("%s: wrote an entry", c.name)
		}
	}
}

const partsJSON = `,"parts":[{"title":"A ticket from Javi","items":[{"kind":"machine"},{"kind":"rubric","body":"Hi Javi"}]},` +
	`{"title":"A vague brief","items":[{"kind":"rubric","body":"  "}]},{"title":"The machine only","items":[{"kind":"machine"}]}]`

func TestExamSubmit(t *testing.T) {
	f := &fakeExam{current: []string{att("running", partsJSON)}, submitBody: att("submitted", "")}
	e := examEnv(t, f)
	e.app.In = strings.NewReader("y\n")
	if err := e.run(t, "exam", "submit"); err != nil {
		t.Fatal(err)
	}
	want := "Parts with an answer: A ticket from Javi\nParts not started: A vague brief\n" +
		"Submit now? You cannot change anything after. [y/N] Submitted. Checking your work. dojo status shows where it is.\n"
	if e.out.String() != want || f.submitted != 1 {
		t.Errorf("%q submitted=%d", e.out, f.submitted)
	}
	e.app.In = strings.NewReader("\n")
	if err := e.run(t, "exam", "submit"); !errors.Is(err, ErrNotReady) || f.submitted != 1 || !strings.Contains(e.out.String(), "Not submitted.") {
		t.Errorf("declined: %v %q %d", err, e.out, f.submitted)
	}
	e.app.In = nil
	if err := e.run(t, "exam", "submit", "--yes"); err != nil || f.submitted != 2 {
		t.Errorf("--yes: %v %d", err, f.submitted)
	}
}

func TestExamSubmitRefusals(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"none", `{"attempt":null}`, examNone},
		{"lost", att("lost", ""), examLost},
		{"paused", att("paused", ""), "Your exam is paused. Resume it on the exam page before you submit."},
		{"grade pending", att("grade_pending", ""), "Nothing to submit: your exam is grade pending."},
	} {
		f := &fakeExam{current: []string{c.body}}
		e := examEnv(t, f)
		if err := e.run(t, "exam", "submit", "--yes"); !errors.Is(err, ErrNotReady) || e.out.String() != c.want+"\n" || f.submitted != 0 {
			t.Errorf("%s: %v %q", c.name, err, e.out)
		}
	}
	for code, want := range map[string]string{"exam_machine_lost": examLost, "exam_not_running": "Your exam is not running, so there is nothing to submit."} {
		e := examEnv(t, &fakeExam{current: []string{att("running", "")}, submitCode: 409, submitBody: `{"error":"` + code + `"}`})
		if err := e.run(t, "exam", "submit", "--yes"); !errors.Is(err, ErrNotReady) || e.out.String() != want+"\n" {
			t.Errorf("%s: %v %q", code, err, e.out)
		}
	}
}

func TestStatusShowsTheExamLine(t *testing.T) {
	t.Setenv("TZ", "UTC")
	for _, c := range []struct{ body, want string }{
		{att("running", `,"clock":{"deadline":"2027-02-14T12:41:00Z"}`), "Exam: Support L1, running, 2 h 41 min left."},
		{att("paused", `,"clock":{"pause_ends_at":"2027-02-14T10:57:00Z"}`), "Exam: Support L1, paused, resumes by 10:57."},
		{att("grade_pending", ""), "Exam: Support L1, submitted. Checking your pass."},
		{att("submitted", ""), "Exam: Support L1, submitted. Checking your work."},
		{att("lost", ""), "Exam: Support L1, machine lost, does not count."},
		{att("published", `,"result":{"result":"not_yet"}`), "Exam: Support L1, result: not yet. See the details on the exam page."},
		{att("appealed", `,"result":{"result":"not_yet"},"appeal":{"state":"open"}`), "Exam: Support L1, result: not yet. See the details on the exam page. Appeal open."},
		{att("published", `,"result":{"result":"not_yet"},"appeal":{"state":"upheld"}`), "Exam: Support L1, result: not yet. See the details on the exam page."},
	} {
		e := examEnv(t, &fakeExam{current: []string{c.body}})
		if err := e.run(t, "status"); err != nil || !strings.Contains(e.out.String(), c.want+"\n") {
			t.Errorf("%s\n%q", c.want, e.out)
		}
	}
	e := examEnv(t, &fakeExam{current: []string{`{"attempt":null}`}})
	if err := e.run(t, "status"); err != nil || strings.Contains(e.out.String(), "Exam:") {
		t.Errorf("no exam: %q", e.out)
	}
}

func TestMCPRefusesWhileAnExamIsOpen(t *testing.T) {
	e := examEnv(t, &fakeExam{examOpen: true})
	var errOut strings.Builder
	e.app.Err = &errOut
	e.app.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n")
	if err := e.run(t, "mcp"); !errors.Is(err, ErrNotReady) || e.out.Len() != 0 || strings.TrimSpace(errOut.String()) != mcpOffText {
		t.Errorf("%v out=%q err=%q", err, e.out, errOut.String())
	}
	e = examEnv(t, &fakeExam{})
	e.app.In = strings.NewReader("")
	if err := e.run(t, "mcp"); err != nil {
		t.Errorf("no exam: %v", err)
	}
	_ = context.Background
}
