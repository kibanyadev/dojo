package container

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

// fakeEngine is an in-memory Docker: it keeps the objects it was asked to make and logs every call.
type fakeEngine struct {
	mu        sync.Mutex
	calls     []string
	nets      []docker.Network
	vols      map[string]bool
	volLabels map[string]map[string]string
	stopErr   error
	ctrs      map[string]*docker.ContainerInfo
	specs     []docker.MachineSpec
	archives  map[string][]byte
	failNet   []error // returned by successive NetworkCreate calls before one succeeds
	failStart error
	exitCode  int // exit code a started container with a Cmd reports
	removeErr map[string]error
	onStart   func()        // runs when a container starts, before it is marked running
	delay     time.Duration // slept in NetworkCreate, so concurrent Creates overlap
	updates   []updateCall
	updateErr map[string]error
}

type updateCall struct {
	id string
	u  docker.Update
}

func (f *fakeEngine) ContainerUpdate(_ context.Context, id string, u docker.Update) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, updateCall{id, u})
	return f.updateErr[id]
}

func newFake() *fakeEngine {
	return &fakeEngine{vols: map[string]bool{}, volLabels: map[string]map[string]string{}, ctrs: map[string]*docker.ContainerInfo{}, archives: map[string][]byte{}, removeErr: map[string]error{}}
}

func (f *fakeEngine) log(s string, a ...any) { f.calls = append(f.calls, fmt.Sprintf(s, a...)) }

func (f *fakeEngine) NetworkList(context.Context) ([]docker.Network, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("net list")
	return append([]docker.Network(nil), f.nets...), nil
}

func (f *fakeEngine) NetworkCreate(_ context.Context, s docker.NetworkSpec) (string, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("net create %s %s", s.Name, s.Subnet)
	if len(f.failNet) > 0 {
		e := f.failNet[0]
		f.failNet = f.failNet[1:]
		return "", e
	}
	n := docker.Network{ID: "id-" + s.Name, Name: s.Name, Internal: true, Labels: s.Labels}
	n.IPAM.Config = []struct{ Subnet, Gateway string }{{Subnet: s.Subnet}}
	f.nets = append(f.nets, n)
	return n.ID, nil
}

func (f *fakeEngine) NetworkConnect(_ context.Context, n, c string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("net connect %s %s", n, c)
	return nil
}

func (f *fakeEngine) NetworkDisconnect(ctx context.Context, n, c string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("net disconnect %s %s", n, c)
	return nil
}

func (f *fakeEngine) NetworkRemove(ctx context.Context, n string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("net remove %s", n)
	for i, x := range f.nets {
		if x.Name == n {
			f.nets = append(f.nets[:i], f.nets[i+1:]...)
			return f.removeErr["net"]
		}
	}
	return &docker.APIError{Status: http.StatusNotFound}
}

func (f *fakeEngine) VolumeCreate(_ context.Context, n string, l map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("vol create %s", n)
	f.vols[n] = true
	f.volLabels[n] = l
	return nil
}

func (f *fakeEngine) VolumeInspect(_ context.Context, n string) (docker.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("vol inspect %s", n)
	if !f.vols[n] {
		return docker.Volume{}, &docker.APIError{Status: http.StatusNotFound}
	}
	return docker.Volume{Name: n, Labels: f.volLabels[n], CreatedAt: "2026-12-11T09:00:00Z"}, nil
}

func (f *fakeEngine) VolumeList(_ context.Context, labels ...string) ([]docker.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("vol list %s", strings.Join(labels, ","))
	var out []docker.Volume
	for n, l := range f.volLabels {
		match := f.vols[n]
		for _, want := range labels {
			k, v, _ := strings.Cut(want, "=")
			match = match && l[k] == v
		}
		if match {
			out = append(out, docker.Volume{Name: n, Labels: l, CreatedAt: "2026-12-11T09:00:00Z"})
		}
	}
	return out, nil
}

func (f *fakeEngine) ContainerStop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr stop %s", id)
	if f.stopErr != nil {
		return f.stopErr
	}
	c, ok := f.ctrs[id]
	if !ok {
		return &docker.APIError{Status: http.StatusNotFound}
	}
	c.State.Running, c.State.Status = false, "exited"
	return nil
}

func (f *fakeEngine) VolumeRemove(ctx context.Context, n string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("vol remove %s", n)
	if !f.vols[n] {
		return &docker.APIError{Status: http.StatusNotFound}
	}
	delete(f.vols, n)
	delete(f.volLabels, n)
	return nil
}

