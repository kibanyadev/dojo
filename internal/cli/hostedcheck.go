package cli

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

const (
	hostedCheckIntro = "Checking on your hosted machine. Hosted labs check without a reboot."
	hostedPermission = "If ssh said Permission denied: the machine has the key of the computer that started it. Run dojo stop, then dojo start --hosted here."
)

// checkHosted is dojo check on a hosted lab (design 3.12, R37); handled is false when the state file has none.
func (a *App) checkHosted(ctx context.Context, repo string) (handled bool, err error) {
	st, err := a.load()
	if err != nil || st.HostedLab == nil {
		return false, nil //nolint:nilerr // an unreadable state file is the local check's to report
	}
	h, msg, err := a.hostedTarget(ctx, st)
	if err != nil {
		return true, err
	}
	if msg != "" {
		fmt.Fprintln(a.Out, msg)
		return true, ErrNotReady
	}
	if err := h.Available(); err != nil {
		return true, err
	}
	err = a.check(ctx, h, false, repo)
	a.retryPush(ctx)
	return true, err
}

// hostedExitReason says why ssh ended, from one read of the lab: the reason it stopped, or the key hint
// when ssh itself failed (exit 255) while it still runs; a shell that exited non-zero gets no hint. An unreadable lab says nothing more than ssh did.
func (a *App) hostedExitReason(ctx context.Context, sshFailed bool) {
	r, err := a.hostedAPI(ctx, http.MethodGet, "/v1/labs/current", nil)
	if err != nil || r.status != http.StatusOK {
		return
	}
	lab, err := decodeLab(r)
	if err != nil {
		return
	}
	switch {
	case lab == nil:
		fmt.Fprintln(a.Out, hostedStopped)
		_ = a.dropHosted()
	case lab.State == "ended" || lab.State == "stopping" || lab.State == "failed":
		fmt.Fprintln(a.Out, a.endedText(lab))
		_ = a.dropHosted()
	case sshFailed:
		fmt.Fprintln(a.Out, hostedPermission)
	}
}

// endedText is the copy for a lab that ended, by its end_reason; quota names the month it ran out in.
func (a *App) endedText(lab *hostedLabView) string {
	switch lab.EndReason {
	case "idle":
		return "Your hosted machine stopped after 15 minutes without typing. Your work in the repo is safe."
	case "expired":
		return "Your hosted machine reached its 90 minute limit."
	case "quota":
		at := a.now()
		if lab.EndedAt != nil {
			at = *lab.EndedAt
		}
		at = at.UTC()
		next := time.Date(at.Year(), at.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		return fmt.Sprintf("Your hosted hours for %s are used up, so the machine stopped. They reset on 1 %s.", at.Month(), next.Month())
	}
	return hostedStopped
}
