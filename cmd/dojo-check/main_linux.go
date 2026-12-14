package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	a.Changes = d.diff(req.Watch, req.Baseline)
	out, err := fit(&a, time.Since(start).Milliseconds())
	if err != nil {
		fmt.Fprintln(stderr, "dojo-check:", err)
		return exitFault
	}
	if _, err := stdout.Write(out); err != nil {
		return exitFault
	}
	return exitOK
}

// maxDurationMS is the widest duration_ms the watchdog allows.
const maxDurationMS = int64(deadline / time.Millisecond)

// fit encodes the answer within 16 KiB, newline included, dropping changes from the end so the watch
// order holds. The trim is sized with the widest duration, so the same disk keeps the same changes
// however long the run took.
func fit(a *checks.Answer, ms int64) ([]byte, error) {
	a.DurationMS = maxDurationMS
	for {
		out, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		if len(out)+1 <= checks.MaxAnswerBytes {
			break
		}
		if len(a.Changes) == 0 {
			return nil, errors.New("answer too large")
		}
		a.Changes = a.Changes[:len(a.Changes)-1]
	}
	a.DurationMS = min(max(ms, 0), maxDurationMS)
	out, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}
