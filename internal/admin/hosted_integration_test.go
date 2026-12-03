//go:build integration

package admin_test

import (
	"net/http"
	"strings"
	"testing"
)

// A learner with sessions and a machine: only this month's allowance sessions count, an open one up to now.
func TestViewShowsHostedHoursAndTheCurrentMachine(t *testing.T) {
	id1, id2 := seedLearners(t)
	b := signedInBrowser(t)
	own := func(learner, extra string) string {
		return "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds, counted_as) " +
			"SELECT org_id, id, " + extra + " FROM learners WHERE id = '" + learner + "'"
	}
	psqlAsOwner(t, own(id1, "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + interval '1 second', now(), 1800, 'allowance'"))
	psqlAsOwner(t, own(id1, "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + interval '2 seconds', now(), 5400, 'allowance'"))
	psqlAsOwner(t, own(id1, "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + interval '3 seconds', now(), 3600, 'exam'"))
	psqlAsOwner(t, own(id1, "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' - interval '1 hour', now(), 3600, 'allowance'"))
	psqlAsOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state) SELECT org_id, id, 'lab', 'zz-it-role/t-one', 'running' FROM learners WHERE id = '"+id1+"'")
	psqlAsOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state, ended_at, end_reason) SELECT org_id, id, 'lab', 'zz-it-role/t-one', 'destroyed', now(), 'stopped' FROM learners WHERE id = '"+id2+"'")

	resp, body := b.admin(http.MethodGet, "/learners/"+id1)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("view: %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{"Hosted hours", "2 h used of 10 h, 8 h left", "<dd>2</dd>", "Practice lab for zz-it-role/t-one", "In use"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	_, body = b.admin(http.MethodGet, "/learners/"+id2)
	for _, want := range []string{"0 min used of 10 h, 10 h left", "No hosted machine right now."} {
		if !strings.Contains(body, want) {
			t.Errorf("learner without hours lacks %q", want)
		}
	}
}
