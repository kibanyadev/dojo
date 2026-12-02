package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/kibanyadev/dojo/internal/state"
)

const (
	hostedSoon      = "Hosted labs are coming soon."
	hostedSoonAdvis = " Turn off the hosted default in Settings to use a local lab."
)

// hostedDefaultOf reads hosted_default from a /v1/me answer.
func hostedDefaultOf(r *apiReply) (value, ok bool) {
	if r == nil || r.status != http.StatusOK {
		return false, false
	}
	var me struct {
		HostedDefault *bool `json:"hosted_default"`
	}
	if json.Unmarshal(r.body, &me) != nil || me.HostedDefault == nil {
		return false, false
	}
	return *me.HostedDefault, true
}

// rememberHostedDefault keeps the account's hosted_default in the state file for offline starts.
func (a *App) rememberHostedDefault(r *apiReply) {
	v, ok := hostedDefaultOf(r)
	if !ok {
		return
	}
	st, err := state.Load()
	if err != nil || st.HostedDefault == v {
		return
	}
	st.HostedDefault = v
	_ = st.Save()
}

// hostedNeedsLogin is what a hosted start says when it cannot reach the API as a signed-in learner.
const hostedNeedsLogin = "Hosted labs need a connection and dojo login."

// hostedGate decides whether dojo start runs a hosted lab: with --hosted, or when the account's
// hosted default is on (design 3.11). It reads /v1/me first: hosted_open false prints the
// coming-soon copy, and no answer (offline, logged out, DOJO_KATAS) prints hostedNeedsLogin; both
// stop with ErrNotReady before any bundle fetch or event. A local start returns false untouched.
func (a *App) hostedGate(ctx context.Context, hostedFlag bool) (bool, error) {
	var me *apiReply
	if a.bundleMode() {
		if token, err := state.LoadToken(); err == nil {
			if r, err := a.callAPI(ctx, http.MethodGet, a.telemetryAPI(), "/v1/me", token, nil); err == nil {
				a.rememberHostedDefault(r)
				me = r
			}
		}
	}
	st, err := a.load()
	if err != nil {
		return false, err
	}
	if !hostedFlag && !st.HostedDefault {
		return false, nil
	}
	if me == nil || me.status != http.StatusOK {
		fmt.Fprintln(a.Out, hostedNeedsLogin)
		return false, ErrNotReady
	}
	var open struct {
		HostedOpen bool `json:"hosted_open"`
	}
	if json.Unmarshal(me.body, &open) != nil || !open.HostedOpen {
		fmt.Fprintln(a.Out, hostedSoon+map[bool]string{true: hostedSoonAdvis}[st.HostedDefault])
		return false, ErrNotReady
	}
	return true, nil
}
