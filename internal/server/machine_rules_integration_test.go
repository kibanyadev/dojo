//go:build integration

package server_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The key step takes the newest token that is not revoked and has a key (R10); with none left it is no key.
func TestLearnerKeyIgnoresRevokedTokens(t *testing.T) {
	resetLearners(t, "1001")
	signUp(t, "ada")
	cliToken(t, newCLIClient(t), "ada")
	cliToken(t, newCLIClient(t), "ada")
	ids := strings.Fields(asOwner(t, "SELECT t.id FROM cli_tokens t JOIN learners l ON l.id = t.learner_id WHERE l.github_id = 1001 ORDER BY t.created_at, t.id"))
	if len(ids) != 2 {
		t.Fatalf("tokens: %v", ids)
	}
	older, newer := ids[0], ids[1]
	asOwner(t, "UPDATE cli_tokens SET ssh_public_key = 'ssh-ed25519 OLDER' WHERE id = '"+older+"'")
	asOwner(t, "UPDATE cli_tokens SET ssh_public_key = 'ssh-ed25519 NEWER' WHERE id = '"+newer+"'")
	lid, err := uuid.Parse(strings.TrimSpace(asOwner(t, "SELECT id FROM learners WHERE github_id = 1001")))
	if err != nil {
		t.Fatal(err)
	}
	learner := pgtype.UUID{Bytes: lid, Valid: true}
	store, err := repo.Open(context.Background(), apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key := func() string {
		k, err := store.LearnerKey(context.Background(), learner)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if got := key(); got != "ssh-ed25519 NEWER" {
		t.Fatalf("newest live token: %q", got)
	}
	asOwner(t, "UPDATE cli_tokens SET revoked_at = now() WHERE id = '"+newer+"'")
	if got := key(); got != "ssh-ed25519 OLDER" {
		t.Fatalf("newest revoked, older live: %q", got)
	}
	asOwner(t, "UPDATE cli_tokens SET revoked_at = now() WHERE id = '"+older+"'")
	if got := key(); got != "" {
		t.Fatalf("all revoked: %q", got)
	}
}

// A pool machine goes creating to warm on the real runner with a 1 hour life (R7), and a stopping pool row is
// destroyed.
func TestMachineWorkerWarmPoolRowLife(t *testing.T) {
	liveLabs(t)
	id := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id) VALUES ('lab', 'creating', gen_random_uuid()) RETURNING id"))[0]
	t.Cleanup(func() {
		asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'rotated' WHERE id = '"+id+"' AND state = 'warm'")
	})
	waitFor := func(want string, within time.Duration) {
		t.Helper()
		for end := time.Now().Add(within); ; time.Sleep(200 * time.Millisecond) {
			got := strings.TrimSpace(asOwner(t, "SELECT state FROM machines WHERE id = '"+id+"'"))
			if got == want {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("state %s, want %s", got, want)
			}
		}
	}
	waitFor("warm", 150*time.Second)
	row := strings.TrimSpace(asOwner(t, "SELECT (expires_at - ready_at) || '/' || (instance_id IS NOT NULL) || '/' || (private_ip IS NOT NULL) FROM machines WHERE id = '"+id+"'"))
	if row != "01:00:00/true/true" {
		t.Fatalf("warm row: %q", row)
	}
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'rotated' WHERE id = '"+id+"'")
	waitFor("destroyed", 90*time.Second)
	if got := scopeObjects(t, "container"); len(got) != 0 {
		t.Fatalf("leftover containers: %v", got)
	}
}

// Cancel frees the row's lease, so the worker destroys a canceled lab on its next tick even when a worker
// held the row a moment ago.
func TestCancelFreesTheLeaseSoTheWorkerDestroysAtOnce(t *testing.T) {
	freshCatalog(t)
	seedCatalog(t)
	resetLearners(t, "1001")
	signUp(t, "ada")
	c := newCLIClient(t)
	ada := labUser{c, cliToken(t, c, "ada")}
	liveLabs(t)
	code, m := ada.start("foundations/a", "")
	if code != 202 {
		t.Fatalf("start: %d %v", code, m)
	}
	id := labOf(t, m)["id"].(string)
	asOwner(t, "UPDATE machines SET lease_until = now() + interval '1 day' WHERE id = '"+id+"'")
	if code, out := ada.cancel(); code != 202 {
		t.Fatalf("cancel: %d %s", code, out)
	}
	for end := time.Now().Add(30 * time.Second); machineRow(t, id) != "destroyed/canceled/true"; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("a canceled lab was not destroyed: %s", asOwner(t, "SELECT state, lease_until FROM machines WHERE id = '"+id+"'"))
		}
	}
}
