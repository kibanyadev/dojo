package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

var running = ok("running\n")

func okCtl() *fakeCtl {
	return &fakeCtl{steps: []func(execCall) (control.Result, error){ok(""), running}}
}

func overlap() error {
	return &docker.APIError{Status: http.StatusForbidden, Message: "invalid pool request: Pool overlaps with other one on this address space"}
}

func TestCreateOrderAndOptions(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	id := uuid.New()
	inst, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab})
	if err != nil {
		t.Fatal(err)
	}
	name := "dojo-m-" + id.String()
	want := []string{"net list", "net create " + name + " 10.213.0.0/29",
		"net connect " + name + " runnerself", "vol create " + name + "-etc", "ctr create " + name, "ctr archive cid-" + name + " /usr/local/lib/dojo",
		"ctr start cid-" + name}
	prev := -1
	for _, w := range want {
		i := e.index(w)
		if i <= prev {
			t.Fatalf("call %q out of order or missing at %d (prev %d): %v", w, i, prev, e.calls)
		}
		prev = i
	}
	if inst.MachineID != id || inst.PrivateIP != "10.213.0.3" || inst.InstanceID != "cid-"+name || inst.Kind != backend.KindLab || inst.CreatedAt.IsZero() {
		t.Fatalf("instance = %+v", inst)
	}
	s := e.specs[0]
	if s.Name != name || s.Network != name || len(s.Volumes) != 7 || s.Volumes[0] != (docker.VolumeMount{Name: name + "-etc", Path: "/etc"}) || s.Volumes[6] != (docker.VolumeMount{Name: name + "-usr-local", Path: "/usr/local"}) || s.Image != "dojo-lab:local" || s.Memory != 1<<30 || s.PidsLimit != 512 || s.NanoCPUs != 1e9 || s.Cmd != nil {
		t.Fatalf("spec = %+v", s)
	}
	if s.Labels["dojo.scope"] != "dojo-it" || s.Labels["dojo.machine"] != id.String() || s.Labels["dojo.kind"] != "lab" {
		t.Fatalf("labels = %v", s.Labels)
	}
	if len(c.calls) != 2 || c.calls[0].addr != "10.213.0.3:22" || c.calls[0].id != id.String() || !strings.Contains(c.calls[1].script, "is-system-running --wait") {
		t.Fatalf("control calls = %+v", c.calls)
	}
}

func TestCreateExamKind(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	inst, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindExam})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Kind != backend.KindExam {
		t.Fatalf("Kind = %q", inst.Kind)
	}
	if got := e.specs[0].Labels["dojo.kind"]; got != "exam" {
		t.Fatalf("dojo.kind label = %q", got)
	}
	// The second Create returns the running machine with the kind it was made with.
	again, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindExam})
	if err != nil || again.Kind != backend.KindExam {
		t.Fatalf("second Create = %+v, %v", again, err)
	}
}

func TestCreateRefusesAKindThatDiffersFromTheRunningMachine(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab}); err != nil {
		t.Fatal(err)
	}
	e.calls = nil
	if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindExam}); !errors.Is(err, backend.ErrKindMismatch) {
		t.Fatalf("Create exam over a lab = %v, want ErrKindMismatch", err)
	}
	if e.has("ctr remove") {
		t.Fatalf("the running lab was touched: %v", e.calls)
	}
}

func TestCreateRefusesOtherKinds(t *testing.T) {
	for _, kind := range []string{"", "probe", "Exam"} {
		b := newTestBackend(t, newFake(), okCtl())
		if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: kind}); err == nil {
			t.Errorf("kind %q accepted", kind)
		}
	}
}

