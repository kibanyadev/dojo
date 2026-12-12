package container

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/backend"
)

func TestDeleteDiskRefusesWhatIsNotTheDisks(t *testing.T) {
	cases := []struct {
		name, suffix, label, value string
	}{
		{"volume scope", "-etc", "dojo.scope", "other"},
		{"volume machine", "-var", "dojo.machine", "someone-else"},
		{"volume path", "-usr-local", "dojo.path", "/etc"},
		{"volume without labels", "-home", "", ""},
		{"marker scope", "-disk", "dojo.scope", "other"},
		{"marker machine", "-disk", "dojo.machine", "someone-else"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newFake()
			b := newTestBackend(t, e, okCtl())
			d, name := detachedDisk(t, e, b)
			if tc.label == "" {
				e.volLabels[name+tc.suffix] = nil
			} else {
				e.volLabels[name+tc.suffix][tc.label] = tc.value
			}
			e.calls = nil
			err := b.DeleteDisk(context.Background(), d)
			if err == nil || errors.Is(err, backend.ErrInUse) || errors.Is(err, backend.ErrNotFound) {
				t.Fatalf("DeleteDisk = %v, want a refusal", err)
			}
			if len(e.vols) != 8 || e.has("vol remove") {
				t.Fatalf("something was removed: vols %v calls %v", e.vols, e.calls)
			}
		})
	}
}

func TestDeleteDiskRefusesAForeignLeftoverWithoutAMarker(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	d, name := detachedDisk(t, e, b)
	delete(e.vols, name+"-disk")
	e.volLabels[name+"-srv"]["dojo.scope"] = "other"
	if err := b.DeleteDisk(context.Background(), d); err == nil || len(e.vols) != 7 {
		t.Fatalf("DeleteDisk = %v, vols %v", err, e.vols)
	}
}

func TestCreateRefusesADetachedDisk(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	d, _ := detachedDisk(t, e, b)
	e.calls = nil
	_, err := b.Create(context.Background(), backend.Spec{ID: uuid.MustParse(d.ID), Kind: backend.KindExam})
	if !errors.Is(err, backend.ErrDiskDetached) {
		t.Fatalf("Create = %v, want ErrDiskDetached", err)
	}
	if len(e.vols) != 8 || e.has("vol remove") || e.has("vol create") || e.has("ctr create") {
		t.Fatalf("Create touched the disk: vols %v calls %v", e.vols, e.calls)
	}
}

func TestCreateRefusesAForeignMarker(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	d, name := detachedDisk(t, e, b)
	e.volLabels[name+"-disk"]["dojo.scope"] = "other"
	if _, err := b.Create(context.Background(), backend.Spec{ID: uuid.MustParse(d.ID), Kind: backend.KindExam}); err == nil || errors.Is(err, backend.ErrDiskDetached) || len(e.vols) != 8 {
		t.Fatalf("Create = %v, vols %v", err, e.vols)
	}
}

func TestCreateKeepsAVolumeThatIsNotTheMachines(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	id := uuid.New()
	name := machineName(id)
	e.vols[name+"-etc"], e.volLabels[name+"-etc"] = true, map[string]string{"dojo.scope": "dojo-it", "dojo.machine": "someone-else", "dojo.path": "/etc"}
	_, err := b.Create(context.Background(), backend.Spec{ID: id, Kind: backend.KindExam})
	if err == nil || !e.vols[name+"-etc"] || e.has("vol remove") || e.has("ctr create") {
		t.Fatalf("Create = %v, vols %v, calls %v", err, e.vols, e.calls)
	}
}

func TestCheckDiskRefusesAMarkerOfAnotherMachine(t *testing.T) {
	e := newFake()
	b := newTestBackend(t, e, okCtl())
	d, name := detachedDisk(t, e, b)
	e.volLabels[name+"-disk"]["dojo.machine"] = "someone-else"
	e.calls = nil
	_, err := b.CheckDisk(context.Background(), d, backend.CheckRequest{Spec: []byte(`{}`)})
	if !errors.Is(err, ErrForeign) || e.has("ctr create") {
		t.Fatalf("CheckDisk = %v, calls %v", err, e.calls)
	}
}
