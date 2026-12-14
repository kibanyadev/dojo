.PHONY: build verify lint test test-dojo-check test-checker-image test-exam-variant test-integration test-it-shards e2e vuln tools sqlc sqlc-check dev down prune flag admin-bootstrap catalog-load

# Pinned tool versions, installed into the repo (never a shared bin) so the local gate and CI
# run exactly the same ones. They are built for this machine; GOOS only changes what they check.
GOLANGCI_LINT_VERSION := v2.14.0
GOVULNCHECK_VERSION := v1.9.0
SQLC_VERSION := v1.31.1
TOOLS := $(CURDIR)/.tools
GOLANGCI_LINT := $(TOOLS)/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOVULNCHECK := $(TOOLS)/govulncheck-$(GOVULNCHECK_VERSION)
SQLC := $(TOOLS)/sqlc-$(SQLC_VERSION)

# The integration stack runs under its own compose project, apart from any other. Each run picks a free host
# port for the SSH gateway (DOJO_GATEWAY_PORT, design R43), so parallel IT_PROJECT lanes do not collide.
IT_PROJECT := dojo-it
# IT_RUN narrows the integration run to the tests matching this regexp (empty runs all). It reaches the recipe
# through the environment, so quotes and $ in it are not re-parsed by the shell.
IT_RUN ?=
export IT_RUN
# IT_SET picks the packages: all, server (internal/server alone) or other (the rest). CI runs internal/server as
# IT_SHARD=<i>/<n> lanes, each with its own stack and IT_PROJECT, and the rest as one lane. IT_SHARD needs IT_SET=server;
# scripts/it-shard.sh assigns the tests and `make test-it-shards` proves none is lost or doubled.
IT_SET := all
IT_SHARD :=
IT_SHARDS := 4
IT_TIMEOUT := 75m
IT_WORKFLOW := .github/workflows/api-tests.yml
IT_SERVER_PKGS := ./internal/server/
IT_OTHER_PKGS := ./internal/github/ ./internal/ghread/ ./internal/admin/ ./internal/storage/ ./internal/catalogload/ ./internal/runnerapi/ ./internal/runner/container/
IT_PKGS := $(IT_SERVER_PKGS) $(IT_OTHER_PKGS)
# Packages with integration tests that run outside this target: the checker image has its own target; the
# Docker client test (internal/runner/docker) is not run by any CI job today.
IT_ELSEWHERE_PKGS := ./images/checker/ ./internal/runner/docker/
ifeq ($(IT_SET),server)
IT_PKGS := $(IT_SERVER_PKGS)
else ifeq ($(IT_SET),other)
IT_PKGS := $(IT_OTHER_PKGS)
else ifneq ($(IT_SET),all)
$(error IT_SET must be all, server or other, not '$(IT_SET)')
endif
# The bare repositories the fake GitHub serves commits from; mounted by compose.it.yaml, pushed to by the tests.
FAKE_GIT_DIR := $(CURDIR)/.tmp/fake-git-$(IT_PROJECT)
COMPOSE := DOJO_SCOPE=$(IT_PROJECT) DOJO_FAKE_GITHUB_GIT_DIR=$(FAKE_GIT_DIR) EDGE_PORT= FAKE_GITHUB_PORT= FAKE_PUSH_PORT= ADMIN_PORT= DOJO_S3_PORT= MAILPIT_PORT= docker compose -p $(IT_PROJECT) -f compose.yaml -f compose.it.yaml --env-file .env.example

# The runner makes machine containers, networks and volumes through the Docker socket, so compose does not know
# them (design R14). They carry dojo.scope=<compose project>; REAP removes what carries the given scope. Run it after
# compose down: the runner is connected to every machine network and must be gone first.
REAP = for c in $$(docker ps -aq --filter label=dojo.scope=$(1)); do docker rm -f $$c >/dev/null; done; \
	for n in $$(docker network ls -q --filter label=dojo.scope=$(1)); do docker network rm $$n >/dev/null; done; \
	for v in $$(docker volume ls -q --filter label=dojo.scope=$(1)); do docker volume rm $$v >/dev/null; done

# The dev stack is the default compose project (dojo); a local .env wins over the fixed values.
# compose.dev.yaml makes http://localhost:4321 (Astro) the public origin, which only this path uses.
DEV_COMPOSE := docker compose -f compose.yaml -f compose.dev.yaml $(if $(wildcard .env),,--env-file .env.example)
NODE_VERSION := $(shell cat web/.nvmrc)

