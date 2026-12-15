package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    config
		wantErr string
	}{
		{"local defaults", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo"},
			config{Env: "local", Backend: "container", Scope: "dojo", Health: "127.0.0.1:8444", Port: "8443", Socket: "/var/run/docker.sock", SecretsDir: "/run/dojo-runner", LabImage: "dojo-lab:local", GatewayPort: "2222"}, ""},
		{"health port override", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_HEALTH_PORT": "9000"},
			config{Env: "local", Backend: "container", Scope: "dojo", Health: "127.0.0.1:9000", Port: "8443", Socket: "/var/run/docker.sock", SecretsDir: "/run/dojo-runner", LabImage: "dojo-lab:local", GatewayPort: "2222"}, ""},
		{"container outside local", map[string]string{"DOJO_ENV": "pro", "DOJO_SCOPE": "dojo"}, config{}, "DOJO_ENV=local"},
		{"local in capitals", map[string]string{"DOJO_ENV": "LOCAL", "DOJO_SCOPE": "dojo"}, config{}, "DOJO_ENV=local"},
		{"env unset", map[string]string{"DOJO_SCOPE": "dojo"}, config{}, "DOJO_ENV=local"},
		{"unknown backend", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_BACKEND": "ec2"}, config{}, "unknown backend"},
		{"scope missing", map[string]string{"DOJO_ENV": "local"}, config{}, "DOJO_SCOPE"},
		{"strict mode typo", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_REQUIRE_BOUND_LIMITS": "TRUE"}, config{}, "not true or false"},
		{"bad port", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_HEALTH_PORT": "x"}, config{}, "DOJO_RUNNER_HEALTH_PORT"},
		{"port out of range", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_HEALTH_PORT": "70000"}, config{}, "DOJO_RUNNER_HEALTH_PORT"},
		{"bad api port", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_PORT": "0"}, config{}, "DOJO_RUNNER_PORT"},
		{"api port clash", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_PORT": "8444"}, config{}, "same port"},
		{"overrides", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_PORT": "9443", "DOJO_DOCKER_SOCKET": "/s.sock", "DOJO_RUNNER_SECRETS_DIR": "/x"},
			config{Env: "local", Backend: "container", Scope: "dojo", Health: "127.0.0.1:8444", Port: "9443", Socket: "/s.sock", SecretsDir: "/x", LabImage: "dojo-lab:local", GatewayPort: "2222"}, ""},
		{"gateway port override", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_GATEWAY_PORT": "2200"},
			config{Env: "local", Backend: "container", Scope: "dojo", Health: "127.0.0.1:8444", Port: "8443", Socket: "/var/run/docker.sock", SecretsDir: "/run/dojo-runner", LabImage: "dojo-lab:local", GatewayPort: "2200"}, ""},
		{"require bound limits", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_REQUIRE_BOUND_LIMITS": "true"},
			config{Env: "local", Backend: "container", Scope: "dojo", Health: "127.0.0.1:8444", Port: "8443", Socket: "/var/run/docker.sock", SecretsDir: "/run/dojo-runner", LabImage: "dojo-lab:local", GatewayPort: "2222", RequireBound: true}, ""},
		{"bad gateway port", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_GATEWAY_PORT": "0"}, config{}, "DOJO_GATEWAY_PORT"},
		{"signed port", map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "dojo", "DOJO_RUNNER_HEALTH_PORT": "+8444"}, config{}, "DOJO_RUNNER_HEALTH_PORT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := loadConfig(env(tt.env))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestHealth(t *testing.T) {
	exp := time.Date(2027, 2, 3, 4, 5, 6, 0, time.UTC)
	h := newHandler(config{Backend: "container", Scope: "dojo-it"}, exp)
	tests := []struct {
		method, path string
		code         int
	}{
		{"GET", "/v1/health", http.StatusOK},
		{"POST", "/v1/health", http.StatusMethodNotAllowed},
		{"GET", "/v1/other", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.method+tt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != tt.code {
				t.Fatalf("code = %d, want %d", rec.Code, tt.code)
			}
			if tt.code != http.StatusOK {
				return
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != 3 || got["backend"] != "container" || got["scope"] != "dojo-it" || got["cert_expires_at"] != "2027-02-03T04:05:06Z" {
				t.Fatalf("body = %v", got)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("content type %q", ct)
			}
		})
	}
}

func TestHealthcheck(t *testing.T) {
	ok := httptest.NewServer(newHandler(config{Backend: "container", Scope: "s"}, time.Time{}))
	defer ok.Close()
	bad := httptest.NewServer(http.NotFoundHandler())
	defer bad.Close()
	tests := []struct {
		name, addr string
		wantErr    bool
	}{
		{"healthy", strings.TrimPrefix(ok.URL, "http://"), false},
		{"wrong status", strings.TrimPrefix(bad.URL, "http://"), true},
		{"nothing listening", "127.0.0.1:1", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := healthcheck(tt.addr); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestRunArgs(t *testing.T) {
	for _, args := range [][]string{{}, {"bogus"}, {"serve", "extra"}} {
		if err := run(args, env(nil)); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Fatalf("%v: err = %v", args, err)
		}
	}
}

// Machine routes are served on the mTLS listener only; the loopback listener answers health and nothing else.
func TestRoutesAreOnlyOnTheAPIHandler(t *testing.T) {
	exp := time.Now()
	cfg := config{Backend: "container", Scope: "dojo-it"}
	const path = "/v1/machines/not-a-uuid" // refused before any backend call
	rec := httptest.NewRecorder()
	newHandler(cfg, exp).ServeHTTP(rec, httptest.NewRequest("DELETE", path, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("health listener answered a machine route with %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	newAPIHandler(cfg, exp, nil, nil, nil).ServeHTTP(rec, httptest.NewRequest("DELETE", path, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("API handler answered %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	newAPIHandler(cfg, exp, nil, nil, nil).ServeHTTP(rec, httptest.NewRequest("GET", "/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("API handler health = %d", rec.Code)
	}
}

func TestRequireBound(t *testing.T) {
	tests := []struct {
		env, v string
		want   bool
	}{
		{"local", "", false}, {"local", "true", true}, {"local", "false", false},
		{"pre", "", true}, {"pro", "", true}, {"", "", true}, {"pro", "false", false}, {"pro", "true", true},
	}
	for _, tt := range tests {
		if got := requireBound(tt.env, tt.v); got != tt.want {
			t.Errorf("requireBound(%q, %q) = %v, want %v", tt.env, tt.v, got, tt.want)
		}
	}
}
