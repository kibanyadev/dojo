package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/kibanyadev/dojo/cmd/dojo-check/internal/drop"
	"github.com/kibanyadev/dojo/internal/exam/checks"
)

const (
	evidence    = "/evidence"
	deadline    = 60 * time.Second
	exitOK      = 0
	exitRefused = 1
	exitDrop    = 2
	exitFault   = 3
)

func main() {
	start := time.Now()
	watchdog(deadline, os.Stderr, os.Exit)
	if err := drop.Drop(); err != nil {
		fmt.Fprintln(os.Stderr, "dojo-check: privilege drop failed:", err)
		os.Exit(exitDrop)
	}
	os.Exit(safely(func() int { return run(os.Stdin, os.Stdout, os.Stderr, evidence, start) }, os.Stderr))
}

// safely turns a panic in f into exit 3: exit 2 is reserved for a failed drop. A runtime fatal error
// (out of memory, a concurrent map write) cannot be recovered; the watchdog still ends the process with 3.
func safely(f func() int, stderr io.Writer) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintln(stderr, "dojo-check: internal error:", r)
			code = exitFault
		}
	}()
	return f()
}

// watchdog ends the process with exit 3 once d has passed, whatever it is doing.
func watchdog(d time.Duration, stderr io.Writer, exit func(int)) (stop func() bool) {
	return time.AfterFunc(d, func() {
		go fmt.Fprintln(stderr, "dojo-check: watchdog")
		exit(exitFault)
	}).Stop
}

func run(stdin io.Reader, stdout, stderr io.Writer, root string, start time.Time) int {
	raw, err := io.ReadAll(io.LimitReader(stdin, checks.MaxRequestBytes+1))
	if err != nil {
		fmt.Fprintln(stderr, "dojo-check: read request:", err)
		return exitRefused
	}
	req, err := checks.ParseRequest(raw)
	if err == nil {
		err = supported(req)
	}
	if err != nil {
		fmt.Fprintln(stderr, "dojo-check: request refused:", err)
		return exitRefused
	}
	d, err := openDisk(root)
	if err != nil {
		fmt.Fprintln(stderr, "dojo-check:", err)
		return exitFault
	}
	defer d.close()
	a := checks.Answer{Version: checks.Version, Results: make([]checks.Result, 0, len(req.Checks)), Changes: []checks.Change{}}
	for i := range req.Checks {
		r := d.check(&req.Checks[i])
		if r == "" {
			fmt.Fprintln(stderr, "dojo-check: internal error on check", req.Checks[i].ID)
			return exitFault
		}
		a.Results = append(a.Results, checks.Result{ID: req.Checks[i].ID, Passed: r == checks.ReasonOK, Reason: r})
	}
	a.DurationMS = time.Since(start).Milliseconds()
	out, err := json.Marshal(a)
	if err != nil || len(out)+1 > checks.MaxAnswerBytes {
		fmt.Fprintln(stderr, "dojo-check: answer too large or unencodable")
		return exitFault
	}
	if _, err := stdout.Write(append(out, '\n')); err != nil {
		return exitFault
	}
	return exitOK
}

// supported refuses what a later PR builds: the guest's accounts (owner and group names, user, group, unit)
// and the diff, so a request never gets an empty changes list for a watch it did not read.
func supported(req *checks.Request) error {
	if len(req.Watch) > 0 {
		return errors.New("watch paths are not supported yet")
	}
	for _, c := range req.Checks {
		alts := c.Any
		if alts == nil {
			alts = []checks.Assertion{c.Assertion}
		}
		for _, a := range alts {
			if a.User != nil || a.Group != nil || a.Unit != nil {
				return fmt.Errorf("check %s: user, group and unit assertions are not supported yet", c.ID)
			}
			if a.Is != nil && (!numeric(a.Is.Owner) || !numeric(a.Is.Group)) {
				return fmt.Errorf("check %s: owner and group names are not supported yet", c.ID)
			}
		}
	}
	return nil
}

func numeric(s string) bool {
	if s == "" {
		return true
	}
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}
