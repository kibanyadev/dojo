package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	// maxFailureDetail is the column's cap (3.11); maxEventDetail is the lab.failed cap (3.8).
	maxFailureDetail = 16384
	maxEventDetail   = 512
	// restartBackoff spaces a restarted machine from the failure before it, so a broken runner is not hammered.
	restartBackoff = 5 * time.Second
)

// runnerFailure marks an error that came from a runner call: the machine is at fault, not the API, so the
// row is restarted (R3). Storage, bundle and database errors are never wrapped and never cost a machine.
type runnerFailure struct{ err error }

func (e runnerFailure) Error() string { return e.err.Error() }
func (e runnerFailure) Unwrap() error { return e.err }

// setupFailure is a setup.sh that ran and exited non-zero: the ticket's fault, never restarted.
type setupFailure struct {
	code   int
	output string
}

func (e setupFailure) Error() string { return fmt.Sprintf("setup.sh exited with code %d", e.code) }

// runnerCode names a runner error without its text, which can carry whatever the runner or a machine said.
func runnerCode(err error) string {
	switch {
	case errors.Is(err, runnerapi.ErrBadRequest):
		return "bad_request"
	case errors.Is(err, runnerapi.ErrNotFound):
		return "not_found"
	case errors.Is(err, runnerapi.ErrBackend):
		return "backend_error"
	case errors.Is(err, runnerapi.ErrTimeout):
		return "timeout"
	case errors.Is(err, runnerapi.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, runnerapi.ErrResponseTooLarge):
		return "response_too_large"
	case errors.Is(err, runnerapi.ErrFull):
		return "full"
	}
	return "error"
}

// sanitizeDetail makes output from a machine safe to store and show an operator: invalid UTF-8 becomes U+FFFD,
// control characters (NUL, escapes, CR, DEL, C1) bidirectional controls and zero-width characters are dropped, tab and newline stay,
// and only the last max characters are kept, because the end of a script's output is what says why it failed.
func sanitizeDetail(s string, max int) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == utf8.RuneError && n == 1:
			b.WriteRune('�')
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20, r >= 0x7f && r <= 0x9f, r >= 0x200b && r <= 0x200f, r == 0x061c, r == 0xfeff, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x2028, r == 0x2029:
		default:
			b.WriteRune(r)
		}
	}
	out := b.String()
	if extra := utf8.RuneCountInString(out) - max; extra > 0 {
		for ; extra > 0; extra-- {
			_, n := utf8.DecodeRuneInString(out)
			out = out[n:]
		}
	}
	return out
}

// setupFailureDetail is the failure_detail of a setup that exited non-zero: a first line an operator and the
// lab.failed event can use, then the output tail.
func setupFailureDetail(code int, output string) string {
	head := fmt.Sprintf("setup.sh exited with code %d\n", code)
	return head + sanitizeDetail(output, maxFailureDetail-utf8.RuneCountInString(head))
}

// labFailure maps an end_reason and its stored detail to the reason and detail of the lab.failed event (3.8).
// The detail is the first line only, so the output tail of a setup never reaches the events table.
func labFailure(endReason, detail string) (string, string) {
	first, _, _ := strings.Cut(detail, "\n")
	first = sanitizeDetail(first, maxEventDetail)
	switch endReason {
	case "setup":
		return "setup", first
	case "start_failed", "lost":
		return "vm", first
	case "queue_timeout":
		return "other", "queue_timeout"
	}
	return "other", first
}

// fail handles a step that returned an error. Only runner failures and a setup that exited non-zero change the
// row; any other error is logged by the caller and the row keeps its lease, which is the backoff.
// It reports whether the row was moved.
func (w *MachineWorker) fail(ctx context.Context, l repo.MachineLease, err error) bool {
	var sf setupFailure
	var rf runnerFailure
	if ctx.Err() != nil { // a shutdown cancelled the call: not the machine's fault
		return false
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineWriteTimeout)
	defer cancel()
	switch {
	case errors.As(err, &sf):
		return w.endFailed(wctx, l, "setup", setupFailureDetail(sf.code, sf.output))
	case errors.As(err, &rf) && l.State == "creating":
		return w.endFailed(wctx, l, "start_failed", runnerCode(rf.err))
	case errors.As(err, &rf) && l.State == "preparing":
		return w.restart(ctx, l, runnerCode(rf.err))
	}
	return false
}

// endFailed moves the row to stopping with the reason that ends it; stop() then destroys and writes failed.
func (w *MachineWorker) endFailed(wctx context.Context, l repo.MachineLease, reason, detail string) bool {
	ok, err := w.Store.FailMachine(wctx, l, reason, detail)
	if err != nil {
		slog.Error("machine failure was not written", "machine", uuidText(l.ID), "reason", reason, "error", err)
		return false
	}
	return ok
}

// restart is the restart sequence of R3: destroy the old instance and wait for its 204, then one guarded update
// with a fresh runner_id. With no tries left the row ends start_failed instead (its destroy follows in stopping).
// A failed destroy marks the row with the code and keeps the lease, so the next lease starts again here.
func (w *MachineWorker) restart(ctx context.Context, l repo.MachineLease, code string) bool {
	if l.Tries+1 >= repo.MaxMachineTries {
		wctx, cancel := writeContext(ctx)
		defer cancel()
		return w.endFailed(wctx, l, "start_failed", code)
	}
	var destroyErr error
	if l.RunnerID.Valid {
		destroyErr = w.Runner.Destroy(ctx, uuidText(l.RunnerID))
	}
	wctx, cancel := writeContext(ctx) // after the destroy, which may take its whole bound
	defer cancel()
	if l.RunnerID.Valid {
		if err := destroyErr; err != nil {
			slog.Error("restart destroy failed", "machine", uuidText(l.ID), "error", err)
			if _, err := w.Store.MarkMachineFailure(wctx, l, code); err != nil {
				slog.Error("restart mark was not written", "machine", uuidText(l.ID), "error", err)
			}
			return false
		}
	}
	ok, err := w.Store.RestartMachine(wctx, l, restartBackoff)
	if err != nil {
		slog.Error("restart was not written", "machine", uuidText(l.ID), "error", err)
		return false
	}
	return ok
}

// resumeCode says why a preparing row must restart instead of running its step, or "": a restart that waits for
// its destroy (the row carries the code), or a lease that ran out in step boot or setup, where setup.sh or the
// key may already have run and neither is idempotent (R3). Steps machine and the start are resumed.
func resumeCode(l repo.MachineLease) string {
	switch {
	case l.Detail != "":
		return l.Detail
	case l.Reclaimed && (l.Step == "boot" || l.Step == "setup"):
		return "interrupted"
	}
	return ""
}

// recordLabFailed writes lab.failed once, after the final state committed (R4, R16). A pool row has no learner
// and no event.
func (w *MachineWorker) recordLabFailed(wctx context.Context, l repo.MachineLease, end repo.MachineEnd) {
	if !end.LearnerID.Valid {
		return
	}
	reason, detail := labFailure(end.EndReason, end.Detail)
	if err := w.Store.RecordLabFailed(wctx, end.LearnerID, end.ItemID, reason, detail); err != nil {
		slog.Error("lab.failed was not written", "machine", uuidText(l.ID), "error", err)
	}
}