# The SPA dev server runs as the node process itself, so its pid file holds Vite's own pid. A recorded
# pid only counts when that process is still a Vite: a stale file is never trusted or killed.
SPA_PID := $(CURDIR)/app/.dev.pid
SPA_UP = [ -s $(SPA_PID) ] && ps -p "$$(cat $(SPA_PID))" -o command= 2>/dev/null | grep -q 'vite/bin/vite.js'

# The CLI ships for these; lint and vet each so platform-only files are checked too.
PLATFORMS := darwin linux windows

verify: lint test vuln sqlc-check

build:
	go build -o bin/dojo ./cmd/dojo

tools: $(GOLANGCI_LINT) $(GOVULNCHECK) $(SQLC)

$(GOLANGCI_LINT):
	GOOS= GOARCH= GOBIN=$(TOOLS) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	mv $(TOOLS)/golangci-lint $@

$(GOVULNCHECK):
	GOOS= GOARCH= GOBIN=$(TOOLS) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	mv $(TOOLS)/govulncheck $@

$(SQLC):
	GOOS= GOARCH= GOBIN=$(TOOLS) go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	mv $(TOOLS)/sqlc $@

# Regenerates the committed sqlc code from db/migrations and the queries.
sqlc: $(SQLC)
	$(SQLC) generate

# Fails when the committed generated code is stale.
sqlc-check: $(SQLC)
	$(SQLC) diff

lint: $(GOLANGCI_LINT)
	@for os in $(PLATFORMS); do \
		echo "lint $$os"; \
		GOOS=$$os $(GOLANGCI_LINT) run ./... || exit 1; \
		GOOS=$$os go vet -tags "e2e integration" ./... || exit 1; \
	done

test:
	go test -race -count=1 -cover ./...

# Needs Docker. dojo-check's Linux tests as root in the Debian golang image, so the privilege drop runs
# (R75); DAC_READ_SEARCH is the one capability it keeps, which Docker does not grant by default.
DOJO_CHECK_TEST_IMAGE := golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
test-dojo-check:
	docker run --rm --cap-add DAC_READ_SEARCH -v "$(CURDIR)":/src -w /src -e GOFLAGS=-buildvcs=false \
		$(DOJO_CHECK_TEST_IMAGE) go test -race -count=1 ./cmd/dojo-check/... ./internal/exam/checks/...

# Needs Docker. Builds the checker image and runs the live forced-command test on it (R73).
test-checker-image:
	docker build -f images/checker/Dockerfile -t dojo-checker:local .
	go test -tags integration -count=1 -v ./images/checker/

# Needs Docker. The content harness (R90) on one exam variant: a throwaway container holds the socket and runs
# `dojo-runner exam-test` against the real container backend and the checker image. EXAM_ARGS=-write-baseline
# rewrites the variant's checks/baseline.json. It needs no compose stack, so it runs beside the integration lanes.
EXAM_VARIANT := internal/catalog/testdata/catalog/exams/support-l1/day-01
EXAM_ARGS :=
EXAM_SCOPE := dojo-exam-test
test-exam-variant:
	docker build -t dojo-lab:local images/lab
	docker build -f images/checker/Dockerfile -t dojo-checker:local .
	@set -e; mkdir -p .tmp; name=$(EXAM_SCOPE)-$$$$; \
	arch=$$(docker info --format '{{.Architecture}}' | sed 's/x86_64/amd64/; s/aarch64/arm64/'); \
	CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -o .tmp/dojo-runner-exam ./cmd/dojo-runner; \
	trap '$(call REAP,$(EXAM_SCOPE))' EXIT; trap 'exit 130' INT TERM; \
	docker create --name $$name --label dojo.scope=$(EXAM_SCOPE) --entrypoint /dojo-runner -e DOJO_ENV=local -e DOJO_SCOPE=$(EXAM_SCOPE) \
		-v /var/run/docker.sock:/var/run/docker.sock dojo-lab:local exam-test -variant /variant $(EXAM_ARGS) >/dev/null; \
	docker cp .tmp/dojo-runner-exam $$name:/dojo-runner; docker cp $(EXAM_VARIANT)/. $$name:/variant; \
	docker start -a $$name; \
	case "$(EXAM_ARGS)" in *-write-baseline*) docker cp $$name:/variant/checks/baseline.json $(EXAM_VARIANT)/checks/baseline.json;; esac

