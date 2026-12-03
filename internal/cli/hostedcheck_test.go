package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/state"
)

// hostedCheckEnv is a ready hosted lab whose ssh is the test binary; out and exit are what the check prints.
func hostedCheckEnv(t *testing.T, labs []string, out, exit string) (*env, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	hostedSSHBin = exe
	t.Cleanup(func() { hostedSSHBin = "" })
	stdin := filepath.Join(t.TempDir(), "stdin")
	t.Setenv("DOJO_FAKE_SSH", "1")
	t.Setenv("DOJO_FAKE_SSH_OUT", out)
	t.Setenv("DOJO_FAKE_SSH_EXIT", exit)
	t.Setenv("DOJO_FAKE_SSH_STDIN", stdin)
	e := hostedEnv(t, &fakeHosted{open: true, labs: labs})
	if err := (&state.State{HostedLab: &state.HostedLab{ID: "L1", ItemID: "white/a"}}).Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.fetchTicket(t.Context(), "white/a"); err != nil {
		t.Fatal(err)
	}
	st, _ := state.Load()
	st.Current = "white/a"
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	return e, stdin
}

func ready() string { return readyLab(sshBlock("localhost")) }

func TestHostedCheckPassRunsCheckShOverSSHWithoutReboot(t *testing.T) {
	e, stdin := hostedCheckEnv(t, []string{ready()}, "PASS  one\nPASS  two\n", "0")
	if err := e.run(t, "check"); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	out := e.out.String()
	for _, want := range []string{hostedCheckIntro, "Ticket passed: Ticket A."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Rebooting") {
		t.Errorf("rebooted:\n%s", out)
	}
	if got, _ := os.ReadFile(stdin); string(got) != "CHECK" {
		t.Errorf("check.sh sent = %q", got)
	}
	st, _ := state.Load()
	if st.Passed["white/a"].IsZero() || st.LastCheck != "PASS  one\nPASS  two\n" {
		t.Errorf("passed %v last check %q", st.Passed, st.LastCheck)
	}
	q, _ := state.LoadEvents()
	if len(q.Events) == 0 || q.Events[len(q.Events)-1].Type != "check.run" || q.Events[len(q.Events)-1].Result != "pass" {
		t.Errorf("events %+v", q.Events)
	}
}

func TestHostedCheckFailIsAVerdictAndQuickChangesNothing(t *testing.T) {
	for _, args := range [][]string{{"check"}, {"check", "--quick"}} {
		e, _ := hostedCheckEnv(t, []string{ready()}, "PASS  one\nFAIL  two: mode is 666\n", "1")
		if err := e.run(t, args...); !errors.Is(err, ErrCheckFailed) {
			t.Fatalf("%v: err %v\n%s", args, err, e.out)
		}
		if !strings.Contains(e.out.String(), "Not fixed yet.") {
			t.Errorf("%v: out %q", args, e.out)
		}
		st, _ := state.Load()
		if len(st.Passed) != 0 {
			t.Errorf("%v: pass recorded", args)
		}
		q, _ := state.LoadEvents()
		if len(q.Events) == 0 || q.Events[len(q.Events)-1].Type != "check.run" || q.Events[len(q.Events)-1].Result != "fail" {
			t.Errorf("%v: events %+v", args, q.Events)
		}
	}
}

func TestHostedQuickPassIsAVerdictToo(t *testing.T) {
	e, _ := hostedCheckEnv(t, []string{ready()}, "PASS  one\n", "0")
	if err := e.run(t, "check", "--quick"); err != nil {
		t.Fatal(err)
	}
	if st, _ := state.Load(); st.Passed["white/a"].IsZero() || strings.Contains(e.out.String(), "Run dojo check without --quick") {
		t.Errorf("quick pass not a verdict: %v\n%s", st.Passed, e.out)
	}
}

func TestHostedCheckSSHFailureSaysWhy(t *testing.T) {
	for _, c := range []struct{ name, lab, want string }{
		{"idle", labJSON("ended", `,"end_reason":"idle"`), "stopped after 15 minutes without typing. Your work in the repo is safe."},
		{"expired", labJSON("ended", `,"end_reason":"expired"`), "Your hosted machine reached its 90 minute limit."},
		{"quota", labJSON("ended", `,"end_reason":"quota","ended_at":"2027-01-20T10:00:00Z"`),
			"Your hosted hours for January are used up, so the machine stopped. They reset on 1 February."},
		{"stopped", labJSON("ended", `,"end_reason":"stopped"`), hostedStopped},
		{"gone", `{"lab":null}`, hostedStopped},
		{"running", ready(), hostedPermission},
	} {
		e, _ := hostedCheckEnv(t, []string{ready(), c.lab}, "ssh: connect failed\n", "255")
		err := e.run(t, "check")
		if err == nil || errors.Is(err, ErrCheckFailed) {
			t.Errorf("%s: err %v", c.name, err)
		}
		if !strings.Contains(e.out.String(), c.want) {
			t.Errorf("%s: out %q lacks %q", c.name, e.out, c.want)
		}
		st, _ := state.Load()
		if len(st.Passed) != 0 {
			t.Errorf("%s: pass recorded", c.name)
		}
		if gone := st.HostedLab == nil; gone != (c.name != "running") {
			t.Errorf("%s: hosted lab forgotten = %v", c.name, gone)
		}
	}
}

func TestHostedSSHExitSaysWhy(t *testing.T) {
	e, _ := hostedCheckEnv(t, []string{ready(), labJSON("ended", `,"end_reason":"idle"`)}, "", "255")
	if err := e.run(t, "ssh"); err == nil || !strings.Contains(e.out.String(), "stopped after 15 minutes without typing.") {
		t.Errorf("idle: err %v out %q", err, e.out)
	}
	e, _ = hostedCheckEnv(t, []string{ready()}, "", "255")
	if err := e.run(t, "ssh"); err == nil || !strings.Contains(e.out.String(), hostedPermission) {
		t.Errorf("running: err %v out %q", err, e.out)
	}
	e, _ = hostedCheckEnv(t, []string{ready()}, "", "1") // the learner's own exit 1
	if err := e.run(t, "ssh"); err == nil || strings.Contains(e.out.String(), hostedPermission) {
		t.Errorf("exit 1: err %v out %q", err, e.out)
	}
}

func TestHostedCheckNotReadyNeverRuns(t *testing.T) {
	e, stdin := hostedCheckEnv(t, []string{labJSON("preparing", "")}, "PASS  one\n", "0")
	if err := e.run(t, "check"); !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), hostedNotReady) {
		t.Errorf("err %v out %q", err, e.out)
	}
	if _, err := os.Stat(stdin); err == nil {
		t.Error("ssh ran")
	}
}

func TestLocalCheckIgnoresTheHostedPath(t *testing.T) {
	e := newEnv(t)
	e.run(t, "start", "white/a")
	if err := e.run(t, "check"); err != nil || !e.lab.has("reboot check") || strings.Contains(e.out.String(), hostedCheckIntro) {
		t.Errorf("err %v calls %v", err, e.lab.calls)
	}
}
