package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

var spec = []byte(`{"version":1,"checks":[],"watch":[],"baseline":{}}`)

// detachedDisk makes an exam machine, stops it, detaches its disk and destroys the instance, as R71 does.
func detachedDisk(t *testing.T, e *fakeEngine, b *Backend) (backend.Disk, string) {
	t.Helper()
	ctx := context.Background()
	inst, name := examMachine(t, e, b)
	if err := b.Stop(ctx, inst); err != nil {
		t.Fatal(err)
	}
	d, err := b.DetachDisk(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	e.calls = nil
	return d, name
}

// leftovers lists every checker object still on the fake daemon.
func leftovers(e *fakeEngine) []string {
	var out []string
	for n, c := range e.ctrs {
		if c.Config.Labels["dojo.kind"] == "checker" {
			out = append(out, "container "+n)
		}
	}
	for _, n := range e.nets {
		if n.Labels["dojo.kind"] == "checker" {
			out = append(out, "network "+n.Name)
		}
	}
	for n := range e.vols {
		if strings.HasSuffix(n, "-keys") {
			out = append(out, "volume "+n)
		}
	}
	return out
}

func untar(t *testing.T, b []byte) map[string]*tar.Header {
	t.Helper()
	out := map[string]*tar.Header{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		h.PAXRecords = map[string]string{"data": string(data)}
		out[h.Name] = h
	}
}

func TestCheckDiskRunsAOneUseChecker(t *testing.T) {
	e, c := newFake(), okCtl()
	c.check = func(execCall) (control.CheckResult, error) {
		return control.CheckResult{Answer: []byte(`{"version":1,"results":[]}`)}, nil
	}
	b := newTestBackend(t, e, c)
	d, disk := detachedDisk(t, e, b)
	res, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec, Timeout: 7 * time.Second})
	if err != nil || string(res.Output) != `{"version":1,"results":[]}` || res.Duration < 0 { // Windows timers can read 0 for a fake call
		t.Fatalf("CheckDisk = %+v, %v", res, err)
	}
	if len(e.checkers) != 1 {
		t.Fatalf("checkers = %+v", e.checkers)
	}
	s := e.checkers[0]
	cid := strings.TrimPrefix(s.Name, "dojo-m-")
	if _, err := uuid.Parse(cid); err != nil || cid == d.ID || s.Network != s.Name || s.Keys != s.Name+"-keys" || s.Image != "dojo-checker:local" {
		t.Fatalf("spec = %+v", s)
	}
	if l := s.Labels; l["dojo.scope"] != "dojo-it" || l["dojo.machine"] != cid || l["dojo.kind"] != "checker" || l["dojo.disk"] != d.ID {
		t.Fatalf("labels = %v", l)
	}
	if len(s.Evidence) != 7 || s.Evidence[0] != (docker.VolumeMount{Name: disk + "-etc", Path: "/etc"}) || s.Evidence[6] != (docker.VolumeMount{Name: disk + "-usr-local", Path: "/usr/local"}) {
		t.Fatalf("evidence = %+v", s.Evidence)
	}
	files := untar(t, e.archives["cid-"+s.Name])
	pub := string(control.CheckerKeyLine(b.pub))
	if h := files["control.pub"]; h == nil || h.PAXRecords["data"] != pub || h.Uid != 0 || h.Gid != 0 || h.Mode != 0o644 {
		t.Fatalf("control.pub = %+v", h)
	}
	if h := files["host_ed25519"]; h == nil || h.Uid != 0 || h.Mode != 0o600 || len(files) != 2 {
		t.Fatalf("archive = %v", files)
	}
	if !strings.HasPrefix(pub, `restrict,command="/usr/local/bin/dojo-check" ssh-ed25519 `) {
		t.Fatalf("key line = %q", pub)
	}
	if len(c.checks) != 1 || c.checks[0].addr != "10.213.0.3:22" || c.checks[0].id != cid || c.checks[0].script != string(spec) || c.checks[0].timeout != 7*time.Second {
		t.Fatalf("checks = %+v", c.checks)
	}
	want := []string{"vol inspect " + disk + "-disk", "vol inspect " + disk + "-etc", "net create " + s.Name, "net connect " + s.Name + " runnerself",
		"vol create " + s.Name + "-keys", "checker create " + s.Name, "ctr archive cid-" + s.Name + " /usr/local/lib/dojo", "ctr start cid-" + s.Name,
		"ctr remove " + s.Name, "net disconnect " + s.Name + " runnerself", "net remove " + s.Name, "vol remove " + s.Name + "-keys"}
	prev := -1
	for _, w := range want {
		i := e.index(w)
		if i <= prev {
			t.Fatalf("call %q out of order or missing: %v", w, e.calls)
		}
		prev = i
	}
	if l := leftovers(e); len(l) != 0 {
		t.Fatalf("left behind: %v", l)
	}
	for _, p := range docker.StatePaths {
		if !e.vols[volumeName(disk, p)] {
			t.Fatalf("the check removed evidence volume %s", p)
		}
	}
}