# Needs Docker. Starts the stack from a clean state, tests it, and always tears it down.
# -p 1: the packages share one database (the operators table is global), so they run one at a time.
test-integration:
	@if [ -n "$(IT_SHARD)" ]; then \
		[ "$(IT_SET)" = server ] || { echo "IT_SHARD needs IT_SET=server"; exit 2; }; \
		[ -z "$$IT_RUN" ] || { echo "IT_SHARD and IT_RUN are exclusive"; exit 2; }; \
		[ "$(word 2,$(subst /, ,$(IT_SHARD)))" = "$(IT_SHARDS)" ] || { echo "IT_SHARD=$(IT_SHARD) must be <i>/$(IT_SHARDS) (IT_SHARDS)"; exit 2; }; \
		i="$(word 1,$(subst /, ,$(IT_SHARD)))"; \
		case "$$i" in ''|*[!0-9]*) echo "IT_SHARD index '$$i' is not a number"; exit 2;; esac; \
		[ "$$i" -ge 1 ] && [ "$$i" -le $(IT_SHARDS) ] || { echo "IT_SHARD index $$i is outside 1..$(IT_SHARDS)"; exit 2; }; \
	fi
	@$(COMPOSE) down -v --remove-orphans; $(call REAP,$(IT_PROJECT))
	@set -e; trap '$(COMPOSE) down -v --remove-orphans; $(call REAP,$(IT_PROJECT)); rm -rf $(FAKE_GIT_DIR)' EXIT; \
	rm -rf $(FAKE_GIT_DIR); mkdir -p $(FAKE_GIT_DIR); chmod 755 $(FAKE_GIT_DIR); \
	run="$$IT_RUN"; \
	if [ -n "$(IT_SHARD)" ]; then run=$$(scripts/it-shard.sh regex $(IT_SERVER_PKGS) $(subst /, ,$(IT_SHARD))); fi; \
	$(COMPOSE) --profile jobs build catalog-load; \
	export DOJO_GATEWAY_PORT=$$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'); \
	$(COMPOSE) up -d --build --wait; \
	port=$$($(COMPOSE) port api 8080 | sed 's/.*://'); \
	edge=$$($(COMPOSE) port edge 8080 | sed 's/.*://'); \
	fake=$$($(COMPOSE) port fake-github 8081 | sed 's/.*://'); \
	push=$$($(COMPOSE) port fake-push 8080 | sed 's/.*://'); \
	admin=$$($(COMPOSE) port admin 8090 | sed 's/.*://'); \
	s3=$$($(COMPOSE) port s3 9000 | sed 's/.*://'); \
	mail=$$($(COMPOSE) port mailpit 8025 | sed 's/.*://'); \
	DOJO_S3_PORT=$$s3 DOJO_S3_ACCESS_KEY=$$(sed -n 's/^DOJO_S3_ACCESS_KEY=//p' .env.example) DOJO_S3_SECRET_KEY=$$(sed -n 's/^DOJO_S3_SECRET_KEY=//p' .env.example) \
	DOJO_ADMIN_URL=http://127.0.0.1:$$admin DOJO_API_URL=http://127.0.0.1:$$port DOJO_EDGE_URL=http://127.0.0.1:$$edge DOJO_FAKE_GITHUB_URL=http://127.0.0.1:$$fake DOJO_FAKE_PUSH_URL=http://127.0.0.1:$$push DOJO_FAKE_GITHUB_GIT_DIR=$(FAKE_GIT_DIR) DOJO_MAILPIT_URL=http://127.0.0.1:$$mail DOJO_COMPOSE_PROJECT=$(IT_PROJECT) \
		go test -tags integration -count=1 -p 1 -timeout $(IT_TIMEOUT) -v -run "$$run" $(IT_PKGS) \
		|| { rc=$$?; $(COMPOSE) logs --no-color --tail=100 api admin fake-github fake-push mailpit s3 s3-init runner runner-certs; exit $$rc; }

# No Docker needed. Fails when the lanes lose or double a test, or a package with integration tests is not listed.
test-it-shards:
	scripts/it-shard.sh packages $(IT_SERVER_PKGS) $(IT_OTHER_PKGS) $(IT_ELSEWHERE_PKGS)
	scripts/it-shard.sh check $(IT_SERVER_PKGS) $(IT_SHARDS)
	scripts/it-shard.sh workflow $(IT_WORKFLOW) $(IT_SHARDS)

