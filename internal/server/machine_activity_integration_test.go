//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// sessionsRunner reports what a test says the runner saw; err makes the call fail.
type sessionsRunner struct {
	server.Runner
	out []runnerapi.Session
	err error
}

func (s *sessionsRunner) Sessions(context.Context) ([]runnerapi.Session, error) { return s.out, s.err }

// activityPoller runs the poll in the test process under its own application name: the quiet triggers only stop the
// compose API's (dojo-api), so this one can move the rows a test seeds.
func activityPoller(t *testing.T, rn server.Runner) *server.ActivityPoller {
	t.Helper()
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr12-activity")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return &server.ActivityPoller{Store: store, Runner: rn}
}

func ts(secs int) time.Time { return time.Now().Add(time.Duration(secs) * time.Second) }

// pollRan polls until a pass runs: the compose API polls under the same lock (4, 2), and a pass that finds it held
// returns Skipped and writes nothing. The wait is bounded.
func pollRan(t *testing.T, p *server.ActivityPoller) (server.ActivityResult, error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err := p.Poll(context.Background())
		if err != nil || !res.Skipped {
			return res, err
		}
		if time.Now().After(deadline) {
			t.Fatal("the activity lock stayed held for 10s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readyLab seeds a ready lab of l whose ready_at is ago seconds in the past and returns its id and runner id.
func readyLab(t *testing.T, l string, ago int) (id, rid string) {
	t.Helper()
	rid = uuid.NewString()
	id = strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state, runner_id, instance_id, ready_at, expires_at",
		fmt.Sprintf("'lab', 'support-l1/c', 'ready', '%s', 'i-act', now() - interval '%d seconds', now() + interval '1 hour'", rid, ago))+" RETURNING id"))[0]
	return id, rid
}

func labRow(t *testing.T, id string) string {
	t.Helper()
	return asOwner(t, "SELECT state || '|' || coalesce(end_reason, '') FROM machines WHERE id = '"+id+"'")
}