func TestCheckDiskDefaultTimeout(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	if _, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if c.checks[0].timeout != backend.CheckTimeout {
		t.Fatalf("timeout = %s", c.checks[0].timeout)
	}
}

func TestCheckDiskRefusesWithoutStartingAChecker(t *testing.T) {
	ctx := context.Background()
	tests := map[string]struct {
		mut  func(e *fakeEngine, d *backend.Disk, disk string, req *backend.CheckRequest)
		want error
	}{
		"bad id": {func(_ *fakeEngine, d *backend.Disk, _ string, _ *backend.CheckRequest) { d.ID = "../x" }, backend.ErrNotFound},
		"no marker": {func(e *fakeEngine, _ *backend.Disk, disk string, _ *backend.CheckRequest) {
			delete(e.vols, disk+"-disk")
		}, backend.ErrNotFound},
		"volume missing": {func(e *fakeEngine, _ *backend.Disk, disk string, _ *backend.CheckRequest) {
			delete(e.vols, disk+"-home")
		}, backend.ErrNotFound},
		"foreign marker": {func(e *fakeEngine, _ *backend.Disk, disk string, _ *backend.CheckRequest) {
			e.volLabels[disk+"-disk"] = map[string]string{"dojo.scope": "other"}
		}, nil},
		"foreign volume": {func(e *fakeEngine, _ *backend.Disk, disk string, _ *backend.CheckRequest) {
			e.volLabels[disk+"-var"] = map[string]string{"dojo.scope": "other", "dojo.path": "/var"}
		}, nil},
		"volume of another machine": {func(e *fakeEngine, _ *backend.Disk, disk string, _ *backend.CheckRequest) {
			e.volLabels[disk+"-srv"]["dojo.machine"] = uuid.NewString()
		}, nil},
		"volume at another path": {func(e *fakeEngine, _ *backend.Disk, disk string, _ *backend.CheckRequest) {
			e.volLabels[disk+"-opt"]["dojo.path"] = "/etc"
		}, nil},
		"empty spec": {func(_ *fakeEngine, _ *backend.Disk, _ string, r *backend.CheckRequest) { r.Spec = nil }, nil},
		"spec too long": {func(_ *fakeEngine, _ *backend.Disk, _ string, r *backend.CheckRequest) {
			r.Spec = make([]byte, 256<<10+1)
		}, nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			e, c := newFake(), okCtl()
			b := newTestBackend(t, e, c)
			d, disk := detachedDisk(t, e, b)
			req := backend.CheckRequest{Spec: spec}
			tt.mut(e, &d, disk, &req)
			_, err := b.CheckDisk(ctx, d, req)
			if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("CheckDisk = %v, want %v", err, tt.want)
			}
			if len(e.checkers) != 0 || e.has("net create") || e.has("vol create") || len(c.checks) != 0 {
				t.Fatalf("a checker was started: %v", e.calls)
			}
		})
	}
}