func TestListReturnsBothKinds(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	lab, exam := uuid.New(), uuid.New()
	for id, kind := range map[uuid.UUID]string{lab: backend.KindLab, exam: backend.KindExam} {
		if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := b.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[uuid.UUID]string{}
	for _, m := range got {
		kinds[m.MachineID] = m.Kind
	}
	if len(got) != 2 || kinds[lab] != backend.KindLab || kinds[exam] != backend.KindExam {
		t.Fatalf("List = %+v", got)
	}
}

func TestCreateUploadsKeysByTar(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab}); err != nil {
		t.Fatal(err)
	}
	wantHost, _ := control.DeriveHostKey(b.cfg.HostSeed, id.String())
	wantPub := ssh.MarshalAuthorizedKey(b.cfg.ControlKey.PublicKey())
	type f struct {
		mode     int64
		data     string
		uid, gid int
	}
	got := map[string]f{}
	tr := tar.NewReader(bytes.NewReader(e.archives["cid-dojo-m-"+id.String()]))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		d, _ := io.ReadAll(tr)
		got[h.Name] = f{h.Mode, string(d), h.Uid, h.Gid}
	}
	want := map[string]f{
		"host_ed25519": {0o600, got["host_ed25519"].data, 0, 0}, // the PEM carries a random check word: compared by key below
		"control.pub":  {0o644, string(wantPub), 0, 0},
		"learner.pub":  {0o644, "", 0, 0},
	}
	signer, err := ssh.ParsePrivateKey([]byte(got["host_ed25519"].data))
	if err != nil {
		t.Fatal(err)
	}
	wantSigner, _ := ssh.NewSignerFromKey(wantHost)
	if !bytes.Equal(signer.PublicKey().Marshal(), wantSigner.PublicKey().Marshal()) {
		t.Fatal("the uploaded host key is not the derived one")
	}
	if len(got) != len(want) {
		t.Fatalf("archive entries = %v", got)
	}
	for n, w := range want {
		if got[n] != w {
			t.Fatalf("%s = %+v, want %+v", n, got[n], w)
		}
	}
}

func TestCreateRetriesOnOverlap(t *testing.T) {
	e := newFake()
	e.failNet = []error{overlap(), overlap()}
	b := newTestBackend(t, e, okCtl())
	if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab}); err != nil {
		t.Fatal(err)
	}
	var subnets []string
	for _, c := range e.calls {
		if strings.HasPrefix(c, "net create") {
			subnets = append(subnets, strings.Fields(c)[3])
		}
	}
	if strings.Join(subnets, " ") != "10.213.0.0/29 10.213.0.8/29 10.213.0.16/29" {
		t.Fatalf("subnets tried = %v", subnets)
	}
}

func TestCreateGivesUpAfterFiveOverlaps(t *testing.T) {
	e := newFake()
	e.failNet = []error{overlap(), overlap(), overlap(), overlap(), overlap(), overlap()}
	b := newTestBackend(t, e, okCtl())
	_, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab})
	if !docker.IsPoolOverlap(err) {
		t.Fatalf("err = %v, want the overlap error", err)
	}
	n := 0
	for _, c := range e.calls {
		if strings.HasPrefix(c, "net create") {
			n++
		}
	}
	if n != 5 {
		t.Fatalf("net create calls = %d, want 5", n)
	}
}

func TestCreateOtherNetworkErrorIsNotRetried(t *testing.T) {
	e := newFake()
	boom := errors.New("boom")
	e.failNet = []error{boom}
	b := newTestBackend(t, e, okCtl())
	if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakeEngine, *fakeCtl)
	}{
		{"start fails", func(e *fakeEngine, _ *fakeCtl) { e.failStart = errors.New("no start") }},
		{"ssh never answers", func(_ *fakeEngine, c *fakeCtl) {
			c.steps = []func(execCall) (control.Result, error){fail(errors.New("refused"))}
		}},
		{"systemd failed", func(_ *fakeEngine, c *fakeCtl) {
			c.steps = []func(execCall) (control.Result, error){ok(""), ok("stopping\n")}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, c := newFake(), okCtl()
			tt.setup(e, c)
			b := newTestBackend(t, e, c)
			if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab}); err == nil {
				t.Fatal("Create succeeded")
			}
			if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
				t.Fatalf("leftovers: nets=%v vols=%v ctrs=%v", e.nets, e.vols, e.ctrs)
			}
		})
	}
}

func TestCreateReturnsTheRunningMachine(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	spec := backend.Spec{ID: uuid.New(), Kind: backend.KindLab}
	first, err := b.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	e.calls = nil
	again, err := b.Create(context.Background(), spec)
	if err != nil || again != first {
		t.Fatalf("again = %+v, %v; want %+v", again, err, first)
	}
	if e.has("net create") || e.has("ctr create") {
		t.Fatalf("a second Create built objects: %v", e.calls)
	}
}

func TestCreateRejectsWhatItCannotRun(t *testing.T) {
	b := newTestBackend(t, newFake(), okCtl())
	if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: "probe"}); err == nil {
		t.Fatal("kind probe accepted")
	}
	for _, kind := range []string{backend.KindLab, backend.KindExam} {
		if _, err := b.Create(context.Background(), backend.Spec{Kind: kind}); err == nil {
			t.Fatalf("nil id accepted for %s", kind)
		}
	}
}

