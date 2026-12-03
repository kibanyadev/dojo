package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

func tstz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

var (
	gwT0     = time.Date(2027, 1, 20, 14, 0, 0, 0, time.UTC)
	runnerID = pgtype.UUID{Bytes: [16]byte{1, 2, 3, 4, 5, 6, 0x70, 8, 0x80, 10, 11, 12, 13, 14, 15, 16}, Valid: true}
)

func TestLabObjectHostedFields(t *testing.T) {
	gw := &labSSH{Host: "localhost", Port: 2222, HostKey: "ssh-ed25519 AAAA"}
	base := repo.GetLabViewRow{ReadyAt: tstz(gwT0), ExpiresAt: tstz(gwT0.Add(90 * time.Minute)), RunnerID: runnerID}
	row := func(state string, f func(*repo.GetLabViewRow)) repo.GetLabViewRow {
		r := base
		r.State = state
		if f != nil {
			f(&r)
		}
		return r
	}
	str := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	ready := labObject(row("ready", nil), gw)
	if str(ready.IdleStopAt) != "2027-01-20T14:15:00Z" || ready.QuotaEndsAt != nil || ready.SSH == nil ||
		ready.SSH.User != uuidText(runnerID) || ready.SSH.Port != 2222 || ready.SSH.HostKey != "ssh-ed25519 AAAA" {
		t.Errorf("ready: %+v ssh=%+v", ready, ready.SSH)
	}
	run := labObject(row("running", func(r *repo.GetLabViewRow) {
		r.LastActivityAt, r.QuotaEndsAt = tstz(gwT0.Add(20*time.Minute)), tstz(gwT0.Add(40*time.Minute))
	}), gw)
	if run.State != "running" || str(run.IdleStopAt) != "2027-01-20T14:35:00Z" || str(run.QuotaEndsAt) != "2027-01-20T14:40:00Z" || run.SSH == nil {
		t.Errorf("running: %+v", run)
	}
	for _, st := range []string{"preparing", "stopping", "destroyed"} {
		v := labObject(row(st, func(r *repo.GetLabViewRow) { r.LastActivityAt, r.QuotaEndsAt = tstz(gwT0), tstz(gwT0) }), gw)
		if v.IdleStopAt != nil || v.QuotaEndsAt != nil || v.SSH != nil {
			t.Errorf("%s shows hosted fields: %+v", st, v)
		}
	}
	if v := labObject(row("ready", nil), nil); v.SSH != nil || v.IdleStopAt == nil {
		t.Errorf("no gateway: %+v", v)
	}
}

type healthRunner struct {
	keys  []string
	errs  []error
	calls int
}

func (h *healthRunner) Health(context.Context) (runnerapi.Health, error) {
	i := h.calls
	h.calls++
	return runnerapi.Health{GatewayHostKey: h.keys[i]}, h.errs[i]
}

func TestGatewayHostKeyIsCachedAndRetriedAfterAFailure(t *testing.T) {
	r := &healthRunner{keys: []string{"", "", "k1", "k2"}, errs: []error{errors.New("down"), nil, nil, nil}}
	g := &Gateway{Host: "h", Port: 1, Runner: r}
	for i, want := range []string{"", "", "k1", "k1"} {
		if got := g.HostKey(context.Background()); got != want {
			t.Errorf("call %d: %q, want %q", i, got, want)
		}
	}
	if r.calls != 3 {
		t.Errorf("health calls %d, want 3 (failure, empty key, success; then cached)", r.calls)
	}
}

func TestLabsLeavesOutSSHWithoutAKnownHostKey(t *testing.T) {
	l := &Labs{Gateway: &Gateway{Host: "h", Port: 22, Runner: &healthRunner{keys: []string{""}, errs: []error{errors.New("down")}}}}
	if v := l.object(context.Background(), repo.GetLabViewRow{State: "ready", RunnerID: runnerID}); v.SSH != nil {
		t.Errorf("ssh with no host key: %+v", v.SSH)
	}
}

func TestParseGateway(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		host    string
		port    int
		wantErr string
	}{
		{"local default", map[string]string{"DOJO_ENV": "local"}, "localhost", 2222, ""},
		{"set", map[string]string{"DOJO_GATEWAY_ADDR": "ssh.dojo.test:22"}, "ssh.dojo.test", 22, ""},
		{"pre requires it", map[string]string{"DOJO_ENV": "pre"}, "", 0, "required in pre"},
		{"pro requires it", map[string]string{"DOJO_ENV": "pro"}, "", 0, "required in pro"},
		{"no port", map[string]string{"DOJO_GATEWAY_ADDR": "ssh.dojo.test"}, "", 0, "host:port"},
		{"bad port", map[string]string{"DOJO_GATEWAY_ADDR": "h:70000"}, "", 0, "host:port"},
		{"no host", map[string]string{"DOJO_GATEWAY_ADDR": ":22"}, "", 0, "host:port"},
	} {
		g, err := ParseGateway(envOf(tc.env), nil)
		switch {
		case tc.wantErr == "" && (err != nil || g.Host != tc.host || g.Port != tc.port):
			t.Errorf("%s: %+v %v", tc.name, g, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}
