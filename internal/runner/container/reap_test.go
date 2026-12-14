package container

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/docker"
)

var reapNow = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

// plant puts checker objects on the fake daemon, created age ago: c is the container, n the network, v the
// keys volume. It returns the checker's name.
func plant(e *fakeEngine, scope, parts string, age time.Duration) string {
	id := uuid.New()
	name := machineName(id)
	at := reapNow.Add(-age).Format(time.RFC3339Nano)
	l := map[string]string{"dojo.scope": scope, "dojo.machine": id.String(), "dojo.kind": kindChecker, "dojo.disk": uuid.NewString()}
	if strings.Contains(parts, "c") {
		ci := &docker.ContainerInfo{ID: "cid-" + name, Created: at}
		ci.Config.Labels = l
		e.ctrs[name] = ci
	}
	if strings.Contains(parts, "n") {
		e.nets = append(e.nets, docker.Network{ID: "id-" + name, Name: name, Internal: true, Labels: l, Created: at})
	}
	if strings.Contains(parts, "v") {
		e.vols[name+"-keys"], e.volLabels[name+"-keys"] = true, l
		if e.volAt == nil {
			e.volAt = map[string]string{}
		}
		e.volAt[name+"-keys"] = at
	}
	return name
}

func reap(t *testing.T, b *Backend) ([]string, error) {
	t.Helper()
	return b.ReapCheckers(context.Background(), reapNow.Add(-10*time.Minute))
}

func TestReapCheckersAgeBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		gone bool
	}{
		{"young", 9*time.Minute + 59*time.Second, false},
		{"exactly the cap", 10 * time.Minute, false},
		{"just over", 10*time.Minute + time.Second, true},
		{"old", 3 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFake()
			b := newTestBackend(t, e, okCtl())
			name := plant(e, "dojo-it", "cnv", tc.age)
			got, err := reap(t, b)
			if err != nil {
				t.Fatal(err)
			}
			if gone := len(got) == 1 && got[0] == name; gone != tc.gone || (tc.gone && len(leftovers(e)) != 0) || (!tc.gone && len(leftovers(e)) != 3) {
				t.Fatalf("removed %v, left %v", got, leftovers(e))
			}
		})
	}
}

func TestReapCheckersRemovesTheContainerFirst(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	name := plant(e, "dojo-it", "cnv", time.Hour)
	if _, err := reap(t, b); err != nil {
		t.Fatal(err)
	}
	c, n, v := e.index("ctr remove "+name), e.index("net remove "+name), e.index("vol remove "+name+"-keys")
	if c < 0 || n < c || v < n {
		t.Fatalf("order wrong: %v", e.calls)
	}
}

func TestReapCheckersLeavesOtherScopesAndUnlabeledObjectsAlone(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	plant(e, "other-scope", "cnv", time.Hour)
	// Right name, no labels: never touched by name alone.
	bare := machineName(uuid.New())
	e.ctrs[bare] = &docker.ContainerInfo{ID: "cid-" + bare, Created: reapNow.Add(-time.Hour).Format(time.RFC3339)}
	e.nets = append(e.nets, docker.Network{Name: bare, Created: reapNow.Add(-time.Hour).Format(time.RFC3339)})
	e.vols[bare+"-keys"], e.volLabels[bare+"-keys"] = true, map[string]string{}
	// Checker labels, but a name that is not the checker's own.
	odd := plant(e, "dojo-it", "n", time.Hour)
	e.nets[len(e.nets)-1].Name = "someone-elses-net"
	before := len(leftovers(e))
	got, err := reap(t, b)
	if err != nil || len(got) != 0 {
		t.Fatalf("removed %v, %v", got, err)
	}
	if after := len(leftovers(e)); after != before || e.has("net remove") || e.has("ctr remove") || e.has("vol remove") {
		t.Fatalf("something was touched (%s): %v", odd, e.calls)
	}
}