func TestDestroy(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	inst, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab})
	if err != nil {
		t.Fatal(err)
	}
	name := "dojo-m-" + id.String()
	e.calls = nil
	if err := b.Destroy(context.Background(), inst); err != nil {
		t.Fatal(err)
	}
	want := []string{"ctr inspect " + name, "net disconnect " + name + " runnerself", "ctr remove " + name, "net remove " + name, "vol inspect " + name + "-disk", "vol inspect " + name + "-state"}
	paths := []string{"etc", "var", "srv", "home", "root", "opt", "usr-local"}
	for _, p := range paths {
		want = append(want, "vol inspect "+name+"-"+p)
	}
	want = append(want, "vol remove "+name+"-state")
	for _, p := range paths {
		want = append(want, "vol remove "+name+"-"+p)
	}
	if strings.Join(e.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %v", e.calls)
	}
	if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
		t.Fatalf("leftovers after Destroy: %v %v %v", e.nets, e.vols, e.ctrs)
	}
	if err := b.Destroy(context.Background(), inst); err != nil {
		t.Fatalf("second Destroy = %v, want nil", err)
	}
}

func TestDestroyReportsARealFailure(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	inst, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab})
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("active endpoints")
	e.removeErr["net"] = boom
	if err := b.Destroy(context.Background(), inst); !errors.Is(err, boom) {
		t.Fatalf("Destroy = %v, want %v", err, boom)
	}
	if len(e.vols) != 0 {
		t.Fatal("the volume was skipped after a network failure")
	}
}

func TestList(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab}); err != nil {
		t.Fatal(err)
	}
	e.ctrs["dojo-m-probe-x"] = &docker.ContainerInfo{ID: "p"}
	e.ctrs["dojo-m-probe-x"].Config.Labels = map[string]string{"dojo.scope": "dojo-it", "dojo.kind": "probe", "dojo.machine": uuid.NewString()} // a valid id: only the kind label rules it out
	e.ctrs["dojo-m-bad"] = &docker.ContainerInfo{ID: "b"}
	e.ctrs["dojo-m-bad"].Config.Labels = map[string]string{"dojo.scope": "dojo-it", "dojo.kind": "lab", "dojo.machine": "not-a-uuid"}
	got, err := b.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].MachineID != id || got[0].PrivateIP != "10.213.0.3" || got[0].Kind != backend.KindLab || got[0].InstanceID != "cid-dojo-m-"+id.String() {
		t.Fatalf("List = %+v", got)
	}
	if !e.has("ctr list dojo.scope=dojo-it") {
		t.Fatalf("list was not filtered by scope: %v", e.calls)
	}
}

func TestExecGoesOverTheControlSSH(t *testing.T) {
	c := &fakeCtl{steps: []func(execCall) (control.Result, error){ok("hi")}}
	b := newTestBackend(t, newFake(), c)
	id := uuid.New()
	res, err := b.Exec(context.Background(), backend.Instance{MachineID: id, PrivateIP: "10.213.0.3"}, backend.ExecRequest{Script: []byte("echo hi"), Timeout: 7e9})
	if err != nil || string(res.Output) != "hi" {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if got := c.calls[0]; got.addr != "10.213.0.3:22" || got.id != id.String() || got.script != "echo hi" || got.timeout != 7e9 {
		t.Fatalf("call = %+v", got)
	}
}

func TestNameAndAssign(t *testing.T) {
	b := newTestBackend(t, newFake(), okCtl())
	if b.Name() != "container" || b.Assign(context.Background(), backend.Instance{}, backend.Owner{}) != nil {
		t.Fatal("Name or Assign wrong")
	}
}

func examMachine(t *testing.T, e *fakeEngine, b *Backend) (backend.Instance, string) {
	t.Helper()
	inst, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindExam})
	if err != nil {
		t.Fatal(err)
	}
	return inst, machineName(inst.MachineID)
}

func TestCreateMakesSevenLabeledVolumes(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	_, name := examMachine(t, e, b)
	want := map[string]string{"etc": "/etc", "var": "/var", "srv": "/srv", "home": "/home", "root": "/root", "opt": "/opt", "usr-local": "/usr/local"}
	if len(e.vols) != 7 {
		t.Fatalf("volumes = %v", e.vols)
	}
	for suffix, path := range want {
		l := e.volLabels[name+"-"+suffix]
		if l["dojo.path"] != path || l["dojo.scope"] != "dojo-it" || l["dojo.kind"] != "exam" {
			t.Errorf("%s labels = %v", suffix, l)
		}
	}
}

