//go:build integration

package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

func TestCheckerOnADetachedDisk(t *testing.T) {
	if os.Getenv(insideEnv) != "" {
		t.Skip("runs inside the throwaway runner container")
	}
	runInsideRunner(t, "TestInsideRunnerChecker", 10*time.Minute)
}

// rawExec runs cmd in a container through the Engine API on the socket. The runner's client allows no exec, so
// this is the test's own reach into the live checker (R73's /proc/self/status assertion).
func rawExec(ctx context.Context, container string, cmd ...string) (string, error) {
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/var/run/docker.sock")
	}}}
	post := func(path string, body any) ([]byte, error) {
		b, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, "POST", "http://docker/v1.44"+path, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("%s: %d %s", path, resp.StatusCode, out)
		}
		return out, nil
	}
	out, err := post("/containers/"+container+"/exec", map[string]any{"AttachStdout": true, "AttachStderr": true, "Tty": true, "Cmd": cmd})
	if err != nil {
		return "", err
	}
	var e struct{ Id string }
	if err := json.Unmarshal(out, &e); err != nil {
		return "", err
	}
	out, err = post("/exec/"+e.Id+"/start", map[string]any{"Detach": false, "Tty": true})
	return string(out), err
}

// statusField returns a field of a /proc/<pid>/status dump.
func statusField(status, field string) string {
	for _, l := range strings.Split(status, "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && k == field {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// probeCtl looks inside the live checker just before the request is sent, then lets the real check run.
type probeCtl struct {
	Controller
	mu      sync.Mutex
	name    string
	self    string // /proc/self/status of a process exec'd into the checker
	sshd    string // /proc/1/status: sshd, the process the control key logs in through
	mounts  string
	write   string
	probErr error
}

func (p *probeCtl) Check(ctx context.Context, addr, id string, req []byte, timeout time.Duration) (control.CheckResult, error) {
	p.mu.Lock()
	p.name = machineName(uuid.MustParse(id))
	var errs []error
	run := func(dst *string, cmd ...string) {
		out, err := rawExec(ctx, p.name, cmd...)
		*dst = out
		errs = append(errs, err)
	}
	run(&p.self, "cat", "/proc/self/status")
	run(&p.sshd, "cat", "/proc/1/status")
	run(&p.mounts, "cat", "/proc/self/mountinfo")
	run(&p.write, "sh", "-c", "touch /evidence/etc/pwned /pwned 2>&1; echo done")
	p.probErr = errors.Join(errs...)
	p.mu.Unlock()
	return p.Controller.Check(ctx, addr, id, req, timeout)
}

// checkerObjects lists every container, network and volume of this scope labeled as a checker.
func checkerObjects(ctx context.Context, t *testing.T, dc *docker.Client, scope string) []string {
	t.Helper()
	var out []string
	cs, err := dc.ContainerList(ctx, "dojo.scope="+scope, "dojo.kind=checker")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		out = append(out, "container "+strings.Join(c.Names, ","))
	}
	vs, err := dc.VolumeList(ctx, "dojo.scope="+scope, "dojo.kind=checker")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		out = append(out, "volume "+v.Name)
	}
	ns, err := dc.NetworkList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range ns {
		if n.Labels["dojo.scope"] == scope && n.Labels["dojo.kind"] == "checker" {
			out = append(out, "network "+n.Name)
		}
	}
	return out
}

const checkRequest = `{"version":1,"checks":[
{"id":"fix-held","item":"fixes","path":"/etc/dojo-pr6.conf","text":{"has_line":"Accepting Yes"}},
{"id":"shadow-readable","item":"fixes","path":"/etc/shadow","text":{"matches":"^root:"}},
{"id":"home-fix","item":"fixes","path":"/home/dojo-pr6/notes","is":{"type":"file","owner":"root","mode":"0600"}},
{"id":"not-fixed","item":"fixes","path":"/etc/dojo-pr6.conf","absent":true}],
"watch":[],"baseline":{}}`

