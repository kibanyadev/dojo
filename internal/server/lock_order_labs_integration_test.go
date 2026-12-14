//go:build integration

package server_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Issue #426: the lab timers, LoseMachines and CancelLab moved a ready or running lab with no learner lock, and
// close_hosted_session then queued E4, whose foreign key takes the learner: machine, then learner, against
// delete_learner (design 3.13). Each test parks a delete_learner transaction on the learner (lo422Race).

// lo426Lab seeds a lab of a learner with an address and an open session over the E4 threshold, so ending the
// machine inserts into email_outbox. It returns the learner, the machine and its runner id.
func lo426Lab(t *testing.T, state, cols, vals string) (learner, machine, runner string) {
	t.Helper()
	skipNearMonthStart(t)
	learner = hostedLearner(t)
	asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'free_hosted_h'")
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '10'::jsonb WHERE key = 'free_hosted_h'") })
	runner = strings.TrimSpace(dbq(t, "SELECT gen_random_uuid()"))
	machine = strings.Fields(asOwner(t, machineSQL(learner, "kind, item_id, state, step, runner_id, instance_id, ready_at"+cols,
		"'lab', 'a/b', '"+state+"', 'key', '"+runner+"', 'i-lo426', now()"+vals)+" RETURNING id"))[0]
	session(t, learner, "'"+machine+"'", "now() - interval '2 hours'", "")
	return learner, machine, runner
}

func lo426Gone(t *testing.T, learner string) {
	t.Helper()
	for _, q := range []string{"learners WHERE id", "machines WHERE learner_id", "hosted_sessions WHERE learner_id"} {
		if got := dbq(t, "SELECT count(*) FROM "+q+" = '"+learner+"'"); got != "0" {
			t.Errorf("%s outlived the delete: %s", q, got)
		}
	}
}

func TestLabTimerLocksLearnerBeforeMachine(t *testing.T) {
	l, _, _ := lo426Lab(t, "ready", ", expires_at", ", now() - interval '1 minute'")
	var ended []repo.TimerEnding
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) (err error) {
		ended, err = store.RunMachineTimers(ctx, 10)
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "RunMachineTimers", workErr)
	if len(ended) != 0 {
		t.Errorf("a lab of a deleted learner was moved: %v", ended)
	}
	lo426Gone(t, l)
}

func TestLoseMachinesLocksLearnerBeforeLabMachine(t *testing.T) {
	l, machine, runner := lo426Lab(t, "ready", "", "")
	asOwner(t, "UPDATE machines SET updated_at = now() - interval '5 minutes' WHERE id = '"+machine+"'")
	var lost []repo.LostMachine
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) (err error) {
		lost, err = store.LoseMachines(ctx, nil, time.Minute, []string{runner})
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "LoseMachines", workErr)
	if len(lost) != 0 {
		t.Errorf("a lab of a deleted learner was lost: %v", lost)
	}
	lo426Gone(t, l)
}

func TestCancelLabLocksLearnerBeforeMachine(t *testing.T) {
	l, _, _ := lo426Lab(t, "ready", "", "")
	var res repo.CancelLabResult
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) (err error) {
		res, err = store.CancelLab(ctx, machineUUID(t, l))
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "CancelLab", workErr)
	if res.Found {
		t.Error("a lab of a deleted learner was canceled")
	}
	lo426Gone(t, l)
}
