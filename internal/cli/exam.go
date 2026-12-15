package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/kibanyadev/dojo/internal/sshconfig"
	"github.com/kibanyadev/dojo/internal/state"
)

const (
	examDefaultRole = "support-l1"
	examBanner      = "Exam machine (no internet, no AI, no hints)."
	examNone        = "No exam is open. Run dojo exam check first."
	examPaused      = "Your exam is paused. Resume it on the exam page."
	examNotReady    = "Your exam machine is not ready yet."
	examLost        = "Your exam machine stopped working. This attempt does not count. You can start again now. Run dojo exam check."
	examPermission  = "If ssh said Permission denied: the exam machine has the key dojo exam check sent. Use the terminal on the exam page instead."
	mcpOffText      = "dojo mcp is off while your exam is open."
)

type examReason struct {
	Code       string     `json:"code"`
	Count      int        `json:"count"`
	Role       string     `json:"role"`
	RetryAfter *time.Time `json:"retry_after"`
}

type examRules struct {
	Title      string       `json:"title"`
	DurationS  int64        `json:"duration_s"`
	TimeFactor float64      `json:"time_factor"`
	CanStart   bool         `json:"can_start"`
	Reasons    []examReason `json:"reasons"`
	Current    *struct {
		State string `json:"state"`
	} `json:"current"`
	Gateway *sshconfig.Endpoint `json:"gateway"`
}

// examView is the attempt object of design 3.13 (the fields the CLI reads).
type examView struct {
	Role      string    `json:"role"`
	RoleTitle string    `json:"role_title"`
	State     string    `json:"state"`
	ServerNow time.Time `json:"server_now"`
	Clock     struct {
		Deadline    *time.Time `json:"deadline"`
		PauseEndsAt *time.Time `json:"pause_ends_at"`
	} `json:"clock"`
	Preflight []struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Version string `json:"version"`
	} `json:"preflight"`
	Machine *struct {
		SSH *sshconfig.Gateway `json:"ssh"`
	} `json:"machine"`
	Parts []struct {
		Title string `json:"title"`
		Items []struct {
			Kind string `json:"kind"`
			Body string `json:"body"`
		} `json:"items"`
	} `json:"parts"`
	Result struct {
		Result string `json:"result"`
	} `json:"result"`
	Appeal *struct {
		State string `json:"state"`
	} `json:"appeal"`
}

// examAPI calls the exams API as the signed-in learner.
func (a *App) examAPI(ctx context.Context, method, path string, body any) (*apiReply, error) {
	token, err := state.LoadToken()
	api := a.telemetryAPI()
	switch {
	case err != nil:
		return nil, errors.New(errLoginText)
	case api == "":
		return nil, errors.New("no Dojo API address: set DOJO_API_URL")
	}
	r, err := a.callAPI(ctx, method, api, path, token, body)
	switch {
	case err != nil:
		return nil, orCanceled(ctx, netErr("the Dojo API did not answer", err))
	case r.status == http.StatusUnauthorized:
		return nil, errors.New(errLoginText)
	}
	return r, nil
}

func apiFailure(r *apiReply) error {
	return fmt.Errorf("the Dojo API answered %d%s", r.status, codeSuffix(r))
}

// currentExam reads the learner's current attempt; nil when there is none.
func (a *App) currentExam(ctx context.Context) (*examView, error) {
	r, err := a.examAPI(ctx, http.MethodGet, "/v1/exams/current", nil)
	if err != nil {
		return nil, err
	}
	if r.status != http.StatusOK {
		return nil, apiFailure(r)
	}
	return decodeExam(r)
}

func decodeExam(r *apiReply) (*examView, error) {
	var out struct {
		Attempt *examView `json:"attempt"`
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		return nil, fmt.Errorf("the Dojo API sent an answer dojo cannot read: %w", err)
	}
	return out.Attempt, nil
}

