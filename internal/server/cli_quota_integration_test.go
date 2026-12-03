//go:build integration

package server_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/cli"
	"github.com/kibanyadev/dojo/internal/state"
)

// The CLI reads the real /v1/me quota for status --quota and the real 403 hours_used for a start.
func TestCLIQuotaStatusAndOutOfHoursStart(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	l := quotaLearner(t, ada)
	t.Setenv("DOJO_HOME", filepath.Join(t.TempDir(), "home"))
	t.Setenv("DOJO_SSH_DIR", t.TempDir())
	if err := state.SaveToken(ada.tok); err != nil {
		t.Fatal(err)
	}
	asOwner(t, "DELETE FROM machines")
	reset := strings.TrimSpace(asOwner(t, "SELECT to_char(date_trunc('month', now() AT TIME ZONE 'UTC') + interval '1 month', 'FMDD FMMonth')"))
	month := strings.TrimSpace(asOwner(t, "SELECT to_char(now() AT TIME ZONE 'UTC', 'FMMonth')"))

	usedSeconds(t, l, 12000)
	out, err := hostedCLI(t, "status", "--quota")
	want := "Hosted hours this month: 3 h 20 min used of 10 h, 6 h 40 min left. They reset on " + reset + ".\n"
	if err != nil || out != want {
		t.Fatalf("ok: %v %q, want %q", err, out, want)
	}

	usedSeconds(t, l, 36000)
	out, err = hostedCLI(t, "status", "--quota")
	if err != nil || !strings.HasPrefix(out, "Hosted hours this month: all 10 h used. They reset on "+reset+".") {
		t.Fatalf("out: %v %q", err, out)
	}
	out, err = hostedCLI(t, "start", "--hosted", "foundations/a")
	want = "You have used your 10 hosted hours for " + month + ". They reset on " + reset + ". " + "Local labs on your own computer have no limit.\n"
	if !errors.Is(err, cli.ErrNotReady) || out != want {
		t.Fatalf("start: %v %q, want %q", err, out, want)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines")); n != "0" {
		t.Fatalf("refused start wrote %s rows", n)
	}
}
