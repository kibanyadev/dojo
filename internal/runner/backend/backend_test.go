package backend

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// stub proves the interface is implementable with the M6b calls unsupported.
type stub struct{}

func (stub) Name() string                                   { return "stub" }
func (stub) Create(context.Context, Spec) (Instance, error) { return Instance{}, nil }
func (stub) Assign(context.Context, Instance, Owner) error  { return nil }
func (stub) Exec(context.Context, Instance, ExecRequest) (ExecResult, error) {
	return ExecResult{}, nil
}
func (stub) Stop(context.Context, Instance) error { return nil }
func (stub) DetachDisk(context.Context, Instance) (Disk, error) {
	return Disk{}, nil
}
func (stub) DeleteDisk(context.Context, Disk) error    { return ErrInUse }
func (stub) ListDisks(context.Context) ([]Disk, error) { return nil, nil }
func (stub) CheckDisk(context.Context, Disk, CheckRequest) (CheckResult, error) {
	return CheckResult{}, ErrNotSupported
}
func (stub) Destroy(context.Context, Instance) error  { return nil }
func (stub) List(context.Context) ([]Instance, error) { return nil, nil }

var _ Backend = stub{}

func TestErrNotSupported(t *testing.T) {
	ctx := context.Background()
	b := stub{}
	_, cerr := b.CheckDisk(ctx, Disk{}, CheckRequest{})
	tests := []struct {
		name string
		err  error
	}{
		{"check", cerr},
		{"wrapped", fmt.Errorf("container: %w", ErrNotSupported)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !errors.Is(tt.err, ErrNotSupported) {
				t.Fatalf("got %v", tt.err)
			}
		})
	}
}