func TestStop(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	inst, name := examMachine(t, e, b)
	ctx := context.Background()
	if err := b.Stop(ctx, inst); err != nil || e.ctrs[name].State.Running {
		t.Fatalf("Stop = %v, running %v", err, e.ctrs[name].State.Running)
	}
	if err := b.Stop(ctx, inst); err != nil {
		t.Fatalf("second Stop = %v", err)
	}
	if err := b.Stop(ctx, backend.Instance{MachineID: uuid.New()}); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Stop of a missing machine = %v", err)
	}
	e.ctrs[name].Config.Labels = map[string]string{"dojo.scope": "other"}
	if err := b.Stop(ctx, inst); err == nil || !strings.Contains(err.Error(), "another scope") {
		t.Fatalf("Stop of a foreign machine = %v", err)
	}
}

func TestDetachDisk(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	ctx := context.Background()
	inst, name := examMachine(t, e, b)
	if _, err := b.DetachDisk(ctx, inst); !errors.Is(err, backend.ErrNotStopped) {
		t.Fatalf("DetachDisk of a running machine = %v", err)
	}
	if e.vols[name+"-disk"] {
		t.Fatal("a marker was made for a running machine")
	}
	if err := b.Stop(ctx, inst); err != nil {
		t.Fatal(err)
	}
	d, err := b.DetachDisk(ctx, inst)
	if err != nil || d.ID != inst.MachineID.String() || d.DetachedAt.IsZero() {
		t.Fatalf("DetachDisk = %+v, %v", d, err)
	}
	l := e.volLabels[name+"-disk"]
	if l["dojo.scope"] != "dojo-it" || l["dojo.machine"] != inst.MachineID.String() || l["dojo.disk"] != "detached" {
		t.Fatalf("marker labels = %v", l)
	}
	if n := e.count("vol create " + name + "-disk"); n != 1 {
		t.Fatal("marker created", n)
	}
	if d2, err := b.DetachDisk(ctx, inst); err != nil || d2 != d || e.count("vol create "+name+"-disk") != 1 {
		t.Fatalf("second DetachDisk = %+v, %v", d2, err)
	}
	lab, err := b.Create(ctx, backend.Spec{ID: uuid.New(), Kind: backend.KindLab})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctx, lab); err != nil {
		t.Fatal(err)
	}
	if _, err := b.DetachDisk(ctx, lab); !errors.Is(err, backend.ErrKindMismatch) {
		t.Fatalf("DetachDisk of a lab = %v", err)
	}
	if _, err := b.DetachDisk(ctx, backend.Instance{MachineID: uuid.New()}); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("DetachDisk of a missing machine = %v", err)
	}
}

