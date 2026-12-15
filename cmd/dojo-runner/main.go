// Command dojo-runner executes machine steps for the Stack Dojo API (technical design 3.11).
// Two listeners: plain HTTP on 127.0.0.1:DOJO_RUNNER_HEALTH_PORT (loopback, /v1/health only,
// permanently) and the mTLS listener on the runner's own address on the runner network (R21).
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/docker"
	"github.com/kibanyadev/dojo/internal/runner/reaper"
	"github.com/kibanyadev/dojo/internal/runner/routes"
	"github.com/kibanyadev/dojo/internal/runnerapi"
)

// apiWriteTimeout is the create route's 150 s plus a margin for the answer.
const apiWriteTimeout = routes.CreateTimeout + 15*time.Second

const usage = "usage: dojo-runner serve|healthcheck|certs|exam-test"

type config struct {
	Env     string
	Backend string
	Scope   string
	Health  string // loopback address of the health listener
	Port    string // DOJO_RUNNER_PORT, the mTLS listener
	// Socket is the Docker socket inside the container; SecretsDir holds ca.pem, runner.pem and runner-key.pem.
	Socket, SecretsDir string
	LabImage           string // DOJO_LAB_IMAGE, the machine image
	GatewayPort        string // DOJO_GATEWAY_PORT, the SSH gateway (R25)
	RequireBound       bool   // DOJO_RUNNER_REQUIRE_BOUND_LIMITS: refuse to start unless the host refuses limit lifts (default on outside local)
	GatewayHostKey     string // the derived gateway host key (R28), set by serve
}

