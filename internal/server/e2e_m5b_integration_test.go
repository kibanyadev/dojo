//go:build integration

package server_test

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	dojo "github.com/kibanyadev/dojo"
	"github.com/kibanyadev/dojo/internal/admin"
	labpkg "github.com/kibanyadev/dojo/internal/lab"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/state"
)

var e2eCSRF = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

// e2eOperator is an operator's browser on A3: it signs in through the fake GitHub as the seeded operator and changes
// flags through the real form, with its CSRF token and reason.
type e2eOperator struct {
	t *testing.T
	c *http.Client
}

func (o *e2eOperator) do(method, target, host string, form url.Values) (*http.Response, string) {
	o.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		o.t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := o.c.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func newE2EOperator(t *testing.T) *e2eOperator {
	t.Helper()
	reset := "DELETE FROM admin_audit WHERE operator_id IN (SELECT id FROM operators WHERE github_id = 1001); " +
		"DELETE FROM admin_sessions WHERE operator_id IN (SELECT id FROM operators WHERE github_id = 1001); " +
		"DELETE FROM operators WHERE github_id = 1001"
	asOwner(t, reset)
	t.Cleanup(func() { asOwner(t, reset) })
	asOwner(t, "INSERT INTO operators (github_id, github_login) VALUES (1001, 'ada')")
	jar, _ := cookiejar.New(nil)
	o := &e2eOperator{t: t, c: &http.Client{Timeout: 15 * time.Second, Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	adminBase := os.Getenv("DOJO_ADMIN_URL")
	start, _ := o.do(http.MethodPost, adminBase+"/auth/github/start", admin.Host, nil)
	authorize, err := url.Parse(start.Header.Get("Location"))
	if start.StatusCode != http.StatusSeeOther || err != nil {
		t.Fatalf("A3 sign-in start: %d %q", start.StatusCode, start.Header.Get("Location"))
	}
	q := authorize.Query()
	q.Set("login", "ada")
	back, _ := o.do(http.MethodGet, fakeURL(t)+authorize.Path+"?"+q.Encode(), "", nil)
	cb, err := url.Parse(back.Header.Get("Location"))
	if err != nil || cb.Path != "/auth/github/callback" {
		t.Fatalf("A3 authorize: %d %q", back.StatusCode, back.Header.Get("Location"))
	}
	if resp, _ := o.do(http.MethodGet, adminBase+cb.Path+"?"+cb.RawQuery, admin.Host, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("A3 callback: %d", resp.StatusCode)
	}
	return o
}

// setFlag changes one flag through the A3 form; from is the value the form was drawn from.
func (o *e2eOperator) setFlag(key, from, to, reason string) {
	o.t.Helper()
	_, page := o.do(http.MethodGet, os.Getenv("DOJO_ADMIN_URL")+"/", admin.Host, nil)
	m := e2eCSRF.FindStringSubmatch(page)
	if m == nil {
		o.t.Fatalf("no csrf_token on the A3 landing page: %s", page)
	}
	form := url.Values{"csrf_token": {m[1]}, "expected": {from}, "value": {to}, "reason": {reason}}
	if to == "true" || to == "false" {
		form["value"] = []string{"false", to} // a checkbox form sends its hidden false first
	}
	if resp, body := o.do(http.MethodPost, os.Getenv("DOJO_ADMIN_URL")+"/flags/"+key, admin.Host, form); resp.StatusCode != http.StatusSeeOther {
		o.t.Fatalf("A3 flag %s %s -> %s: %d %s", key, from, to, resp.StatusCode, body)
	}
}

// e2eTerminal opens the browser terminal through the edge with the learner's session cookie and the page's Origin.
func e2eTerminal(t *testing.T, login string) *websocket.Conn {
	t.Helper()
	sc := (&browser{}).sessionCookie(newBrowser(t).signIn(login, "", "", false))
	if sc == nil {
		t.Fatal("no session cookie for the terminal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(edgeURL(t), "http")+"/v1/labs/current/terminal?cols=100&rows=30", &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {server.SessionCookie + "=" + sc.Value}, "Origin": {"http://localhost:8080"}}})
	if err != nil {
		t.Fatalf("terminal dial: %v", err)
	}
	c.SetReadLimit(1 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

// M5b end to end on the real stack (design 3.12, test plan "End to end"; build order row 22): an operator opens hosted
// labs in A3, a learner starts a lab with the CLI, reaches it through the gateway, checks it, and reads the browser
// terminal; the activity poll opens the session; an idle stop and a quota stop end labs; E4 arrives. Each stage builds on
// the one before.
func TestE2EM5bHostedLabsWithGatewayTerminalAndHours(t *testing.T) {
	// Registered first so it runs last, after every other cleanup: nothing of this test may outlive it.
	t.Cleanup(func() {
		for _, c := range scopeObjects(t, "container") {
			t.Errorf("container left behind: %s", c)
			_ = exec.Command("docker", "rm", "-f", c).Run()
		}
		for _, kind := range []string{"network", "volume"} {
			for _, n := range scopeObjects(t, kind) {
				t.Errorf("%s left behind: %s", kind, n)
				if id, ok := strings.CutPrefix(strings.TrimSuffix(n, "-state"), "dojo-m-"); ok {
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

	read := func(name string) []byte {
		b, err := dojoKata(name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Hello, lab\nrole: support-l1\norder: 1\nest_minutes: 10\ntags: [files]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: read("setup.sh")},
		"support-l1/c/check.sh":    {Data: read("check.sh")},
	}
	solution, err := os.ReadFile("../../katas/example/motd-01/solution.sh")
	if err != nil {
		t.Fatal(err)
	}
	app, ctx, out, _ := hostedCLIEnv(t, tree)
	tok, err := state.LoadToken()
	if err != nil {
		t.Fatal(err)
	}
	ada := labUser{newCLIClient(t), tok}
	l := quotaLearner(t, ada)
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '10'::jsonb WHERE key = 'free_hosted_h'") })
	clearInbox(t)
	const addr = "ada@example.test" // the address the learner signed up with; E4 copies it when it is queued

	var lab, runner string
	var be labpkg.Backend

	stage("A3 opens hosted labs", func(t *testing.T) {
		flag(t, "hosted_labs_open", "false")
		if code, m := ada.start("support-l1/c", ""); code != 403 || m["error"] != "hosted_closed" {
			t.Fatalf("start with labs closed: %d %v", code, m)
		}
		newE2EOperator(t).setFlag("hosted_labs_open", "false", "true", "e2e: open hosted labs")
		if got := asOwner(t, "SELECT value::text FROM system_flags WHERE key = 'hosted_labs_open'"); got != "true" {
			t.Fatalf("flag after A3: %s", got)
		}
		if got := asOwner(t, "SELECT count(*) FROM admin_audit WHERE action = 'flag.set' AND target_id = 'hosted_labs_open'"); got != "1" {
			t.Fatalf("audit rows: %s", got)
		}
	})

	startLab := func(t *testing.T) {
		t.Helper()
		seen := len(out.String())
		if err := app.Run(ctx, []string{"start", "--hosted", "support-l1/c"}); err != nil {
			t.Fatalf("dojo start: %v\n%s", err, out.String()[seen:])
		}
		lab = strings.TrimSpace(asOwner(t, "SELECT id FROM machines WHERE state = 'ready' AND learner_id = '"+l+"'"))
		if lab == "" {
			t.Fatalf("no ready lab after dojo start:\n%s", out.String()[seen:])
		}
		runner = runnerOf(t, lab)
		if !hasContainer(t, runner) {
			t.Fatalf("lab %s has no container dojo-m-%s", lab, runner)
		}
		if be, err = app.HostedBackend(ctx); err != nil {
			t.Fatal(err)
		}
	}

	stage("start and ssh through the gateway", func(t *testing.T) {
		startLab(t)
		if !strings.Contains(out.String(), "Connect with dojo ssh or ssh dojo.") {
			t.Fatalf("ready copy missing:\n%s", out.String())
		}
		if res, code, err := be.Run(ctx, []byte("echo via-gateway; id -u\n")); err != nil || code != 0 || string(res) != "via-gateway\n0\n" {
			t.Fatalf("ssh: code %d err %v out %q", code, err, res)
		}
	})

	stage("dojo check fails then passes", func(t *testing.T) {
		seen := len(out.String())
		if err := app.Run(ctx, []string{"check"}); err == nil || !strings.Contains(out.String()[seen:], "Not fixed yet.") {
			t.Fatalf("broken machine: %v\n%s", err, out.String()[seen:])
		}
		if res, code, err := be.Run(ctx, solution); err != nil || code != 0 {
			t.Fatalf("solution: code %d err %v\n%s", code, err, res)
		}
		seen = len(out.String())
		if err := app.Run(ctx, []string{"check"}); err != nil || !strings.Contains(out.String()[seen:], "Ticket passed: Hello, lab.") {
			t.Fatalf("fixed machine: %v\n%s", err, out.String()[seen:])
		}
	})

	stage("browser terminal and the first session", func(t *testing.T) {
		c := e2eTerminal(t, "ada")
		rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := c.Write(rctx, websocket.MessageBinary, []byte("echo o''k\n")); err != nil {
			t.Fatal(err)
		}
		// The typed line echoes as o''k; only the shell's answer holds ok on a line of its own.
		var got strings.Builder
		for !strings.Contains(got.String(), "ok\r\n") {
			mt, data, err := c.Read(rctx)
			if err != nil {
				t.Fatalf("read after %q: %v", got.String(), err)
			}
			if mt == websocket.MessageBinary {
				got.Write(data)
			}
		}
		// The compose API's poll (every 30 s) sees the connections: one open session and a running lab.
		eventually(t, 90*time.Second, "the poll to open the session", func() bool { return labRow(t, lab) == "running|" })
		if n := asOwner(t, "SELECT count(*) FROM hosted_sessions WHERE machine_id = '"+lab+"' AND ended_at IS NULL"); n != "1" {
			t.Fatalf("open sessions: %s", n)
		}
		if got := asOwner(t, "SELECT quota_ends_at IS NOT NULL AND last_activity_at IS NOT NULL FROM machines WHERE id = '"+lab+"'"); got != "t" {
			t.Fatalf("running lab columns: %s", got)
		}
		c.CloseNow()
	})

	stage("idle stop", func(t *testing.T) {
		// The poll in this process reports no connections, so the aged time is not moved forward again; the compose API's
		// own poll may touch it between the two statements, so the pair repeats until the stop lands.
		p := activityPoller(t, &sessionsRunner{})
		eventually(t, 60*time.Second, "the idle stop", func() bool {
			asOwner(t, "UPDATE machines SET last_activity_at = now() - interval '16 minutes' WHERE id = '"+lab+"' AND state = 'running'")
			if _, err := p.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			return strings.HasPrefix(machineRow(t, lab), "stopping/idle") || strings.HasPrefix(machineRow(t, lab), "destroyed/idle")
		})
		waitDestroyed(t, lab, "idle", runner)
		if got := asOwner(t, "SELECT count(*) FROM hosted_sessions WHERE machine_id = '"+lab+"' AND ended_at IS NOT NULL AND seconds >= 0"); got != "1" {
			t.Fatalf("closed sessions: %s", got)
		}
	})

	stage("quota stop", func(t *testing.T) {
		// One hour a month, 57 minutes used: the next session has 3 minutes.
		newE2EOperator(t).setFlag("free_hosted_h", "10", "1", "e2e: cut free hours")
		usedSeconds(t, l, 3420)
		clearInbox(t)
		if q := meQuota(t, ada); q["allowance_s"] != float64(3600) || q["state"] != "low" || q["left_s"] != float64(180) {
			t.Fatalf("quota before: %v", q)
		}
		startLab(t)
		if _, code, err := be.Run(ctx, []byte("true\n")); err != nil || code != 0 {
			t.Fatalf("ssh: code %d err %v", code, err)
		}
		eventually(t, 90*time.Second, "the session to open", func() bool { return labRow(t, lab) == "running|" })
		if got := asOwner(t, "SELECT extract(epoch FROM m.quota_ends_at - s.started_at)::int BETWEEN 170 AND 181 FROM machines m JOIN hosted_sessions s ON s.machine_id = m.id WHERE m.id = '"+lab+"'"); got != "t" {
			t.Fatalf("quota_ends_at is not about 3 minutes after the session opened: %s", got)
		}
		eventually(t, 120*time.Second, "E4 at 80 percent", func() bool { return len(inboxOf(t, addr)) == 1 })
		if s := inboxOf(t, addr)[0].Subject; !strings.Contains(s, "Most of your hosted hours") {
			t.Fatalf("first E4: %q", s)
		}

		eventually(t, 240*time.Second, "the quota stop", func() bool { return strings.Contains(machineRow(t, lab), "/quota/") })
		waitDestroyed(t, lab, "quota", runner)
		if q := meQuota(t, ada); q["state"] != "out" || q["left_s"] != float64(0) {
			t.Fatalf("quota after: %v", q)
		}
		if code, m := ada.start("support-l1/c", ""); code != 403 || m["error"] != "hours_used" {
			t.Fatalf("start with no hours: %d %v", code, m)
		}
		seen := len(out.String())
		if err := app.Run(ctx, []string{"status", "--quota"}); err != nil || !strings.Contains(out.String()[seen:], "all 1 h used") {
			t.Fatalf("status --quota: %v\n%s", err, out.String()[seen:])
		}
		eventually(t, 60*time.Second, "E4 at 100 percent", func() bool { return len(inboxOf(t, addr)) == 2 })
		subjects := inboxOf(t, addr)[0].Subject + "|" + inboxOf(t, addr)[1].Subject
		if !strings.Contains(subjects, "Most of your hosted hours") || !strings.Contains(subjects, "are used up") {
			t.Fatalf("E4 mails: %s", subjects)
		}
		if got := outboxRefs(t, l); got != "100,80" {
			t.Fatalf("E4 refs: %q", got)
		}
	})
}

// dojoKata reads a file of the example kata the checks are built from.
func dojoKata(name string) ([]byte, error) {
	return fs.ReadFile(dojo.Katas(), "example/motd-01/"+name)
}