func TestDestroyKeepsADetachedDisk(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	ctx := context.Background()
	inst, name := examMachine(t, e, b)
	if err := b.Stop(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := b.DetachDisk(ctx, inst); err != nil {
		t.Fatal(err)
	}
	e.calls = nil
	if err := b.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if len(e.ctrs) != 0 || len(e.nets) != 0 || len(e.vols) != 8 || !e.vols[name+"-disk"] || e.has("vol remove") {
		t.Fatalf("after Destroy: ctrs %v nets %v vols %v calls %v", e.ctrs, e.nets, e.vols, e.calls)
	}
	// The sweep a second Create makes goes through remove() too, and keeps the disk as well.
	if err := b.remove(ctx, name); err != nil || len(e.vols) != 8 {
		t.Fatalf("remove = %v, vols %v", err, e.vols)
	}
}

func TestDeleteDisk(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	ctx := context.Background()
	inst, name := examMachine(t, e, b)
	disk := backend.Disk{ID: inst.MachineID.String()}
	if err := b.DeleteDisk(ctx, disk); !errors.Is(err, backend.ErrInUse) {
		t.Fatalf("DeleteDisk while running = %v", err)
	}
	if err := b.Stop(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := b.DetachDisk(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteDisk(ctx, disk); !errors.Is(err, backend.ErrInUse) || len(e.vols) != 8 {
		t.Fatalf("DeleteDisk while the stopped container exists = %v, vols %v", err, e.vols)
	}
	if err := b.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteDisk(ctx, disk); err != nil || len(e.vols) != 0 {
		t.Fatalf("DeleteDisk = %v, vols %v", err, e.vols)
	}
	if err := b.DeleteDisk(ctx, disk); err != nil {
		t.Fatalf("second DeleteDisk = %v", err)
	}
	if err := b.DeleteDisk(ctx, backend.Disk{ID: "nope"}); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("DeleteDisk of a bad id = %v", err)
	}
	// A machine never detached: its leftovers go once the container is gone.
	own := map[string]string{"dojo.scope": "dojo-it", "dojo.machine": inst.MachineID.String()}
	e.vols[name+"-etc"], e.volLabels[name+"-etc"] = true, map[string]string{"dojo.scope": "dojo-it", "dojo.machine": inst.MachineID.String(), "dojo.path": "/etc"}
	e.vols[name+"-state"], e.volLabels[name+"-state"] = true, own
	if err := b.DeleteDisk(ctx, disk); err != nil || len(e.vols) != 0 {
		t.Fatalf("DeleteDisk of leftovers = %v, vols %v", err, e.vols)
	}
}

func TestListDisks(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	ctx := context.Background()
	inst, _ := examMachine(t, e, b)
	if d, err := b.ListDisks(ctx); err != nil || len(d) != 0 {
		t.Fatalf("ListDisks before a detach = %+v, %v", d, err)
	}
	if err := b.Stop(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := b.DetachDisk(ctx, inst); err != nil {
		t.Fatal(err)
	}
	e.vols["dojo-m-x-disk"], e.volLabels["dojo-m-x-disk"] = true, map[string]string{"dojo.scope": "other", "dojo.machine": uuid.NewString(), "dojo.disk": "detached"}
	d, err := b.ListDisks(ctx)
	if err != nil || len(d) != 1 || d[0].ID != inst.MachineID.String() || d[0].DetachedAt.IsZero() {
		t.Fatalf("ListDisks = %+v, %v", d, err)
	}
	if !e.has("vol list dojo.scope=dojo-it,dojo.disk=detached") {
		t.Fatalf("calls = %v", e.calls)
	}
}

func TestProbe(t *testing.T) {
	tests := []struct {
		name    string
		exit    int
		wantErr string
	}{{"cgroup2 writable", 0, ""}, {"cgroup2 read-only", 1, "writable-cgroups"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newFake()
			e.exitCode = tt.exit
			b := newTestBackend(t, e, okCtl())
			err := b.Probe(context.Background())
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Probe = %v, want %q", err, tt.wantErr)
			}
			if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
				t.Fatalf("the probe left objects: %v %v %v", e.nets, e.vols, e.ctrs)
			}
			s := e.specs[0]
			if s.Image != "dojo-lab:local" || s.Memory != 1<<30 || len(s.Cmd) == 0 || s.Labels["dojo.kind"] != "probe" || s.Labels["dojo.scope"] != "dojo-it" {
				t.Fatalf("probe spec = %+v", s)
			}
		})
	}
}

func foreign(running bool) *docker.ContainerInfo {
	ci := &docker.ContainerInfo{ID: "other"}
	ci.State.Running = running
	ci.Config.Labels = map[string]string{"dojo.scope": "another-lane"}
	return ci
}

func noRemoves(t *testing.T, e *fakeEngine) {
	t.Helper()
	for _, p := range []string{"ctr remove", "net remove", "vol remove", "net disconnect"} {
		if e.has(p) {
			t.Fatalf("%q ran against another scope's machine: %v", p, e.calls)
		}
	}
}

func TestCreateRefusesAnotherScope(t *testing.T) {
	for _, running := range []bool{true, false} {
		e := newFake()
		id := uuid.New()
		e.ctrs[machineName(id)] = foreign(running)
		b := newTestBackend(t, e, okCtl())
		inst, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab})
		if err == nil || !strings.Contains(err.Error(), "another scope") || inst != (backend.Instance{}) {
			t.Fatalf("running=%v: Create = %+v, %v", running, inst, err)
		}
		noRemoves(t, e)
		if e.has("net create") || e.has("ctr create") {
			t.Fatalf("running=%v: built objects: %v", running, e.calls)
		}
	}
}

