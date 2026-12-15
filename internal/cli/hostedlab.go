package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/sshconfig"
	"github.com/kibanyadev/dojo/internal/state"
)

const (
	hostedPoll      = 3 * time.Second
	hostedMaxErrors = 5  // consecutive failed polls before the wait gives up
	hostedMax429    = 10 // consecutive 429 answers before the wait gives up
	// hostedFollowMax caps one wait, past the 10-minute preparing timeout; the lab itself goes on.
	hostedFollowMax = 15 * time.Minute

	errLoginText = "you are not logged in: run dojo login"
)

// hostedLabView is the lab object of design 3.11 (the fields the CLI reads).
type hostedLabView struct {
	ID            string `json:"id"`
	ItemID        string `json:"item_id"`
	ItemTitle     string `json:"item_title"`
	State         string `json:"state"`
	QueuePosition *int   `json:"queue_position"`
	FromPool      bool   `json:"from_pool"`
	Steps         []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"steps"`
	ExpiresAt *time.Time         `json:"expires_at"`
	EndedAt   *time.Time         `json:"ended_at"`
	EndReason string             `json:"end_reason"`
	SSH       *sshconfig.Gateway `json:"ssh"`
}

var stepDone = map[string]string{
	"machine": "Found a machine.",
	"boot":    "Machine started.",
	"setup":   "Server broken on purpose.",
	"key":     "Your key is on it.",
}

const (
	hostedBusy    = "All hosted machines are busy. You are number %d in line; we will start yours as soon as one frees up."
	hostedNoKey   = "No SSH key on file, so none was added."
	hostedNewVM   = "Starting a new machine, this can take up to a minute and a half."
	hostedStopped = "Your hosted machine has stopped. Your work in the repo is safe."
)

var errNoToken = errors.New("hosted labs need a connection and dojo login: run dojo login")

// hostedAPI calls the labs API as the signed-in learner.
func (a *App) hostedAPI(ctx context.Context, method, path string, body any) (*apiReply, error) {
	token, err := state.LoadToken()
	if err != nil {
		return nil, errNoToken
	}
	r, err := a.callAPI(ctx, method, a.telemetryAPI(), path, token, body)
	if err != nil {
		return nil, orCanceled(ctx, fmt.Errorf("the hosted labs API did not answer: %w", err))
	}
	return r, nil
}

func decodeLab(r *apiReply) (*hostedLabView, error) {
	var out struct {
		Lab *hostedLabView `json:"lab"`
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		return nil, fmt.Errorf("the hosted labs API sent an answer dojo cannot read: %w", err)
	}
	return out.Lab, nil
}

// hostedKey resolves the learner's public key as a local start does. No key anywhere is fine (the
// machine starts without one); a key the learner chose that cannot be used stops the start.
func (a *App) hostedKey(st *state.State, flagKey, id string) (priv, pub string, err error) {
	chosen := st.SSHKey
	if flagKey != "" {
		chosen = flagKey
	}
	dir, err := sshconfig.Dir()
	if err == nil {
		var pubKey []byte
		if priv, pubKey, err = sshconfig.ResolveKey(dir, chosen); err == nil {
			return priv, string(pubKey), nil
		}
	}
	if chosen == "" && errors.Is(err, sshconfig.ErrNoKey) {
		return "", "", nil
	}
	return "", "", fmt.Errorf("%w (pick another key with dojo start --key <path> %s)", err, id)
}

// startHosted starts a hosted lab for id and follows it until ready, failed or Ctrl-C.
func (a *App) startHosted(ctx context.Context, id, flagKey string) error {
	if !catalog.ValidTicketID(id) {
		return fmt.Errorf("%q is not a ticket id (expected <role>/<ticket>)", id)
	}
	st, err := a.load()
	if err != nil {
		return err
	}
	priv, pub, err := a.hostedKey(st, flagKey, id)
	if err != nil {
		return err
	}
	req := map[string]string{"item_id": id}
	if pub != "" {
		req["ssh_public_key"] = pub
	}
	r, err := a.hostedAPI(ctx, http.MethodPost, "/v1/labs", req)
	if err != nil {
		return err
	}
	lab, err := a.startAnswer(ctx, r, id)
	if err != nil {
		return err
	}
	a.hostedPriv = priv
	st.HostedLab = &state.HostedLab{ID: lab.ID, ItemID: id}
	if err := a.save(st); err != nil {
		return err
	}
	a.seedMentorFiles(st)
	fmt.Fprintf(a.Out, "Starting a hosted lab for %s.\n", id)
	return a.followHosted(ctx, lab)
}

// startAnswer turns the POST /v1/labs answer into a lab or a plain message.
func (a *App) startAnswer(ctx context.Context, r *apiReply, id string) (*hostedLabView, error) {
	switch {
	case r.status == http.StatusOK || r.status == http.StatusAccepted:
		lab, err := decodeLab(r)
		if err == nil && lab == nil {
			err = errors.New("the hosted labs API sent no lab")
		}
		return lab, err
	case r.code == "hosted_closed":
		fmt.Fprintln(a.Out, hostedSoon)
		return nil, ErrNotReady
	case r.status == http.StatusForbidden && (r.code == "hours_used" || r.code == "fair_use_reached"):
		a.outOfHours(ctx, r)
		return nil, ErrNotReady
	case r.code == "lab_open":
		held := printable(jsonField(r.body, "item_id"))
		if held == "" {
			held = "another ticket"
		}
		return nil, fmt.Errorf("your hosted lab for %s is still running: run dojo stop first", held)
	case r.code == "invalid_key":
		return nil, fmt.Errorf("the server did not accept your SSH key: pick another with dojo start --key <path> %s", id)
	case r.status == http.StatusTooManyRequests:
		return nil, fmt.Errorf("you are starting labs too fast: try again in %s", retryIn(r))
	case r.status == http.StatusNotFound:
		return nil, fmt.Errorf("%s is not a ticket that can run on a hosted machine", id)
	case r.status == http.StatusUnauthorized:
		return nil, errors.New(errLoginText)
	}
	return nil, fmt.Errorf("the hosted labs API answered %d%s", r.status, codeSuffix(r))
}

func retryIn(r *apiReply) string {
	if r.retryAfter <= 0 {
		return "a minute"
	}
	return r.retryAfter.Round(time.Second).String()
}

func codeSuffix(r *apiReply) string {
	if r.code == "" {
		return ""
	}
	return " (" + printable(r.code) + ")"
}

// followHosted polls the lab every 3 s and prints each change once.
func (a *App) followHosted(ctx context.Context, lab *hostedLabView) error {
	seen := map[string]bool{}
	lastQueue, errs, limited := 0, 0, 0
	var waited time.Duration
	followCap := hostedFollowMax
	if a.hostedCap > 0 {
		followCap = a.hostedCap
	}
	for {
		if lab != nil {
			if done, err := a.printHosted(ctx, lab, seen, &lastQueue); done {
				return err
			}
		}
		wait := hostedPoll
		r, err := a.hostedAPI(ctx, http.MethodGet, "/v1/labs/current", nil)
		switch {
		case ctx.Err() != nil:
			fmt.Fprintln(a.Out, "\nStopped waiting. Your hosted machine keeps starting: dojo status shows it, dojo stop ends it.")
			return ErrNotReady
		case err != nil && errors.Is(err, errNoToken):
			return err
		case err == nil && r.status == http.StatusUnauthorized:
			return errors.New(errLoginText)
		case err != nil || r.status >= 500:
			if errs++; errs >= hostedMaxErrors {
				return errors.New("lost contact with the hosted labs API: dojo status shows the machine, dojo stop ends it")
			}
		case r.status == http.StatusTooManyRequests:
			if limited++; limited >= hostedMax429 {
				return errors.New("the hosted labs API keeps asking dojo to slow down: dojo status shows the machine, dojo stop ends it")
			}
			wait = max(r.retryAfter, hostedPoll)
		case r.status == http.StatusOK:
			errs, limited = 0, 0
			if lab, err = decodeLab(r); err != nil {
				return err
			}
			if lab == nil {
				fmt.Fprintln(a.Out, hostedStopped)
				return a.dropHosted()
			}
		default:
			return fmt.Errorf("the hosted labs API answered %d%s", r.status, codeSuffix(r))
		}
		if waited += wait; waited > followCap {
			fmt.Fprintln(a.Out, "\nStopped waiting after 15 minutes. Your hosted machine keeps going: dojo status shows it, dojo stop ends it.")
			return ErrNotReady
		}
		if err := a.sleep(ctx, wait); err != nil {
			fmt.Fprintln(a.Out, "\nStopped waiting. Your hosted machine keeps starting: dojo status shows it, dojo stop ends it.")
			return ErrNotReady
		}
	}
}

// printHosted prints what is new in lab; done is true once the lab is in a final state.
func (a *App) printHosted(ctx context.Context, lab *hostedLabView, seen map[string]bool, lastQueue *int) (done bool, err error) {
	say := func(key, line string) {
		if !seen[key] {
			seen[key] = true
			fmt.Fprintln(a.Out, line)
		}
	}
	switch lab.State {
	case "queued":
		if n := lab.QueuePosition; n != nil && *n != *lastQueue {
			*lastQueue = *n
			fmt.Fprintf(a.Out, hostedBusy+"\n", *n)
		}
		return false, nil
	case "ready", "preparing", "stopping", "ended", "failed":
	default:
		return false, nil
	}
	if !lab.FromPool && lab.State != "failed" {
		say("newvm", hostedNewVM)
	}
	for _, s := range lab.Steps {
		switch s.State {
		case "done":
			say(s.ID, stepDone[s.ID])
		case "skipped":
			say(s.ID, hostedNoKey)
		}
	}
	switch lab.State {
	case "ready":
		return true, a.hostedReady(ctx, lab)
	case "failed":
		fmt.Fprintln(a.Out, hostedFailure(lab.EndReason))
		_ = a.dropHosted()
		return true, ErrNotReady
	case "stopping", "ended":
		fmt.Fprintln(a.Out, hostedStopped)
		return true, a.dropHosted()
	}
	return false, nil
}

func hostedFailure(reason string) string {
	switch reason {
	case "setup":
		return "This ticket's setup failed on our side. Report it from the lab page on the web, or try another ticket."
	case "queue_timeout":
		return "No machine freed up in 30 minutes. Try again."
	}
	return "The machine did not start. Try again."
}

// dropHosted forgets the hosted lab once the API says it ended.
func (a *App) dropHosted() error {
	st, err := a.load()
	if err != nil || st.HostedLab == nil {
		return err
	}
	st.HostedLab = nil
	if err := a.save(st); err != nil {
		return err
	}
	a.removeHostedEntry()
	return nil
}

// removeHostedEntry clears the ssh dojo entry of the lab that ended; a
// failure leaves a stale entry, which the next start rewrites, so it is not reported.
func (a *App) removeHostedEntry() {
	removeEntry("dojo")
}

// removeEntry drops one Host entry of dojo_config and, when it was the last, the pinned gateway key.
func removeEntry(alias string) {
	dir, err := sshconfig.Dir()
	if err != nil {
		return
	}
	if left, err := sshconfig.RemoveHost(dir, alias); err == nil && left == 0 {
		_ = os.Remove(filepath.Join(dir, sshconfig.KnownHostsName))
	}
}

// stopHosted ends the hosted lab the state file remembers; handled is false when there is none.
func (a *App) stopHosted(ctx context.Context) (handled bool, err error) {
	st, err := a.load()
	if err != nil || st.HostedLab == nil {
		return false, nil //nolint:nilerr // an unreadable state file is the local stop's to report
	}
	r, err := a.hostedAPI(ctx, http.MethodDelete, "/v1/labs/current", nil)
	if err != nil {
		return true, err
	}
	switch r.status {
	case http.StatusAccepted:
	case http.StatusNoContent:
		fmt.Fprintln(a.Out, "No hosted lab is running.")
		return true, a.dropHosted()
	case http.StatusUnauthorized:
		return true, errors.New(errLoginText)
	default:
		return true, fmt.Errorf("the hosted labs API answered %d%s", r.status, codeSuffix(r))
	}
	fmt.Fprintln(a.Out, "Stopping your hosted machine. Your work in the repo is safe.")
	return true, a.dropHosted()
}

// hostedStatus prints the hosted lab's state, ticket and stop time; the API is the truth.
func (a *App) hostedStatus(ctx context.Context, st *state.State) {
	r, err := a.hostedAPI(ctx, http.MethodGet, "/v1/labs/current", nil)
	if err != nil || r.status != http.StatusOK {
		fmt.Fprintf(a.Out, "Hosted lab: unknown (%s)\n", printable(st.HostedLab.ItemID))
		return
	}
	lab, err := decodeLab(r)
	if err != nil || lab == nil || lab.State == "ended" || lab.State == "failed" {
		fmt.Fprintln(a.Out, "Hosted lab: none")
		_ = a.dropHosted()
		return
	}
	line := fmt.Sprintf("Hosted lab: %s (%s)", printable(lab.State), printable(st.HostedLab.ItemID))
	if lab.State == "queued" && lab.QueuePosition != nil {
		line += fmt.Sprintf(", number %d in line", *lab.QueuePosition)
	}
	if lab.ExpiresAt != nil {
		line += ", stops at " + lab.ExpiresAt.Local().Format("15:04")
	}
	fmt.Fprintln(a.Out, strings.TrimSpace(line))
}

// jsonField reads one string field of a JSON object; empty when absent.
func jsonField(body []byte, name string) string {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	s, _ := m[name].(string)
	return s
}