func TestCheckDiskTearsDownOnEveryPath(t *testing.T) {
	boom := errors.New("boom")
	tests := map[string]func(e *fakeEngine, c *fakeCtl){
		"start fails":       func(e *fakeEngine, _ *fakeCtl) { e.failStart = boom },
		"never answers":     func(_ *fakeEngine, c *fakeCtl) { c.pingErr = boom },
		"check fails":       func(_ *fakeEngine, c *fakeCtl) { c.check = checkFail(boom) },
		"check times out":   func(_ *fakeEngine, c *fakeCtl) { c.check = checkFail(control.ErrTimeout) },
		"refused request":   answers(control.CheckResult{ExitCode: 1, Stderr: []byte("dojo-check: request refused\n")}),
		"empty answer":      answers(control.CheckResult{}),
		"answer over bound": answers(control.CheckResult{Answer: []byte(`{"version":1,"results":[`), Over: true}),
		"stderr on exit 0":  answers(control.CheckResult{Answer: []byte(`{"version":1}`), Stderr: []byte("warning\n")}),
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			e, c := newFake(), okCtl()
			b := newTestBackend(t, e, c)
			d, _ := detachedDisk(t, e, b)
			mut(e, c)
			res, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec})
			if err == nil || res.Output != nil {
				t.Fatalf("CheckDisk = %+v, %v", res, err)
			}
			if l := leftovers(e); len(l) != 0 {
				t.Fatalf("left behind: %v", l)
			}
		})
	}
}

func TestCheckDiskWaitsForTheChecker(t *testing.T) {
	e, c := newFake(), okCtl()
	c.pingErrs = []error{errors.New("refused"), errors.New("refused")}
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	if _, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if len(c.pings) != 3 || len(c.checks) != 1 {
		t.Fatalf("pings = %v, checks = %d", c.pings, len(c.checks))
	}
}

func TestCheckDiskTeardownOutlivesTheCaller(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	ctx, cancel := context.WithCancel(context.Background())
	c.check = func(execCall) (control.CheckResult, error) { cancel(); return control.CheckResult{}, context.Canceled }
	if _, err := b.CheckDisk(ctx, d, backend.CheckRequest{Spec: spec}); err == nil {
		t.Fatal("want an error")
	}
	if l := leftovers(e); len(l) != 0 {
		t.Fatalf("left behind: %v", l)
	}
}

func TestCheckDiskReportsAFailedTeardown(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	e.removeErr["net"] = &docker.APIError{Status: http.StatusInternalServerError, Message: "stuck"}
	res, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec})
	if err == nil || !strings.Contains(err.Error(), "stuck") || res.Output != nil {
		t.Fatalf("CheckDisk = %+v, %v", res, err)
	}
}

func checkFail(err error) func(execCall) (control.CheckResult, error) {
	return func(execCall) (control.CheckResult, error) { return control.CheckResult{}, err }
}

func answers(r control.CheckResult) func(*fakeEngine, *fakeCtl) {
	return func(_ *fakeEngine, c *fakeCtl) {
		c.check = func(execCall) (control.CheckResult, error) { return r, nil }
	}
}

func TestCheckDiskErrorNamesDojoChecksStderr(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	answers(control.CheckResult{ExitCode: 4, Stderr: []byte("dojo-check: request refused: bad\n")})(e, c)
	_, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec})
	if err == nil || !strings.Contains(err.Error(), "exited 4") || !strings.Contains(err.Error(), "request refused: bad") {
		t.Fatalf("CheckDisk = %v", err)
	}
}

// waiters blocks until n callers hold or wait for id's lock.
func waiters(t *testing.T, b *Backend, id uuid.UUID, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.lockMu.Lock()
		got := 0
		if l := b.locks[id]; l != nil {
			got = l.refs
		}
		b.lockMu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d callers on the lock, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// noChecker fails when anything of a checker was made: a container, a network, or any volume.
func noChecker(t *testing.T, e *fakeEngine, c *fakeCtl) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.checkers) != 0 || e.has("net create") || e.has("vol create") || len(c.checks) != 0 {
		t.Fatalf("a checker was started: %v", e.calls)
	}
}

// A DeleteDisk that holds the disk's lock first wins: CheckDisk then finds the disk gone and makes nothing,
// where reading the volumes before the lock would mount the deleted ones and Docker would recreate them empty.
func TestCheckDiskLosesToADeleteDiskHoldingTheLock(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, disk := detachedDisk(t, e, b)
	diskID := uuid.MustParse(d.ID)
	inDelete, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.onVolRm = func(string) { once.Do(func() { close(inDelete); <-release }) }
	delErr := make(chan error, 1)
	go func() { delErr <- b.DeleteDisk(context.Background(), d) }()
	<-inDelete
	chkErr := make(chan error, 1)
	go func() {
		_, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec})
		chkErr <- err
	}()
	waiters(t, b, diskID, 2)
	close(release)
	if err := <-delErr; err != nil {
		t.Fatalf("DeleteDisk = %v", err)
	}
	if err := <-chkErr; !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("CheckDisk = %v, want ErrNotFound", err)
	}
	noChecker(t, e, c)
	for n := range e.vols {
		if strings.HasPrefix(n, disk) {
			t.Fatalf("volume %s is left", n)
		}
	}
}

