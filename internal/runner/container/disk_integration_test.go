//go:build integration

package container

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

func TestExamDisks(t *testing.T) {
	if os.Getenv(insideEnv) != "" {
		t.Skip("runs inside the throwaway runner container")
	}
	runInsideRunner(t, "TestInsideRunnerDisks", 10*time.Minute)
}

func insideBackend(t *testing.T) (*Backend, *docker.Client, string) {
	t.Helper()
	scope := os.Getenv("DOJO_SCOPE")
	self, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, control.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	dc := docker.New("/var/run/docker.sock")
	be, err := NewDocker(dc, Config{Scope: scope, Image: "dojo-lab:local", CheckerImage: "dojo-checker:local", Self: self, ControlKey: key, HostSeed: seed})
	if err != nil {
		t.Fatal(err)
	}
	return be, dc, scope
}

// stateFiles writes one file on each state volume and flushes it.
func stateFiles(ctx context.Context, t *testing.T, be *Backend, inst backend.Instance) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("set -e\n")
	for _, p := range docker.StatePaths {
		sb.WriteString("echo kept-" + inst.MachineID.String()[:8] + " > " + p + "/dojo-it-marker\n")
	}
	sb.WriteString("sync\n")
	run(ctx, t, be, inst, sb.String())
}

// readState starts a throwaway container on the machine's seven volumes and reports whether every file
// stateFiles wrote is still there; the container and its network are removed before it returns.
func readState(ctx context.Context, t *testing.T, be *Backend, dc *docker.Client, scope string, id uuid.UUID) bool {
	t.Helper()
	name := "dojo-m-rd-" + uuid.NewString()[:8]
	labels := map[string]string{"dojo.scope": scope, "dojo.machine": name, "dojo.kind": "reader"}
	if err := be.network(ctx, name, labels); err != nil {
		t.Fatal(err)
	}
	defer func() { // a stopped container still holds its volumes, so it goes before the caller deletes them
		bg := context.Background()
		_ = dc.ContainerRemove(bg, name)
		_ = dc.NetworkRemove(bg, name)
	}()
	var vols []docker.VolumeMount
	var sb strings.Builder
	for _, p := range docker.StatePaths {
		vols = append(vols, docker.VolumeMount{Name: volumeName(machineName(id), p), Path: p})
		sb.WriteString("[ \"$(cat " + p + "/dojo-it-marker)\" = kept-" + id.String()[:8] + " ] && ")
	}
	cid, err := dc.ContainerCreate(ctx, docker.MachineSpec{Name: name, Image: "dojo-lab:local", Network: name, Volumes: vols,
		Memory: 128 << 20, PidsLimit: 64, NanoCPUs: 5e8, Labels: labels, Cmd: []string{"sh", "-c", sb.String() + "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := dc.ContainerStart(ctx, cid); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		ci, err := dc.ContainerInspect(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if ci.State.Status == "exited" {
			return ci.State.ExitCode == 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the reader container never exited")
	return false
}

func volumesOf(ctx context.Context, t *testing.T, dc *docker.Client, id uuid.UUID) map[string]docker.Volume {
	t.Helper()
	l, err := dc.VolumeList(ctx, "dojo.machine="+id.String())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]docker.Volume{}
	for _, v := range l {
		out[v.Name] = v
	}
	return out
}

func TestInsideRunnerDisks(t *testing.T) {
	if os.Getenv(insideEnv) == "" {
		t.Skip("runs only inside TestExamDisks' container")
	}
	be, dc, scope := insideBackend(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	create := func() (backend.Instance, string) {
		id := uuid.New()
		t.Cleanup(func() {
			bg := context.Background()
			_ = be.Destroy(bg, backend.Instance{MachineID: id})
			_ = be.DeleteDisk(bg, backend.Disk{ID: id.String()})
		})
		started := time.Now()
		inst, err := be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindExam})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		t.Logf("exam machine boot with seven volumes: %s", time.Since(started).Round(time.Millisecond))
		return inst, machineName(id)
	}

	t.Run("a machine has seven labeled volumes", func(t *testing.T) {
		inst, name := create()
		vols := volumesOf(ctx, t, dc, inst.MachineID)
		if len(vols) != 7 {
			t.Fatalf("volumes = %v", vols)
		}
		for _, p := range docker.StatePaths {
			v, ok := vols[volumeName(name, p)]
			if !ok || v.Labels["dojo.path"] != p || v.Labels["dojo.scope"] != scope {
				t.Errorf("volume for %s = %+v", p, v)
			}
		}
		out := run(ctx, t, be, inst, "for p in /etc /var /srv /home /root /opt /usr/local; do grep -c \" $p \" /proc/self/mountinfo; done | tr -d '\\n'")
		if out != "1111111" {
			t.Errorf("mounts = %q", out)
		}
	})

	// R72's flagged assumption: removing a stopped container keeps its named volumes and their content.
	t.Run("removing a stopped container keeps its named volumes", func(t *testing.T) {
		inst, name := create()
		stateFiles(ctx, t, be, inst)
		stopped := time.Now()
		if err := be.Stop(ctx, inst); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		t.Logf("clean stop: %s", time.Since(stopped).Round(time.Millisecond))
		ci, err := dc.ContainerInspect(ctx, name)
		if err != nil || ci.State.Running {
			t.Fatalf("after Stop: %+v, %v", ci.State, err)
		}
		if err := dc.ContainerRemove(ctx, name); err != nil { // the daemon's own remove, not the backend's
			t.Fatalf("remove the stopped container: %v", err)
		}
		if _, err := dc.ContainerInspect(ctx, name); !errors.Is(err, docker.ErrNotFound) {
			t.Fatalf("container still there: %v", err)
		}
		for _, p := range docker.StatePaths {
			if _, err := dc.VolumeInspect(ctx, volumeName(name, p)); err != nil {
				t.Errorf("volume %s after the container was removed: %v", p, err)
			}
		}
		if !readState(ctx, t, be, dc, scope, inst.MachineID) {
			t.Error("a file written before the stop is gone from a volume")
		}
	})

	t.Run("detach, destroy, list and delete", func(t *testing.T) {
		inst, name := create()
		if _, err := be.DetachDisk(ctx, inst); !errors.Is(err, backend.ErrNotStopped) {
			t.Fatalf("DetachDisk of a running machine = %v", err)
		}
		stateFiles(ctx, t, be, inst)
		if err := be.Stop(ctx, inst); err != nil {
			t.Fatal(err)
		}
		if err := be.Stop(ctx, inst); err != nil {
			t.Fatalf("second Stop: %v", err)
		}
		d, err := be.DetachDisk(ctx, inst)
		if err != nil || d.ID != inst.MachineID.String() || time.Since(d.DetachedAt) > time.Hour || d.DetachedAt.IsZero() {
			t.Fatalf("DetachDisk = %+v, %v", d, err)
		}
		if again, err := be.DetachDisk(ctx, inst); err != nil || again != d {
			t.Fatalf("second DetachDisk = %+v, %v", again, err)
		}
		if err := be.DeleteDisk(ctx, d); !errors.Is(err, backend.ErrInUse) {
			t.Fatalf("DeleteDisk while the stopped container exists = %v", err)
		}
		if err := be.Destroy(ctx, inst); err != nil {
			t.Fatalf("Destroy: %v", err)
		}
		if _, err := dc.ContainerInspect(ctx, name); !errors.Is(err, docker.ErrNotFound) {
			t.Errorf("container left: %v", err)
		}
		if vols := volumesOf(ctx, t, dc, inst.MachineID); len(vols) != 8 {
			t.Fatalf("after Destroy of a detached machine: %d volumes, want 7 and the marker", len(vols))
		}
		if !readState(ctx, t, be, dc, scope, inst.MachineID) {
			t.Error("the detached disk lost a file")
		}
		l, err := be.ListDisks(ctx)
		if err != nil || len(l) != 1 || l[0].ID != d.ID || !l[0].DetachedAt.Equal(d.DetachedAt) {
			t.Fatalf("ListDisks = %+v, %v", l, err)
		}
		if err := be.DeleteDisk(ctx, d); err != nil {
			t.Fatalf("DeleteDisk: %v", err)
		}
		if err := be.DeleteDisk(ctx, d); err != nil {
			t.Fatalf("second DeleteDisk: %v", err)
		}
		if vols := volumesOf(ctx, t, dc, inst.MachineID); len(vols) != 0 {
			t.Errorf("volumes left after DeleteDisk: %v", vols)
		}
		if l, err := be.ListDisks(ctx); err != nil || len(l) != 0 {
			t.Errorf("ListDisks after DeleteDisk = %+v, %v", l, err)
		}
	})

	t.Run("a detached disk refuses Create and a foreign volume refuses DeleteDisk", func(t *testing.T) {
		inst, name := create()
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
		if _, err := be.Create(ctx, backend.Spec{ID: inst.MachineID, Kind: backend.KindExam}); !errors.Is(err, backend.ErrDiskDetached) {
			t.Fatalf("Create over a detached disk = %v", err)
		}
		if vols := volumesOf(ctx, t, dc, inst.MachineID); len(vols) != 8 {
			t.Fatalf("after the refused Create: %d volumes, want 7 and the marker", len(vols))
		}
		etc := volumeName(name, "/etc")
		if err := dc.VolumeRemove(ctx, etc); err != nil {
			t.Fatal(err)
		}
		if err := dc.VolumeCreate(ctx, etc, map[string]string{"dojo.scope": scope + "-other", "dojo.machine": inst.MachineID.String(), "dojo.path": "/etc"}); err != nil {
			t.Fatal(err)
		}
		if err := be.DeleteDisk(ctx, d); !errors.Is(err, ErrForeign) {
			t.Fatalf("DeleteDisk with a foreign volume = %v", err)
		}
		if n := len(volumesOf(ctx, t, dc, inst.MachineID)); n != 8 {
			t.Fatalf("after the refused DeleteDisk: %d volumes, want 8", n)
		}
		if err := dc.VolumeRemove(ctx, etc); err != nil {
			t.Fatal(err)
		}
		if err := be.DeleteDisk(ctx, d); err != nil {
			t.Fatalf("DeleteDisk after the foreign volume went: %v", err)
		}
	})

	t.Run("a machine never detached loses its volumes on Destroy", func(t *testing.T) {
		inst, _ := create()
		if err := be.DeleteDisk(ctx, backend.Disk{ID: inst.MachineID.String()}); !errors.Is(err, backend.ErrInUse) {
			t.Fatalf("DeleteDisk of a running machine = %v", err)
		}
		if err := be.Destroy(ctx, inst); err != nil {
			t.Fatal(err)
		}
		if vols := volumesOf(ctx, t, dc, inst.MachineID); len(vols) != 0 {
			t.Errorf("volumes left: %v", vols)
		}
	})

	t.Run("a lab cannot be detached", func(t *testing.T) {
		id := uuid.New()
		t.Cleanup(func() { _ = be.Destroy(context.Background(), backend.Instance{MachineID: id}) })
		lab, err := be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindLab})
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Stop(ctx, lab); err != nil {
			t.Fatal(err)
		}
		if _, err := be.DetachDisk(ctx, lab); !errors.Is(err, backend.ErrKindMismatch) {
			t.Fatalf("DetachDisk of a lab = %v", err)
		}
	})
}