func main() {
	if err := run(os.Args[1:], os.Getenv); err != nil {
		slog.Error("dojo-runner failed", "error", err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string) error {
	if len(args) > 0 && args[0] == "certs" {
		return certs(args[1:], os.Stdout, os.Chown)
	}
	if len(args) > 0 && args[0] == "exam-test" {
		return examTest(args[1:], getenv, os.Stdout)
	}
	if len(args) != 1 {
		return errors.New(usage)
	}
	switch args[0] {
	case "healthcheck":
		addr, err := healthAddr(getenv)
		if err != nil {
			return err
		}
		return healthcheck(addr)
	case "serve":
		cfg, err := loadConfig(getenv)
		if err != nil {
			return err
		}
		return serve(cfg)
	}
	return errors.New(usage)
}

// loadConfig reads the environment. The container backend drives the Docker socket with root's power,
// so it refuses to run anywhere but a local stack.
func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{Env: getenv("DOJO_ENV"), Backend: getenv("DOJO_RUNNER_BACKEND"), Scope: getenv("DOJO_SCOPE")}
	if cfg.Backend == "" {
		cfg.Backend = "container"
	}
	if cfg.Backend != "container" {
		return config{}, fmt.Errorf("unknown backend %q", cfg.Backend)
	}
	if cfg.Env != "local" {
		return config{}, errors.New("the container backend runs only with DOJO_ENV=local")
	}
	if cfg.Scope == "" {
		return config{}, errors.New("DOJO_SCOPE (the compose project) is required")
	}
	addr, err := healthAddr(getenv)
	if err != nil {
		return config{}, err
	}
	cfg.Health = addr
	cfg.Port = getenv("DOJO_RUNNER_PORT")
	if cfg.Port == "" {
		cfg.Port = "8443"
	}
	if n, err := strconv.ParseUint(cfg.Port, 10, 16); err != nil || n < 1 {
		return config{}, fmt.Errorf("DOJO_RUNNER_PORT %q is not a port", cfg.Port)
	}
	if "127.0.0.1:"+cfg.Port == cfg.Health {
		return config{}, errors.New("DOJO_RUNNER_PORT and DOJO_RUNNER_HEALTH_PORT are the same port")
	}
	cfg.GatewayPort = orDefault(getenv("DOJO_GATEWAY_PORT"), "2222")
	if n, err := strconv.ParseUint(cfg.GatewayPort, 10, 16); err != nil || n < 1 {
		return config{}, fmt.Errorf("DOJO_GATEWAY_PORT %q is not a port", cfg.GatewayPort)
	}
	cfg.Socket = orDefault(getenv("DOJO_DOCKER_SOCKET"), "/var/run/docker.sock")
	cfg.SecretsDir = orDefault(getenv("DOJO_RUNNER_SECRETS_DIR"), "/run/dojo-runner")
	cfg.LabImage = orDefault(getenv("DOJO_LAB_IMAGE"), "dojo-lab:local")
	switch v := getenv("DOJO_RUNNER_REQUIRE_BOUND_LIMITS"); v {
	case "", "true", "false":
		cfg.RequireBound = requireBound(cfg.Env, v)
	default:
		return config{}, fmt.Errorf("DOJO_RUNNER_REQUIRE_BOUND_LIMITS %q is not true or false", v)
	}
	return cfg, nil
}

// requireBound is the strict mode of the limits check: DOJO_RUNNER_REQUIRE_BOUND_LIMITS decides when set
// ("true" or "false"), otherwise it is on everywhere except DOJO_ENV=local.
func requireBound(env, v string) bool {
	switch v {
	case "true":
		return true
	case "false":
		return false
	}
	return env != "local"
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func healthAddr(getenv func(string) string) (string, error) {
	port := getenv("DOJO_RUNNER_HEALTH_PORT")
	if port == "" {
		port = "8444"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n < 1 {
		return "", fmt.Errorf("DOJO_RUNNER_HEALTH_PORT %q is not a port", port)
	}
	return "127.0.0.1:" + port, nil
}

// newHandler is the loopback listener's handler: health and nothing else.
func newHandler(cfg config, certExpires time.Time) http.Handler {
	return routes.HealthOnly(routes.Config{Name: cfg.Backend, Scope: cfg.Scope, CertExpires: certExpires, GatewayHostKey: cfg.GatewayHostKey})
}

// newAPIHandler is the mTLS listener's: health and every machine route.
func newAPIHandler(cfg config, certExpires time.Time, be routes.Backend, act *activity.Tracker, shells routes.ShellOpener) http.Handler {
	return routes.New(routes.Config{Name: cfg.Backend, Backend: be, Scope: cfg.Scope, CertExpires: certExpires, GatewayHostKey: cfg.GatewayHostKey, Activity: act, Shells: shells})
}

func serve(cfg config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tlsCfg, exp, err := runnerapi.ServerConfig(filepath.Join(cfg.SecretsDir, "ca.pem"),
		filepath.Join(cfg.SecretsDir, "runner.pem"), filepath.Join(cfg.SecretsDir, "runner-key.pem"))
	if err != nil {
		return fmt.Errorf("load mTLS files: %w", err)
	}
	if cfg.GatewayHostKey, err = gatewayHostKey(cfg.SecretsDir); err != nil {
		return err
	}
	dc := docker.New(cfg.Socket)
	be, err := newBackend(cfg, dc)
	if err != nil {
		return err
	}
	// A daemon that ignores writable-cgroups would boot machines without systemd: refuse to start (R18).
	if err := be.Probe(ctx); err != nil {
		return err
	}
	bound, err := be.LimitsBound(ctx)
	if err != nil {
		if cfg.RequireBound {
			return fmt.Errorf("the machine limits could not be verified and DOJO_RUNNER_REQUIRE_BOUND_LIMITS is on: %w", err)
		}
		slog.Warn("machine limits not verified: the host may let root inside lift them", "reason", err)
	} else if !bound {
		if cfg.RequireBound {
			return errors.New("the host lets root inside a machine lift its own limits (cgroup2 without nsdelegate) and DOJO_RUNNER_REQUIRE_BOUND_LIMITS is true")
		}
		slog.Warn("machine limits are not bound: root inside can lift them between re-applies (cgroup2 without nsdelegate)")
	}
	shells, err := newShells(cfg)
	if err != nil {
		return err
	}
	act := activity.New(nil) // one tracker for every route and the gateway (R29)
	ln, err := listenRunnerAPI(ctx, dc, cfg.Port)
	if err != nil {
		return err
	}
	go (&reaper.Reaper{M: be, C: be, OnDestroy: act.End}).Run(ctx)
	errc := make(chan error, 3) // two HTTP servers and the gateway
	gwDone, err := startGateway(ctx, cfg, dc, be, act, errc)
	if err != nil {
		return err
	}
	// WriteTimeout covers the whole handler: it must outlast the longest route (create, 150 s).
	servers := []*http.Server{
		{Addr: cfg.Health, Handler: newHandler(cfg, exp), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second},
		{Handler: newAPIHandler(cfg, exp, be, act, shells), TLSConfig: tlsCfg, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: apiWriteTimeout, IdleTimeout: 60 * time.Second},
	}
	go func() { errc <- servers[0].ListenAndServe() }()
	go func() { errc <- servers[1].Serve(tls.NewListener(ln, tlsCfg)) }()
	slog.Info("dojo-runner listening", "health", cfg.Health, "mtls", ln.Addr().String(), "backend", cfg.Backend,
		"scope", cfg.Scope, "cert_expires_at", exp.UTC().Format(time.RFC3339))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = errors.Join(servers[0].Shutdown(shutdown), servers[1].Shutdown(shutdown))
	<-gwDone // the gateway stops with ctx
	return err
}

// healthcheck probes the local server; the scratch image has no curl for the compose check.
func healthcheck(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health returned %d", resp.StatusCode)
	}
	return nil
}
