// Package admin is the operator service: handlers and server-rendered pages. cmd/dojo-api never
// imports it (ADR 0002); a test in this package fails if it does.
package admin

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// Host is the only Host header the service answers. The operator reaches it through a loopback
// port-forward, so any other name means a DNS-rebinding page or a misrouted request (design 3.7).
const Host = "127.0.0.1:8090"

// healthTimeout bounds the database check so a hung database cannot hang the probe.
const healthTimeout = 2 * time.Second

// Readiness reports whether the service's dependencies are usable.
type Readiness interface {
	Ready(ctx context.Context) error
}

// New returns the operator router. Every request, known path or not, passes the host check first.
// Without a GitHub client and a store the sign-in routes are not mounted.
func New(ready Readiness, d Deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health(ready))
	mux.HandleFunc("GET "+cssPath, stylesheet)
	if d.GitHub != nil && d.Store != nil {
		s := &signIn{Deps: d}
		mux.HandleFunc("GET /signin", s.page)
		mux.HandleFunc("POST "+startPath, s.start)
		mux.HandleFunc("GET "+callbackPath, s.callback)
		mux.HandleFunc("GET /{$}", s.authenticated(s.landing))
		mux.HandleFunc("POST /signout", s.authenticated(s.signout))
		if d.Flags != nil {
			f := &flagsUI{Flags: d.Flags}
			mux.HandleFunc("GET /flags", s.authenticated(f.list))
			mux.HandleFunc("GET /flags/{key}", s.authenticated(f.form))
			mux.HandleFunc("POST /flags/{key}", s.authenticated(f.act))
		}
		if d.Review != nil {
			u := &reviewUI{Review: d.Review}
			mux.HandleFunc("GET /review", s.authenticated(u.queue))
			mux.HandleFunc("GET /review/attempts/{id}", s.authenticated(auditedRead(u.attempt)))
			mux.HandleFunc("POST /review/attempts/{id}/items/{code}", s.authenticated(u.override))
			mux.HandleFunc("POST /review/attempts/{id}/publish", s.authenticated(u.publish))
			mux.HandleFunc("POST /review/appeals/{id}", s.authenticated(u.resolve))
		}
		if d.Learners != nil {
			l := &lookup{Learners: d.Learners}
			mux.HandleFunc("GET /learners", s.authenticated(auditedRead(l.search)))
			mux.HandleFunc("GET /learners/{id}", s.authenticated(auditedRead(l.view)))
			mux.HandleFunc("GET /learners/{id}/suspend", s.authenticated(l.confirm(true)))
			mux.HandleFunc("POST /learners/{id}/suspend", s.authenticated(l.act(true)))
			mux.HandleFunc("GET /learners/{id}/unsuspend", s.authenticated(l.confirm(false)))
			mux.HandleFunc("POST /learners/{id}/unsuspend", s.authenticated(l.act(false)))
			mux.HandleFunc("GET /learners/{id}/attempts/{attempt}/void", s.authenticated(l.confirmVoid))
			mux.HandleFunc("POST /learners/{id}/attempts/{attempt}/void", s.authenticated(l.actVoid))
			mux.HandleFunc("GET /learners/{id}/delete", s.authenticated(l.confirmDelete))
			mux.HandleFunc("POST /learners/{id}/delete", s.authenticated(l.actDelete))
		}
	}
	return onlyHost(Host, secureHeaders(mux))
}

// secureHeaders marks every answer uncacheable and unframeable, with a CSP that allows no script,
// script or subresource, and styles only from this origin. form-action is left open on purpose,
// the start form is answered with a redirect to GitHub and Chrome applies form-action to redirects.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// onlyHost answers 421 Misdirected Request with an empty body to any other Host. For an absolute-form
// request line Go sets r.Host from the URL; browsers never send that form, so rebinding stays blocked.
func onlyHost(host string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host {
			w.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func health(ready Readiness) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
		defer cancel()
		status, body := http.StatusOK, "ok"
		if err := ready.Ready(ctx); err != nil {
			slog.Warn("health check failed", "error", err)
			status, body = http.StatusServiceUnavailable, "unavailable"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": body})
	}
}