// The poll opens the session of a ready lab at the first connection, moves it to running with the activity time and
// quota_ends_at (the quota read before the insert), then only moves the activity time forward (R30, R32, R34).
func TestActivityPollOpensTheSessionAndTracksActivity(t *testing.T) {
	skipNearMonthStart(t)
	l := hostedLearner(t)
	usedSeconds(t, l, 10800)
	id, rid := readyLab(t, l, 300)
	first, last := ts(-120), ts(-60)
	rn := &sessionsRunner{out: []runnerapi.Session{{ID: rid, Sessions: 1, FirstSessionAt: first, LastActivityAt: last}}}
	p := activityPoller(t, rn)
	if res, err := pollRan(t, p); err != nil || res.Opened != 1 {
		t.Fatalf("poll: %+v %v", res, err)
	}
	if got := labRow(t, id); got != "running|" {
		t.Fatalf("machine: %q", got)
	}
	q := fmt.Sprintf("SELECT abs(extract(epoch FROM started_at - '%s'::timestamptz)) < 1 AND ended_at IS NULL FROM hosted_sessions WHERE machine_id = '%s'", first.UTC().Format(time.RFC3339Nano), id)
	if got := asOwner(t, q); got != "t" {
		t.Fatalf("session started_at is not the first connection: %q", got)
	}
	// 36000 s of allowance minus 10800 used; the new row's own time is not counted twice.
	if got := asOwner(t, "SELECT extract(epoch FROM m.quota_ends_at - s.started_at)::int FROM machines m JOIN hosted_sessions s ON s.machine_id = m.id WHERE m.id = '"+id+"'"); got != "25200" {
		t.Fatalf("quota window: %q s, want 25200", got)
	}
	if got := asOwner(t, fmt.Sprintf("SELECT abs(extract(epoch FROM last_activity_at - '%s'::timestamptz)) < 1 FROM machines WHERE id = '%s'", last.UTC().Format(time.RFC3339Nano), id)); got != "t" {
		t.Fatalf("last_activity_at: %q", got)
	}

	// A later report moves the activity time on; an older one never moves it back; neither opens a second session.
	newer := ts(-10)
	rn.out[0].LastActivityAt = newer
	if _, err := pollRan(t, p); err != nil {
		t.Fatal(err)
	}
	rn.out[0].LastActivityAt = last
	if _, err := pollRan(t, p); err != nil {
		t.Fatal(err)
	}
	if got := asOwner(t, fmt.Sprintf("SELECT abs(extract(epoch FROM last_activity_at - '%s'::timestamptz)) < 1 FROM machines WHERE id = '%s'", newer.UTC().Format(time.RFC3339Nano), id)); got != "t" {
		t.Fatalf("last_activity_at after a newer and an older report: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM hosted_sessions WHERE machine_id = '"+id+"'"); got != "1" {
		t.Fatalf("sessions: %q", got)
	}
	// A report for an id no row holds changes nothing.
	rn.out = []runnerapi.Session{{ID: uuid.NewString(), Sessions: 1, FirstSessionAt: first, LastActivityAt: last}}
	if res, err := pollRan(t, p); err != nil || res.Opened != 0 {
		t.Fatalf("unknown id: %+v %v", res, err)
	}
}

// A runner clock ahead of the database never puts a session or an activity time in the future, and a first
// connection before ready_at counts from ready_at.
func TestActivityPollGuardsAgainstRunnerClockSkew(t *testing.T) {
	l := hostedLearner(t)
	_, ahead := readyLab(t, l, 300)
	rn := &sessionsRunner{out: []runnerapi.Session{{ID: ahead, Sessions: 1, FirstSessionAt: ts(3600), LastActivityAt: ts(7200)}}}
	if _, err := pollRan(t, activityPoller(t, rn)); err != nil {
		t.Fatal(err)
	}
	if got := asOwner(t, "SELECT s.started_at <= clock_timestamp() AND m.last_activity_at <= clock_timestamp() AND s.started_at >= m.ready_at FROM hosted_sessions s JOIN machines m ON m.id = s.machine_id"); got != "t" {
		t.Fatalf("a runner clock ahead leaked into the rows: %q", got)
	}
	asOwner(t, "DELETE FROM machines")
	_, behind := readyLab(t, l, 300)
	rn.out = []runnerapi.Session{{ID: behind, Sessions: 1, FirstSessionAt: ts(-86400), LastActivityAt: ts(-86400)}}
	if _, err := pollRan(t, activityPoller(t, rn)); err != nil {
		t.Fatal(err)
	}
	if got := asOwner(t, "SELECT s.started_at >= m.ready_at AND m.last_activity_at >= s.started_at AND m.state = 'running' FROM hosted_sessions s JOIN machines m ON m.id = s.machine_id"); got != "t" {
		t.Fatalf("a first connection before ready_at started before it, or went idle at once: %q", got)
	}
}

// R31: 15 minutes idle stop a ready lab (counted from ready_at when nobody connected) and a running one (from its last
// activity); a fresher row stays, and the stop closes the session through the 3.11 stop path.
func TestActivityPollStopsIdleLabs(t *testing.T) {
	l := hostedLearner(t)
	p := activityPoller(t, &sessionsRunner{})
	// Same learner: the one-active-lab rule does not apply to hand rows of different states, so seed them one by one.
	_, _ = readyLab(t, l, 14*60) // not idle yet
	if _, err := pollRan(t, p); err != nil {
		t.Fatal(err)
	}
	if got := asOwner(t, "SELECT state FROM machines"); got != "ready" {
		t.Fatalf("a ready lab idle for 14 minutes went %q", got)
	}
	asOwner(t, "UPDATE machines SET ready_at = now() - interval '15 minutes 5 seconds'")
	res, err := pollRan(t, p)
	if err != nil || res.Idle != 1 {
		t.Fatalf("poll: %+v %v", res, err)
	}
	if got := asOwner(t, "SELECT state || '|' || end_reason FROM machines"); got != "stopping|idle" {
		t.Fatalf("never connected: %q", got)
	}

	asOwner(t, "DELETE FROM machines")
	id, _ := readyLab(t, l, 3600)
	session(t, l, "'"+id+"'", "now() - interval '40 minutes'", "")
	asOwner(t, "UPDATE machines SET state = 'running', last_activity_at = now() - interval '14 minutes', quota_ends_at = now() + interval '1 hour' WHERE id = '"+id+"'")
	if _, err := pollRan(t, p); err != nil {
		t.Fatal(err)
	}
	if got := labRow(t, id); got != "running|" {
		t.Fatalf("a running lab active 14 minutes ago went %q", got)
	}
	asOwner(t, "UPDATE machines SET last_activity_at = now() - interval '16 minutes' WHERE id = '"+id+"'")
	if _, err := pollRan(t, p); err != nil {
		t.Fatal(err)
	}
	if got := labRow(t, id); got != "stopping|idle" {
		t.Fatalf("running idle for 16 minutes: %q", got)
	}
	if got := asOwner(t, "SELECT (ended_at IS NOT NULL) AND seconds > 0 FROM hosted_sessions WHERE machine_id = '"+id+"'"); got != "t" {
		t.Fatalf("the close trigger did not close the session: %q", got)
	}
}

// A runner report keeps a lab from going idle, and a poll that failed decides nothing: an idle row survives it.
func TestActivityPollNeverStopsAfterAFailedPoll(t *testing.T) {
	l := hostedLearner(t)
	id, rid := readyLab(t, l, 3600)
	rn := &sessionsRunner{err: runnerapi.ErrUnavailable}
	p := activityPoller(t, rn)
	if _, err := pollRan(t, p); err == nil {
		t.Fatal("the failed poll reported success")
	}
	if got := labRow(t, id); got != "ready|" {
		t.Fatalf("an unreachable runner stopped a lab: %q", got)
	}
	// The same row, with the runner back and a fresh connection: it opens and is not idle.
	rn.err, rn.out = nil, []runnerapi.Session{{ID: rid, Sessions: 1, FirstSessionAt: ts(-30), LastActivityAt: ts(-5)}}
	if _, err := pollRan(t, p); err != nil {
		t.Fatal(err)
	}
	if got := labRow(t, id); got != "running|" {
		t.Fatalf("after a good poll: %q", got)
	}
}

// R36: the poll queues E4 for every learner with an open session, only the highest threshold reached.
func TestActivityPollQueuesHoursMail(t *testing.T) {
	skipNearMonthStart(t)
	l := hostedLearner(t)
	id, _ := readyLab(t, l, 300)
	session(t, l, "'"+id+"'", "now() - interval '1 minute'", "")
	asOwner(t, "UPDATE machines SET state = 'running', last_activity_at = now(), quota_ends_at = now() + interval '1 hour' WHERE id = '"+id+"'")
	p := activityPoller(t, &sessionsRunner{})
	for _, c := range []struct {
		used int
		want string
	}{{7200, ""}, {28800, "80"}, {35950, "100,80"}} {
		asOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+l+"' AND ended_at IS NOT NULL")
		for i, left := 0, c.used; left > 0; i++ {
			n := min(left, 14000)
			session(t, l, "NULL", fmt.Sprintf("date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + interval '%d hours'", i*4),
				fmt.Sprintf("date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + interval '%d hours' + interval '%d seconds'", i*4, n))
			left -= n
		}
		if _, err := pollRan(t, p); err != nil {
			t.Fatal(err)
		}
		if got := outboxRefs(t, l); got != c.want {
			t.Fatalf("used %d s: E4 %q, want %q", c.used, got, c.want)
		}
	}
}