func TestDestroyChecksTheScope(t *testing.T) {
	e := newFake()
	id := uuid.New()
	e.ctrs[machineName(id)] = foreign(true)
	b := newTestBackend(t, e, okCtl())
	if err := b.Destroy(context.Background(), backend.Instance{MachineID: id}); err == nil || !strings.Contains(err.Error(), "another scope") {
		t.Fatalf("Destroy = %v", err)
	}
	noRemoves(t, e)
	if len(e.ctrs) != 1 {
		t.Fatal("the foreign container was removed")
	}
	// Not found is done, and still clears a network and volume an earlier attempt left.
	id2 := uuid.New()
	e.vols[machineName(id2)+"-state"], e.volLabels[machineName(id2)+"-state"] = true, map[string]string{"dojo.scope": "dojo-it", "dojo.machine": id2.String()}
	if err := b.Destroy(context.Background(), backend.Instance{MachineID: id2}); err != nil || len(e.vols) != 0 {
		t.Fatalf("Destroy of a missing container = %v, vols %v", err, e.vols)
	}
}

func TestConcurrentCreatesShareOneMachine(t *testing.T) {
	e := newFake()
	e.delay = 30 * time.Millisecond
	b := newTestBackend(t, e, okCtl())
	spec := backend.Spec{ID: uuid.New(), Kind: backend.KindLab}
	var wg sync.WaitGroup
	insts, errs := make([]backend.Instance, 2), make([]error, 2)
	for i := range insts {
		wg.Add(1)
		go func() { defer wg.Done(); insts[i], errs[i] = b.Create(context.Background(), spec) }()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || insts[0] != insts[1] {
		t.Fatalf("results = %+v %v / %+v %v", insts[0], errs[0], insts[1], errs[1])
	}
	if e.count("ctr create") != 1 || len(e.ctrs) != 1 || len(e.nets) != 1 || len(e.vols) != 7 {
		t.Fatalf("the loser disturbed the winner: creates=%d ctrs=%d nets=%d vols=%d", e.count("ctr create"), len(e.ctrs), len(e.nets), len(e.vols))
	}
}

func TestCleanupSurvivesACancelledCall(t *testing.T) {
	e := newFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.onStart = cancel // the caller gives up while the machine boots
	c := &fakeCtl{steps: []func(execCall) (control.Result, error){fail(errors.New("refused"))}}
	b := newTestBackend(t, e, c)
	if _, err := b.Create(ctx, backend.Spec{ID: uuid.New(), Kind: backend.KindLab}); err == nil {
		t.Fatal("Create succeeded")
	}
	if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
		t.Fatalf("a cancelled Create left objects: %v %v %v", e.nets, e.vols, e.ctrs)
	}
}

func TestLimitsBound(t *testing.T) {
	tests := []struct {
		name    string
		exit    int
		want    bool
		wantErr string
	}{
		{"write refused (nsdelegate)", limitsBoundExit, true, ""},
		{"write accepted", limitsWritableExit, false, ""},
		{"pids.max missing", limitsMissingExit, false, "no readable"},
		{"old unknown-failure code", 21, false, "exited 21"},
		{"shell not found", 127, false, "exited 127"},
		{"killed", 137, false, "exited 137"},
		{"old not-bound code", 1, false, "exited 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newFake()
			e.exitCode = tt.exit
			b := newTestBackend(t, e, okCtl())
			got, err := b.LimitsBound(context.Background())
			if got != tt.want || (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("LimitsBound = %v, %v, want %v, %q", got, err, tt.want, tt.wantErr)
			}
			if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
				t.Fatalf("the check left objects: %v %v %v", e.nets, e.vols, e.ctrs)
			}
			if c := e.specs[0].Cmd; len(c) != 3 || c[2] != limitsScript {
				t.Fatalf("cmd = %v", c)
			}
		})
	}
}

// TestLimitsScript runs the real script against a directory standing in for /sys/fs/cgroup.
func TestLimitsScript(t *testing.T) {
	run := func(t *testing.T, dir string) int {
		t.Helper()
		err := exec.Command("sh", "-c", limitsScript, "sh", dir).Run()
		if err == nil {
			return 0
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return ee.ExitCode()
	}
	t.Run("file missing", func(t *testing.T) {
		if got := run(t, t.TempDir()); got != limitsMissingExit {
			t.Fatalf("exit = %d, want %d", got, limitsMissingExit)
		}
	})
	t.Run("non-numeric control", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte("max\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := run(t, dir); got != limitsMissingExit {
			t.Fatalf("exit = %d, want %d", got, limitsMissingExit)
		}
	})
	t.Run("write permitted restores the value", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "pids.max")
		if err := os.WriteFile(f, []byte("512\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := run(t, dir); got != limitsWritableExit {
			t.Fatalf("exit = %d, want %d", got, limitsWritableExit)
		}
		if b, _ := os.ReadFile(f); strings.TrimSpace(string(b)) != "512" {
			t.Fatalf("pids.max = %q, want 512 restored", b)
		}
	})
	t.Run("write refused", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file modes")
		}
		dir := t.TempDir()
		f := filepath.Join(dir, "pids.max")
		if err := os.WriteFile(f, []byte("512\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		if got := run(t, dir); got != limitsBoundExit {
			t.Fatalf("exit = %d, want %d", got, limitsBoundExit)
		}
	})
}

