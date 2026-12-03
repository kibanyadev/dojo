//go:build integration

package server_test

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	dojo "github.com/kibanyadev/dojo"
	"github.com/kibanyadev/dojo/internal/cli"
	"github.com/kibanyadev/dojo/internal/state"
)

// dojo check on a hosted lab runs a real ticket's check.sh over the real gateway: it fails on the broken
// machine, passes after the fix, and never reboots the machine (design 3.12, R37; build order row 16).
func TestCLIHostedCheckThroughTheGateway(t *testing.T) {
	read := func(name string) []byte {
		b, err := fs.ReadFile(dojo.Katas(), "example/motd-01/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	solution, err := os.ReadFile("../../katas/example/motd-01/solution.sh")
	if err != nil {
		t.Fatal(err)
	}
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Hello, lab\nrole: support-l1\norder: 1\nest_minutes: 10\ntags: [files]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: read("setup.sh")},
		"support-l1/c/check.sh":    {Data: read("check.sh")},
	}
	app, ctx, out, _ := hostedCLIEnv(t, tree)
	if err := app.Run(ctx, []string{"start", "--hosted", "support-l1/c"}); err != nil {
		t.Fatalf("dojo start: %v\n%s", err, out.String())
	}
	be, err := app.HostedBackend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The start time of PID 1 changes if the machine restarts.
	up := []byte("cut -d' ' -f22 /proc/1/stat\n")
	before, _, err := be.Run(ctx, up)
	if err != nil || len(before) == 0 {
		t.Fatalf("uptime marker %q: %v", before, err)
	}

	seen := len(out.String())
	if err := app.Run(ctx, []string{"check"}); !errors.Is(err, cli.ErrCheckFailed) {
		t.Fatalf("broken machine: err %v\n%s", err, out.String()[seen:])
	}
	got := out.String()[seen:]
	for _, want := range []string{"Hosted labs check without a reboot.", "✗ /etc/motd says exactly", "Not fixed yet."} {
		if !strings.Contains(got, want) {
			t.Errorf("fail output lacks %q:\n%s", want, got)
		}
	}
	if st, _ := state.Load(); len(st.Passed) != 0 {
		t.Errorf("pass recorded on a broken machine: %v", st.Passed)
	}

	if res, code, err := be.Run(ctx, solution); err != nil || code != 0 {
		t.Fatalf("solution: code %d err %v\n%s", code, err, res)
	}
	seen = len(out.String())
	if err := app.Run(ctx, []string{"check"}); err != nil {
		t.Fatalf("fixed machine: %v\n%s", err, out.String()[seen:])
	}
	got = out.String()[seen:]
	if !strings.Contains(got, "✓ /etc/motd says exactly: Welcome to the dojo") || !strings.Contains(got, "Ticket passed: Hello, lab.") {
		t.Errorf("pass output:\n%s", got)
	}
	if st, _ := state.Load(); st.Passed["support-l1/c"].IsZero() {
		t.Error("pass not recorded")
	}
	if after, _, err := be.Run(ctx, up); err != nil || string(after) != string(before) {
		t.Errorf("machine restarted: marker %q then %q (%v)", before, after, err)
	}
	if err := app.Run(ctx, []string{"stop"}); err != nil {
		t.Errorf("dojo stop: %v", err)
	}
}
