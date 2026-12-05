package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kibanyadev/dojo/internal/lab"
	"github.com/kibanyadev/dojo/internal/sshconfig"
	"github.com/kibanyadev/dojo/internal/state"
)

const (
	hostedNotReady = "Your hosted machine is not ready yet. dojo status shows where it is."
	hostedNoSSHKey = "This hosted machine has no SSH key on it, because it was started from the web. Use the terminal on the lab page, or run dojo stop and start it again here."
	hostedNoSSH    = "dojo ssh needs the ssh command (OpenSSH)."
)

// HostedSSH is the lab.Backend of a hosted lab: the system ssh through the gateway (design 3.12, R26-R28).
// Every value reaches ssh as one argument, never through a shell.
type HostedSSH struct {
	Bin      string // the ssh command; empty means "ssh"
	Gateway  sshconfig.Gateway
	Identity string // the learner's private key
	Dir      string // the ssh directory holding dojo_config and dojo_known_hosts
	Exam     bool   // the machine is an exam machine: its entry is "Host exam"
}

// hostedSSHBin overrides the ssh command of every hosted backend; tests point it at a fake.
var hostedSSHBin string

var errNoHostedOp = errors.New("a hosted lab has no such operation: use dojo start and dojo stop")

func (h *HostedSSH) bin() string {
	if h.Bin != "" {
		return h.Bin
	}
	return "ssh"
}

// args builds the ssh command line. -F points at dojo_config so a broad Host * in the learner's own
// config cannot reach it, and the host key is pinned: StrictHostKeyChecking yes, our file only.
func (h *HostedSSH) args(extra, remote []string) ([]string, error) {
	if err := h.Gateway.Validate(); err != nil {
		return nil, err
	}
	kh, err := sshconfig.OptPath(filepath.Join(h.Dir, sshconfig.KnownHostsName))
	if err != nil {
		return nil, err
	}
	a := []string{"-F", filepath.Join(h.Dir, sshconfig.FileName), "-o", "UserKnownHostsFile=" + kh,
		"-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes", "-i", h.Identity, "-p", strconv.Itoa(h.Gateway.Port)}
	a = append(a, extra...)
	a = append(a, h.Gateway.User+"@"+h.Gateway.Host)
	return append(a, remote...), nil
}

func (h *HostedSSH) Name() string { return "hosted" }

func (h *HostedSSH) Available() error {
	if _, err := exec.LookPath(h.bin()); err != nil {
		return errors.New(hostedNoSSH) //nolint:staticcheck // learner-facing copy, ends with a period
	}
	return nil
}

func (h *HostedSSH) Exists(context.Context) (bool, error)       { return true, nil }
func (h *HostedSSH) Recreate(context.Context) error             { return errNoHostedOp }
func (h *HostedSSH) Reboot(context.Context) error               { return errNoHostedOp }
func (h *HostedSSH) Delete(context.Context) error               { return errNoHostedOp }
func (h *HostedSSH) AuthorizeKey(context.Context, []byte) error { return errNoHostedOp }

// SSHConfig is the "Host dojo" entry for this gateway, or "Host exam" for an exam machine.
func (h *HostedSSH) SSHConfig(_ context.Context, identityFile string) (string, error) {
	if h.Exam {
		return sshconfig.ExamBlock(h.Gateway, identityFile, h.Dir)
	}
	return sshconfig.HostedBlock(h.Gateway, identityFile, h.Dir)
}

// Shell attaches the terminal to a root shell on the machine.
func (h *HostedSSH) Shell(ctx context.Context) error {
	args, err := h.args(nil, nil)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, h.bin(), args...) //nolint:gosec // validated arguments, no shell
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// Run executes a bash script as root and returns its combined output and exit code. Exit 255 is
// ssh's own failure (no route, host key, key refused), reported as an error.
func (h *HostedSSH) Run(ctx context.Context, script []byte) ([]byte, int, error) {
	args, err := h.args([]string{"-T", "-o", "BatchMode=yes"}, []string{"bash", "-s"})
	if err != nil {
		return nil, -1, err
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, h.bin(), args...) //nolint:gosec // validated arguments, no shell
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(script), &out, &out
	var exit *exec.ExitError
	switch err := cmd.Run(); {
	case err == nil:
		return out.Bytes(), 0, nil
	case errors.As(err, &exit) && exit.ExitCode() != 255:
		return out.Bytes(), exit.ExitCode(), nil
	default:
		tail := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
		return out.Bytes(), -1, fmt.Errorf("ssh to the hosted machine failed: %w\n%s", err, strings.Join(tail[max(0, len(tail)-5):], "\n"))
	}
}

var _ lab.Backend = (*HostedSSH)(nil)

// hostedEntry pins the gateway host key and writes the ssh dojo entry for lab, using the key the
// start sent (priv; empty means the remembered or default key). It returns the backend that reaches it.
func (a *App) hostedEntry(ctx context.Context, st *state.State, lab *hostedLabView, priv string) (*HostedSSH, error) {
	if lab.SSH == nil {
		return nil, errors.New("the Dojo API did not say where the hosted machine is")
	}
	return a.installEntry(ctx, st, *lab.SSH, priv, false)
}