// One task polls at a time: while another holds (4, 2) the pass does nothing.
func TestActivityPollSkipsUnderTheLock(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(4, 2)"); err != nil {
		t.Fatal(err)
	}
	res, err := activityPoller(t, &sessionsRunner{err: runnerapi.ErrUnavailable}).Poll(ctx)
	if err != nil || !res.Skipped {
		t.Fatalf("poll under the lock: %+v %v", res, err)
	}
}

// A pass that finds the lock held is retried until it runs, so a test never reads the rows of a pass that did nothing.
func TestActivityPollRanWaitsForTheLock(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(4, 2)"); err != nil {
		t.Fatal(err)
	}
	l := hostedLearner(t)
	_, rid := readyLab(t, l, 300)
	rn := &sessionsRunner{out: []runnerapi.Session{{ID: rid, Sessions: 1, FirstSessionAt: ts(-60), LastActivityAt: ts(-30)}}}
	released := make(chan struct{})
	time.AfterFunc(500*time.Millisecond, func() { _ = tx.Rollback(ctx); close(released) })
	res, err := pollRan(t, activityPoller(t, rn))
	<-released // one goroutine at a time on conn
	if err != nil || res.Skipped || res.Opened != 1 {
		t.Fatalf("poll: %+v %v", res, err)
	}
}

