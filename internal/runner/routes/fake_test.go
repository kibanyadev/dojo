package routes

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/backend"
)

type write struct {
	id, path, data string
	mode           os.FileMode
}

// fakeBackend keeps machines in memory and records what the routes asked of it.
type fakeBackend struct {
	mu             sync.Mutex
	machines       map[uuid.UUID]backend.Instance
	err            error // returned by every call that can fail
	exec           backend.ExecResult
	execReq        backend.ExecRequest
	assigned       []backend.Owner
	writes         []write
	destroyed      []uuid.UUID
	destroyedKinds []string
	created        []string      // kinds Create was asked for
	left           time.Duration // time left on the context of the last Create, Exec, WriteFile or Destroy
}

func newFake() *fakeBackend { return &fakeBackend{machines: map[uuid.UUID]backend.Instance{}} }

func (f *fakeBackend) add(id uuid.UUID) backend.Instance { return f.addKind(id, backend.KindLab) }

func (f *fakeBackend) addKind(id uuid.UUID, kind string) backend.Instance {
	i := backend.Instance{MachineID: id, InstanceID: "cid-" + id.String(), PrivateIP: "10.213.0.3", Kind: kind,
		CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	f.machines[id] = i
	return i
}

func (f *fakeBackend) note(ctx context.Context) {
	if d, ok := ctx.Deadline(); ok {
		f.left = time.Until(d)
	}
}

func (f *fakeBackend) Create(ctx context.Context, s backend.Spec) (backend.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	if f.err != nil {
		return backend.Instance{}, f.err
	}
	if i, ok := f.machines[s.ID]; ok {
		return i, nil
	}
	f.created = append(f.created, s.Kind)
	return f.addKind(s.ID, s.Kind), nil
}

func (f *fakeBackend) List(context.Context) ([]backend.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	var out []backend.Instance
	for _, i := range f.machines {
		out = append(out, i)
	}
	return out, nil
}

func (f *fakeBackend) Assign(_ context.Context, _ backend.Instance, o backend.Owner) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assigned = append(f.assigned, o)
	return f.err
}

func (f *fakeBackend) Exec(ctx context.Context, _ backend.Instance, r backend.ExecRequest) (backend.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	f.execReq = r
	return f.exec, f.err
}

func (f *fakeBackend) WriteFile(ctx context.Context, i backend.Instance, path string, data []byte, mode os.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	f.writes = append(f.writes, write{i.MachineID.String(), path, string(data), mode})
	return f.err
}

func (f *fakeBackend) Destroy(ctx context.Context, i backend.Instance) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	f.destroyed = append(f.destroyed, i.MachineID)
	f.destroyedKinds = append(f.destroyedKinds, i.Kind)
	delete(f.machines, i.MachineID)
	return f.err
}

var errDocker = errors.New("docker: secret detail 10.0.0.1")
