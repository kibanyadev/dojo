package cli

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/state"
)

func TestLoggedInFlushSharesOneDeadline(t *testing.T) {
	var mu sync.Mutex
	var block chan struct{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		blk := block
		mu.Unlock()
		if blk != nil && (r.URL.Path == "/v1/events" || r.URL.Path == "/v1/telemetry") {
			select {
			case <-blk:
			case <-r.Context().Done():
			}
		}
		if r.URL.Path == "/v1/events" {
			_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"ignored":0}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	e := newEnv(t)
	e.app.Login = LoginConfig{APIURL: srv.URL}
	e.app.Getenv = func(string) string { return "" }
	shown(t)
	if err := state.SaveToken("tok"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if err := e.run(t, "doctor"); err != nil {
		t.Fatal(err)
	}
	baseline := time.Since(t0)

	keep := state.ProgressEvent{Type: "lab.stopped", ItemID: "white/a", ID: "keep", At: "2026-11-16T12:00:00Z"}
	if err := state.SaveEvents(state.EventQueue{Events: []state.ProgressEvent{keep}}); err != nil {
		t.Fatal(err)
	}
	block = make(chan struct{})
	t.Cleanup(func() { close(block) })
	t0 = time.Now()
	if err := e.run(t, "doctor"); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if d := time.Since(t0); d > baseline+telemetryTimeout+time.Second {
		t.Fatalf("command held %v by a slow API, baseline %v", d, baseline)
	}
	if q, _ := state.LoadQueue(); len(q.Events) == 0 {
		t.Fatal("telemetry queue lost its events")
	}
	if q, _ := state.LoadEvents(); len(q.Events) == 0 {
		t.Fatal("events queue lost its events")
	}
}