func (f *fakeEngine) ContainerCreate(_ context.Context, m docker.MachineSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr create %s", m.Name)
	f.specs = append(f.specs, m)
	ci := &docker.ContainerInfo{ID: "cid-" + m.Name, Created: "2026-12-01T10:00:00.123456789Z"}
	ci.Config.Labels = m.Labels
	f.ctrs[m.Name] = ci
	return ci.ID, nil
}

func (f *fakeEngine) ContainerArchive(_ context.Context, id, dir string, r io.Reader) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr archive %s %s", id, dir)
	b, _ := io.ReadAll(r)
	f.archives[id] = b
	return nil
}

func (f *fakeEngine) ContainerStart(_ context.Context, id string) error {
	if f.onStart != nil {
		f.onStart()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr start %s", id)
	if f.failStart != nil {
		return f.failStart
	}
	for name, c := range f.ctrs {
		if c.ID != id {
			continue
		}
		if f.specs[len(f.specs)-1].Cmd != nil { // a probe runs its command and exits
			c.State.Status, c.State.ExitCode = "exited", f.exitCode
			continue
		}
		c.State.Running, c.State.Status = true, "running"
		c.NetworkSettings.Networks = map[string]struct{ IPAddress, NetworkID string }{name: {IPAddress: "10.213.0.3"}}
	}
	return nil
}

func (f *fakeEngine) ContainerInspect(_ context.Context, id string) (docker.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr inspect %s", id)
	if c, ok := f.ctrs[id]; ok {
		return *c, nil
	}
	return docker.ContainerInfo{}, &docker.APIError{Status: http.StatusNotFound}
}

func (f *fakeEngine) ContainerRemove(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr remove %s", id)
	if _, ok := f.ctrs[id]; ok {
		delete(f.ctrs, id)
		return nil
	}
	return &docker.APIError{Status: http.StatusNotFound}
}

func (f *fakeEngine) ContainerList(_ context.Context, labels ...string) ([]docker.ListedContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ctr list %s", strings.Join(labels, ","))
	var out []docker.ListedContainer
	for name, c := range f.ctrs {
		l := docker.ListedContainer{ID: c.ID, Names: []string{"/" + name}, Created: 1796119200, State: "running", Labels: c.Config.Labels}
		l.NetworkSettings.Networks = c.NetworkSettings.Networks
		out = append(out, l)
	}
	return out, nil
}

func (f *fakeEngine) has(prefix string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeEngine) count(prefix string) (n int) {
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// index returns the position of the first call with the prefix, or -1.
func (f *fakeEngine) index(prefix string) int {
	for i, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

type execCall struct {
	addr, id, script string
	timeout          time.Duration
}

// fakeCtl answers control calls from a script of results, then repeats the last one.
type fakeCtl struct {
	mu     sync.Mutex
	calls  []execCall
	writes []writeCall
	steps  []func(execCall) (control.Result, error)
}

func (c *fakeCtl) Exec(_ context.Context, addr, id string, script []byte, timeout time.Duration) (control.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := execCall{addr, id, string(script), timeout}
	c.calls = append(c.calls, call)
	i := len(c.calls) - 1
	if i >= len(c.steps) {
		i = len(c.steps) - 1
	}
	return c.steps[i](call)
}

type writeCall struct{ addr, id, path, data string }

func (c *fakeCtl) WriteFile(_ context.Context, addr, id, path string, data []byte, _ os.FileMode) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, writeCall{addr, id, path, string(data)})
	return nil
}

func ok(out string) func(execCall) (control.Result, error) {
	return func(execCall) (control.Result, error) { return control.Result{Output: []byte(out)}, nil }
}

func fail(err error) func(execCall) (control.Result, error) {
	return func(execCall) (control.Result, error) { return control.Result{}, err }
}

func testKeys(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, control.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	return s, seed
}

func newTestBackend(t *testing.T, e *fakeEngine, c *fakeCtl) *Backend {
	t.Helper()
	key, seed := testKeys(t)
	b, err := New(e, c, Config{Scope: "dojo-it", Image: "dojo-lab:local", Self: "runnerself", ControlKey: key, HostSeed: seed,
		Poll: time.Millisecond, SSHWait: 200 * time.Millisecond, SystemdWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