func TestProbeCleanupSurvivesACancelledCall(t *testing.T) {
	e := newFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.onStart = cancel
	e.exitCode = 1 // the probe fails after its caller is gone: the cleanup must still run
	b := newTestBackend(t, e, okCtl())
	if err := b.Probe(ctx); err == nil {
		t.Fatal("Probe succeeded")
	}
	if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
		t.Fatalf("a cancelled Probe left objects: %v %v %v", e.nets, e.vols, e.ctrs)
	}
}

func TestSystemdStates(t *testing.T) {
	tests := []struct {
		out     string
		wantErr bool
	}{{"running\n", false}, {"degraded\n", false}, {"some warning\ndegraded\n", false}, {"starting\n", true}, {"maintenance\n", true}, {"", true}}
	for _, tt := range tests {
		c := &fakeCtl{steps: []func(execCall) (control.Result, error){ok(""), ok(tt.out)}}
		b := newTestBackend(t, newFake(), c)
		_, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab})
		if (err != nil) != tt.wantErr {
			t.Fatalf("output %q: err = %v", tt.out, err)
		}
	}
}

func TestWritableCgroupPattern(t *testing.T) {
	re := regexp.MustCompile(cgroupPattern)
	tests := []struct {
		name, line string
		want       bool
	}{
		{"rw cgroup2", "35 30 0:28 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw", true},
		{"rw with options after", "35 30 0:28 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:5 - cgroup2 cgroup rw,nsdelegate,memory_recursiveprot", true},
		{"bare rw options", "35 30 0:28 / /sys/fs/cgroup rw - cgroup2 cgroup rw", true},
		{"bare rw with optional fields", "35 30 0:28 / /sys/fs/cgroup rw shared:5 master:2 - cgroup2 cgroup rw", true},
		{"rw-prefixed word", "35 30 0:28 / /sys/fs/cgroup rwx - cgroup2 cgroup rw", false},
		{"ro cgroup2", "35 30 0:28 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw", false},
		{"ro superblock", "35 30 0:28 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup ro", false},
		{"cgroup v1 type", "35 30 0:28 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup cgroup rw,cpu", false},
		{"tmpfs on the path", "35 30 0:28 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - tmpfs tmpfs rw", false},
		{"sub-path mount", "36 35 0:29 / /sys/fs/cgroup/unified rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw", false},
		{"other mount only", "30 22 0:25 / /sys rw,nosuid,nodev,noexec,relatime - sysfs sysfs rw", false},
	}
	for _, tt := range tests {
		if got := re.MatchString(tt.line); got != tt.want {
			t.Errorf("%s: match = %v, want %v", tt.name, got, tt.want)
		}
	}
	if writableCgroup[2] != cgroupPattern {
		t.Fatal("the probe command does not use the tested pattern")
	}
}

func TestDefaultWaits(t *testing.T) {
	key, seed := testKeys(t)
	b, err := New(newFake(), okCtl(), Config{Scope: "s", Image: "i", Self: "me", ControlKey: key, HostSeed: seed})
	if err != nil || b.cfg.Poll != 500*time.Millisecond || b.cfg.SSHWait != 120*time.Second || b.cfg.SystemdWait != 60*time.Second ||
		b.cfg.CheckerImage != "dojo-checker:local" || b.cfg.CheckerWait != 30*time.Second {
		t.Fatalf("waits = %+v, %v", b.cfg, err)
	}
}

func TestLocksAreDroppedWhenIdle(t *testing.T) {
	e := newFake()
	e.delay = 5 * time.Millisecond
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab})
		}()
		go func() { defer wg.Done(); _ = b.Destroy(context.Background(), backend.Instance{MachineID: id}) }()
	}
	wg.Wait()
	for range 3 {
		if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.New(), Kind: backend.KindLab}); err != nil {
			t.Fatal(err)
		}
	}
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	if len(b.locks) != 0 {
		t.Fatalf("%d lock entries left after every call returned", len(b.locks))
	}
}