// installEntry pins gw's host key and writes the "Host dojo" (or, for an exam, "Host exam") entry.
func (a *App) installEntry(ctx context.Context, st *state.State, gw sshconfig.Gateway, priv string, exam bool) (*HostedSSH, error) {
	dir, err := sshconfig.Dir()
	if err != nil {
		return nil, err
	}
	if priv == "" {
		if priv, _, err = sshconfig.ResolveKey(dir, st.SSHKey); err != nil {
			return nil, err
		}
	}
	h := &HostedSSH{Bin: hostedSSHBin, Gateway: gw, Identity: priv, Dir: dir, Exam: exam}
	if err := h.Gateway.Validate(); err != nil {
		return nil, err
	}
	block, err := h.SSHConfig(ctx, priv)
	if err != nil {
		return nil, err
	}
	if err := sshconfig.WriteKnownHosts(dir, h.Gateway); err != nil {
		return nil, err
	}
	if err := sshconfig.Install(dir, block); err != nil {
		return nil, err
	}
	if st.SSHKey != priv {
		st.SSHKey = priv
		return h, a.save(st)
	}
	return h, nil
}

// hostedReady runs once the start sees the lab ready: R38 (the current ticket and its bundle), then
// the ssh dojo entry and the ready copy.
func (a *App) hostedReady(ctx context.Context, lab *hostedLabView) error {
	st, err := a.load()
	if err != nil || st.HostedLab == nil {
		return err
	}
	if _, err := a.fetchTicket(ctx, st.HostedLab.ItemID); err != nil {
		return fmt.Errorf("your hosted machine is ready but its ticket could not be saved: %w (run dojo start again)", err)
	}
	st.Current, st.HintsShown, st.LastCheck = st.HostedLab.ItemID, 0, ""
	if err := a.save(st); err != nil {
		return err
	}
	stops := ""
	if lab.ExpiresAt != nil {
		stops = " It stops at " + lab.ExpiresAt.Local().Format("15:04") + ", or after 15 minutes without typing."
	}
	fmt.Fprintln(a.Out, "Your hosted machine is ready."+stops)
	if keySkipped(lab) {
		fmt.Fprintln(a.Out, hostedNoSSHKey)
		return nil
	}
	if _, err := a.hostedEntry(ctx, st, lab, a.hostedPriv); err != nil {
		fmt.Fprintf(a.Out, "Warning: ssh dojo is not set up: %v\n", err)
		return nil
	}
	fmt.Fprintln(a.Out, "Connect with dojo ssh or ssh dojo.")
	return nil
}

func keySkipped(lab *hostedLabView) bool {
	for _, s := range lab.Steps {
		if s.ID == "key" && s.State == "skipped" {
			return true
		}
	}
	return false
}

// hostedTarget reads the current lab and, when it can be reached, refreshes the entry. msg is what to
// tell the learner when it cannot.
func (a *App) hostedTarget(ctx context.Context, st *state.State) (h *HostedSSH, msg string, err error) {
	r, err := a.hostedAPI(ctx, http.MethodGet, "/v1/labs/current", nil)
	switch {
	case err != nil:
		return nil, "", err
	case r.status == http.StatusUnauthorized:
		return nil, "", errors.New(errLoginText)
	case r.status != http.StatusOK:
		return nil, "", fmt.Errorf("the hosted labs API answered %d%s", r.status, codeSuffix(r))
	}
	lab, err := decodeLab(r)
	if err != nil {
		return nil, "", err
	}
	switch {
	case lab == nil || lab.State == "ended" || lab.State == "failed" || lab.State == "stopping":
		_ = a.dropHosted()
		return nil, hostedStopped, nil
	case lab.State != "ready" && lab.State != "running":
		return nil, hostedNotReady, nil
	case keySkipped(lab):
		return nil, hostedNoSSHKey, nil
	}
	h, err = a.hostedEntry(ctx, st, lab, "")
	return h, "", err
}

// sshHosted is dojo ssh on a hosted lab; handled is false when the state file has none.
func (a *App) sshHosted(ctx context.Context) (handled bool, err error) {
	st, err := a.load()
	if err != nil || st.HostedLab == nil {
		return false, nil //nolint:nilerr // an unreadable state file is the local ssh's to report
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
	fmt.Fprintln(a.Out, "You're on your hosted machine (no internet). Type exit to leave.")
	err = h.Shell(ctx)
	if err != nil && ctx.Err() == nil {
		var exit *exec.ExitError
		a.hostedExitReason(ctx, errors.As(err, &exit) && exit.ExitCode() == 255 || !errors.As(err, &exit))
	}
	return true, err
}

// HostedBackend is the backend of the learner's running hosted lab, with the ssh entry refreshed.
func (a *App) HostedBackend(ctx context.Context) (lab.Backend, error) {
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	if st.HostedLab == nil {
		return nil, errors.New("no hosted lab: run dojo start --hosted <role>/<ticket>")
	}
	h, msg, err := a.hostedTarget(ctx, st)
	if err == nil && msg != "" {
		err = errors.New(msg)
	}
	if err != nil {
		return nil, err
	}
	return h, nil
}