func TestInsideRunnerChecker(t *testing.T) {
	if os.Getenv(insideEnv) == "" {
		t.Skip("runs only inside TestCheckerOnADetachedDisk's container")
	}
	be, dc, scope := insideBackend(t)
	probe := &probeCtl{Controller: be.ctl}
	be.ctl = probe
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	// A disk as PR 5 makes it: an exam machine with fixes, stopped, detached, its instance destroyed (R71).
	id := uuid.New()
	t.Cleanup(func() {
		bg := context.Background()
		_ = be.Destroy(bg, backend.Instance{MachineID: id})
		_ = be.DeleteDisk(bg, backend.Disk{ID: id.String()})
	})
	inst, err := be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindExam})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	run(ctx, t, be, inst, "set -e; printf 'Name floor2\\nAccepting Yes\\n' > /etc/dojo-pr6.conf; mkdir -p /home/dojo-pr6; "+
		"umask 077; echo private > /home/dojo-pr6/notes; chmod 700 /home/dojo-pr6; sync")
	if err := be.Stop(ctx, inst); err != nil {
		t.Fatal(err)
	}
	d, err := be.DetachDisk(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}

	req, err := checks.ParseRequest([]byte(checkRequest))
	if err != nil {
		t.Fatalf("the test request is invalid: %v", err)
	}
	started := time.Now()
	res, err := be.CheckDisk(ctx, d, backend.CheckRequest{Spec: []byte(checkRequest)})
	if err != nil {
		t.Fatalf("CheckDisk: %v", err)
	}
	t.Logf("checker create to answer: %s, answer %s", time.Since(started).Round(time.Millisecond), res.Output)
	ans, err := checks.ParseAnswer(res.Output, req)
	if err != nil {
		t.Fatalf("ParseAnswer(%s): %v", res.Output, err)
	}
	want := map[string]bool{"fix-held": true, "shadow-readable": true, "home-fix": true, "not-fixed": false}
	for _, r := range ans.Results {
		if r.Passed != want[r.ID] {
			t.Errorf("check %s: passed %v (%s), want %v", r.ID, r.Passed, r.Reason, want[r.ID])
		}
	}

	t.Run("the live checker holds R73's privileges", func(t *testing.T) {
		if probe.probErr != nil {
			t.Fatalf("probe: %v", probe.probErr)
		}
		for what, status := range map[string]string{"/proc/self/status": probe.self, "sshd /proc/1/status": probe.sshd} {
			t.Logf("%s: Uid %q CapEff %s NoNewPrivs %s", what, statusField(status, "Uid"), statusField(status, "CapEff"), statusField(status, "NoNewPrivs"))
			if statusField(status, "Uid") != "0\t0\t0\t0" || statusField(status, "CapEff") != "00000000000404c4" ||
				statusField(status, "CapBnd") != "00000000000404c4" || statusField(status, "NoNewPrivs") != "1" {
				t.Errorf("%s: Uid %q CapEff %q CapBnd %q NoNewPrivs %q", what, statusField(status, "Uid"),
					statusField(status, "CapEff"), statusField(status, "CapBnd"), statusField(status, "NoNewPrivs"))
			}
		}
		if !strings.Contains(probe.sshd, "Name:\tsshd") {
			t.Errorf("pid 1 is not sshd:\n%s", probe.sshd)
		}
		mounts := map[string]string{}
		for _, l := range strings.Split(probe.mounts, "\n") {
			if f := strings.Fields(l); len(f) > 5 {
				mounts[f[4]] = f[5]
			}
		}
		for _, p := range append([]string{"/"}, docker.StatePaths...) {
			at := p
			if p != "/" {
				at = "/evidence" + p
			}
			if o := mounts[at]; !strings.HasPrefix(o, "ro,") && o != "ro" {
				t.Errorf("%s is mounted %q, want read-only", at, o)
			}
		}
		for _, p := range docker.StatePaths {
			if _, ok := mounts[p]; ok {
				t.Errorf("a disk volume is mounted at its guest path %s", p)
			}
		}
		if strings.Count(probe.write, "Read-only file system") != 2 {
			t.Errorf("writes were not refused: %q", probe.write)
		}
	})

	t.Run("nothing of the checker is left", func(t *testing.T) {
		if _, err := dc.ContainerInspect(ctx, probe.name); !errors.Is(err, docker.ErrNotFound) {
			t.Errorf("checker container %s: %v", probe.name, err)
		}
		if l := checkerObjects(ctx, t, dc, scope); len(l) != 0 {
			t.Errorf("left behind: %v", l)
		}
		if vols := volumesOf(ctx, t, dc, id); len(vols) != 8 {
			t.Errorf("the check changed the disk: %d volumes, want 7 and the marker", len(vols))
		}
	})

	t.Run("a refused request still tears the checker down", func(t *testing.T) {
		if _, err := be.CheckDisk(ctx, d, backend.CheckRequest{Spec: []byte(`{"version":1}`)}); err == nil || !strings.Contains(err.Error(), "exited 1") {
			t.Fatalf("CheckDisk of a refused request = %v", err)
		}
		if l := checkerObjects(ctx, t, dc, scope); len(l) != 0 {
			t.Errorf("left behind: %v", l)
		}
	})

	t.Run("a disk that is not detached is not found", func(t *testing.T) {
		if _, err := be.CheckDisk(ctx, backend.Disk{ID: uuid.NewString()}, backend.CheckRequest{Spec: []byte(checkRequest)}); !errors.Is(err, backend.ErrNotFound) {
			t.Fatalf("CheckDisk of an unknown disk = %v", err)
		}
	})
}
