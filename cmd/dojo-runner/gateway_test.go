package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/gateway"
)

type fakeLister struct {
	insts []backend.Instance
	err   error
}

func (f fakeLister) List(context.Context) ([]backend.Instance, error) { return f.insts, f.err }

func TestLabsAddr(t *testing.T) {
	lab, exam := uuid.New(), uuid.New()
	l := labs{fakeLister{insts: []backend.Instance{
		{MachineID: lab, Kind: backend.KindLab, PrivateIP: "10.213.0.2"},
		{MachineID: exam, Kind: "exam", PrivateIP: "10.213.0.10"},
	}}}
	if got, err := l.Addr(context.Background(), lab.String()); err != nil || got != "10.213.0.2:22" {
		t.Fatalf("got %q, %v", got, err)
	}
	if got, err := l.Addr(context.Background(), exam.String()); err != nil || got != "10.213.0.10:22" {
		t.Fatalf("exam machine: got %q, %v", got, err)
	}
	probe := uuid.New()
	l.be = fakeLister{insts: []backend.Instance{{MachineID: probe, Kind: "probe", PrivateIP: "10.213.0.20"}}}
	for name, id := range map[string]string{"other kind": probe.String(), "unknown": uuid.NewString()} {
		if _, err := l.Addr(context.Background(), id); !errors.Is(err, gateway.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
	boom := errors.New("boom")
	if _, err := (labs{fakeLister{err: boom}}).Addr(context.Background(), lab.String()); !errors.Is(err, boom) {
		t.Errorf("backend error must pass through, got %v", err)
	}
}

func TestNewGatewayNeedsSecrets(t *testing.T) {
	if _, err := newGateway(config{SecretsDir: t.TempDir()}, fakeLister{}, activity.New(nil)); err == nil {
		t.Fatal("missing control key accepted")
	}
}