// examCmd is dojo exam: bare it connects, check and submit are its subcommands.
func (a *App) examCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return a.examConnect(ctx)
	}
	fset := flag.NewFlagSet("exam "+args[0], flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	var testOut, yes *bool
	switch args[0] {
	case "check":
		testOut = fset.Bool("test-out", false, "skip the tickets rule")
	case "submit":
		yes = fset.Bool("yes", false, "do not ask")
	default:
		return fmt.Errorf("unknown command %q (see dojo help)", "exam "+args[0])
	}
	var pos []string
	for rest := args[1:]; ; {
		if err := fset.Parse(rest); err != nil {
			return fmt.Errorf("%w (see dojo help)", err)
		}
		if fset.NArg() == 0 {
			break
		}
		pos, rest = append(pos, fset.Arg(0)), fset.Args()[1:]
	}
	if args[0] == "submit" {
		if len(pos) != 0 {
			return errors.New("usage: dojo exam submit [--yes]")
		}
		return a.examSubmit(ctx, *yes)
	}
	role := examDefaultRole
	if len(pos) > 1 {
		return errors.New("usage: dojo exam check [--test-out] [role]")
	} else if len(pos) == 1 {
		role = pos[0]
	}
	return a.examCheck(ctx, role, *testOut)
}

// examCheck is dojo exam check: the rules in words, then the preflight attempt and its lines.
func (a *App) examCheck(ctx context.Context, role string, testOut bool) error {
	r, err := a.examAPI(ctx, http.MethodGet, "/v1/exams/"+url.PathEscape(role), nil)
	switch {
	case err != nil:
		return err
	case r.status == http.StatusNotFound:
		return fmt.Errorf("there is no exam for %q", role)
	case r.status != http.StatusOK:
		return apiFailure(r)
	}
	var rules examRules
	if err := json.Unmarshal(r.body, &rules); err != nil {
		return fmt.Errorf("the Dojo API sent an answer dojo cannot read: %w", err)
	}
	if c := rules.Current; c != nil && examOpenState(c.State) {
		fmt.Fprintln(a.Out, "You already have an exam open. Run dojo exam to connect, or dojo status to see where it is.")
		return nil
	}
	if !rules.CanStart {
		a.printReasons(rules.Title, rules.Reasons)
		return ErrNotReady
	}
	sshStatus, sshLine := a.sshCheck(ctx, rules.Gateway)
	at, err := a.openPreflight(ctx, role, testOut, rules, sshStatus)
	if err != nil || at == nil {
		return err
	}
	failed := false
	for _, c := range at.Preflight {
		line := examLine(c.ID, c.Status, c.Version)
		if c.ID == "ssh" && sshLine != "" {
			line = sshLine
		}
		fmt.Fprintln(a.Out, line)
		failed = failed || (c.Status == "failed" && (c.ID == "rules" || c.ID == "hosted_lab" || c.ID == "exam_slot"))
	}
	if failed {
		fmt.Fprintln(a.Out, "Not ready yet. Fix the lines above and run dojo exam check again.")
		return ErrNotReady
	}
	fmt.Fprintf(a.Out, "Ready. Start the exam on %s/app/exam/%s when you have %s.\n", a.telemetryAPI(), url.PathEscape(role), examHours(rules))
	return nil
}

// examOpenState is a state that holds the exam slot; ended and appealed attempts leave the call to the eligibility rules.
func examOpenState(state string) bool {
	switch state {
	case "preparing", "running", "paused", "submitted", "grade_pending":
		return true
	}
	return false
}

// openPreflight creates or reuses the preflight attempt and reports this computer's lines to it.
func (a *App) openPreflight(ctx context.Context, role string, testOut bool, rules examRules, sshStatus string) (*examView, error) {
	r, err := a.examAPI(ctx, http.MethodPost, "/v1/exams/"+url.PathEscape(role)+"/attempts", map[string]bool{"test_out": testOut})
	if err != nil {
		return nil, err
	}
	if r.status == http.StatusForbidden && r.code == "exam_not_eligible" {
		var body struct {
			Reasons []examReason `json:"reasons"`
		}
		_ = json.Unmarshal(r.body, &body)
		a.printReasons(rules.Title, body.Reasons)
		return nil, ErrNotReady
	}
	if r.status != http.StatusCreated && r.status != http.StatusOK {
		return nil, apiFailure(r)
	}
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	report := map[string]any{"cli_version": cleanVersion(Version), "ssh": sshStatus, "local_lab": a.localLabRunning(ctx)}
	if dir, err := sshconfig.Dir(); err == nil {
		if _, pub, err := sshconfig.ResolveKey(dir, st.SSHKey); err == nil {
			report["ssh_public_key"] = strings.TrimSpace(string(pub))
		}
	}
	r, err = a.examAPI(ctx, http.MethodPut, "/v1/exams/current/preflight", report)
	switch {
	case err != nil:
		return nil, err
	case r.status == http.StatusConflict && r.code == "not_preflight":
		fmt.Fprintln(a.Out, "Your exam has already started. Run dojo exam to connect.")
		return nil, nil
	case r.status != http.StatusOK:
		return nil, apiFailure(r)
	}
	return decodeExam(r)
}

