//go:build integration

package server_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/cli"
	"github.com/kibanyadev/dojo/internal/state"
)

// hostedCLI runs the real CLI against the stack; the first wait for the lab ends it, as Ctrl-C would
// (no machine worker runs here, so a start never reaches ready).
func hostedCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out := &syncBuf{}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	app := &cli.App{
		Out: out, Now: time.Now, // no Err: the first-run usage notice goes to Err and would precede the output
		HTTP:  &http.Client{Timeout: 15 * time.Second, Transport: ipTransport{newBrowser(t).ip}},
		Login: cli.LoginConfig{APIURL: apiURL(t)},
		Sleep: func(context.Context, time.Duration) error { cancel(); return context.Canceled },
	}
	err := app.Run(ctx, args)
	return out.String(), err
}

func TestCLIHostedStartStatusStop(t *testing.T) {
	us := labFixture(t, "ada")
	t.Setenv("DOJO_HOME", filepath.Join(t.TempDir(), "home"))
	sshDir := t.TempDir()
	t.Setenv("DOJO_SSH_DIR", sshDir)
	pub := newKey(t)
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte(pub+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveToken(us["ada"].tok); err != nil {
		t.Fatal(err)
	}
	asOwner(t, "DELETE FROM machines")

	// Closed: the coming-soon copy, no machine.
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'hosted_labs_open'")
	out, err := hostedCLI(t, "start", "--hosted", "foundations/a")
	if !errors.Is(err, cli.ErrNotReady) || !strings.HasPrefix(out, "Hosted labs are coming soon.") {
		t.Fatalf("closed: %v %q", err, out)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines")); n != "0" {
		t.Fatalf("closed start wrote %s rows", n)
	}

	// Open: the start reaches the stack and the learner's key is what the API stored.
	hostedLabs(t, 10, 8)
	out, err = hostedCLI(t, "start", "--hosted", "foundations/a")
	if !errors.Is(err, cli.ErrNotReady) || !strings.Contains(out, "Starting a hosted lab for foundations/a.") || !strings.Contains(out, "dojo stop ends it") {
		t.Fatalf("start: %v\n%s", err, out)
	}
	stored := strings.TrimSpace(asOwner(t, "SELECT ssh_public_key FROM cli_tokens WHERE ssh_public_key IS NOT NULL"))
	if fields := strings.Fields(pub); stored != fields[0]+" "+fields[1] {
		t.Fatalf("stored key %q, sent %q", stored, pub)
	}

	out, err = hostedCLI(t, "status")
	if err != nil || !strings.Contains(out, "Hosted lab: ") || !strings.Contains(out, "(foundations/a)") {
		t.Fatalf("status: %v\n%s", err, out)
	}

	out, err = hostedCLI(t, "stop")
	if err != nil || !strings.Contains(out, "Stopping your hosted machine.") {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	if s := strings.TrimSpace(asOwner(t, "SELECT state FROM machines WHERE kind = 'lab' AND learner_id IS NOT NULL")); s != "stopping" && s != "destroyed" {
		t.Fatalf("machine state after stop: %q", s)
	}
	if st, _ := state.Load(); st.HostedLab != nil {
		t.Errorf("hosted_lab kept after stop: %+v", st.HostedLab)
	}
}