# Starts the stack in the background, then the SPA's Vite dev server (background, its own pid in app/.dev.pid)
# and the web dev server in the foreground (Astro detaches when there is no terminal). The web dev
# server proxies /v1 to the edge and /app to Vite, so page, API and SPA share one origin as behind
# Caddy. With a terminal, leaving Astro also stops Vite; without one, `make down` does.
dev:
	@node --version 2>/dev/null | grep -q '^v$(NODE_VERSION)\.' || \
		{ echo "make dev needs Node $(NODE_VERSION) (web/.nvmrc); with fnm: fnm install && fnm use"; exit 1; }
	$(DEV_COMPOSE) up -d --build --wait
	cd web && corepack pnpm install --frozen-lockfile
	cd app && corepack pnpm install --frozen-lockfile
	@if $(SPA_UP); then echo "SPA dev server already running (pid $$(cat $(SPA_PID)))"; else \
		cd app && { nohup node node_modules/vite/bin/vite.js > .dev.log 2>&1 & echo $$! > .dev.pid; }; \
		for i in 1 2 3 4 5 6 7 8 9 10; do curl -fs --max-time 2 -o /dev/null http://127.0.0.1:5174/app/ 2>/dev/null && break; sleep 1; done; \
		sleep 1; $(SPA_UP) || { echo "SPA dev server failed to start:"; tail -n 20 .dev.log; exit 1; }; \
	fi
	@edge=$$($(DEV_COMPOSE) port edge 8080 | sed 's/.*://'); \
		if [ -t 1 ]; then trap 'if $(SPA_UP); then kill $$(cat $(SPA_PID)); fi; rm -f $(SPA_PID)' EXIT; fi; \
		cd web && DOJO_EDGE_URL=http://127.0.0.1:$$edge ASTRO_TELEMETRY_DISABLED=1 corepack pnpm dev

# Stops the dev stack, keeping its database volume, the SPA dev server (by its own pid file, never by
# pattern) and a web dev server Astro left in the background (it detaches when there is no terminal).
down:
	$(DEV_COMPOSE) down
	@$(call REAP,dojo)
	-@if $(SPA_UP); then kill $$(cat $(SPA_PID)); fi; rm -f $(SPA_PID)
	-@cd web && corepack pnpm exec astro dev stop 2>/dev/null

# Runs the nightly job (db/jobs/nightly.sql: telemetry and audit retention) against the dev stack, as the migration role.
prune:
	$(DEV_COMPOSE) --profile jobs run --rm prune

# Sets a system flag in the dev stack as the database owner. KEY defaults to hosted_labs_open and VALUE to true,
# so `make flag` opens hosted labs and `make flag VALUE=false` closes them; `make flag KEY=max_exam_machines VALUE=3`
# sets any key. VALUE must be a boolean or a plain integer (JSON), checked here before it reaches SQL.
# This writes as the database owner and bypasses A3: no registry bounds and no cross-flag rules (exam slots
# at most the machine ceiling, exam pool at most the slots); keep them true yourself.
flag:
	@key="$${KEY:-hosted_labs_open}"; value="$${VALUE:-true}"; \
	case "$$key" in *[!a-z0-9_]*) key=;; esac; \
	test -n "$$key" || { echo "usage: make flag [KEY=<flag key>] [VALUE=<true|false|integer>]"; exit 2; }; \
	case "$$value" in true|false|0) ;; [1-9]*) case "$$value" in *[!0-9]*) value=;; esac;; *) value=;; esac; \
	test -n "$$value" || { echo "usage: VALUE must be true, false or an integer"; exit 2; }; \
	printf '%s\n' "UPDATE system_flags SET value = :'value'::jsonb WHERE key = :'key';" "SELECT key, value FROM system_flags WHERE key = :'key';" | \
	$(DEV_COMPOSE) exec -T db psql -U dojo -d dojo -v ON_ERROR_STOP=1 -v key="$$key" -v value="$$value" -f -

# Makes LOGIN the first operator of the dev stack (`dojo-admin bootstrap`, migration role), e.g.
# `make admin-bootstrap LOGIN=ada`; the fake GitHub knows ada, bob and cy. Refuses once an operator exists.
admin-bootstrap:
	@test -n "$$LOGIN" || { echo "usage: make admin-bootstrap LOGIN=<github-login>"; exit 2; }
	$(DEV_COMPOSE) --profile jobs run --build --rm admin-bootstrap bootstrap "$$LOGIN"

# Loads a catalog checkout into the dev stack (`dojo-catalog-load`, migration role): uploads new ticket bundles
# and upserts the catalog tables. VERSION is the catalog repo commit, e.g.
# `make catalog-load CATALOG=~/catalog VERSION=$(git -C ~/catalog rev-parse HEAD)`.
catalog-load:
	@test -n "$(CATALOG)" -a -n "$(VERSION)" || { echo "usage: make catalog-load CATALOG=<dir> VERSION=<commit>"; exit 2; }
	CATALOG_DIR="$(abspath $(CATALOG))" $(DEV_COMPOSE) --profile jobs run --build --rm catalog-load -version "$(VERSION)"

# Boots a real Lima VM and takes minutes: not part of verify.
e2e:
	go test -tags e2e -count=1 -v -timeout 30m ./internal/lab/

vuln: $(GOVULNCHECK)
	$(GOVULNCHECK) ./...