// sshCheck is the ssh item of the report and, when it has something specific to say, its line. It needs
// the ssh binary and, when the API advertises a gateway, a handshake with it: the key exchange completes
// and the host key is the advertised one. Authentication is never tried, so the check needs no
// credentials; the gateway refusing a stranger is the expected end. Without an advertised gateway only
// the binary is checked ("skipped"). The result is advisory (design 3.13, R60).
func (a *App) sshCheck(ctx context.Context, gw *sshconfig.Endpoint) (status, line string) {
	bin := hostedSSHBin
	if bin == "" {
		bin = "ssh"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return "failed", "ssh is not installed. The terminal on the exam page needs no ssh."
	}
	if gw == nil {
		return "skipped", ""
	}
	if gw.Validate() != nil {
		return "failed", "The Dojo API sent a gateway address dojo cannot use. The terminal on the exam page needs no ssh."
	}
	switch err := gw.Handshake(ctx); {
	case err == nil:
		return "ok", "ssh works: the exam gateway answered and its key matches."
	case errors.Is(err, sshconfig.ErrHostKeyMismatch):
		return "failed", "The exam gateway key is not the one Dojo published. Do not connect with ssh; use the terminal on the exam page."
	default:
		return "failed", "ssh cannot reach the exam gateway from this network. The terminal on the exam page needs no ssh."
	}
}

func (a *App) localLabRunning(ctx context.Context) bool {
	if a.NewBackend == nil {
		return false
	}
	b, err := a.NewBackend(a.BackendName)
	if err != nil || b == nil || b.Available() != nil {
		return false
	}
	ok, err := b.Exists(ctx)
	return err == nil && ok
}

func (a *App) printReasons(title string, rs []examReason) {
	for _, r := range rs {
		var s string
		switch r.Code {
		case "exam_not_ready":
			s = "The " + title + " exam is not ready yet."
		case "passed":
			s = "You already passed " + title + "."
		case "tickets_left":
			s = fmt.Sprintf("%d %s tickets left to pass.", r.Count, title)
			if r.Count == 1 {
				s = "1 " + title + " ticket left to pass."
			}
		case "open_attempt":
			s = "You already have an exam open for " + printable(r.Role) + ". Run dojo exam."
		case "retry_wait":
			s = "You can take it again from " + r.RetryAfter.Local().Format("2 January") + "."
		case "supporter_only":
			s = "This exam needs Supporter."
		default:
			s = "Not allowed: " + printable(r.Code) + "."
		}
		fmt.Fprintln(a.Out, s)
	}
}

func examLine(id, status, version string) string {
	ok := status == "ok"
	pick := func(good, other string) string {
		if ok {
			return good
		}
		return other
	}
	switch id {
	case "rules":
		return pick("Rules: you can take this exam.", "Rules: you cannot take this exam yet.")
	case "hosted_lab":
		return pick("No hosted lab is running.", "A hosted lab is running. Run dojo stop first.")
	case "exam_slot":
		return pick("An exam machine is free.", "All exam machines are busy. Try again later.")
	case "cli_version":
		if status == "warn" {
			return "This dojo is older than the exam needs. Update it."
		}
		return pick(strings.TrimSpace("dojo "+printable(version)+" is up to date."), "dojo version: not checked.")
	case "ssh":
		return pick("ssh works.", "ssh to the exam machine is checked when you connect. The terminal on the exam page needs no ssh.")
	case "local_lab":
		if status == "warn" {
			return "A local lab is running. Run dojo stop to free your computer."
		}
		return pick("No local lab is running.", "Local lab: not checked.")
	}
	return printable(id) + ": " + printable(status)
}

