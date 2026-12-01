//go:build integration

package server_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// A row another transaction holds is skipped, never waited for (design 3.11 lease, FOR UPDATE SKIP LOCKED):
// the call returns at once with nothing, where a plain lock would block until the holder ends.
func TestLeaseMachinesSkipsLockedRows(t *testing.T) {
	ctx := context.Background()
	asOwner(t, "DELETE FROM machines")
	t.Cleanup(func() { asOwner(t, "DELETE FROM machines") })
	// Due in 2 s, so the API's own worker leaves it alone until it is locked.
	id := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id, lease_until) "+
		"VALUES ('lab', 'creating', gen_random_uuid(), now() + interval '2 seconds') RETURNING id"))[0]
	holder, err := apiConn(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback(ctx) })
	if _, err := holder.Exec(ctx, "SELECT id FROM machines WHERE id = $1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)

	store, err := repo.Open(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	got, err := store.LeaseMachines(cctx, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("leased %d rows past a locked one: %v", len(got), err)
	}
}
