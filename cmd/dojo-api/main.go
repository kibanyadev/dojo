// Command dojo-api serves the Stack Dojo HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kibanyadev/dojo/internal/github"
	"github.com/kibanyadev/dojo/internal/mail"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/storage"
	"github.com/kibanyadev/dojo/internal/webpush"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("dojo-api failed", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	addr := envOr("LISTEN_ADDR", ":8080")
	switch {
	case len(args) == 1 && args[0] == "healthcheck":
		return healthcheck(addr)
	case len(args) > 0:
		return fmt.Errorf("unknown arguments %q: usage: dojo-api [healthcheck]", args)
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	secure, err := server.ParseOrigin(os.Getenv("DOJO_ENV"), os.Getenv("PUBLIC_ORIGIN"))
	if err != nil {
		return err
	}
	hops, err := server.ParseTrustedHops(os.Getenv("TRUSTED_PROXY_HOPS"))
	if err != nil {
		return err
	}
	local := os.Getenv("DOJO_ENV") == "local"
	ghCfg, err := github.LoadConfig(os.Getenv, local)
	if err != nil {
		return err
	}
	if err := github.RequireReadToken(os.Getenv("DOJO_ENV"), ghCfg); err != nil {
		return err
	}
	stateKey, err := server.ParseStateKey(os.Getenv("AUTH_STATE_KEY"), local)
	if err != nil {
		return err
	}
	termsVersion, err := server.ParseTermsVersion(os.Getenv("TERMS_VERSION"))
	if err != nil {
		return err
	}
	storeCfg, err := storage.LoadConfig(os.Getenv, local)
	if err != nil {
		return err
	}
	objects, err := storage.New(storeCfg)
	if err != nil {
		return err
	}
	slog.Info("object store configured", "bucket", storeCfg.Bucket, "endpoint", storeCfg.Endpoint, "public_endpoint", storeCfg.PublicEndpoint)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := repo.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer store.Close()

	heartbeat, err := server.ParseStreamHeartbeat(os.Getenv("STREAM_HEARTBEAT_SECONDS"))
	if err != nil {
		return err
	}
	flagTTL, err := server.ParseFlagCacheTTL(os.Getenv("DOJO_FLAG_CACHE_SECONDS"))
	if err != nil {
		return err
	}
	hub := server.NewHub(store.ListenConn)
	go hub.Run(ctx)
	expiryEvery, err := server.ParseExpiryInterval(os.Getenv)
	if err != nil {
		return err
	}
	go server.RunExpiry(ctx, store, expiryEvery)
	if err := startOutbox(ctx, store); err != nil {
		return err
	}

	gh := github.New(ghCfg)
	verifyEvery, verifyBatch, err := server.ParseCommitVerify(os.Getenv)
	if err != nil {
		return err
	}
	go server.RunCommitVerifier(ctx, &server.CommitVerifier{Store: store, GitHub: gh, Batch: verifyBatch}, verifyEvery)

	reviewEvery, reviewBatch, err := server.ParseReview(os.Getenv)
	if err != nil {
		return err
	}
	adapter, err := server.ParseAIAdapter(os.Getenv)
	if err != nil {
		return err
	}
	go server.RunReviewWorker(ctx, &server.ReviewWorker{Store: store, Adapter: adapter,
		Enabled: server.NewReviewsEnabled(store.Queries(), flagTTL), Batch: reviewBatch}, reviewEvery)

	runner, err := server.ParseRunner(os.Getenv)
	if err != nil {
		return err
	}
	checker := &server.CheckerScorer{Bundles: objects, Adapter: adapter, Reviews: store,
		Enabled: server.NewReviewsEnabled(store.Queries(), flagTTL)}
	if runner != nil {
		checker.Runner = runner
	}
	examScorer, err := server.ParseExamScorer(os.Getenv, checker)
	if err != nil {
		return err
	}
	var hostedOpen func(context.Context) bool
	var labs *server.Labs
	examAccess := &server.ExamAccess{Store: store, Runner: runner}
	exams := &server.Exams{Store: store, Access: examAccess}
	if runner != nil {
		hostedOpen = server.NewHostedOpen(store.Queries(), flagTTL)
		gateway, err := server.ParseGateway(os.Getenv, runner)
		if err != nil {
			return err
		}
		labs = &server.Labs{Starter: store, Reader: store, Canceler: store, Open: hostedOpen, Gateway: gateway,
			Terminals: runner, Origin: strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/")}
		exams.Gateway, exams.Terminals, exams.Origin = gateway, runner, labs.Origin
		go logRunnerHealth(ctx, runner)
		gateway.CachedOrRefresh()
		machineEvery, machineBatch, err := server.ParseMachine(os.Getenv)
		if err != nil {
			return err
		}
		go server.RunMachineWorker(ctx, &server.MachineWorker{Store: store, Runner: runner, Bundles: objects, Batch: machineBatch}, machineEvery)
		reconcileEvery, err := server.ParseReconcile(os.Getenv)
		if err != nil {
			return err
		}
		go server.RunReconciler(ctx, &server.Reconciler{Store: store, Runner: runner}, reconcileEvery)
		go server.RunTeardownWorker(ctx, &server.TeardownWorker{Store: store.Queries(), Runner: runner})
		activityEvery, err := server.ParseActivity(os.Getenv)
		if err != nil {
			return err
		}
		go server.RunActivityPoller(ctx, &server.ActivityPoller{Store: store, Runner: runner}, activityEvery)
	}

	go server.RunSpendAlarm(ctx, &server.SpendAlarm{Store: store.Queries()})
	go server.RunExamSweeper(ctx, &server.ExamSweeper{Store: store, Access: examAccess})
	scoreWorker := &server.ExamScoreWorker{Store: store, Scorer: examScorer, Bundles: objects}
	if runner != nil {
		scoreWorker.Runner = runner
	}
	go server.RunExamScoreWorker(ctx, scoreWorker)

	pushCfg, err := server.ParsePush(os.Getenv)
	if err != nil {
		return err
	}

	pushEvery, err := server.ParsePushInterval(os.Getenv)
	if err != nil {
		return err
	}
	subject, err := server.PushSubject(os.Getenv("DOJO_ENV"), os.Getenv("DOJO_EMAIL_DOMAIN"))
	if err != nil {
		return err
	}
	sender, err := webpush.NewSender(pushCfg.Policy, pushCfg.VAPID, subject)
	if err != nil {
		return err
	}
	go server.RunPushWorker(ctx, &server.PushWorker{Store: store, Sender: sender}, pushEvery)

	auth := server.Auth{Store: store.Queries(), Catalog: store.Queries(),
		Bundles: &server.Bundles{Store: store.Queries(), Signer: objects}, Secure: secure, Events: store,
		Stream: hub, StreamHeartbeat: heartbeat,
		Tickets: &server.Tickets{Reader: store.Queries(), Opener: store}, Items: &server.Items{Reader: store.Queries(), Answerer: store, Chooser: store, Drafter: store, Submitter: store, FlagTTL: flagTTL}, Inbox: &server.Inbox{Store: store}, Notifications: &server.Notifications{Store: store}, Reports: store, HostedOpen: hostedOpen, Quota: store.ReadQuota, Labs: labs, Exams: exams,
		Record: &server.Record{Store: store, Origin: strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/")},
		Push:   &server.Push{Store: store, Policy: pushCfg.Policy, VAPID: pushCfg.VAPID},
		Onboarding: &server.Onboarding{Facts: store.Queries(), Doctor: store, Confirmer: store,
			Env: os.Getenv("DOJO_ENV"), PublicOrigin: strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/")}}
	cli := &server.CLILogin{GitHub: gh, Store: store.Queries(), Tokens: store}
	signin := &server.SignIn{GitHub: gh, Store: store.Queries(), Auth: auth,
		Origin: strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/"), Key: stateKey, TermsVersion: termsVersion}
	srv := &http.Server{
		Addr:              addr,
		Handler:           server.New(store, auth, server.NewRateLimits(hops), signin, cli),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	srv.RegisterOnShutdown(hub.Shutdown) // open streams never end on their own
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// logRunnerHealth calls the runner at start, retrying for up to a minute while it comes up, so the log says
// whether the mTLS path works. Failure is a warning: hosted labs are optional and the API starts without them.
func logRunnerHealth(ctx context.Context, r server.Runner) {
	var err error
	for i := 0; i < 20; i++ {
		var h runnerapi.Health
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		h, err = r.Health(cctx)
		cancel()
		if err == nil {
			slog.Info("runner health ok", "backend", h.Backend, "scope", h.Scope)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
	slog.Warn("runner health failed", "error", err)
}

// healthcheck probes the local server; the scratch image has no curl for the compose check.
func healthcheck(addr string) error {
	if addr[0] == ':' {
		addr = "127.0.0.1" + addr
	}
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

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// startOutbox runs the email sender (design 3.3). With no DOJO_SMTP_HOST it logs that mail is off and
// returns: queued mail then waits in email_outbox.
func startOutbox(ctx context.Context, store *repo.Store) error {
	reportsTo := os.Getenv("DOJO_REPORTS_TO")
	switch {
	case reportsTo == "" && os.Getenv("DOJO_ENV") != "local":
		return errors.New("DOJO_REPORTS_TO is required outside local")
	case reportsTo != "" && !mail.ValidAddress(reportsTo):
		return errors.New("DOJO_REPORTS_TO must be a bare email address")
	}
	host := os.Getenv("DOJO_SMTP_HOST")
	if host == "" {
		slog.Warn("DOJO_SMTP_HOST is not set: queued email will not be sent")
		return nil
	}
	domain := os.Getenv("DOJO_EMAIL_DOMAIN")
	if domain == "" {
		return errors.New("DOJO_EMAIL_DOMAIN is required with DOJO_SMTP_HOST")
	}
	smtp := &mail.SMTP{Host: host, Port: envOr("DOJO_SMTP_PORT", "587"),
		Username: os.Getenv("DOJO_SMTP_USERNAME"), Password: os.Getenv("DOJO_SMTP_PASSWORD")}
	o := &server.Outbox{Queue: store, Reader: store.Queries(), Mail: smtp, Domain: domain, Origin: os.Getenv("PUBLIC_ORIGIN")}
	slog.Info("email sender configured", "host", host, "port", smtp.Port, "domain", domain)
	go server.RunOutbox(ctx, o, server.OutboxInterval)
	if reportsTo == "" {
		slog.Warn("DOJO_REPORTS_TO is not set: reports are stored and not forwarded")
		return nil
	}
	go server.RunReportForwarder(ctx, &server.ReportForwarder{Queue: store, Mail: smtp, To: reportsTo, Domain: domain}, server.OutboxInterval)
	return nil
}