// examHours is the time to keep free, with the learner's extra time included.
func examHours(r examRules) string {
	s := int64(float64(r.DurationS) * max(r.TimeFactor, 1))
	if s%3600 == 0 {
		return fmt.Sprintf("%d free hours", s/3600)
	}
	return hoursText(s) + " free"
}

// examConnect is bare dojo exam: it writes the ssh exam entry and opens the machine.
func (a *App) examConnect(ctx context.Context) error {
	at, err := a.currentExam(ctx)
	if err != nil {
		return err
	}
	if at == nil || !examLive(at.State) {
		a.removeExamEntry()
	}
	msg := ""
	switch {
	case at == nil:
		msg = examNone
	case at.State == "lost":
		msg = examLost
	case at.State == "voided":
		msg = "This attempt was voided. You can start again: run dojo exam check."
	case at.State == "preflight":
		msg = fmt.Sprintf("Your exam has not started. Start it on %s/app/exam/%s.", a.telemetryAPI(), url.PathEscape(at.Role))
	case at.State == "paused":
		msg = examPaused
	case at.State != "preparing" && at.State != "running":
		msg = "Your exam is over. dojo status shows where it is."
	case at.Machine == nil || at.Machine.SSH == nil:
		msg = examNotReady
	}
	if msg != "" {
		fmt.Fprintln(a.Out, msg)
		return ErrNotReady
	}
	st, err := a.load()
	if err != nil {
		return err
	}
	h, err := a.installEntry(ctx, st, *at.Machine.SSH, "", true)
	if err != nil {
		return fmt.Errorf("ssh exam is not set up: %w (the terminal on the exam page works without it)", err)
	}
	if err := h.Available(); err != nil {
		return err
	}
	if at.State == "running" && at.Clock.Deadline != nil {
		fmt.Fprintf(a.Out, "%s The clock is running: %s left.\n", examBanner, hoursText(int64(at.Clock.Deadline.Sub(at.ServerNow).Seconds())))
	} else {
		fmt.Fprintln(a.Out, examBanner+" Connecting starts the clock.")
	}
	err = h.Shell(ctx)
	if err != nil && ctx.Err() == nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 255 || !errors.As(err, &exit) {
			fmt.Fprintln(a.Out, examPermission)
		}
	}
	return err
}

// examSubmit is dojo exam submit: it shows what is answered, asks, and ends the exam.
func (a *App) examSubmit(ctx context.Context, yes bool) error {
	at, err := a.currentExam(ctx)
	if err != nil {
		return err
	}
	msg := ""
	switch {
	case at == nil:
		msg = examNone
	case at.State == "lost":
		msg = examLost
	case at.State == "paused":
		msg = "Your exam is paused. Resume it on the exam page before you submit."
	case at.State != "running":
		msg = "Nothing to submit: your exam is " + printable(strings.ReplaceAll(at.State, "_", " ")) + "."
	}
	if msg != "" {
		fmt.Fprintln(a.Out, msg)
		return ErrNotReady
	}
	var done, open []string
	for _, p := range at.Parts {
		boxes, filled := 0, false
		for _, it := range p.Items {
			if it.Kind == "rubric" {
				boxes++
				filled = filled || strings.TrimSpace(it.Body) != ""
			}
		}
		switch {
		case boxes == 0:
		case filled:
			done = append(done, printable(p.Title))
		default:
			open = append(open, printable(p.Title))
		}
	}
	if len(done) > 0 {
		fmt.Fprintln(a.Out, "Parts with an answer: "+strings.Join(done, ", "))
	}
	if len(open) > 0 {
		fmt.Fprintln(a.Out, "Parts not started: "+strings.Join(open, ", "))
	}
	if !yes {
		if a.In == nil {
			return errors.New("dojo exam submit needs a terminal to ask; use --yes")
		}
		fmt.Fprint(a.Out, "Submit now? You cannot change anything after. [y/N] ")
		line, _ := bufio.NewReader(a.In).ReadString('\n')
		if l := strings.ToLower(strings.TrimSpace(line)); l != "y" && l != "yes" {
			fmt.Fprintln(a.Out, "\nNot submitted.")
			return ErrNotReady
		}
	}
	r, err := a.examAPI(ctx, http.MethodPost, "/v1/exams/current/submit", map[string]bool{"confirm": true})
	switch {
	case err != nil:
		return err
	case r.status == http.StatusConflict && r.code == "exam_machine_lost":
		fmt.Fprintln(a.Out, examLost)
		return ErrNotReady
	case r.status == http.StatusConflict && r.code == "exam_not_running":
		fmt.Fprintln(a.Out, "Your exam is not running, so there is nothing to submit.")
		return ErrNotReady
	case r.status != http.StatusOK:
		return apiFailure(r)
	}
	a.removeExamEntry()
	fmt.Fprintln(a.Out, "Submitted. Checking your work. dojo status shows where it is.")
	return nil
}