// Sessions is GET /v1/sessions on the real runner, through the throwaway-container curl of the reconciler tests.
func (c curlRunner) Sessions(context.Context) ([]runnerapi.Session, error) {
	code, body := c.call("GET", "/v1/sessions", "")
	if code != 200 {
		return nil, fmt.Errorf("sessions: %d %s", code, body)
	}
	var out struct {
		Machines []runnerapi.Session `json:"machines"`
	}
	return out.Machines, json.Unmarshal([]byte(body), &out)
}

// A real terminal connection to a real machine of the real runner makes the poll open the session and move the lab to
// running; the helper runs in a container on the runner network with the API's certificates.
func TestActivityPollSeesARealTerminalConnection(t *testing.T) {
	skipNearMonthStart(t)
	l := hostedLearner(t)
	rn := curlRunner{t: t}
	ctx := context.Background()
	rid := uuid.NewString()
	if _, err := rn.Create(ctx, rid, runnerapi.KindLab); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rn.Destroy(ctx, rid) })
	id, _ := readyLabWith(t, l, rid)

	proj := composeProject(t)
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[strings.TrimSpace(dockerOut(t, "info", "--format", "{{.Architecture}}"))]
	if arch == "" {
		t.Fatal("unsupported daemon architecture")
	}
	bin := filepath.Join(t.TempDir(), "termdial")
	build := exec.Command("go", "build", "-o", bin, "./testdata/termdial") //nolint:gosec // fixed go CLI, test only
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build termdial: %v\n%s", err, out)
	}
	img := strings.TrimSpace(dockerOut(t, "inspect", "--format", "{{.Config.Image}}", proj+"-s3-init-1"))
	name := proj + "-it-termdial-" + uuid.NewString()[:8]
	dockerOut(t, "create", "--name", name, "--network", proj+"_runner", "--user", "65532", "--entrypoint", "/termdial",
		"-v", proj+"_runner-tls-api:/tls:ro", img, rid, "90")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() }) //nolint:gosec // our own container
	dockerOut(t, "cp", bin, name+":/termdial")
	if out, err := exec.Command("docker", "start", name).CombinedOutput(); err != nil { //nolint:gosec // our own container
		t.Fatalf("start termdial: %v %s", err, out)
	}

	p := activityPoller(t, rn)
	for end := time.Now().Add(60 * time.Second); ; time.Sleep(time.Second) {
		if _, err := p.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if labRow(t, id) == "running|" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the lab never reached running; helper log:\n%s", dockerOut(t, "logs", name))
		}
	}
	if got := asOwner(t, "SELECT count(*) FROM hosted_sessions WHERE machine_id = '"+id+"' AND ended_at IS NULL"); got != "1" {
		t.Fatalf("open sessions: %q", got)
	}
	if got := asOwner(t, "SELECT quota_ends_at IS NOT NULL AND last_activity_at IS NOT NULL FROM machines WHERE id = '"+id+"'"); got != "t" {
		t.Fatalf("running lab columns: %q", got)
	}
}

func readyLabWith(t *testing.T, l, rid string) (string, string) {
	t.Helper()
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state, runner_id, instance_id, ready_at, expires_at",
		fmt.Sprintf("'lab', 'support-l1/c', 'ready', '%s', 'i-act', now(), now() + interval '1 hour'", rid))+" RETURNING id"))[0]
	return id, rid
}

func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // fixed docker CLI, test only
	if err != nil {
		t.Fatalf("docker %v: %v %s", args, err, out)
	}
	return string(out)
}
