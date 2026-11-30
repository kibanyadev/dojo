// Command dojo-runner executes machine steps for the Dojo API (technical design 3.11).
// PR 1 serves only the health listener: plain HTTP on 127.0.0.1:DOJO_RUNNER_HEALTH_PORT with the one
// route /v1/health, permanently. The mTLS listener on DOJO_RUNNER_PORT arrives in PR 3 and PR 5.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const usage = "usage: dojo-runner serve|healthcheck|certs"

type config struct {
	Env     string
	Backend string
	Scope   string
	Health  string // loopback address of the health listener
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
	return cfg, nil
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

func newHandler(cfg config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": cfg.Backend, "scope": cfg.Scope})
	})
	return mux
}

func serve(cfg config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: cfg.Health, Handler: newHandler(cfg), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("dojo-runner listening", "addr", cfg.Health, "backend", cfg.Backend, "scope", cfg.Scope)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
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