// examStatus prints the exam line of dojo status; it stays silent when the API cannot say.
func (a *App) examStatus(ctx context.Context) {
	if _, err := state.LoadToken(); err != nil || a.telemetryAPI() == "" {
		return
	}
	at, err := a.currentExam(ctx)
	if err != nil {
		return
	}
	if at == nil || !examLive(at.State) {
		a.removeExamEntry()
	}
	if at != nil {
		fmt.Fprintln(a.Out, examStatusLine(at))
	}
}

// examLive is a state in which the exam machine can still be reached, so the ssh exam entry stays.
func examLive(state string) bool {
	return state == "preparing" || state == "running" || state == "paused"
}

// removeExamEntry drops the ssh exam entry once the exam is over, as 3.12 drops ssh dojo with its lab, and
// the pinned gateway key with the last entry. A failure leaves a stale entry the next exam rewrites.
func (a *App) removeExamEntry() {
	removeEntry("exam")
}

func examStatusLine(at *examView) string {
	head := "Exam: " + printable(at.RoleTitle) + ", "
	switch at.State {
	case "preflight":
		return head + "not started."
	case "preparing":
		return head + "machine preparing."
	case "running":
		if at.Clock.Deadline != nil {
			return head + "running, " + hoursText(int64(at.Clock.Deadline.Sub(at.ServerNow).Seconds())) + " left."
		}
		return head + "running."
	case "paused":
		if at.Clock.PauseEndsAt != nil {
			return head + "paused, resumes by " + at.Clock.PauseEndsAt.Local().Format("15:04") + "."
		}
		return head + "paused."
	case "submitted":
		return head + "submitted. Checking your work."
	case "grade_pending":
		return head + "submitted. Checking your pass."
	case "published", "appealed":
		line := head + "result: " + printable(strings.ReplaceAll(at.Result.Result, "_", " ")) + ". See the details on the exam page."
		if at.State == "appealed" || (at.Appeal != nil && at.Appeal.State == "open") {
			line += " Appeal open."
		}
		return line
	case "voided":
		return head + "voided. You can start again with dojo exam check."
	case "lost":
		return head + "machine lost, does not count."
	}
	return head + printable(at.State) + "."
}

// mcpExamGuard refuses dojo mcp while an exam is open. Without a login, an API address or an answer
// within 3 seconds it cannot know, and lets the server start.
func (a *App) mcpExamGuard(ctx context.Context) error {
	token, err := state.LoadToken()
	api := a.telemetryAPI()
	if err != nil || api == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	r, err := a.callAPI(ctx, http.MethodGet, api, "/v1/me", token, nil)
	if err != nil || r.status != http.StatusOK {
		return nil
	}
	var me struct {
		ExamOpen bool `json:"exam_open"`
	}
	if json.Unmarshal(r.body, &me) == nil && me.ExamOpen {
		if a.Err != nil {
			fmt.Fprintln(a.Err, mcpOffText)
		}
		return ErrNotReady
	}
	return nil
}
