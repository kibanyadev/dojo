package cli

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/kibanyadev/dojo/internal/state"
)

const esc = "\x1b]0;pwned\x07\x1b[2J\u202e"

func noControl(t *testing.T, what, s string) {
	t.Helper()
	for _, r := range s {
		if r < 0x20 && r != '\n' || r == 0x7f || r >= 0x80 && r < 0xa0 || r == 0x202e {
			t.Errorf("%s keeps control %U: %q", what, r, s)
			return
		}
	}
}

func TestSafeTextKeepsNewlinesOnly(t *testing.T) {
	if got := safeText("a\x1b[2Jb\nc\td\u009b\u202e"); got != "a[2Jb\ncd" {
		t.Fatalf("got %q", got)
	}
}

func TestAPIStringsAreCleanedBeforePrinting(t *testing.T) {
	var out bytes.Buffer
	when := time.Unix(0, 0)
	a := &App{Out: &out}
	a.printReasons("T", []examReason{
		{Code: "x" + esc},
		{Code: "open_attempt", Role: "r" + esc},
		{Code: "retry_wait", RetryAfter: &when},
	})
	noControl(t, "printReasons", out.String())

	at := &examView{RoleTitle: "t" + esc, State: "s" + esc}
	noControl(t, "examStatusLine", examStatusLine(at))
	noControl(t, "examLine id", examLine("i"+esc, "ok", ""))
	noControl(t, "examLine version", examLine("cli_version", "ok", "v"+esc))
	noControl(t, "codeSuffix", codeSuffix(&apiReply{code: "c" + esc}))
	noControl(t, "exit error", SafeError(errString("bad "+esc)))
	if !strings.Contains(SafeError(errString("a\nb")), "a\nb") {
		t.Error("newline in an error was dropped")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// hostileJSON is a JSON string body holding terminal escapes, a bell and a bidi override.
const hostileJSON = `ev\u001b]0;pwned\u0007\u001b[2J\u202eil`

const hostileYAML = `"ev\e]0;pwned\a\e[2J\u202eil"`

func hostileCatalog() fstest.MapFS {
	return fstest.MapFS{
		"white/a/ticket.yaml": {Data: []byte("id: white/a\ntitle: " + hostileYAML + "\nrole: white\norder: 1\nest_minutes: 5\n" +
			"brief: \"line one \\e[2J\\nline two\"\nhints: [\"h\\e[2Jint\\none more\"]\n")},
		"white/a/setup.sh": {Data: []byte("SETUP")},
		"white/a/check.sh": {Data: []byte("CHECK")},
	}
}

func TestLoginCleansTheUsernameFromTheAPI(t *testing.T) {
	s := newStack(t)
	s.polls = []map[string]any{granted()}
	s.meBody = `{"username":"` + hostileJSON + `","github_login":"x"}`
	e, _ := loginEnv(t, s)
	if err := e.run(t, "login"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "Logged in as", e.out.String())
	if !strings.Contains(e.out.String(), "Logged in as ev]0;pwned[2Jil") {
		t.Errorf("name not shown cleaned: %q", e.out)
	}
	s.meBody = `{"username":"","github_login":"` + hostileJSON + `"}`
	if err := e.run(t, "login"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "Already logged in as", e.out.String())
	if !strings.Contains(e.out.String(), "Already logged in as ev]0;pwned[2Jil.") {
		t.Errorf("github_login not shown cleaned: %q", e.out)
	}
}

func TestTicketBundleTextIsCleanedBeforePrinting(t *testing.T) {
	e := newEnv(t)
	e.app.Catalog = hostileCatalog()
	if err := e.run(t, "start", "white/a"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "brief", e.out.String())
	if !strings.Contains(e.out.String(), "line one [2J\nline two") {
		t.Errorf("brief should keep its newline: %q", e.out)
	}
	if err := e.run(t, "hint"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "hint", e.out.String())
	if !strings.Contains(e.out.String(), "Hint 1/1: h[2Jint\none more") {
		t.Errorf("hint: %q", e.out)
	}
	if err := e.run(t, "check"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "Ticket passed", e.out.String())
	if !strings.Contains(e.out.String(), "Ticket passed: ev]0;pwned[2Jil.") {
		t.Errorf("pass title: %q", e.out)
	}
}

func TestDoctorCleansTextFromTheAPI(t *testing.T) {
	e, api, _ := githubEnv(t, 200, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	api.meBody = `{"id":"x","username":"ada","github_login":"` + hostileJSON + `","github_id":1001}`
	if err := state.SaveToken("tok"); err != nil {
		t.Fatal(err)
	}
	_ = e.run(t, "doctor")
	noControl(t, "doctor", e.out.String())
	if !strings.Contains(e.out.String(), "ev]0;pwned[2Jil") {
		t.Errorf("the login never reached the report, so the test proves nothing:\n%s", e.out)
	}
}

func TestExamSubmitCleansTitlesAndState(t *testing.T) {
	parts := `,"parts":[{"title":"` + hostileJSON + `","items":[{"kind":"machine"},{"kind":"rubric","body":"x"}]},` +
		`{"title":"o\u001b[2Jpen","items":[{"kind":"rubric","body":" "}]},{"title":"m","items":[{"kind":"machine"}]}]`
	f := &fakeExam{current: []string{att("running", parts)}, submitBody: att("submitted", "")}
	e := examEnv(t, f)
	e.app.In = strings.NewReader("y\n")
	if err := e.run(t, "exam", "submit"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "exam submit", e.out.String())
	if !strings.Contains(e.out.String(), "Parts with an answer: ev]0;pwned[2Jil") {
		t.Errorf("titles: %q", e.out)
	}
	f2 := &fakeExam{current: []string{att("odd\\u001b[2Jstate", "")}}
	e2 := examEnv(t, f2)
	if err := e2.run(t, "exam", "submit", "--yes"); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
	noControl(t, "exam submit state", e2.out.String())
	if !strings.Contains(e2.out.String(), "your exam is odd[2Jstate.") {
		t.Errorf("state: %q", e2.out)
	}
}

func TestHostedStatusAndLabOpenAreCleaned(t *testing.T) {
	f := &fakeHosted{open: true, labs: []string{`{"lab":{"id":"L1","item_id":"white/a","state":"re\u001b[2Jady"}}`}}
	e := hostedEnv(t, f)
	if err := (&state.State{HostedLab: &state.HostedLab{ID: "L1", ItemID: "white/a\x1b[2J\u202e"}}).Save(); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "status"); err != nil {
		t.Fatal(err)
	}
	noControl(t, "hostedStatus", e.out.String())
	if !strings.Contains(e.out.String(), "Hosted lab: re[2Jady (white/a[2J)") {
		t.Errorf("status: %q", e.out)
	}

	g := &fakeHosted{open: true, postCode: 409, postBody: `{"error":"lab_open","item_id":"` + hostileJSON + `"}`}
	e2 := hostedEnv(t, g)
	err := e2.run(t, "start", "--hosted", "white/a")
	if err == nil {
		t.Fatal("want lab_open error")
	}
	noControl(t, "lab_open", err.Error()+e2.out.String())
	if !strings.Contains(err.Error(), "ev]0;pwned[2Jil is still running") {
		t.Errorf("lab_open: %v", err)
	}
}