// The evidence is read under the disk's lock: a change made while CheckDisk waits for it is what it sees.
func TestCheckDiskReadsTheEvidenceUnderTheLock(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, disk := detachedDisk(t, e, b)
	diskID := uuid.MustParse(d.ID)
	unlock := b.lock(diskID)
	chkErr := make(chan error, 1)
	go func() {
		_, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec})
		chkErr <- err
	}()
	waiters(t, b, diskID, 2)
	e.mu.Lock()
	e.volLabels[disk+"-var"] = map[string]string{"dojo.scope": "other", "dojo.path": "/var"}
	e.mu.Unlock()
	unlock()
	if err := <-chkErr; err == nil || !strings.Contains(err.Error(), "is not disk") {
		t.Fatalf("CheckDisk = %v, want the relabeled volume refused", err)
	}
	noChecker(t, e, c)
}

var errTransient = &docker.APIError{Status: http.StatusInternalServerError, Message: "daemon busy"}

func TestRemoveCheckerRetriesATransientInspect(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	name := plant(e, "dojo-it", "cnv", time.Hour)
	e.inspectErrs = []error{errTransient, errTransient}
	if err := b.removeChecker(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(e); len(l) != 0 {
		t.Fatalf("left behind: %v", l)
	}
}

func TestRemoveCheckerReturnsAnInspectThatKeepsFailingAndRemovesNothing(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	name := plant(e, "dojo-it", "cnv", time.Hour)
	e.inspectErrs = []error{errTransient, errTransient, errTransient, errTransient, errTransient}
	err := b.removeChecker(context.Background(), name)
	if !errors.Is(err, errTransient) {
		t.Fatalf("removeChecker = %v", err)
	}
	if l := leftovers(e); len(l) != 3 || e.has("ctr remove") || e.has("net remove") || e.has("vol remove") {
		t.Fatalf("removed something unconfirmed: %v %v", l, e.calls)
	}
}

func TestRemoveCheckerStalledDisconnectDoesNotStarveTheRemovals(t *testing.T) {
	old := disconnectTimeout
	disconnectTimeout = 50 * time.Millisecond
	defer func() { disconnectTimeout = old }()
	e := newFake()
	e.stallDisconnect = true
	b := newTestBackend(t, e, okCtl())
	name := plant(e, "dojo-it", "cnv", time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.removeChecker(ctx, name); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(e); len(l) != 0 {
		t.Fatalf("left behind: %v", l)
	}
}

func TestCheckDiskCanceledWhileWaitingForTheLockMakesNothing(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	diskID := uuid.MustParse(d.ID)
	unlock, err := b.lockCtx(context.Background(), diskID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := b.CheckDisk(ctx, d, backend.CheckRequest{Spec: spec})
		done <- err
	}()
	waiters(t, b, diskID, 2)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckDisk = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CheckDisk still waits for the lock after its context ended")
	}
	waiters(t, b, diskID, 1)
	unlock()
	noChecker(t, e, c)
}

func TestLockCtxCanceledBeforeTheWaitTakesNothing(t *testing.T) {
	b := newTestBackend(t, newFake(), okCtl())
	id := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.lockCtx(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("lockCtx = %v", err)
	}
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	if len(b.locks) != 0 {
		t.Fatalf("%d lock entries left", len(b.locks))
	}
}

func TestCheckDiskRegistersItsCheckerUntilTeardownEnds(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, _ := detachedDisk(t, e, b)
	seen := -1
	c.check = func(execCall) (control.CheckResult, error) {
		b.liveMu.Lock()
		seen = len(b.liveCheckers)
		b.liveMu.Unlock()
		return control.CheckResult{Answer: []byte("{}")}, nil
	}
	if _, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: spec}); err != nil {
		t.Fatal(err)
	}
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	if seen != 1 || len(b.liveCheckers) != 0 {
		t.Fatalf("registered during the check: %d, after: %d", seen, len(b.liveCheckers))
	}
}
