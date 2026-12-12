//go:build integration

package container

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

func TestReapLeakedCheckers(t *testing.T) {
	if os.Getenv(insideEnv) != "" {
		t.Skip("runs inside the throwaway runner container")
	}
	runInsideRunner(t, "TestInsideRunnerReapCheckers", 10*time.Minute)
}

func TestInsideRunnerReapCheckers(t *testing.T) {
	if os.Getenv(insideEnv) == "" {
		t.Skip("runs only inside TestReapLeakedCheckers' container")
	}
	be, dc, scope := insideBackend(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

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
	evidence, err := be.evidence(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	// A teardown that never ran: a live checker with its network and keys volume.
	cid := uuid.New()
	leak := machineName(cid)
	t.Cleanup(func() { _ = be.removeChecker(context.Background(), leak) })
	if _, err := be.startChecker(ctx, id, cid, evidence, func() {}); err != nil {
		t.Fatalf("startChecker: %v", err)
	}
	// A network and keys volume whose container is long gone, and another scope's checker volume.
	half := uuid.New()
	halfName := machineName(half)
	t.Cleanup(func() { _ = be.removeChecker(context.Background(), halfName) })
	hl := be.labels(half.String(), kindChecker)
	hl["dojo.disk"] = d.ID
	if err := be.network(ctx, halfName, hl); err != nil {
		t.Fatal(err)
	}
	if err := dc.VolumeCreate(ctx, halfName+"-keys", hl); err != nil {
		t.Fatal(err)
	}
	foreign := machineName(uuid.New()) + "-keys"
	t.Cleanup(func() { _ = dc.VolumeRemove(context.Background(), foreign) })
	if err := dc.VolumeCreate(ctx, foreign, map[string]string{"dojo.scope": scope + "-other", "dojo.machine": uuid.NewString(), "dojo.kind": kindChecker}); err != nil {
		t.Fatal(err)
	}
	want := []string{"container /" + leak, "network " + leak, "network " + halfName, "volume " + leak + "-keys", "volume " + halfName + "-keys"}
	sorted := func(l []string) []string { slices.Sort(l); return l }
	if got := sorted(checkerObjects(ctx, t, dc, scope)); !slices.Equal(got, sorted(slices.Clone(want))) {
		t.Fatalf("leaked objects = %v, want %v", got, want)
	}

	t.Run("young checkers are left", func(t *testing.T) {
		got, err := be.ReapCheckers(ctx, time.Now().Add(-10*time.Minute))
		if err != nil || len(got) != 0 {
			t.Fatalf("ReapCheckers = %v, %v", got, err)
		}
		if l := checkerObjects(ctx, t, dc, scope); len(l) != len(want) {
			t.Fatalf("objects = %v", l)
		}
	})

	t.Run("old checkers go, and only they", func(t *testing.T) {
		got, err := be.ReapCheckers(ctx, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if want := sorted([]string{leak, halfName}); !slices.Equal(sorted(got), want) {
			t.Fatalf("removed %v, want %v", got, want)
		}
		if l := checkerObjects(ctx, t, dc, scope); len(l) != 0 {
			t.Fatalf("left behind: %v", l)
		}
		if _, err := dc.ContainerInspect(ctx, leak); !errors.Is(err, docker.ErrNotFound) {
			t.Fatalf("checker container: %v", err)
		}
		if _, err := dc.VolumeInspect(ctx, foreign); err != nil {
			t.Fatalf("another scope's volume: %v", err)
		}
		if vols := volumesOf(ctx, t, dc, id); len(vols) != 8 {
			t.Fatalf("the disk has %d volumes, want 7 and the marker", len(vols))
		}
		if got, err := be.ReapCheckers(ctx, time.Now().Add(time.Minute)); err != nil || len(got) != 0 {
			t.Fatalf("second pass = %v, %v", got, err)
		}
	})
}
