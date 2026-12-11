package gateway

import (
	"errors"
	"io"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

var ptyTerms = map[string]bool{"xterm": true, "xterm-256color": true, "screen": true, "screen-256color": true,
	"tmux": true, "tmux-256color": true, "vt100": true, "linux": true}

var signals = map[string]bool{"ABRT": true, "ALRM": true, "FPE": true, "HUP": true, "ILL": true, "INT": true, "KILL": true,
	"PIPE": true, "QUIT": true, "SEGV": true, "TERM": true, "USR1": true, "USR2": true}

// closeGrace is how long a closed learner channel waits for the machine side to drain.
const closeGrace = 2 * time.Second

type ptyReq struct {
	Term                    string
	Cols, Rows, Width, High uint32
	Modes                   string
}

type winChange struct{ Cols, Rows, Width, High uint32 }

type oneString struct{ S string }

func clamp(v, lo, hi uint32) uint32 { return min(max(v, lo), hi) }

// filter applies R27 to one learner request: the payload to forward, or false to refuse it.
func filter(r *ssh.Request, started *bool) ([]byte, bool) {
	switch r.Type {
	case "pty-req":
		var p ptyReq
		if ssh.Unmarshal(r.Payload, &p) != nil {
			return nil, false
		}
		if !ptyTerms[p.Term] {
			p.Term = "xterm-256color"
		}
		p.Cols, p.Rows = clamp(p.Cols, 10, 500), clamp(p.Rows, 5, 200)
		return ssh.Marshal(p), true
	case "window-change":
		var w winChange
		if ssh.Unmarshal(r.Payload, &w) != nil {
			return nil, false
		}
		w.Cols, w.Rows = clamp(w.Cols, 10, 500), clamp(w.Rows, 5, 200)
		return ssh.Marshal(w), true
	case "shell":
		if *started || len(r.Payload) != 0 {
			return nil, false
		}
		*started = true
		return nil, true
	case "exec", "subsystem", "signal":
		var s oneString
		if ssh.Unmarshal(r.Payload, &s) != nil {
			return nil, false
		}
		switch {
		case r.Type == "signal":
			return r.Payload, signals[s.S]
		case *started || (r.Type == "exec" && len(s.S) > maxCommand) || (r.Type == "subsystem" && s.S != "sftp"):
			return nil, false
		}
		*started = true
		return r.Payload, true
	}
	return nil, false // env, auth-agent-req, x11-req and anything else
}

// proxyChannel accepts one learner session channel and mirrors it onto a session channel on the machine.
//
// release gives back the connection's channel slot (once, whatever the path). It is called when the machine side has
// drained, which can be after proxyChannel returns: a command without a pty keeps the machine's sshd from answering the
// close until it exits, and a copy blocked on that channel cannot be interrupted, so the slot stays held until the
// onward connection ends and frees the copies. That bounds what one connection can leak.
//
// startTimeout bounds every forwarded request that wants a reply: a machine that accepts the channel and never answers
// would otherwise hang the learner. When it passes, or when the learner's channel goes away while a request is waiting,
// the learner fails fast (reply false, learner channel closed) and the upstream channel is closed. The slot is not freed
// here: it stays held until the machine side drains, as above, so a machine that never acks the close can strand at
// most maxChannels sets of goroutines per connection, and further channels are rejected while they are held.
func proxyChannel(nch ssh.NewChannel, onward *ssh.Client, tr Tracker, id string, startTimeout time.Duration, release func()) {
	var once sync.Once
	free := func() { once.Do(release) }
	oc, oreqs, err := onward.OpenChannel("session", nil)
	if err != nil {
		_ = nch.Reject(ssh.ConnectionFailed, "machine unreachable")
		free()
		return
	}
	lc, lreqs, err := nch.Accept()
	if err != nil {
		_ = oc.Close()
		free()
		return
	}
	var out sync.WaitGroup
	out.Add(3)
	go func() { // exit-status and exit-signal come back
		defer out.Done()
		for r := range oreqs {
			if r.Type == "exit-status" || r.Type == "exit-signal" {
				_, _ = lc.SendRequest(r.Type, false, r.Payload)
			}
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
		}
	}()
	go func() { defer out.Done(); _, _ = io.Copy(lc, oc) }()
	go func() { defer out.Done(); _, _ = io.Copy(lc.Stderr(), oc.Stderr()) }()
	var in sync.WaitGroup
	in.Add(1)
	go func() { // learner input, counted as activity (R29)
		defer in.Done()
		_, _ = io.Copy(oc, countReader{lc, tr, id})
		_ = oc.CloseWrite()
	}()
	// handling guards each learner request from forwarding to its reply. The machine may answer a start request, write,
	// send exit-status and close in one burst; closing the learner's channel before the reply is sent makes the
	// client's Start fail with EOF and drop the exit status.
	var handling sync.Mutex
	go func() { // the machine side ended: close the learner's channel (after any pending reply), which ends lreqs
		out.Wait()
		handling.Lock()
		_ = lc.Close()
		handling.Unlock()
	}()

	// The learner's requests are read by a pump so that the channel closing is seen while a forward is waiting.
	// The pump never blocks: past the buffer a request is refused, so the close is seen promptly and the memory is bounded.
	reqs := make(chan *ssh.Request, 64)
	gone := make(chan struct{})
	go func() {
		defer close(reqs)
		for r := range lreqs {
			select {
			case reqs <- r:
			default:
				if r.WantReply {
					_ = r.Reply(false, nil)
				}
			}
		}
		close(gone)
	}()

	started := false
	for r := range reqs {
		handling.Lock()
		payload, ok := filter(r, &started)
		abandoned := false
		if ok {
			var sent bool
			sent, abandoned, err = forward(oc, r, payload, startTimeout, gone)
			ok = err == nil && sent
			if abandoned { // the machine never answered, or the learner left; the slot stays held until the machine drains
				_ = oc.Close()
			}
			if r.Type == "exec" {
				tr.Input(id, len(payload))
			}
			if !ok && (r.Type == "shell" || r.Type == "exec" || r.Type == "subsystem") {
				_ = oc.Close() // the machine refused to start it: end the channel rather than leave it half open
			}
		}
		if r.WantReply {
			_ = r.Reply(ok, nil)
		}
		if abandoned {
			_ = lc.Close() // after the reply: a locally closed channel refuses it
		}
		handling.Unlock()
	}
	_ = oc.Close() // the learner's channel ended: unblock the machine side
	// The wait is bounded so the handler can return (the session's wg.Wait runs before onward.Close); after the grace
	// the copies and this goroutine end with the onward connection.
	drained := make(chan struct{})
	go func() { out.Wait(); free(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(closeGrace):
	}
	_ = lc.Close()
	in.Wait()
}

// forward sends one request upstream. A request that wants a reply is abandoned when timeout passes or gone closes
// (the learner's channel ended): the blocked SendRequest cannot be interrupted, so it is left to end with the onward
// connection.
func forward(oc ssh.Channel, r *ssh.Request, payload []byte, timeout time.Duration, gone <-chan struct{}) (sent, abandoned bool, err error) {
	if !r.WantReply {
		sent, err = oc.SendRequest(r.Type, false, payload)
		return sent, false, err
	}
	type result struct {
		sent bool
		err  error
	}
	res := make(chan result, 1)
	go func() {
		s, e := oc.SendRequest(r.Type, true, payload)
		res <- result{s, e}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v := <-res:
		return v.sent, false, v.err
	case <-timer.C:
		return false, true, errStartTimeout
	case <-gone:
		return false, true, errStartTimeout
	}
}

var errStartTimeout = errors.New("gateway: start request not answered")

type countReader struct {
	r  io.Reader
	tr Tracker
	id string
}

func (c countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.tr.Input(c.id, n)
	return n, err
}