func TestReapCheckersNeverTouchesADiskOrALab(t *testing.T) {
	e, c := newFake(), okCtl()
	b := newTestBackend(t, e, c)
	d, disk := detachedDisk(t, e, b)
	lab, _ := examMachine(t, e, b)
	e.volAt = map[string]string{}
	var diskVols []string
	for n := range e.vols {
		e.volAt[n] = "2020-01-01T00:00:00Z"
		if strings.HasPrefix(n, disk+"-") {
			diskVols = append(diskVols, n)
		}
	}
	// A leaked checker of this very disk: it goes, the disk stays.
	leak := plant(e, "dojo-it", "cnv", time.Hour)
	e.ctrs[leak].Config.Labels["dojo.disk"] = d.ID
	vols := len(e.vols)
	e.calls = nil
	got, err := reap(t, b)
	if err != nil || len(got) != 1 || got[0] != leak || len(e.vols) != vols-1 || e.ctrs[machineName(lab.MachineID)] == nil {
		t.Fatalf("removed %v, %v; volumes %d of %d", got, err, len(e.vols), vols)
	}
	for _, n := range diskVols {
		if !e.vols[n] {
			t.Fatalf("disk volume %s was removed: %v", n, e.calls)
		}
	}
	if len(diskVols) != 8 {
		t.Fatalf("disk volumes = %v, want the seven evidence volumes and the marker", diskVols)
	}
	if e.has("vol remove " + disk) {
		t.Fatalf("a disk volume was removed: %v", e.calls)
	}
}

func TestReapCheckersTakesPartialLeftovers(t *testing.T) {
	for _, parts := range []string{"c", "n", "v", "cn", "nv", "cv"} {
		t.Run(parts, func(t *testing.T) {
			e := newFake()
			b := newTestBackend(t, e, okCtl())
			name := plant(e, "dojo-it", parts, time.Hour)
			got, err := reap(t, b)
			if err != nil || !slices.Equal(got, []string{name}) || len(leftovers(e)) != 0 {
				t.Fatalf("removed %v, %v, left %v", got, err, leftovers(e))
			}
		})
	}
}

// A network is made before its container: an old network next to a young container is a checker in progress.
func TestReapCheckersSparesAYoungContainersOlderNetwork(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	name := plant(e, "dojo-it", "cv", time.Minute)
	e.nets = append(e.nets, docker.Network{Name: name, Labels: e.ctrs[name].Config.Labels, Created: reapNow.Add(-time.Hour).Format(time.RFC3339Nano)})
	got, err := reap(t, b)
	if err != nil || len(got) != 0 || len(leftovers(e)) != 3 {
		t.Fatalf("removed %v, %v, left %v", got, err, leftovers(e))
	}
}

func TestReapCheckersUnknownCreationTimeIsNotReaped(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	name := plant(e, "dojo-it", "nv", time.Hour)
	e.nets[0].Created, e.volAt[name+"-keys"] = "", "garbage"
	if got, err := reap(t, b); err != nil || len(got) != 0 || len(leftovers(e)) != 2 {
		t.Fatalf("removed %v, %v, left %v", got, err, leftovers(e))
	}
}

func TestReapCheckersLogsAFailureAndRetriesNextPass(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	bad := plant(e, "dojo-it", "cnv", time.Hour)
	good := plant(e, "dojo-it", "cnv", time.Hour)
	e.removeErr["ctr"] = &docker.APIError{Status: http.StatusInternalServerError, Message: "stuck"}
	got, err := reap(t, b)
	if err == nil || !strings.Contains(err.Error(), "stuck") || len(got) != 0 {
		t.Fatalf("removed %v, %v", got, err)
	}
	// The network and keys volume were still tried; the containers are what the next pass has left.
	if l := leftovers(e); len(l) != 2 || !slices.Contains(l, "container "+bad) || !slices.Contains(l, "container "+good) {
		t.Fatalf("left %v", l)
	}
	delete(e.removeErr, "ctr")
	got, err = reap(t, b)
	if want := slices.Sorted(slices.Values([]string{bad, good})); err != nil || !slices.Equal(got, want) || len(leftovers(e)) != 0 {
		t.Fatalf("retry removed %v, %v, left %v", got, err, leftovers(e))
	}
}

func TestReapCheckersListFailureIsReturned(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	b.eng = listFails{e}
	if _, err := reap(t, b); !errors.Is(err, errList) {
		t.Fatalf("err = %v", err)
	}
}

var errList = errors.New("list down")

type listFails struct{ *fakeEngine }

func (listFails) ContainerList(context.Context, ...string) ([]docker.ListedContainer, error) {
	return nil, errList
}

func TestReapCheckersSparesALiveCheckerOfThisRunnerHoweverOld(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	live := plant(e, "dojo-it", "cnv", 3*time.Hour)
	leaked := plant(e, "dojo-it", "cnv", 3*time.Hour)
	b.liveMu.Lock()
	b.liveCheckers[live] = struct{}{}
	b.liveMu.Unlock()
	got, err := reap(t, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != leaked {
		t.Fatalf("removed %v, want only %s", got, leaked)
	}
	if _, ok := e.ctrs[live]; !ok || len(leftovers(e)) != 3 {
		t.Fatalf("the live checker was touched: %v", leftovers(e))
	}
}
