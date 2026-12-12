// Package backend is the seam between the runner and the machines it runs on (technical design 3.11).
// It holds no Docker or AWS import: the container backend and, in M0b, the ec2 backend implement it.
package backend

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrNotSupported is returned by calls a backend does not implement yet.
var ErrNotSupported = errors.New("backend: not supported")

var (
	ErrNotStopped = errors.New("backend: the instance is still running")
	ErrInUse      = errors.New("backend: the disk's instance still exists")
	ErrNotFound   = errors.New("backend: no such instance or disk")
)

// StopGrace is how long Stop waits for a clean shutdown before it forces the instance off.
const StopGrace = 30 * time.Second

// ErrKindMismatch is returned by Create when a machine already runs under the id with another kind.
var ErrKindMismatch = errors.New("backend: a machine of another kind exists under this id")

// ErrDiskDetached is returned by Create when a detached disk exists under the id: its volumes would be mounted writable.
var ErrDiskDetached = errors.New("backend: a detached disk exists under this id")

// Kinds of machine: a lab for an item, an exam machine for an attempt (R51).
const (
	KindLab  = "lab"
	KindExam = "exam"
)

// ValidKind reports whether kind is one a backend creates and lists.
func ValidKind(kind string) bool { return kind == KindLab || kind == KindExam }

// Spec asks for a machine; ID is the row's runner_id.
type Spec struct {
	ID   uuid.UUID
	Kind string
}

// Instance is a machine as the backend knows it.
type Instance struct {
	MachineID  uuid.UUID
	InstanceID string
	PrivateIP  string
	Kind       string
	CreatedAt  time.Time
}

// Owner tags an instance for operators and cost tracking. A lab has an ItemID, an exam machine an AttemptID;
// exactly one is set.
type Owner struct {
	LearnerID string
	ItemID    string
	AttemptID string
}

// ExecRequest is a script run as root over the control SSH.
type ExecRequest struct {
	Script  []byte
	Timeout time.Duration
}

// ExecResult holds the exit code and the last 16 KiB of output.
type ExecResult struct {
	ExitCode int
	Output   []byte
	Duration time.Duration
}

// Disk is a detached exam disk: ID is the machine's runner_id on every backend (R72).
type Disk struct {
	ID         string
	DetachedAt time.Time
}

// CheckTimeout is a check's default timeout, MaxCheckTimeout its cap (kept well under the reaper's 10-minute
// checker cutoff) and MaxCheckSpec the largest request it carries (3.14).
const (
	CheckTimeout    = 60 * time.Second
	MaxCheckTimeout = 5 * time.Minute
	MaxCheckSpec    = 256 << 10
)

// CheckRequest is the request JSON for dojo-check; a zero Timeout means CheckTimeout.
type CheckRequest struct {
	Spec    []byte
	Timeout time.Duration
}

// CheckResult is dojo-check's answer as printed (at most 16 KiB), never parsed by the runner.
type CheckResult struct {
	Output   []byte
	Duration time.Duration
}

// Backend is implemented by the container backend (M5a) and the ec2 backend (M0b).
type Backend interface {
	Name() string // "container", later "ec2"
	// Create starts the machine for spec.ID, or returns the one that already exists for it, and returns
	// once the control SSH answers with the pinned host key.
	Create(ctx context.Context, spec Spec) (Instance, error)
	// Assign tags the instance with its owner. Container: a no-op.
	Assign(ctx context.Context, inst Instance, owner Owner) error
	// Exec runs a script as root over the control SSH and returns its exit code and output tail.
	Exec(ctx context.Context, inst Instance, req ExecRequest) (ExecResult, error)
	// Stop shuts the instance down, forced off after StopGrace; nil when it is already stopped.
	// ErrNotFound when the instance is gone.
	Stop(ctx context.Context, inst Instance) error
	// DetachDisk takes a stopped exam instance's state out of its lifetime, so Destroy leaves it;
	// idempotent. ErrNotStopped while it runs, ErrKindMismatch for a lab, ErrNotFound when gone.
	DetachDisk(ctx context.Context, inst Instance) (Disk, error)
	// CheckDisk reads a detached disk on a one-use checker (R73) and returns its raw answer; the checker is
	// gone when it returns. ErrNotFound when the disk is not detached.
	CheckDisk(ctx context.Context, d Disk, req CheckRequest) (CheckResult, error)
	// DeleteDisk removes a machine's disk, detached or not; nil when nothing is left, ErrInUse while its
	// instance exists.
	DeleteDisk(ctx context.Context, d Disk) error
	// ListDisks returns every detached disk of this runner's scope.
	ListDisks(ctx context.Context) ([]Disk, error)
	// Destroy removes the instance and everything made for it; nil when nothing is left.
	Destroy(ctx context.Context, inst Instance) error
	// List returns every instance of this runner's scope, for the reconciler and the reaper.
	List(ctx context.Context) ([]Instance, error)
}