func TestDestroyWaitsForAnInFlightCreate(t *testing.T) {
	e := newFake()
	started, release := make(chan struct{}), make(chan struct{})
	e.onStart = func() { close(started); <-release }
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	created := make(chan error, 1)
	go func() {
		_, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab})
		created <- err
	}()
	<-started
	e.mu.Lock()
	before := e.count("ctr remove")
	e.mu.Unlock()
	destroyed := make(chan error, 1)
	go func() { destroyed <- b.Destroy(context.Background(), backend.Instance{MachineID: id}) }()
	time.Sleep(100 * time.Millisecond)
	e.mu.Lock()
	during := e.count("ctr remove")
	e.mu.Unlock()
	if during != before {
		t.Fatal("Destroy ran while Create was still building the machine")
	}
	close(release)
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	if err := <-destroyed; err != nil {
		t.Fatal(err)
	}
	if len(e.nets) != 0 || len(e.vols) != 0 || len(e.ctrs) != 0 {
		t.Fatalf("Destroy after Create left objects: %v %v %v", e.nets, e.vols, e.ctrs)
	}
}

func TestLockEntryOutlivesItsWaiters(t *testing.T) {
	b := newTestBackend(t, newFake(), okCtl())
	id := uuid.New()
	unlock1 := b.lock(id)
	acquired, hold, third := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { u := b.lock(id); close(acquired); <-hold; u() }()
	for { // the second caller is counted before it waits
		b.lockMu.Lock()
		n := 0
		if l := b.locks[id]; l != nil {
			n = l.refs
		}
		b.lockMu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	unlock1()
	<-acquired
	go func() { u := b.lock(id); close(third); u() }()
	select {
	case <-third:
		t.Fatal("a third caller got the id while the second held it: the entry was dropped under its waiter")
	case <-time.After(100 * time.Millisecond):
	}
	close(hold)
	<-third
}

func TestWriteFileGoesOverTheControlSSH(t *testing.T) {
	c := &fakeCtl{steps: []func(execCall) (control.Result, error){ok("")}}
	b := newTestBackend(t, newFake(), c)
	id := uuid.New()
	err := b.WriteFile(context.Background(), backend.Instance{MachineID: id, PrivateIP: "10.213.0.3"}, "/usr/local/lib/dojo/learner.pub", []byte("k\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.writes) != 1 || c.writes[0].addr != "10.213.0.3:22" || c.writes[0].id != id.String() || c.writes[0].path != "/usr/local/lib/dojo/learner.pub" || c.writes[0].data != "k\n" {
		t.Fatalf("writes = %+v", c.writes)
	}
}

func TestReapplyLimits(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab}); err != nil {
		t.Fatal(err)
	}
	if err := b.ReapplyLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := docker.Update{Memory: 1 << 30, PidsLimit: 512, NanoCPUs: 1e9}
	if len(e.updates) != 1 || e.updates[0].id != "cid-dojo-m-"+id.String() || e.updates[0].u != want {
		t.Fatalf("updates = %+v", e.updates)
	}
}

func TestReapplyLimitsSkipsAVanishedMachineAndTriesTheRest(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for _, id := range ids {
		if _, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindLab}); err != nil {
			t.Fatal(err)
		}
	}
	gone, broken := "cid-dojo-m-"+ids[0].String(), "cid-dojo-m-"+ids[1].String()
	e.updateErr = map[string]error{gone: &docker.APIError{Status: http.StatusNotFound}, broken: errors.New("daemon hiccup")}
	err := b.ReapplyLimits(context.Background())
	if err == nil || !strings.Contains(err.Error(), "daemon hiccup") || !strings.Contains(err.Error(), ids[1].String()) {
		t.Fatalf("err = %v, want the plain failure joined", err)
	}
	if strings.Contains(err.Error(), ids[0].String()) {
		t.Fatalf("a vanished machine was reported: %v", err)
	}
	if len(e.updates) != 3 {
		t.Fatalf("updates = %d, want all 3 attempted", len(e.updates))
	}
}

// lock takes id's lock without a context.
func (b *Backend) lock(id uuid.UUID) (unlock func()) {
	unlock, _ = b.lockCtx(context.Background(), id)
	return unlock
}
