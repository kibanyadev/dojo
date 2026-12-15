# Technical design: Dojo v1

Status: draft for review, rewritten 2026-11-20 for the paths, roles and work-day exam model.
It replaces the belt and kata design of 2026-11-19. Updated the same day with the project's answers to
the open questions (exam grading and appeals, onboarding, waitlist, share link, caps, domain,
accounts). Updated 2026-11-21 for the operator service (section 3.7, ADR 0002).

Sources of truth: the project brief of 2026-11-20, the design canvas v104 (its Map lists every
screen, codes below are the Map's) and the design ledger, both kept outside this repo. Where this document needs something none of them decides, it says
NEEDS-DECISION. Section 6 lists every place where the canvas and the brief disagree and says which
side wins; the canvas is fixed in a parallel round.

## 0. Scope and shape

Category: fast-money. Free to learn, with limits; money only where we pay for machines (Supporter
and hour packs). Done-line: a first learner finishes Foundations and Support L1 and passes the
Support L1 work-day exam on a hosted machine by 2027-03-31.

In v1 (from the brief): the `dojo` CLI with one verb set; local labs by default; hosted EC2
machines for the role exam and for laptops that cannot run labs, with a browser terminal; the web
(public pages, onboarding with "pick your path", Today, Path, ticket page with written hints and
the AI hint button, Practice, the role exam, "Ready for: Support L1", track record, emails, PWA);
Free, Supporter and hour packs through Stripe; usage analytics (EU, consent) and CLI telemetry
with opt-out.

Out of v1 (binding non-goals): Systems L2, Junior DevOps, SOC L1, Dev fundamentals, Backend,
Frontend (paths are drawn, not built); a Data path; chat with the AI on the site; peer review;
public portfolio and community pages; a Teams plan; per-learner ticket variants for practice; belt
marks beyond what Foundations and Support L1 need; any promise of a job or salary. Where a
non-goal touches a screen, this document designs at most a seam (a column or a flag) and says so.

The CLI and the local labs exist in this repo (`cmd/dojo`, `internal/lab`, `internal/kata`,
`internal/doctor`, `internal/sshconfig`, `internal/state`; the mentor files and `dojo mcp` are in
flight in PRs 6d and 6e). This document covers the CLI changes v1 needs and everything around it.

```mermaid
flowchart LR
  subgraph laptop[Learner's computer]
    cli[dojo CLI] --> lab[(Local lab VM<br/>Lima / WSL2)]
    ai[Learner's own AI] -- stdio --> mcp[dojo mcp]
    term[Terminal / VS Code] -- ssh dojo --> lab
  end
  browser[Browser / PWA] -->|HTTPS| cf[CloudFront]
  browser -->|marketing site| cfw[Cloudflare Workers<br/>static site]
  cli -->|HTTPS, CLI token| cf
  cf -->|static| s3[(S3: app, installers)]
  cf -->|/v1/*| api[API<br/>dojo-api, ECS]
  api --> db[(Postgres, RDS)]
  api --> bedrock[Bedrock<br/>hint button, reviews]
  api --> stripe[Stripe]
  api --> ses[SES email]
  api -. sign-in .-> gh[GitHub OAuth]
  api == mTLS ==> runner
  op[Operator laptop] -. SSM port-forward .-> admin[dojo-admin<br/>private, ECS, count 0]
  admin --> db
  subgraph machines[AWS account: dojo-machines]
    runner[Runner + gateway<br/>dojo-runner, ECS] --> ec2[(EC2 lab and exam machines<br/>private, no egress)]
    runner --> checker[(One-use checker)]
  end
  term -. ssh exam / ssh dojo hosted .-> runner
```

Pieces, one repo (public now; it will likely become one private monorepo, section 1.6):

| Piece | Where | What it does |
|---|---|---|
| Site | `web/` | Public pages (static Astro). |
| App | `app/` | The signed-in app: one React SPA, its own Vite build, served at `/app`. |
| API | `cmd/dojo-api`, `internal/server/...` | Sign-in, progress, hints, billing, exams, emails. Writes the database as `dojo_api`; operator writes go through the operator service (section 3.7). |
| Operator service | `cmd/dojo-admin`, `internal/admin/...` | Review queue, learner lookup, flags, every operator action audited. Private, never on the public origin (section 3.7, ADR 0002). |
| Runner | `cmd/dojo-runner`, `internal/runner/...` | Starts, pools, checks and destroys machines; SSH gateway; browser terminal. Runs in the machines account. |
| CLI | `cmd/dojo` (exists) | Labs, checks, hints, `dojo login`, `dojo exam`, `dojo mcp`. |
| Infra | `infra/` | OpenTofu for both accounts. |

## 1. Stack and services

### 1.1 Choices and why

Each row says why for this project. Nothing is here because another Kibanya project uses it.

| Layer | Choice | Why this and not the alternative |
|---|---|---|
| API | Go, `net/http` routing, `pgx` + `sqlc`, `goose` | The CLI is Go, so the ticket format, the check protocol and the lab code are shared, not rewritten. `sqlc` keeps SQL visible and typed; the schema is relational and small, an ORM adds nothing. |
| Database | Postgres on RDS (`db.t4g.micro`, single AZ, daily backups, 30-day retention) | Constraints do real work here: one open exam per learner, unique usernames, a role pass needs a passed exam. RDS, not Aurora: Aurora is blocked on a Free-plan account and costs more than we need. One task fans live updates out with `LISTEN/NOTIFY`, so no cache or broker is needed. |
| Public pages | Astro, static output, Tailwind 4, shadcn/ui tokens | The distribution plan rests on search ("prácticas ASIR/SMR"), so public pages must be real HTML with no JavaScript needed to read them. |
| Signed-in app | One React SPA, its own Vite build in `app/` served by Caddy at `/app` with an index.html fallback (it shares only the design tokens with Astro, no mounting), React Router, TanStack Query, xterm.js | The app keeps state across screens: the command palette (K1), the inbox bell (N1), the live check mirror and the exam clock must survive navigation. Per-page islands would reload them on every move. No SEO is needed behind sign-in. |
| Live updates | Server-sent events (`GET /v1/stream`) from the API, `LISTEN/NOTIFY` between tasks | The web mirrors what the CLI reports (O3 "this page updates while you run it", L3 check results, H1 progress). One-way push is all that is needed; SSE passes CloudFront and the ALB without extra setup. Fallback: polling every 10 s. |
| Browser terminal | xterm.js, WebSocket to the API, which streams it to the runner over mTLS; the runner opens SSH to the machine | Brief and design decision 2026-11-20. The runner holds the only route to the private machines; the API in front keeps the runner off the public edge (section 3.12, R23). |
| Hosting, web and API | The marketing site on Cloudflare Workers static assets (ADR 0003); CloudFront in front of S3 (app, installers) and an ALB (`/v1/*`, WebSocket); API on ECS Fargate (ARM) | All-in on AWS (decided 2026-11-20). Fargate: no host to patch. Not Lambda or App Runner: the API holds SSE and long-lived connections. One origin for app and API: no CORS, `SameSite` cookies just work, and the domain choice no longer constrains the design. The ALB accepts only CloudFront (managed prefix list plus a secret header). This choice does not depend on the parked one-shared-platform decision: everything here is Dojo's own account and is easy to move. |
| Region | `eu-south-2` (Spain) for both accounts, if Bedrock (and SES) are available there | Learners are in Spain; prices from the research (2026-11-19) match between the two regions for `t3.small`. Availability of the Bedrock model and SES in `eu-south-2` is not verified: M0b checks it. Fallback, decided now: Bedrock (and SES if needed) in `eu-west-1`, or the EU cross-region inference profile, with everything else staying in `eu-south-2`. |
| Hosted machines | EC2 `t3.small` from a Packer AMI, private subnet, no public IP, no egress, no instance profile, IMDS off, separate account | Per-machine isolation, per-second billing, security groups enforced outside the guest. Measured cost about EUR 0.025 per hosted hour. Fly Machines, E2B and Hetzner were compared and lost on systemd, egress control or checker access (ledger 2026-11-20). See ADR 0001. |
| Warm pool | A pool of running spare instances kept by the runner (1, 3, 10 at 100, 1,000, 10,000 active learners) | Cuts the 30 to 90 s start to a few seconds. About EUR 15 per spare instance per month; the pricing research says to cut it first if conversion stays low. Not the Auto Scaling warm pool: it keeps stopped instances and we do not use an Auto Scaling group. |
| Sign-in | GitHub OAuth App: web flow and device flow | Every learner needs GitHub anyway (repo, SSH key, signed commits). No passwords. |
| Payments | Stripe: Checkout, Customer Portal, webhooks | Chosen 2026-11-20. Monthly and yearly Supporter prices, one-off hour packs. Tax handling (Stripe Tax, a merchant of record or a gestor) and the GDPR review for 14 to 17 year olds are decided before the first charge (M8), not before building starts (section 7). |
| Email | Amazon SES over SMTP, from `carmen@` and `hello@` the domain | Same cloud, cents per thousand. SMTP gives one code path in production and in compose (Mailpit speaks it). Bounces and complaints come back through SNS to an API endpoint. Needs SES production access before launch. |
| Push | Web Push with VAPID keys sent by the API | No third-party push service. |
| AI hint button and reviews | Amazon Bedrock, a Haiku-class Claude model, called through an adapter | All-in on AWS (decided 2026-11-20), pays per token, and the provider does not train on inputs (verify in AWS service terms before launch). Cost estimate in the pricing research: about EUR 0.04 per learner a month. Exact model id and region verified in M7. |
| Web analytics | PostHog Cloud EU, loaded only after consent | Confirmed 2026-11-20: EU hosting, consent first. A signed-out visitor's choice lives in a first-party cookie and fills `learners.analytics_consent` at sign-in only while it is null; a choice already on the account wins. The cookie is `dojo_analytics_consent`, value `granted` or `denied` (anything else reads as unknown, which means no tracking), host-only, `Path=/`, `Max-Age` one year, `SameSite=Lax`, `Secure` on https, set by us and never by a third party. No table and no new API route: the choice is a cookie plus the existing `learners.analytics_consent`. A signed-in learner sets it through the existing `PATCH /v1/me` `analytics_consent` field, and the sign-in callback copies the cookie onto the account while it is null, with a conditional `UPDATE ... WHERE analytics_consent IS NULL` so a concurrent PATCH is never overwritten; a failed copy is logged and never fails the sign-in. |
| CLI telemetry | Our own `POST /v1/telemetry`, a table in our database, kept 12 months | The CLI must not talk to a third party. Opt-out with `dojo telemetry off`; events carry command names, results and timings, never files or output. Anonymous events are accepted, rate limited per IP; authenticated ones per learner. The nightly job deletes rows older than 12 months (`prune_telemetry()`, section 3.3). |
| Infrastructure as code | OpenTofu in `infra/`, state in S3, GitHub OIDC for CI | Portable HCL with no long-lived AWS keys. |
| Domain and accounts | `stackdojo.dev` (was `dojo.kyoten.dev`), kept a config value (`PUBLIC_ORIGIN`); an AWS Organization with an app account and a machines account, created in M0b | Decided 2026-11-20 that no code, cookie name or email template hardcodes the host. `stackdojo.dev` was registered and chosen on 2026-12-03; the marketing site is served there from Cloudflare Workers since 2026-12-11 (ADR 0003), so the domain no longer waits for M0b. |
| Environments | `pre` from M0b, `pro` created only at launch | Halves fixed cost until there are learners (the research estimates about USD 55 to 60 per environment). `pre` and `pro` are separate stacks (VPC, database, ECS) in the app account; the machines account holds the machine networks of both. Names are `pre` and `pro`, never "prod". |

### 1.2 Engineering bars (from the first commit)

- **Supply chain (web):** pnpm, exact versions, `save-exact=true`, committed lockfile,
  `--frozen-lockfile` in CI, `pnpm audit` and OSV failing on high or critical, install scripts off,
  every dependency justified in its PR, an SBOM per release.
- **Layers (API):** handlers thin; logic in `internal/server/service/<domain>`; database access in
  `internal/server/repo`; every external system (GitHub, Stripe, SES, Bedrock, the runner,
  PostHog) behind an adapter with one interface.
- **Tenant column from day one:** every learner-owned row carries `org_id`. v1 has one org,
  `public`. Teams are parked; the column costs nothing and avoids a migration of every table.
- **Webhooks:** none leave us in v1. Inbound ones are verified: Stripe by its signature header, SNS
  by its signing certificate. If we ever send one it carries HMAC-SHA256.
- **Tests:** `test` is unit; `test:integration` runs against the real stack from
  `docker compose` (section 1.7), never mocks. Isolation is not testable on a container backend:
  an end-to-end exam on real EC2 with escape attempts (a planted symlink, a removed firewall rule,
  a job left running in a pause) is a gate before `pro`.
- **Workflows** follow the repo rules: one file per component and purpose (`Web: Tests`,
  `API: Tests`, `Infra: Plan`), Harden Runner, SHA-pinned actions, required checks never
  path-filtered (steps skip inside the job using our own `git diff`).

### 1.3 Hosted machines

The runner talks to a `Backend` interface (`Create`, `Assign`, `Exec`, `Stop`, `DetachDisk`,
`CheckDisk`, `Destroy`, plus `List` for the reconciler), the same idea as the local `lab.Backend`.
Implementations: a container backend for compose (M5a, contracts in section 3.11) and `ec2` (M0b).

- **Network:** each machine has a private IP, a security group with no egress and ingress only
  from the runner's group, no instance profile, IMDS disabled, and a hard lifetime cap (the
  deadline plus one hour for exams, the session cap for labs) so a stuck machine cannot bill
  forever. Per-ticket egress allowlists are a seam, not built: v1 machines have no internet.
- **Control channel:** the runner SSHes in with its own key (public half baked into the AMI).
  There is no SSM and no instance role, so nothing on the machine can call AWS.
- **Assign:** a warm machine is taken from the pool, tagged to the learner, the ticket's
  `setup.sh` runs over SSH ("breaking the server on purpose", H1), and the learner's public key is
  authorized for that machine only. With an empty pool the runner launches a new instance (30 to
  90 s) and H1 says so.
- **Gateway:** the runner runs a small Go SSH server on a public endpoint. `dojo ssh` and
  `dojo exam` connect with the learner's own key, which is accepted only for that learner's open
  machine, then proxy to the private IP. The browser terminal is a WebSocket to the API, on the
  session cookie, which streams it to the runner over mTLS (section 3.12, R23). The CLI writes an
  `ssh exam` and `ssh dojo` host entry as it does today. The public endpoint is an NLB TCP listener
  on port 22 (section 3.12, R25).
- **Metering:** a `hosted_sessions` row opens when the terminal first opens and closes when the
  machine ends. Free hosted lab sessions are capped at 90 minutes and stop after 15 minutes idle
  (decided 2026-11-20). The role exam is never metered: it does not draw on hosted hours, on any
  plan, and its session is recorded as `counted_as = exam` for cost tracking only.
- **Supporter hosted hours (fair use).** Supporter lab hours are not unlimited: a soft cap of
  60 hours a month (about 2 hours a day) after which the app asks for an hour pack (pricing research wording), and a hard stop at 100 hours a month (numbers from the
  pricing research). Both live in `system_flags` (`supporter_soft_cap_h`, `supporter_hard_cap_h`)
  and are served with the quota by `/v1/me`, so `dojo status --quota` and E4 read them from
  `hosted_sessions` totals without a second source. The exam is never counted against them.
- **Machine ceilings.** `system_flags.max_concurrent_machines` caps every running machine, and
  `system_flags.max_free_lab_machines` caps the share free learners can hold (the free-pool
  ceiling). When a ceiling is hit, a new lab start is queued, not refused: H1 and `dojo start`
  say "All hosted machines are busy. You are number N in line; we will start yours as soon as one
  frees up." Exam machines are never queued behind labs: each exam slot is reserved outside the
  free-lab ceiling, so an exam that passed preflight never loses its slot.
- **Abuse limits.** Sign-in and machine starts are rate-limited by IP (and by learner on starts)
  at the API, so farmed accounts cannot drain the free pool. The exam has its own spend alarm: an
  AWS Budget on the machines account at EUR 100 a month for exam machines, emailing us at 80 and
  100 percent.
- **Exam checks run outside the guest** (ADR 0001): stop the machine gracefully, force it off
  after 30 seconds, attach its root volume to a one-use checker with no network (the runner reads
  results over the checker's SSH, which needs no outbound), mount read-only with `noload,nodev,
  nosuid,noexec`, and run the checks against that tree. File content is treated as hostile data:
  no symlink follows out of the mount (`openat2` with `RESOLVE_IN_ROOT`), nothing from the disk is
  executed. A crafted filesystem attacks the checker's kernel and could in principle forge its
  output; v1 accepts that for a step on our own path rather than a third-party credential, and the
  checker is destroyed after every use. The M6b spike chose the kernel mount over userspace reading
  (section 3.14, R74); the paths, the checker and the check format are R70 to R76. Consequence for content: Support L1 exam tickets are written
  as file-state checks (configs, enabled units, permissions, rotation rules).

### 1.4 AI hint button and reviews

One adapter, one endpoint family, two uses.

- **Hint (`POST /v1/hints/ai`, also `dojo hint`):** needs an active ticket id. The server loads the
  ticket brief and the written hints the learner already opened, plus the last check output (cut at
  16 KB), and calls Bedrock. It sends nothing else. Rules, all server side, none in the prompt:
  3 per ticket on Free and 10 on Supporter; each hint is unlocked by a failed check since the
  previous one; each one is more specific than the last and never the command; a hint is refused on
  an exam machine and in role exams; input capped at 6,000 tokens and output at 400; one request
  per 20 seconds. The reply is checked before it is shown: any code block, or a match against the
  ticket's `hint_guard` patterns (derived from the private solution and kept in the API-only
  `catalog_secrets` table, section 3.3; the CLI never has them), rejects it and the learner gets the next written hint instead.
- **Spend control (decided 2026-11-20):** every call records its tokens in `ai_hints`. A hidden
  daily cap of 20 AI hints per learner (never shown in the UI; hitting it reads as "no more hints
  today, try the written hints, back tomorrow") and a monthly Bedrock spend cap of EUR 50. The
  app estimates spend from recorded tokens and, at the cap, writes the current month to
  `system_flags.ai_cap_month` through `trip_ai_cap()` (section 3.7). AI hints are off while
  `ai_enabled` is false (the operator's switch) or `ai_cap_month` is the current month, so the cap
  lifts by itself when the month turns; an AWS Budget alarm at 80 percent and 100 percent of EUR 50 emails us and is the backstop
  if the estimate drifts. When AI is off, the button on L3 is disabled with the text "AI hints are
  paused for now. The written hints still work", `dojo hint` says the same, nothing is charged
  to the learner, and writing-task and exam rubric reviews keep their own reserve: the reserve is
  a separate flag (`ai_reviews_enabled`) that only the operator turns off, so a hint spike can
  never block an exam grade.
- **Review (writing tasks, simulated feedback rounds; story moments use fixed reactions and no AI,
  decided 2026-11-27, contracts in section 3.10):** the same adapter returns a
  rubric review as strict JSON (a list of named boolean criteria with a quoted line as evidence).
  Feedback only: it never decides a role. The exam is the exception, section 2.7, where the same
  booleans feed the pass rule and a person checks each pass while volume is low.
- **Privacy:** terminal output of learners aged 14 to 17 goes to a processor. Legal review is open
  (section 7).

### 1.5 Environments, delivery, operations

| Environment | What | How |
|---|---|---|
| local | The whole product, `docker compose up` (section 1.7) | Docker and Docker Compose only |
| `pre` | Real GitHub OAuth app, Stripe test mode, SES sandbox, real Bedrock, a small machine pool of its own | Deploy on merge to `main` |
| `pro` | Same shape in its own stack in the app account, real Stripe, warm pool sized to the active learners | Deploy on a release tag, created at launch |

- API and runner are container images on ECR (pushed over GitHub OIDC); migrations run as a
  one-off ECS task before each deploy; the app is synced to S3 and invalidated; the marketing site is built and deployed by Cloudflare Workers Builds on a push to `main` (ADR 0003).
- Logs are JSON to CloudWatch with a request id that the 500 page (X2) shows. Metrics and alarms:
  request errors, machines running, exam start latency and failure rate (alarm over 2%, a kill
  trigger in the pricing research), hosted spend against revenue, Bedrock spend, SES bounces.
- Maintenance (X3) is a `system_flags` value the API serves; the CLI keeps working on local labs
  and queues events.
- Backups: RDS daily, 30 days. The privacy page says deleted accounts leave backups within 30 days.

### 1.6 Distribution, and the switch to a private repo

The repo is public now and will likely become one private monorepo (CLI, web, API). Nothing may
depend on its being public:

- The installer (`curl -fsSL <domain>/install | sh`) and the binaries are served from our own S3
  and CloudFront (`/dl/<version>/dojo-<os>-<arch>` plus a checksum manifest signed with a key the
  script knows). The release workflow builds with GoReleaser and uploads over OIDC; GitHub Releases
  is not used. There is no Homebrew tap in v1.
- The API tells the CLI the minimum version it supports (`min_cli_version`); `dojo doctor` and
  `dojo exam check` report an outdated CLI.
- Ticket bundles (`ticket.yaml`, `setup.sh`, `check.sh`, an optional `files/` directory, no
  solutions) are built from the private catalog repo (`kibanyadev/dojo-katas`) into S3 and fetched
  by `dojo start` through the API with the CLI token, with a `catalog_version` (format in section
  3.8). A ticket can be fixed without a CLI release. Solutions, wrong-fix tests, the exam pool and
  exam checks stay in the private repo and on the runner, never in a bundle. The hint guard
  patterns travel the other way: from M7 the deploy job reads them from the private catalog repo
  and writes them to `catalog_secrets` (API-only, section 3.3) in the same step that loads
  `catalog_items`; they are not in S3 and no endpoint serves them. Until M7 nothing reads them, so
  the table does not exist and the deploy job loads `catalog_items` only.
- **`check.sh` ships.** It is in every bundle and on hosted labs, so a practice ticket's expected
  end state is readable by the learner and by their AI. That is an accepted limit of practice,
  which is self-reported anyway (section 3.2). Exams never ship checks.
- **Going private.** On the free GitHub org plan, private repos lose rulesets and get capped
  Actions minutes. The move to a private monorepo therefore goes together with GitHub Team.
- "Report a broken ticket" and "I'm stuck: get help" post to our API (section 3.3,
  `ticket_reports`) instead of opening a GitHub issue, so they keep working when the repo closes.
- The learner's own practice repo (`<login>/dojo`) is theirs and unaffected.

### 1.7 Local stack

Every piece must run locally with Docker and Docker Compose, and one `docker compose up` brings up
the whole product. The AWS deployment stays the target, but nothing is built against AWS first:
every milestone is built and tested on the local stack, and deploying to `pre` is a separate step.
Each external service sits behind an adapter (section 1.2); production and local differ only in
configuration and the adapter implementation chosen, never in the code that calls it.

| Piece | Production | Local stand-in | Not covered locally |
|---|---|---|---|
| Edge (site, `/v1/*`, WebSocket) | CloudFront, S3, ALB | Caddy in front of the web build and the API on `http://localhost:8080`, same single origin and path routing | CDN caching, TLS, the ALB-only-from-CloudFront rule |
| Marketing site | Cloudflare Workers static assets | The built static files served by Caddy | Worker routing, `_headers` |
| App | S3 static | Vite dev server for `make dev`, or the built static files served by Caddy | none |
| API | ECS Fargate | The same container image | Fargate limits |
| Operator service | ECS Fargate in a private subnet, desired count 0, reached by SSM port-forward | The same image as a compose service published only on `127.0.0.1:8090`, not behind Caddy, with its own fake-GitHub OAuth client | SSM, IAM and MFA, scaling to 0 |
| Database | RDS Postgres | Postgres in a container, same major version, migrations run by a one-off service | RDS backups, failover |
| Installer, binaries, ticket bundles | S3 over CloudFront | RustFS in the `s3` compose service (S3 API, so the same `internal/storage` adapter and presigned URLs), private bucket `dojo-catalog` created by the one-off `s3-init`. MinIO was the first choice, but its community repo is archived and its images are no longer published. Presigned URLs carry `DOJO_S3_PUBLIC_ENDPOINT` (`http://localhost:9000`, the loopback port the CLI reaches), while the API connects as `s3:9000`. `Put` stages under `staging/`, verifies size and sha256, then copies to the final key and never overwrites (`ErrExists`); production expires `staging/` with a lifecycle rule and `SweepStaging` covers the stand-in. Confirm presigned URLs on a real bucket before pre: minio-go signs for the dualstack S3 host | CloudFront signing |
| Email (E1 to E8) | SES over SMTP | Mailpit (SMTP in, web inbox to read) | Deliverability, DKIM, SNS bounce delivery (tests post a signed bounce payload to the endpoint) |
| Payments | Stripe | `stripe-mock` (Stripe's own mock API) for Checkout and Portal calls. Webhooks are sent by a small test helper that signs them with a local signing secret, so the handler verifies signatures exactly as in production. The Stripe CLI forwarder is not used: it needs a Stripe account and the network | Real Stripe behavior, Tax, 3-D Secure |
| AI hints and reviews | Bedrock | The same adapter pointed at a deterministic stand-in (fixed replies keyed on the ticket and the hint number, used by every test). An optional compose profile points it at Ollama with a small local model to try real wording | Real model quality, quotas, Bedrock spend |
| Web analytics | PostHog Cloud EU | A browser-side analytics adapter (PostHog runs in the browser) whose local sink logs each event to the browser console, so nothing leaves the machine. The SPA module `app/src/lib/measure/` (not `analytics/`: ad blockers block `/analytics/events` paths in dev, which blanks the app) has one interface (`page`, `track`, `identify`, `reset`, `setConsent`, `setAccountConsent`) over a sink picked by `VITE_ANALYTICS_SINK` (`console` or `noop`; unset means `console` in dev builds, `noop` in production builds). Nothing reaches a sink until consent is granted; `track` takes only events declared in `events.ts`, each with an allowlist of prop keys and value kinds (anything undeclared is dropped), page views send the route pattern (never the raw URL) and none for unmatched routes, and the learner is known only through `identify(id)`. The PostHog sink plugs in later behind the same interface | PostHog itself |
| CLI telemetry | Our endpoint | The same endpoint and table | none |
| Sign-in | GitHub OAuth App (web flow, device flow, check-token and revoke endpoints) | A small fake GitHub in the repo that implements those endpoints (a generic OIDC stand-in such as dex does not implement GitHub's device flow or token check). The API reads the GitHub base URL from config. Device flow is enabled per client (`FAKE_GITHUB_DEVICE_CLIENTS`, default the web client); tests approve a code with `POST /login/device` (`user_code`, `login`, `decision`) | GitHub's real consent screen, rate limits |
| Hosted machines | EC2 in the machines account | The runner with a container backend: each machine is a systemd-capable container on an internal Docker network of its own, shared only with the runner and with no route out, started through the Docker socket (a development-only privilege, never in `pre` or `pro`). The warm pool, assignment, SSH gateway, browser-terminal WebSocket, pause and metering all run. The check flow is scoped to "exercises the same runner code path": a container rootfs is not a detachable volume, so the local machine keeps the state to be checked on a named Docker volume (not its rootfs), and the checker is a second container that mounts that volume read-only. systemd inside Docker Desktop is fragile: the M5a spike (section 3.11, R18) proved a machine boots to `running` with `writable-cgroups` and no `SYS_ADMIN`; the M6b spike proves the checker's read (or the claim stays at this scope) | Real isolation (security groups, IMDS, no instance role), EBS detach and attach, kernel-mount attacks, real start times. The EC2 exam with escape attempts is the gate for this |
| API-to-runner mTLS | Private CA certificates, client cert on the API, server cert on the runner | The same mTLS code path: a one-off compose service generates a throwaway CA and the two certificates into a shared volume at start; the API and runner load them like in `pre` | Real certificate issuance and rotation |
| Machine image | Packer AMI | A Dockerfile per image | Packer |
| Push | Browser vendors' endpoints | A local push endpoint stub | Real delivery |
| Infrastructure | OpenTofu | none | All of it, checked by `Infra: Plan` in CI |

- One `compose.yaml` starts all of it; profiles keep the heavy parts optional (the Ollama model,
  the browser end-to-end tests). `make dev` is `docker compose up` plus the web dev server.
- Secrets in local are fixed test values in `.env.example`. The public origin is a config value
  (`PUBLIC_ORIGIN`), `http://localhost:8080` locally (`http://localhost:4321` under `make dev`, via `compose.dev.yaml`).
- `test:integration` runs against this stack and never mocks a service we have a stand-in for. The
  fake GitHub and the deterministic AI stand-in are ours; each gets one smoke test against the
  real service in `pre`.

## 2. App flow

### 2.1 Where the learner moves

```
public (P1-P4, P6, LG1) -> O0 pick path -> O1 sign in -> O2 install -> O3 doctor -> O4 key+repo
  -> O5 first ticket -> Today (L1) <-> Path (R1) <-> Practice (R6)
Today -> Ticket (L3) -> writing task (L9) / quiz (L11) / story moment (L4) -> next ticket
Path -> all tickets of the role done -> L6 rules + preflight -> H1 preparing -> R3/H2 work day
  -> submit -> defend (feedback) -> result (a pass waits for a person first): R4 role passed -> R5 record
     or L6 not yet -> practice -> retry (an appeal is possible once, after the result)
```

The app nav is Today, Path, Practice, plus the inbox bell (N1), the command palette (K1, desktop)
and the avatar menu (Settings S1-S4). Exam screens drop the nav for the on-call header: role, four
parts as a status strip, "no hints, no AI", the shift clock, Pause and Leave.

A signed-out visit to an app route redirects to sign-in and returns. A signed-in learner with no
role progress lands on O0 (no path) or the first unfinished onboarding step. O0 arrives in M3;
before it, a learner with no `chosen_path_id` is treated as being on the only available path, so
Today and Path work without a pick.

### 2.2 Screens

Routes are a proposal; the Map's codes are the contract. "State" lists the first-run, empty and
error cases the page must draw. Status is the Map's. The signed-in pages (the L, R, N and K rows)
are SPA routes served under `/app`: L3 is `/app/t/support-l1/perms-03`, and `dojo hint` prints that URL.

| Code | Route | Primary action | States |
|---|---|---|---|
| P1 Home | `/` | Pick your path (to O0); install line | Static. Board: SuAuroraLanding on the canvas Public page. The install line shows `curl -fsSL <host>/install \| sh` with a "Coming soon" label and no copy control until the installer is served in M0b. |
| P2 How it works | `/how-it-works` | Start Support L1 (to O0) | Static. The FAQ section is written in M9 from the questions real learners ask (M2 demo and first learners), then drawn on the board; no page of its own. |
| P3 Paths and roles | `/paths` | Pick your path | Static. Four paths drawn; only Systems and DevOps is open, the others say "coming soon" (section 2.3). |
| P4 The story | `/story` | Pick your path | Static. |
| P6 Pricing | `/pricing` | Become a supporter (to sign-in, then Stripe Checkout); Buy hours | Monthly and yearly toggle. Signed-in learners see their own plan. Teams: "Contact us" mailto only. |
| LG1 Privacy, terms, conduct | `/privacy`, `/terms`, `/conduct` | none | Names the hint button, usage stats and what survives account deletion. Legal text written and reviewed before launch (NEEDS-DECISION for the reviewer). Ships in M2 as a draft with `noindex`, and stays that way until the M9 legal review. |
| O0 Pick your path | `/start` | Continue: stores the chosen path in a short-lived cookie, applied at first sign-in | Reachable signed out. Security, Backend and Frontend show "coming soon" with "Tell me when" (the waitlist, section 2.3). |
| O1 Sign in | `/app/signin` (in the SPA) | Continue with GitHub (web flow, section 3.1) | Asks for age (14 or older) and terms on first sign-in. Error: GitHub refused or the state check failed, retry. |
| O2 Install | `/start/install` | Copy the install command per OS (Windows with WSL, macOS, Linux), then `dojo login` | Waits for `login` via SSE ("Waiting for dojo login on your computer"). Shows the usage-stats notice and `dojo telemetry off`. Error: code expired, show a new one. Contracts in section 3.9. |
| O3 Doctor | `/start/doctor` | Continue (enabled when no line fails; amber lines do not block) | Waiting, 2 to fix, all good, blocked. Blocked: "Use a hosted lab" turns on `learners.hosted_default` and goes on. "I'm stuck: get help" opens the report form. |
| O4 SSH key and repo | `/start/key` | Continue when the checklist is green | Steps the learner follows, each with the command to copy; `dojo doctor` verifies them and the page turns each line green (section 2.4). Failing lines show the fix. |
| O5 First ticket | `/start/first` | Copy `dojo start <id>` for the path's first ticket (`first_ticket` of `GET /v1/onboarding`) | Updates when the lab is ready, then when the ticket passes (a signed commit). |
| L1 Today | `/today` | Continue the ticket / Start the next one | First run (after O5): "day one done", next ticket, role progress. Empty never occurs after onboarding. Maintenance and offline show a banner. |
| R1 Your path | `/path` | Start or continue the role; Test out of Support L1 | Systems L2 and Junior DevOps show as locked "coming later" with no test-out card. Foundations passed; belt on the side. |
| L3 Ticket | `/t/*id` (for example `/t/support-l1/perms-03`; served at `/app/t/support-l1/perms-03`) | Copy `dojo start <id>`; Show hint; Ask Carmen (AI hint) | States below. |
| L9 Writing task | `/w/*id` (for example `/w/support-l1/write-01`) | Ask for review; Save draft | Draft saved as you type; review shows criteria and one fix. Done when submitted (feedback only). Review pending, paused, capped and failed states (section 3.10). |
| L11 Quiz | `/quiz/*id` | Check answer, Next | Never blocks. Done screen offers the missed question again. |
| L4 Story moment | `/story/*id`, also the feedback round | Choose a reply (story); write a reply and ask for review (feedback) | A story shows who wrote (`from`) and, for the chosen reply, its authored verdict badge and reaction, with no AI and no trust state (decided 2026-11-27, section 3.10); Today shows the next moment. In v1. |
| R6 Practice | `/practice` | Copy `dojo start <id>` (for example `practice/disk-full`) | Filter chips by kind, role, tag and difficulty; a scenario you have passed shows "passed". Never blocks the path. |
| N1 Inbox | bell dropdown, `/inbox` on phone | Open the item | Empty: "Nothing new". Mark all read. |
| K1 Command palette | `Cmd+K`, everywhere in the app on desktop | Run the highlighted action | Continue ticket, next hint, copy `dojo check`, search tickets and lessons. No docs search in v1. |
| L6 Exam rules and preflight | `/exam/:role` | Start the exam | Rules; preflight checklist (CLI version, SSH reachable, no other lab, three free hours); disabled reason shown for each unmet rule (section 2.7). Leave says what happens to the clock and the work. |
| H1 Preparing your machine | `/exam/:role/machine`; `/lab` for a hosted lab (section 3.11) | none (waits); Cancel while queued, Stop when ready | Four steps with real progress from the runner, CLI mirror. Queued with the position. Error: no capacity or start failed, retry; the clock has not started. Lab states in section 3.11. |
| R3/H2 The work day | `/exam/:role/day` | Submit the exam (after a confirm step) | Queue of four parts, answer boxes that autosave ("Saved 10:42"), browser terminal or `dojo exam`. Clock states: extra time applied, paused, warnings, clock hidden (section 2.7). Phone: "open this on a computer", the clock has not started. |
| L6 Defend | `/exam/:role/defend` | Send answers | Three questions, 30 minutes, draft saved, skip allowed. Feedback only, never scored. |
| L6 Submitted, checking a pass | `/exam/:role/result` | none (waits) | Canvas v109 L6 Submitted. While scoring and defend run it says "Submitted. Checking your work."; once defend closes, a Not yet goes straight to L6 Not yet, and a pass waiting for review shows "Submitted. Checking your pass." (telling the learner it scored as a pass before E2 is deliberate: the wait already says so). Shows the submitted time and the one-appeal rule. `dojo status` shows the same. |
| L6 Not yet / R4 Role passed | `/exam/:role/result`, `/roles/:role/passed` | Practice (not yet); See your track record (passed); Appeal | Not yet shows the five scored items, what did not hold and one retry date. Appeal is offered once per attempt, with a reason box (canvas v104 L6 Appeal and L6 Appeal decided, section 2.7). |
| R5 Track record | `/record` | Share (opt-in switch, copy link, regenerate or revoke) | Empty before the first role. Private by default; the learner turns sharing on and chooses which practice items show. Foundations and Support L1 entries read "Verified by Stack Dojo" only when the pass is server-side (exam); tickets and practice read "Practice". |
| Public record | `/r/:token` | none | Only when the learner opted in; the token is long, random and unguessable, and the learner can revoke it or regenerate it (the old link then dies). Shows verified work, the items they chose and the name they chose to show, if any (R69), nothing else, `noindex`, not listed. There is no per-name record URL and no username namespace. This is not a public portfolio. |
| L7 / L8 Belt mark, belt | `/celebrate/:id` | Next ticket | Shown once, then in the inbox. L8 only when the four white marks are done. |
| A1 Review queue | `dojo-admin` `/review` (never on the public origin) | Confirm a pass; Override a part with a note; Resolve an appeal | Operator only, served by the operator service (section 3.7); canvas v108 A1 (desktop only). Section 2.7. |
| A2 Learner lookup | `dojo-admin` `/learners` | Give hours or Supporter, take a gift back; void an attempt; suspend or unsuspend; delete (GDPR) | Operator only, section 3.7; canvas v108 A2 and the delete confirm (desktop only). |
| A3 System switches | `dojo-admin` `/flags` | Change a flag (confirm and reason) | Operator only, section 3.7; canvas v108 A3 and the switch confirm (desktop only). |
| Accessibility statement | `/accessibility` | none | New, from the a11y review; linked from the footer. |
| S1 Account | `/settings/account` | Save; Switch path; Test out; Delete account | Username and language of explanations save through `PATCH /v1/me` (section 3.1); the rest of the list is path, plan, hour packs, extra time, usage stats, danger zone. |
| S2 Machines | `/settings/machines` | Revoke a CLI token | Lists CLI devices (OS, version, last seen; `GET /v1/me/devices`) and the SSH key (a later milestone); revoking calls `DELETE /v1/me/devices/{id}` (3.1). |
| S3 Notifications | `/settings/notifications` | Toggle | Per-kind push and email; quiet 22:00 to 08:00 local. No streak emails ever. |
| S4 Your AI | `/settings/ai` | Copy MCP config; Test the connection | Per-tool tabs. |
| E1-E8 | emails | see 2.9 | |
| W1-W5 | PWA | see 2.10 | |
| X1-X3 | `/404`, `/500`, `/maintenance` | Go to Today; Try again | 500 shows the request id. |

**Ticket page (L3) states:** starting (progress while the lab boots), in progress, lab did not
start (for example not enough disk: offers `dojo doctor` and a hosted lab), lab expired (after
7 days without a report from the CLI, work is in the repo, run `dojo start` again), failed check (last
output mirrored), passed (time, hints, the commit from M3 on), revisit (a passed ticket; all written hints
open; `dojo start <id>` again restarts the same ticket, with no new variant and no change to
progress). The states come from `ticket_progress.state` and `lab_state` (section 3.8).

### 2.3 Paths in v1

O0 shows the four paths. v1 builds only Systems and DevOps: Foundations and Support L1, with
Systems L2 and Junior DevOps drawn as locked "coming later". Security, Backend and Frontend are
"coming soon": picking one does not start anything. The learner can leave their email address on
file (their sign-in email) with "Tell me when", which adds a row to `path_waitlist`; signed out,
the choice is kept in the cookie and the row is written after sign-in. A learner who wants to
start meanwhile picks Systems and DevOps, whose Foundations every path shares. The waitlist counts
are the signal for which path to build next.

### 2.4 First run (O0 to O5), with the CLI

1. **O0:** pick a path.
2. **O1:** sign in with GitHub, confirm age 14 or older and the terms. First sign-in creates the
   learner and sends E1.
3. **O2:** `curl ... | sh` installs the CLI, `dojo login` runs the device flow. The page turns
   green when the API sees the login.
4. **O3:** `dojo doctor` checks memory, disk, git, git identity and a VM manager (Lima, or WSL2 on
   Windows), prints a fix line per problem, and reports each result to the page. A laptop that
   cannot run labs sets the hosted lab default and skips to O4.
5. **O4:** the learner follows the steps on the page: create an SSH key, add it to GitHub for
   signing (and again for authentication when the practice repo is cloned over SSH, which is the
   default clone; a learner who clones over HTTPS skips that), turn on commit signing
   (`gpg.format ssh`), create the public practice repo `<login>/dojo` with an `AGENTS.md` and a
   ruleset on `main`, and turn on 2FA and secret scanning. Every step shows the command or
   the GitHub link to copy. We never receive write access to their GitHub, which keeps O1's
   promise ("no access to your code"). `dojo doctor` verifies each step from the laptop (the key
   exists and is on the account, signing is configured, the repo exists and is public, the
   ruleset is on, AGENTS.md is present) and reports the result, so the page turns green line by
   line. 2FA and secret scanning cannot be read without a token, so the page asks the learner to
   confirm them (section 3.9). There is no `dojo setup git` command. The `ssh dojo` host entry is written by
   `dojo start`.
6. **O5:** `dojo start <first ticket>` boots the first lab; `dojo check` passes it as a
   signed commit; Today opens.

### 2.5 CLI commands

One verb set for tickets, practice and exams. Labs run on the laptop by default; a hosted machine
only for the role exam and for laptops that cannot run labs.

| Command | What it does | States and errors |
|---|---|---|
| `dojo doctor` | Checks the computer can run labs and, for O4, the SSH key, signing, practice repo and ruleset; a fix to copy per problem; reports results to the API as one `doctor.run` event (section 3.9). | Offline works, results queue. Outdated CLI is reported. |
| `dojo login` | GitHub device flow (section 3.1), stores the CLI token in the OS keychain or `DOJO_HOME` (file `token`, 0600; the keychain is a later card). `--force` logs in again. Address, GitHub host and client id come from flags or `DOJO_API_URL`, `DOJO_GITHUB_URL`, `DOJO_GITHUB_CLIENT_ID`; the API address and client id have no built-in default until the domain exists. | Code expired (`expired_token` or `token_expired`): retry. Denied on GitHub: retry. No account yet: sign up on the website first. Already logged in: says who. |
| `dojo logout` | `DELETE /v1/auth/cli`, then deletes the token file (also on `401`, the token was already dead). | API unreachable: the file stays, the command fails and points to `--local`, which only forgets the token on this computer. |
| `dojo start <id>` | Fetches the ticket bundle from the API with the CLI token, so the first start of a ticket needs `dojo login`; a bundle already cached on this computer starts logged out or offline, and its events queue and send after the next login (section 3.8; a ticket already started or passed restarts the same ticket, `--again` is not a variant), starts the lab (a hosted machine, `--hosted` or a laptop that cannot, goes through `POST /v1/labs` from M5a, section 3.11; until hosted labs open to learners in M5b both print that hosted labs are coming soon), runs the ticket's `setup.sh`, writes `AGENTS.md` and `CLAUDE.md` (`@AGENTS.md`) into the lab and repo (PR 6d), reports `ticket.started`, then `lab.started` or `lab.failed`. `DOJO_KATAS=<dir>` stays as a local development override: it reads the catalog from that directory, skips the API and sends no ticket events. | Not logged in and no cached bundle: says `dojo login`. Not enough disk or memory: says how much and offers a hosted lab. Offline: starts from a cached bundle if present (the first fetch needs the network once), else says so. Out of hosted hours: on Free, names the reset date and, from M8, the pack and Supporter options (section 3.12); a Supporter at the 100 h hard stop is told the fair-use limit is reached and the date it resets. |
| `dojo ssh` | Opens a root shell on the lab (local, or through the gateway for a hosted one). | No lab running: says `dojo start <id>`. |
| `dojo check` | Reboots the lab so only persistent fixes pass, runs the checks, keeps the last output (PR 6d), reports pass or fail and the output as a `check.run` event, and from M3 on a pass writes a signed commit into the local clone of the practice repo and pushes it (the repo is set up in O4, so M2 reports the pass without a commit and `passed_commit` stays empty; contract in section 3.9). `--repo PATH` picks and remembers the clone. On a hosted lab it runs `check.sh` over the gateway without the reboot (section 3.12, R37). | `--quick` skips the reboot. Offline: result saved and sent later. |
| `dojo stop` | Stops the lab, frees memory, reports `lab.stopped`. Hosted: ends the machine and the session. | Work stays in the repo. |
| `dojo status` | What is running and the current ticket id; `--quota` shows hosted hours (E4). | Nothing running: says so. |
| `dojo exam` | `check` runs preflight; bare `exam` connects to the hosted exam machine over SSH; `submit` ends the exam. | Refuses with the missing rule (section 2.7). No AI, no hints on this machine. |
| `dojo hint` | The AI hint for the current ticket (section 1.4), from M7. Until then it prints the L3 URL of the current ticket, where the written hints are. Written hints stay on the web. | Needs a failed check; shows hints left; offline or capped says so. |
| `dojo mcp` | MCP server over stdio for the learner's own AI: current ticket, last check, hints opened; never a solution (PR 6e, hand-rolled JSON-RPC; tools in section 3.9). | Does not run while an exam is open (a courtesy). |
| `dojo telemetry [on\|off\|status]` | Local switch for CLI usage stats (file `telemetry.json` in `DOJO_HOME`; on by default); mirrored to the account's `usage_stats` through `PATCH /v1/me` when logged in. `off` also drops the queue. The first command prints the notice on stderr ("Dojo shares usage stats ... When you are logged in they are tied to your account ... Turn it off any time with: dojo telemetry off") and neither it nor any earlier command sends; sending starts with the next one. The dispatcher records the command name, a result (`ok`, `failed`, `error`, `canceled`) and `duration_ms`, never arguments; `mcp` and `telemetry` are not recorded. Events queue in `telemetry-queue.json` (0600, atomic writes, at most 100) and flush in batches of at most 20 within 2 s at the end of a command: `204` or `400` drop the batch, `429` and other failures keep it and hold sending (Retry-After or one minute, at most an hour), a `401` on the bearer drops the batch and holds sending, never resending it anonymously (the account may have usage stats off) and never logging the learner out. `DOJO_TELEMETRY=off` or `DO_NOT_TRACK=1` always wins, and the environment can only turn it off. At `dojo login` (and when already logged in) the CLI reads `usage_stats` from `/v1/me`: an account that is off turns the local switch off. | API unreachable on `off`: the local switch stays off and the command says the account setting was not changed. |

The CLI was `list`, `hint` (written), `shell`, `clean` and `ssh-config`; v1 renames `shell` to
`ssh`, `clean` to `stop`, drops `list` (the web lists tickets), repoints `hint`, folds `ssh-config`
into `start` (`dojo start [--key PATH] <id>` writes the `ssh dojo` entry and remembers the key; a key
that cannot be used stops `start` before the lab is touched, a lab that refuses it only warns) and
`doctor` (which names the fix), and adds `login`, `exam`, `mcp`, `telemetry`. Each is its own small
PR. M2.4a landed `ssh`, `stop`, `start --key` and the removals, with no deprecated aliases (no users
yet): `shell`, `clean`, `ssh-config` and `list` answer "unknown command" with a hint to the new verb,
and are never recorded in usage stats. Until the catalog comes from the API (M2.4b), `start` reads
the local kata tree and the web is where a learner finds the ids.

### 2.6 Hints

- **Written hints** (one to three per ticket, in the catalog): shown on the web only after the
  learner opens them (`hint.opened` event, section 3.8). Hint 3 needs hint 2. It is a nudge, not a
  lock: they ship in the bundle, which is fine for practice.
- **AI hint:** the button on L3 ("Ask Carmen") opens after a failed check and works as in 1.4,
  with the same limits from `dojo hint`. It shows hints left and the answer in place. No chat.
- Hints are counted for the learner, never gate anything.

### 2.7 Role exam: the work day

One rule, for this document and the canvas. The work day has **four parts**: a ticket from Javi
(the printer), a vague brief from Lucía, an incident, and a handoff. It is scored on **five
items**: (1) the fixes, checked on the machine, (2) the ticket reply, (3) the response to the brief
(the questions asked), (4) the incident update, (5) the handoff. Pass is **4 of 5**. Three hours,
one pause of up to 15 minutes, extra time 1.5x if the learner turned it on, retry 7 days after the
result is published. No hints, man pages and docs allowed. The learner's own AI is never allowed
during the exam, and neither is ours.

```mermaid
stateDiagram-v2
  [*] --> preflight: dojo exam check
  preflight --> preparing: Start (all green)
  preparing --> running: terminal opens, clock starts
  running --> paused: Pause (once, max 15 min)
  paused --> running: Resume or 15 min
  running --> submitted: Submit or deadline
  running --> lost: machine lost before the deadline, does not count
  paused --> lost: machine lost, does not count
  submitted --> lost: machine lost before its disk was kept (3.14, R78)
  submitted --> published: scored and defend closed, Not yet (or a pass with review off)
  submitted --> grade_pending: scored and defend closed, pass while review is on
  grade_pending --> published: operator confirms the pass
  published --> appealed: one appeal
  appealed --> published: human review resolves it
  preflight --> voided: overturn of the earlier attempt
  preparing --> voided: overturn of the earlier attempt
  running --> voided: overturn of the earlier attempt
  paused --> voided: overturn of the earlier attempt
  submitted --> voided: overturn of the earlier attempt
  grade_pending --> voided: overturn of the earlier attempt
  appealed --> voided: overturn of the earlier attempt
  published --> voided: overturn of the earlier attempt
  published --> [*]
  voided --> [*]
  lost --> [*]
```

- **What is written where.** The fixes happen on the machine. The reply, the questions on the
  brief, the incident update and the handoff are written in answer boxes on the page and autosave
  to `exam_artifacts` ("Saved 10:42"); the page shows the autosave state.
- **Who can start.** The API refuses unless the learner passed every ticket of the role (or is
  testing out of Support L1), has no open attempt (open = preflight, preparing, running, paused, submitted or grade_pending; published, appealed, voided and lost are not open), and `retry_after` and any tombstone for their
  GitHub id are past. L6 names which rule is missing. **Test out** (Support L1 only) skips the
  "passed every ticket" rule and nothing else: `POST /v1/exams/support-l1/attempts` with
  `{"test_out": true}` (stored as `exam_attempts.test_out`), the same preflight, the same exam,
  the same 4 of 5 pass rule. The API ignores the flag for any other role. Support L1 is free on every plan. Roles
  marked `advanced` need Supporter (a seam for later roles, nothing in v1).
- **Clock on the server.** `deadline = started_at + 3h x time_factor`; resume moves it by the time
  actually paused. A sweeper (one task at a time, Postgres advisory lock) runs every 15 seconds:
  it resumes pauses past 15 minutes, never ends a paused exam, submits at the deadline and sets
  `defend_closed_at` once defend has been open 30 minutes.
  Whatever is autosaved at the deadline is what is graded, and the page says so.
- **Exam screen states** (all components of the on-call header): extra time applied ("Extra time
  on, 4:30"), running, paused with "Pause used" and a Resume button, warnings at 30, 10 and 5
  minutes as a text banner (never color or sound alone), expired (autosaved answers submitted),
  clock hidden on request (the warnings stay), saved or saving, a submit confirmation that lists
  the parts done and not started, and a Leave dialog that says what happens to the clock and the
  work (the clock keeps running; leaving does not pause it). Pause is one control with one name.
- **Pause** kills open SSH sessions and forwards, refuses new ones and stops the clock. A job left
  running is accepted: checks read the final state.
- **Access.** Preparing uses a warm machine when one exists. Exams are free and equal on every
  plan: no plan is served first. The clock starts when the terminal opens. The learner reaches the machine through the gateway with
  their own key, or the browser terminal.
- **Scoring.** On submit the machine is checked on the checker (section 1.3), item 1 passing only
  if every fix holds. Items 2 to 5 are scored by the Bedrock reviewer, which returns booleans
  against a fixed rubric per item with a quoted line as evidence; an item passes when its required
  booleans are true, computed by code, not by the model. The reviewer reads the learner's free
  text, so prompt injection could try to flip the booleans; the operator check on every pass (below)
  covers it. `pass_review_required` is not switched off until a prompt-injection eval set
  passes against the rubric reviewer. The result so far is stored as
  `provisional_result`. The learner sees a one-line `learner_summary` per item and never check
  output or the rubric.
- **Pass review (while volume is low).** Decided 2026-11-21: only a pass waits for a person.
  Prompt injection only helps a learner pass, so a scored Not yet is published as soon as scoring
  ends (E3 at once) and the learner can still appeal it. A scored pass sits in `grade_pending` and
  appears in the review queue (A1 in the operator service, section 3.7): oldest first, showing the
  learner's answers, each rubric boolean with its evidence, the machine results and the learner
  summary. The operator confirms, or overrides an item with a note; the override is recorded and
  wins, so a pass can become a Not yet. Publishing sets `result`, `retry_after` (publication plus
  7 days) and `published_at`, writes the role pass on a pass and sends E2 or E3. The requirement is
  a flag (`system_flags.pass_review_required`) so it can be switched off when volume justifies it;
  with it off, a pass is published automatically too. While a pass waits the learner sees
  "Submitted. Checking your pass." on L6 and in `dojo status`, and gets no result email until
  publication. The target turnaround shown to the learner is NEEDS-DECISION (the canvas says
  "usually within one working day").
- **Appeal.** After publication the learner can appeal once per attempt, with a short reason, within
  7 days. A person reads the answers and the grade, and either upholds it or overturns an item;
  an overturn can turn a not yet into a pass (then the role pass is written, `retry_after` is
  cleared and a corrected E2 is sent); an overturn also voids any open second attempt, so the
  learner never holds a pass and a live retry together: every later attempt of the role that is not voided or lost moves to `voided`, its result (if any) is dropped, its machine, if still running, ends through `stopping`, and its kept disk goes through `teardown_jobs` (section 3.14, R86). The appeal does not pause the retry wait. The decision and
  who made it are stored in `exam_appeals`. Appeals appear in the same review queue.
- **Defend.** After submit the learner answers three "why" questions written from a text diff of
  their changes against the broken baseline (read, never run), within 30 minutes, skippable. It is
  feedback only and is never scored. It runs while scoring finishes, and publication waits until
  defend closes (answered, skipped or 30 minutes), so a Not yet never lands in the middle of it. It stays in v1.
- **One retry date.** `retry_after` is the only date, set at publication; L6 Not yet, E3 and
  `dojo status` all show it.
- **After scoring:** the machine and the checker are destroyed; the root volume is kept as
  evidence until the appeal window ends (7 days after publication), then deleted.
- **Delete during an exam:** it counts as a `not_yet` for the retry wait (the tombstone), queues
  the teardown, and the attempt row is deleted with the rest.
- **Machine lost mid-exam** (decided by Cesar 2026-12-04): the attempt ends as `lost` and does not
  count: no result, no retry wait, no tombstone, and the learner may start again at once. The answers
  are kept. Exact rule in section 3.13 (R68).

### 2.8 Hosted lab (a laptop that cannot run labs)

`learners.hosted_default` (set from O3 or `--hosted`) makes `dojo start` ask the API for a hosted
machine. The same H1 progress screen appears in the web and the CLI; H1 (`/lab`) shows the
browser terminal next to the ticket ("hosted machine, no internet") and L3 links to it; `dojo ssh` works through the
gateway; `dojo check` runs `check.sh` on the machine over SSH, without a reboot, and the result is self-reported like
a local one (section 3.12). Free is 10 hours a month; at 80 percent and at 100 percent the learner gets E4 and,
from M8, sees "Buy 10 hours" and "Become a supporter". Packs are used last, after the monthly allowance.
Sessions stop at the 90 minute cap or after 15 minutes idle. Supporters have fair use: a soft cap
of 60 hours a month and a hard stop at 100 (section 1.3). When the machine ceilings are hit,
starts wait in a queue with a clear message (section 1.3). The role exam machine is never drawn
from these hours. On a phone there is no terminal.

### 2.9 Billing and emails

- **Supporter:** Checkout (EUR 9 a month or EUR 90 a year, founding price kept for life by staying
  on the founding Stripe price while subscribed), then E5. Cancel in the Customer Portal; E6 says
  what stays. Packs are one-off Checkout sessions (10 h for EUR 3, 25 h for EUR 6, valid 12 months).
  Webhooks are idempotent by Stripe event id and are the only writer of billing tables.
- **Emails:** E1 welcome (names the path), E2 role passed, E3 not yet, E4 hours low, E5 supporter
  welcome, E6 supporter ends, E7 weekly summary (Sundays), E8 account deleted (the last email,
  sent once). Product news is off by default. No streak or "you have not practiced" email.
  Every email is queued in `email_outbox` (section 3.3), whose `(kind, ref)` key makes it go once;
  bounces suppress an address.

### 2.10 Phone and offline

W1 install sheet, W2 notification ask, W3 push content, W4 offline page, W5 Today on the phone. The
service worker caches the app shell, the current ticket and its opened written hints. Writes made
offline are not queued by the web; the CLI keeps working against the local lab and queues its own
events. The exam and the browser terminal are desktop only.

### 2.11 System states

Maintenance (X3): the site shows it, local labs keep working, `dojo check` saves and syncs later.
500 (X2): request id shown. 404 (X1). Signed-in pages show a banner when the API is unreachable.

## 3. Data and auth

### 3.1 Sign-in

- **Web:** OAuth authorization-code flow run by the API (`/v1/auth/github/start` and
  `/callback`), with PKCE and a `state` bound to the browser by a short-lived cookie. Scopes:
  `read:user user:email` (the email is needed for E1 to E8; GitHub emails can be private, and
  `/user/emails` needs `user:email`). The callback upserts the learner by numeric `github_id`,
  revokes the GitHub token it received (`DELETE /applications/{client_id}/token`, never
  `.../grant`), and sets the session cookie `dojo_session`: a random 256-bit id stored hashed,
  `HttpOnly`, `SameSite=Lax`, 30-day sliding expiry, and `Secure` whenever `PUBLIC_ORIGIN` is
  `https` (Safari drops `Secure` cookies on `http://localhost`, so the local stack goes without).
  In `pre` and `pro` the API refuses to start unless `PUBLIC_ORIGIN` is `https`, so a wrong origin
  can never ship cookies without `Secure`. The environment is the required `DOJO_ENV` variable
  (`local`, `pre` or `pro`). The cookie value is 32 random bytes in unpadded base64url (43
  characters); the API stores and looks up the sha256 of that string, and a value of any other
  length never reaches the database. The sliding expiry is written at most once a minute per session.
  GitHub may return no usable email; `learners.email` is then empty until GitHub returns one.
  GitHub is the only source of the email for now: every sign-in (web or CLI) replaces the stored
  email with a non-empty GitHub one and keeps it when GitHub returns none. There is no learner
  email setting yet; when one arrives (M9), a learner-set email stops being overwritten (decided
  2026-11-23, issue 69).
- **Sign-out:** `POST /v1/auth/logout` (no body, `Content-Type: application/json` and `X-Dojo-Csrf`)
  needs a cookie session that the session middleware resolved; it sets `revoked_at` on that session,
  clears `dojo_session` with the attributes it was set with and answers `204`. No cookie principal
  (anonymous, an unknown or already revoked cookie, or a bearer call) is `401`; a missing CSRF header
  is `403`. A suspended learner can still sign out. A bearer call is not a cookie session: it gets `401`
  here and signs out through `DELETE /v1/auth/cli` (below).
- **Age and terms:** O1 asks for both before "Continue with GitHub". `start` takes them in a
  POST body (never query parameters, so a link from elsewhere cannot tick them) and carries them in
  the short-lived state cookie, which is signed by the API and bound to the OAuth `state`, as O0
  carries the path. The callback records `age_confirmed_at`, `terms_accepted_at` and `terms_version`
  from the server's own clock and the required `TERMS_VERSION` config (the API refuses to start
  without a valid one; `unrecorded` is reserved); the cookie only says the boxes were ticked.
  They are needed only to create a learner:
  when an unknown GitHub account comes back without them (for example from a sign-in started on
  P6), the callback stores nothing and sends the browser back to O1 to confirm. So no GitHub data
  is kept before the 14-or-older confirmation, and no session exists for a half-created account.
  A returning learner signs in without ticking them again.
- **Rate limit:** every `/v1/auth/*` route, and anonymous `POST /v1/telemetry` (60 a minute), is limited per
  client IP; authenticated `POST /v1/telemetry` is limited per learner (120 a minute, shared by the learner's devices), so one valid token is not unlimited. `POST /v1/events` has its own budget of 60 requests a minute per learner, `GET /v1/stream` one of 30 connections a minute, the bundle route 30 a minute, and the catalog, path, today and ticket reads share 120 a minute (section 3.8; M4 adds its reads to that budget and a between-tickets write budget of 60 a minute, section 3.10). The other authenticated writes (`PATCH /v1/me`, `DELETE /v1/me`, `DELETE /v1/me/devices/{id}`) share one budget of 10 a minute per learner, whatever the route, session or device (a `409 username_taken` is a one-guess-per-request enumeration signal, so renames are capped); `DELETE /v1/me` also keeps the per-IP limit above. Sign-out routes stay on the per-IP limit only: they reveal nothing and end the caller's own credential. The per-learner limits are taken after authentication (a request with no valid credential is a `401` and never spends a learner's budget; an authenticated write refused later, by the CSRF check or validation, still spends one, the safe side for a guessing signal), refuse with `429 rate_limited` and `Retry-After`, and are held in memory per API task with bounded size (full buckets are swept, the stalest evicted at the cap, a new learner is never refused). The client IP is the address `TRUSTED_PROXY_HOPS` entries from the right of
  `X-Forwarded-For` (1 locally, behind Caddy; 2 in AWS, behind CloudFront and the ALB), or the
  connection address when the header is shorter; the header is never trusted further.
- **CLI login:** `dojo login` uses the GitHub device flow with our client id (the same OAuth App as
  the web flow, device flow enabled), asking for the scopes `read:user user:email`, and sends the
  resulting token once to `POST /v1/auth/cli`. Rate limited with the rest of `/v1/auth/*`.
  - Request: JSON body (`Content-Type: application/json`, at most 4 KB) with `access_token` (the GitHub
    token, 1 to 255 of `A-Za-z0-9_-`), `device_name` (1 to 64 characters, no control or invisible format
    characters, no leading or trailing space), `os` (1 to 32 of `A-Za-z0-9._/+ -`, for example `darwin/arm64`) and
    `cli_version` (1 to 32 of `A-Za-z0-9._+-`). Unknown fields are ignored. The route reads no cookie
    and no `Authorization` header, so a stale token on the CLI never blocks a new login.
  - The API calls GitHub's check-token endpoint (`POST /applications/{client_id}/token`, basic auth
    with our client id and secret) and accepts only a `200` whose `app.client_id` is ours: another
    app's token, an unknown or a revoked one is refused. It reads the user id and login from that
    answer, the verified primary email from `GET /user/emails` when the grant includes `user:email`
    (a grant without it logs in with no email), and then revokes the GitHub token
    (`DELETE /applications/{client_id}/token`, a `404` counts as already gone, two retries). If the
    revoke fails the login fails and is retried from the device flow: no GitHub token is ever stored
    or logged. The revoke happens for every outcome after a successful check, including the refusals
    below.
  - Only an **existing learner** gets a CLI token. Age and terms are confirmed only on O1, so the CLI
    never creates a learner: an unknown GitHub account is `403 signup_required` and `dojo login` tells
    the person to sign up on the website first. A suspended learner is `403 account_suspended`. A known
    learner's `github_login` and `email` are refreshed as in the web flow (a non-empty GitHub email
    replaces the stored one, an empty one keeps it).
  - Response `201` with `{"token": "dojo_<43 characters>"}`, `Cache-Control: no-store`. The token is
    `dojo_` plus 32 random bytes in unpadded base64url (48 characters in all); the prefix tells a
    secret scanner and a person it is ours and never a session cookie. Only its sha256 is stored,
    with the device name, OS and CLI version. It has no expiry: it lives until revoked, and
    `last_used_at` (written at most once a minute) is what S2 shows as "last seen".
  - Errors, all `{"error": "<code>"}`: `400 bad_request` (not JSON, wrong content type, a field out of
    its limits), `401 github_rejected` (GitHub does not know the token as ours: expired, revoked,
    another app's, already used for a login), `403 signup_required`, `403 account_suspended`,
    `429 rate_limited` (with `Retry-After`), `502 github_unavailable` (GitHub failed, including a
    revoke that kept failing; retry the whole login), `500 server_error`.
- **CLI requests:** `Authorization: Bearer dojo_...`. The API checks the shape, then the sha256 in
  `cli_tokens`; a revoked token does not resolve (`401 unauthenticated`); a suspended learner's
  token resolves but gets `403 account_suspended` on routes that need an active learner, like
  `/v1/me`. A non-empty `Authorization` header that is not a valid, active CLI token is `401` on
  every route, never an anonymous request. A request has one credential: with an `Authorization`
  header the bearer decides and any session cookie is ignored (bearer wins), so a call is never both
  CSRF-exempt and cookie-authenticated. A bearer is not a cookie session either: the web sign-out
  refuses it.
- **CLI sign-out:** `DELETE /v1/auth/cli` with the bearer token revokes that token (`dojo logout`)
  and answers `204`; no bearer principal is `401`; a suspended learner can still do it. Revoking
  another device's token by id is S2, below.
- **Devices (S2):** both routes need an active learner and take the cookie or the bearer (a cookie
  `DELETE` needs the CSRF headers). Errors are `{"error": "<code>"}`: `401 unauthenticated`,
  `403 account_suspended` (list only), `403 csrf_rejected`, `500 server_error`.
  - `GET /v1/me/devices` answers `200 {"devices": [...]}`: the learner's non-revoked CLI tokens,
    most recently used first, each `{id, device_name, os, cli_version, created_at, last_used_at,
    current}`. `id` is the `cli_tokens` row id (never the token or its hash); `current` is `true`
    only on the token the request itself carries, so it is always `false` for a cookie call. An
    empty list is `[]`.
  - `DELETE /v1/me/devices/{id}` revokes that token and answers `204`, only if it is the caller's
    and not yet revoked. An unknown, another learner's, already revoked or malformed id (anything
    but the canonical 8-4-4-4-12 form, hex digits in either case; no dashes, underscores or braces) is the same `404 not_found`, so the route is no oracle for
    other learners' token ids. Revoking the token the call carries is allowed (it is a sign-out):
    the next call with it is `401`. A suspended learner cannot list (`403 account_suspended`) but can
    still revoke their own tokens (self-service, scoped by `learner_id`, like `DELETE /v1/auth/cli`
    and web sign-out); another learner's id stays `404`.
- **No token to the learner's GitHub.** Their practice repo is public and is read without auth.
- **CSRF:** every state-changing request authenticated by the session cookie needs a JSON body and
  a custom header (`X-Dojo-Csrf`, any non-empty value, with `Content-Type: application/json`;
  refused with 403 `csrf_rejected`); the site and the API share one origin, so no CORS is allowed. CLI requests carry
  their token in the `Authorization` header, which a browser never adds by itself, so they are
  exempt. A request is authenticated by one credential only: one with a bearer token ignores any
  session cookie, so the exemption never covers a cookie-authenticated request.
- **Untrusted CLI input:** event payloads are limited (64 KB per event, 1 MB per batch, check
  output 16 KB) and always rendered escaped.
- **Username:** unique, lowercased, 3 to 30 characters `[a-z0-9-]`, reserved list; defaults
  to the GitHub login when free. GitHub logins can be 1 to 39 characters, so sign-up never fails on
  the rule: the login is lowercased and used as is when it fits and is not reserved; otherwise
  (1 or 2 characters, over 30, reserved, or a character outside `[a-z0-9-]`) the name is
  `<base>-<id36>`, where `<id36>` is the GitHub id in base 36 and `<base>` is the login stripped of
  other characters, cut so the whole name stays within 30 characters, with edge hyphens trimmed
  (`learner` when nothing is left). A taken name (the unique index decides) is retried as
  `<base>-<id36>-2`, `-3`, and so on, up to 5 deterministic tries in all. Those names are public
  knowledge and a learner can claim any of them through `PATCH /v1/me`, so when all 5 are taken up to
  5 more tries use `<base>-<12 random hex characters>` (crypto/rand), which nobody can claim in
  advance; sign-up then cannot be blocked for a chosen GitHub user (issue #475). The deterministic
  names depend only on the login, the id and which names are taken, and the `<id36>` part is unique
  per account. The learner can rename in
  S1. Only shown to the learner and used in the app; it carries no
  public URL, so a change needs no redirect.
- **Profile update (S1):** `PATCH /v1/me`, for an active learner by cookie (with the CSRF header and a
  JSON content type) or bearer. Body `{"username"?, "language"?, "usage_stats"?, "analytics_consent"?}` (M3 adds `hosted_default`, `email` and `first_run_seen`, section 3.9; M4 adds `time_zone`, section 3.10) (`usage_stats` a JSON boolean, the usage-stats switch the CLI mirrors; `analytics_consent` a JSON boolean, the web analytics choice), at least one, and any other field is
  refused (`400 bad_request`, as is a non-JSON, empty, oversized or trailing body; a `null` counts as
  absent). `username` is lowercased, then held to the sign-in rules (`^[a-z0-9-]{3,30}$`, not reserved),
  so `Ada-New` saves as `ada-new`; `language` is `en` or `es`, exactly; a non-boolean `usage_stats` or `analytics_consent` is `400 bad_request`. Answers `200` with the body of
  `GET /v1/me`, and sets `updated_at`. Errors, all `{"error": "<code>"}`: `400 invalid_username`,
  `400 invalid_language`, `400 bad_request`, `401 unauthenticated`, `403 csrf_rejected`,
  `403 account_suspended`, `409 username_taken` (the unique index decides, so two racing renames
  cannot both win), `429 rate_limited` (10 writes a minute per learner, section 3.1), `500 server_error`. Re-sending the current values is a `200`. It writes only the
  columns `dojo_api` may update (3.3). There is no availability-check route in M1: it would let a
  signed-in learner enumerate usernames for little gain, and S1 shows the `409` at save instead.
- **Account deletion (S1):** `DELETE /v1/me`, by the cookie session only, with the CSRF header and a
  JSON content type. Body `{"confirm": "<github_login>"}`, compared with the learner's GitHub login
  case-insensitively; any other field, a missing or non-string `confirm`, or a non-JSON, oversized or
  trailing body is `400 bad_request`. It calls `delete_learner` (section 3.5) and answers `204` with the
  session cookie cleared, like web sign-out. A suspended learner may delete their own account
  (erasure is a right, and it only ends their own data, like revoking their own tokens). A CLI
  bearer is refused with `403 forbidden` even though the token is valid: a CLI token must not erase
  an account, and a `401` would make the CLI ask for a new login. Errors, all `{"error": "<code>"}`:
  `400 bad_request`, `400 confirm_mismatch`, `401 unauthenticated` (no session, or the learner was
  already gone, so a repeat call queues no second E8), `403 forbidden`, `403 csrf_rejected`,
  `429 rate_limited` (the per-IP limit of the auth routes, and the per-learner write budget), `500 server_error`. Nothing personal
  is logged.
- **Age:** a self-declared confirmation of 14 or older at first sign-in. No other check.
- **Exam SSH access:** the learner's public key is registered for one machine; no lookup by GitHub
  username, so a renamed login cannot be authorised by mistake.
- **Operators:** listed in the `operators` table, which only the operator service can read or
  write. Every operator screen and action lives in the private operator service (section 3.7);
  the public API has no operator routes and the public app no operator screens. Every action
  records who made it and why.

### 3.2 Who is trusted with what

Local checks run on the learner's machine, so a ticket pass is self-reported. That is fine:
tickets are practice. Only the role exam is authoritative, and it runs on our machines.

| Event | Source | Trusted for |
|---|---|---|
| Onboarding steps, doctor results | CLI | Showing progress only |
| Pass commit sha | CLI; the API reads the learner's public repo | Showing "verified" on L3 and Today, nothing else |
| Ticket started, check run (pass or fail and output), written hint opened | CLI, web | Today, path, role progress |
| Hosted lab check | CLI over the gateway | Same as local: self-reported |
| Quiz answers | Web | Quizzes |
| Writing task, story reply, reviews | Web and Bedrock | Feedback only |
| Exam items and result | Machine checks on the runner, the rubric reviewer, and the operator's confirmation of a pass | Role passes, track record "Verified" |
| Stripe events | Stripe (signed) | Plans and hours |

The CLI sends events to `POST /v1/events` (batched, idempotent by a client-generated id) after each
command; offline it queues them in `DOJO_HOME`. The API stores them, updates `ticket_progress`, and
pushes the change to any open page over SSE ("mirrored from your laptop" is the last check and lab
state the CLI reported, not a live stream). The exact contracts are in section 3.8.

### 3.3 Tables

Every table also has `org_id`, `created_at`, `updated_at`. Ids are UUIDv7. `learner_id` references
`learners(id)` and cascades on delete unless noted. Columns arrive with the milestone that first
reads or writes them (M1 creates `learners` with the sign-in, settings and consent columns only);
each migration states the grants for `dojo_api` and `dojo_admin` (section 3.7).

| Table | Key columns | Notes |
|---|---|---|
| `orgs` | `slug`, `name` | One row, `public`. |
| `learners` | `github_id` (unique), `github_login`, `username` (unique), `email`, `language` (en, es: explanations), `extra_time`, `hosted_default`, `email_source`, `first_run_seen_at`, `age_confirmed_at`, `terms_accepted_at`, `terms_version`, `usage_stats` (bool), `analytics_consent` (null, true, false), `chosen_path_id`, `time_zone` (IANA name, null means UTC; from M4, section 3.10), `record_shared` (default false), `record_token_hash` (null when not shared), `record_name` (null unless the learner types one, section 3.13 R69), `suspended_at` | `extra_time` applies to every exam. `terms_version` is the API's required `TERMS_VERSION` at creation (1 to 32 of `a-z 0-9 . -`), insert-only like `terms_accepted_at`; rows from before the column read `unrecorded`. `record_shared` is the opt-in for the share link; the token is shown once, stored hashed, and regenerating replaces the hash. |
| `sessions`, `cli_tokens` | `learner_id`, `token_hash`, `last_used_at`, `revoked_at`; tokens add `device_name`, `os`, `cli_version`, `ssh_public_key` | Hashes only. M1 creates `cli_tokens` without `ssh_public_key` (M5a adds it for hosted labs, migration 00033, section 3.11). `dojo_api` reads, inserts the device row and updates `last_used_at`, `revoked_at` and `updated_at`; no `DELETE`, and `dojo_admin` has no grant. No expiry: a token ends when revoked or when the learner is deleted (cascade). |
| `paths` | `slug`, `title`, `status` (available, planned), `position` | Content, loaded at deploy from `catalog.yaml`. v1 data: one available path. |
| `roles` | `slug`, `title`, `summary` (one line, at most 120 characters, default empty), `kind` (foundations, role), `has_exam`, `advanced` (default false) | Content. A role has no home path and no order of its own: membership and order live in `path_roles`, so Foundations is one row shared by every path. |
| `path_roles` | `path_id`, `role_id`, `position` | Content. Unique `(path_id, role_id)`. |
| `catalog_state` | `id` (always 1, `CHECK (id = 1)`), `catalog_version` | One row, upserted on `id = 1` by every successful catalog load (section 3.8) in the same transaction; before the first load there is no row and `GET /v1/catalog` answers `catalog_version: null` with empty lists. It is where `GET /v1/catalog` reads the top-level version; `catalog_items.catalog_version` keeps the version each item was last loaded with. |
| `catalog_items` | `id` (for example `support-l1/perms-03`), `role_id` (null for practice), `kind` (ticket, writing, quiz, story, feedback, practice), `position`, `title`, `est_minutes`, `tags` (text array), `brief` (markdown), `hints` (text array, one to three), `awards_mark` (a `belt_marks` slug, writing and feedback only), `payload` (jsonb, the kind fields of writing, quiz, story and feedback; from M4), `difficulty` (practice only, optional; from M4), `catalog_version`, `bundle_key`, `bundle_sha256`, `bundle_bytes` | Loaded from the catalog at deploy; the API never parses YAML per request. Tickets and practice items fill `brief`, `hints` and the bundle columns (section 3.8); the four other kinds leave them null and fill `payload` (section 3.10, migration 00025). A practice item has no role and is numbered by id order. |
| `ticket_progress` | `learner_id`, `item_id`, `state` (started, passed, revisit), `lab` (local, hosted; null when an event other than `ticket.started` made the row), `lab_state` (starting, running, failed, stopped, expired; null until a lab event), `lab_state_at`, `first_started_at`, `last_seen_at`, `check_count`, `last_check_at`, `last_check_ok` (null before the first check), `last_check_passed`, `last_check_total`, `last_check_output`, `first_passed_at`, `passed_seconds`, `passed_commit`; from M3 `commit_state`, `commit_tries`, `commit_next_at`, `commit_checked_at`, `commit_at` (section 3.9, migration 00021) | One row per learner and item; no row means not started. Written by the events projection in the same transaction (section 3.8). `lab_state_at` and `last_check_at` are the CLI's `client_at` of the event that set the field, so an older event cannot overwrite a newer one; `first_started_at` is a `client_at` too, and `created_at` is the server's. Revisits never change `first_passed_at`. `passed_commit` stays null until M3. The record is kept for the life of the account. |
| `hint_opens` | `learner_id`, `item_id`, `n` (1 to 3), `opened_at` | Written hints the learner opened, one row each; primary key `(learner_id, item_id, n)`, `learner_id` cascades on delete, `dojo_api` may SELECT and INSERT only (no UPDATE or DELETE). Kept apart from `ticket_progress` so opening a hint never creates a row or marks a ticket started. The count and list are read from here. |
| `events` | `learner_id`, `client_event_id` (unique with `learner_id`; the wire field `id`), `type`, `payload` (jsonb), `at` (server clock), `client_at` | Append-only audit behind `ticket_progress`. `at` is the server's; `client_at` is what the CLI said and orders only the per-field rules of section 3.8. A `check.run` payload keeps no output (it lives in `last_check_output`). Deleted after 12 months by `prune_events()`, run by the nightly job like `prune_telemetry()`. Migration 00013 builds all three progress tables and `prune_events()` (fixed 12 months, `EXECUTE` revoked from everyone). `events` has `org_id` but no `created_at` or `updated_at` (`at` is the server time); `hint_opens` has `org_id` and `opened_at` only. `item_id` is the catalog item's text id; on `ticket_progress` and `hint_opens` it references `catalog_items (id)` with no cascade, so a catalog load cannot drop an item that has progress. `dojo_api` has `SELECT` and `INSERT` on `events` (no `UPDATE`) and `hint_opens`, and `SELECT`, `INSERT` and `UPDATE` on the projected columns of `ticket_progress`; `dojo_admin` only reads `ticket_progress`; nobody has `DELETE`. |
| `item_completions` | `learner_id`, `item_id`, `completed_at` | One row when a non-ticket item is done (writing or feedback submitted, quiz completed, story chosen); never removed. Today's `between` and Path's `between_items` read it (section 3.10, migration 00025). |
| `quiz_answers` | `learner_id`, `item_id`, `question_id`, `first_choice`, `first_correct`, `first_at`, `last_choice`, `last_correct`, `last_at` | Server-checked answers; the first answer never changes and keeps the stats, a retake moves only the `last_*` columns (section 3.10, migration 00026). |
| `story_choices` | `learner_id`, `item_id`, `choice_id`, `chosen_at` | One final choice per story moment (section 3.10, migration 00026). |
| `written_work` | `learner_id`, `item_id`, `draft`, `draft_saved_at`, `body`, `first_submitted_at`, `submitted_at`, `submit_count`, `review_state` (pending, done, capped, failed), `review` (jsonb), `review_tries`, `review_next_at`, `reviewed_at` | Writing tasks and feedback replies: the autosaved draft, the last submitted body and its review, claimed by the review worker with a lease (section 3.10, migration 00027). Feedback only. |
| `belt_marks`, `belt_awards` | mark `slug`, `belt` (one of the seven), `title`, `summary`, `position`; award `learner_id`, `mark_id`, `source_item_id`, `awarded_at` | Marks are loaded from `catalog.yaml`; an award is written on submit, once per learner and mark (section 3.10, migrations 00025 and 00029). Maturity, from writing, simulated feedback rounds and exam artifacts. The white belt has four marks; none unlocks or blocks a role. The fourth, a feedback round, is a simulated one: Carmen or a team lead sends feedback in a `feedback` item (drawn like a story moment, L4) and the learner replies, reviewed by rubric. No peer is involved. |
| `exam_defs`, `exam_items`, `exam_variants` | def: role, `version`, `duration_s` (10800), `pause_s` (900), `pass_items` (4), `parts` (the four parts); item `code` (fixes, reply, brief, update, handoff), `kind` (machine, rubric), `part`, `title`; variant: the four messages, the rubrics, the defend questions, the exam bundle | Content. The five items are data; the rubric is per variant (section 3.13, R49, migration 00037). |
| `exam_attempts` | `learner_id`, `role_id`, `def_version`, `state` (preflight, preparing, running, paused, submitted, grade_pending, published, appealed, voided, lost), `test_out`, `started_at`, `deadline`, `paused_at`, `pause_used`, `time_factor`, `machine_id`, `submitted_at`, `defend_closed_at` (set by the API when defend is answered or skipped, or by the sweeper at 30 minutes), `provisional_result`, `grade_status` (pending, published), `result` (passed, not_yet, null), `items_passed`, `published_at`, `retry_after`; `grade_status` defaults to `pending`, the publication columns to null. Section 3.13 drops `machine_id` (`machines.attempt_id` points the other way) and adds `variant_id`, `preflight`, `access`, `paused_s`, `submit_reason`, `defend_skipped`, the scoring lease, `voided_at` and `lost_at`, and the state `lost` (R68) (migration 00038) | Partial unique index: one open attempt per learner (`state IN (preflight, preparing, running, paused, submitted, grade_pending)`), so an appeal, a voided or a lost row never blocks a retry. `result` is set once at publication; the only later changes are an overturn through `exam_appeals` and voiding (an overturn of the learner's earlier attempt), both enforced by a trigger. Unique `(id, learner_id, role_id, result)`. |
| `exam_item_results` | `attempt_id`, `item_code`, `passed`, `rubric_result` (jsonb: booleans and evidence), `learner_summary`, `internal_output`, `override_passed` (null unless overridden), `overridden_by`, `override_note` | `internal_output` and `rubric_result` are for us; the learner sees `learner_summary`. An override wins over the scored value. |
| `exam_artifacts` | `attempt_id`, `item_code`, `body`, `saved_at` | The learner's replies, questions, update and handoff. |
| `exam_appeals` | `attempt_id` (unique: one per attempt), `reason`, `state` (open, upheld, overturned, void), `resolved_by`, `resolution_note`, `resolved_at` | A person decides. Exact columns, the insert trigger and the window in section 3.14 (R85, migration 00047). |
| `exam_defense` | `attempt_id`, `question`, `answer`, `review` | Three rows; feedback only, never scored. `review` waits for whatever reviews defend (section 3.13). |
| `role_passes` | `learner_id`, `role_id`, `attempt_id`, `exam_result` | Foreign key `(attempt_id, learner_id, role_id, exam_result)` to `exam_attempts`, with `exam_result = 'passed'` and every column not null, so a pass needs a published passed attempt by the same learner for the same role. Foundations passes have no attempt and live in `ticket_progress` rules. |
| `machines` | `learner_id` (null while warm), `kind` (lab, exam), `item_id` or `attempt_id` (M6a, section 3.13, migration 00038), `state` (creating, warm, queued, preparing, ready, running, paused, stopping, checking, destroyed, failed), `step`, `queued_at`, `instance_id`, `private_ip`, `ready_at`, `expires_at`, `ended_at`, `end_reason`, `last_activity_at` and `quota_ends_at` (M5b) | The runner reports; the API writes. A start over a ceiling is a `queued` row; the position shown on H1 and by `dojo start` is its rank by `queued_at` among queued lab rows. Exact columns, the worker and the grants in section 3.11 (migration 00032); the M5b columns in section 3.12 (migration 00034). |
| `hosted_sessions` | `learner_id`, `machine_id`, `started_at`, `ended_at`, `seconds`, `counted_as` (allowance, pack, exam), `pack_id` | Source of the monthly quota (calendar month of `started_at`, UTC). Created in M5b, when the first connection opens a session (section 3.11, R17; contract in section 3.12, migration 00035). |
| `subscriptions`, `hour_packs`, `billing_customers`, `stripe_events` | customer id; subscription `price_kind` (founding, standard), `interval`, `status`, `current_period_end`, `cancel_at`; pack `seconds_total`, `seconds_left`, `expires_at`, `payment_ref`; event `id` unique | Written only by the webhook handler. |
| `ai_hints` | `learner_id`, `item_id`, `seq`, `check_event_id`, `tokens_in`, `tokens_out`, `model`, `body`, `rejected_reason` | Counts per ticket and per day; drives the spend cap. |
| `ai_reviews` | `learner_id` (set null on delete), `item_id`, `submit_count`, `model`, `tokens_in`, `tokens_out`, `outcome` (ok, invalid, error) | One row per review call: the hidden daily cap of 20 counts it and the monthly spend estimate sums it with `ai_hints`, excluding exam rows (`item_id` `exam:%`, section 3.14, R80). No learner text. Pruned after 12 months by `prune_ai_reviews()` (section 3.10, migration 00027). |
| `inbox_items` | `learner_id`, `kind` (mark, belt, review_ready, story, quiz, check), `ref`, `title`, `body`, `url`, `read_at`, `push_state`, `push_tries`, `push_next_at`, `pushed_at` | Unique `(learner_id, kind, ref)`, so every kind is bounded; the push worker claims pending rows with a lease (section 3.10, migration 00028). |
| `push_subscriptions`, `notification_prefs` | endpoint, `p256dh`, `auth`, `device_label`, `last_success_at`; per-kind `push` and `email` toggles | At most 10 subscriptions per learner, endpoints on an allowlist of push services. Story push max one a day, quiet 22:00 to 08:00 in the learner's zone, fixed (section 3.10, migration 00030). |
| `email_log`, `email_suppressions` | kind and `sent_at`; address and reason | `email_log` since 00017; suppressions arrive with the bounce work. |
| `telemetry_events` | `org_id`, `learner_id` (nullable, cascades on delete), `command`, `result`, `duration_ms`, `cli_version`, `os`, `at` (server clock) | CLI usage stats. Accepted without a token (`learner_id` null, rate limited) so the CLI can report before `dojo login`, but the CLI sends nothing until it has shown its usage-stats notice once (on first run) with `dojo telemetry off`. The API drops events sent with a token whose learner has `usage_stats` off. `dojo telemetry off` is the local switch; when logged in it also sets `learners.usage_stats` (`PATCH /v1/me` accepts `usage_stats`, a boolean, alongside `username` and `language`), which the CLI reads at login. Deleted after 12 months by `prune_telemetry()` (migration 00007: a fixed 12 months, one `DELETE`, returns the count, `EXECUTE` revoked from everyone), run by the nightly job (`db/jobs/nightly.sql`) with the migration role, so `dojo_api` has no `DELETE`, no `SELECT` and no `UPDATE`: it only inserts, and `dojo_admin` has no grant. Indexed by `at` for the prune. |
| `ticket_reports` | `learner_id`, `item_id`, `kind` (`broken_ticket`, `setup_help`), `cli_version`, `last_check_output`, `message`, `doctor_summary`, `emailed_at` | Forwarded by email to us by the sender, which reads the unsent rows (section 3.9, M3; migration 00022). |
| `pending_commits` | `learner_id`, `item_id`, `commit`, `client_at` (unique on the first two) | A `ticket.commit` sha that arrived before its pass; applied and deleted when the pass projects, first sha wins, removed after 30 days by `prune_pending_commits()` in the nightly job (section 3.9, migration 00021). |
| `path_waitlist` | `learner_id`, `path_id` (unique together) | The "Tell me when" list for planned paths (section 3.9, migration 00018). |
| `doctor_results` | `learner_id`, `check_id`, `status`, `text`, `fix`, `source` (`cli`, `learner`), `checked_at` | Latest result per `dojo doctor` check, written by the events projection and by the two self-confirmed steps (section 3.9, migration 00019). |
| `record_items` | `learner_id`, `ref` (ticket or practice item), `shown` | What the learner chose to show on a shared record (section 3.13, R63, migration 00041). |
| `system_flags` | `key`, `value` | `maintenance`, `ai_enabled`, `ai_reviews_enabled`, `pass_review_required`, `min_cli_version`, `max_concurrent_machines`, `max_free_lab_machines`, `supporter_soft_cap_h` (60), `supporter_hard_cap_h` (100), `ai_cap_month`, from M5a `hosted_labs_open` and `warm_pool_size` (section 3.11), and from M5b `free_hosted_h` (10; section 3.12). No org. Created in M4 (migration 00027) with `ai_reviews_enabled` seeded true; each later key is seeded by the migration of the milestone that first reads it (`pass_review_required` seeded on); changed only from A3 (M5b on) or `trip_ai_cap()`. |
| `catalog_secrets` | `item_id`, `hint_guard` (patterns), `catalog_version` | API only: no endpoint returns it, never in a bundle, never readable by a learner or a CLI. Loaded at deploy from the private catalog repo (section 1.6). Created in M7 with the output guard that is its only reader; M2 does not create it. |
| `teardown_jobs` | `kind`, `resource_id` (a machine's disk, by its `runner_id`; snapshots in M0b), `attempt_id` (set null on delete), `detached_at`, `tries`, `next_at`, `done_at` | No learner id. One row per submitted exam machine, inserted at submit; its disk is deleted one hour after the appeal window ends (R82's grace; A2's "Evidence kept until" shows that time), or at once on a void, a loss or account deletion, and the row is marked `done_at`; done rows are pruned 30 days later (section 3.14, R82, migration 00045). |
| `operators` | `github_id` (unique), `github_login`, `added_by`, `added_at`, `revoked_at` | Operator service only; `dojo_api` has no grant. No `org_id` (platform level, like `system_flags`); migration 00008. `dojo_admin` inserts `github_id`, `github_login`, `added_by` and updates only `revoked_at`, which is one-way (a trigger refuses any change once it is set); no service role deletes. The audit FK keeps an operator row, and so its `github_login`, until that operator's audit rows are pruned after 2 years (flag for the legal review). The first row is written by `dojo-admin bootstrap` with the migration role. |
| `admin_sessions` | `operator_id`, `token_hash`, `created_at`, `expires_at` (created plus 1 hour, no sliding), `revoked_at` | Operator service only. Migration 00008: a CHECK pins `expires_at` to `created_at` plus 1 hour; `dojo_admin` inserts `operator_id` and `token_hash` and updates only `revoked_at`, one-way like `operators.revoked_at`. |
| `admin_audit` | `operator_id`, `operator_login` (copied), `action`, `target_type`, `target_id`, `reason`, `before`, `after` (jsonb, changed fields only), `at` | Append-only: `dojo_admin` may insert and select; no role a service uses may update or delete. Written in the same transaction as the change. `before` and `after` never hold an email, a username or a login: for those fields the row says only that they changed. The reason box asks for no personal data. Kept 2 years, then removed by `prune_admin_audit()` (migration 00009, fixed 2 years, proposed, confirm with the legal review). Migration 00008: no `org_id`, `target_id` is text, `reason` is optional. |
| `email_outbox` | `learner_id` (null on delete), `to_address` (copied when queued), `kind` (E1 to E8), `ref`, `sent_at` | The operator service never sends mail: it inserts here and the API's sender delivers. Unique `(kind, ref)` so each mail goes once; `ref` per kind: E1 the learner, E2 and E3 the attempt, a corrected E2 the appeal, E4 the learner, month and threshold, E5 and E6 the Stripe event, E7 the learner and ISO week, E8 the learner id. The sender skips kinds whose template is not built yet. On send it calls `mark_email_sent(id)` (section 3.7), which writes `email_log` (except E8), sets `sent_at` and clears `to_address`, and deletes an E8 row, so no address of a deleted learner stays. The address is copied so E8 can go after the learner row is gone. Migration 00010: no `org_id` (a platform queue like `system_flags`, and the learner link is nulled on delete); `kind` is a CHECK on `E1` to `E8`; `to_address` is nullable because the sender clears it; `dojo_api` and `dojo_admin` have `SELECT` and `INSERT` on `learner_id`, `to_address`, `kind`, `ref` only, no `UPDATE` and no `DELETE`. Migration 00017 adds `mark_email_sent(id)` (owner, `EXECUTE` to `dojo_api` only; it locks the unsent row, writes `email_log` when the learner exists, sets `sent_at` and clears `to_address`, or deletes an E8 row; false for an unknown or already sent id) and `email_log` (`learner_id` cascading, `kind` E1 to E7, `sent_at`, the common columns; no service grant). The sender (`internal/server/outbox.go`) scans every 5 s the unsent rows of kinds with a template (E1 to E4 so far) that have an address and a learner (E8 needs none), and sends each inside a transaction holding `pg_try_advisory_xact_lock(5, hashtext(id::text))` (class 5, the email outbox row claim), because `dojo_api` has no `UPDATE` and so no `SELECT ... FOR UPDATE`; a row that fails to send is left out of the scan (so it cannot fill the batch of 20) for 5 minutes, or an hour after an SMTP 5xx, and a crash between send and mark sends again (at least once). A mail already in flight when its learner is deleted still goes out: the row is gone before the mark, which is logged and not retried. E1 is sent from `carmen@` the domain in `DOJO_EMAIL_DOMAIN`, names the first available path, and is queued with the new learner in one statement; a learner with no address queues nothing. |
| `comp_grants` | `learner_id`, `kind` (hours, supporter), `seconds` or `until`, `operator_id`, `reason`, `revoked_at`, `revoked_by` | Written only by `dojo_admin`; `dojo_api` reads it for the quota and plan entitlements. Kept apart from Stripe's tables so comps are told apart. |
| `exam_tombstones` | `github_id`, `role_id`, `retry_after` | Kept after a delete so deleting does not skip the retry wait; deleted at `retry_after`. No name, email or results. |

### 3.4 Who reads and writes what

| Actor | Reads | Writes |
|---|---|---|
| Learner (session) | Own rows only, plus the public catalog | Account settings, quiz answers, writing drafts and submits, story choices, inbox read marks, push subscriptions (session only), notification prefs, exam artifacts, one appeal per attempt, report, waitlist, record sharing (M4 routes in section 3.10; exam answers and record sharing in section 3.13) |
| CLI (token) | Own progress, ticket bundles, quota | Events (`doctor.run` carries the M4 `mcp` check), check results, telemetry, hint requests, exam commands |
| Review and push workers (API tasks) | Pending `written_work` and `inbox_items` rows, by lease | Reviews, `ai_reviews`, `review_ready` items, push results (section 3.10) |
| Stripe webhook | none | Billing tables |
| SES bounce (SNS) | none | `email_suppressions` |
| Runner (mTLS, API only) | its own machines (EC2, or containers locally) | none: the API writes `machines` from its replies (section 3.11) |
| Public | Pages, and a track record only through its unguessable share token while `record_shared` is true | none |
| Operator (operator service, `dojo_admin` role) | Everything a screen in section 3.7 needs | Pass confirmations and overrides, appeal decisions, comp grants, attempt void, suspend, delete, `system_flags`, the operator list; always with an `admin_audit` row |

No learner can read another's rows. Exam checks, rubrics and `internal_output` are never sent to a
learner or a CLI.

### 3.5 Deleting an account (S1)

In one transaction: through `delete_learner(learner_id)` (section 3.7), write the tombstone (a
retry wait of 7 days if an exam is open, as a `not_yet` would, or the wait already running);
queue E8 in `email_outbox` with the address copied; delete every other learner row and revoke every token; a live machine is destroyed by the reconciler,
and every kept exam disk becomes due in `teardown_jobs`, which the API retries until each is deleted. Stripe
keeps invoices as the law requires; backups keep data for 30 days; E8 is sent once.
Built in M1 (migration 00011): `delete_learner(uuid)` is `SECURITY DEFINER` with a pinned `search_path` and `EXECUTE` for `dojo_api` and `dojo_admin` only. It returns `true` when it deleted a learner and `false` for an unknown id (so a repeat call is a no-op that queues no second E8), queues E8 only when the learner has an address, deletes the learner's unsent outbox rows so no address stays, and relies on the cascading foreign keys for sessions, CLI tokens and telemetry. The tombstone step arrived with M6a (migration 00040, section 3.13, R66), and M6b needs no new step: deleting the attempts nulls `teardown_jobs.attempt_id`, which makes any kept disk due at once (section 3.14, R82). A restore on
request within 30 days is a manual backup restore, not a soft delete.

### 3.6 API groups

`/v1/auth/*`, `/v1/me` and prefs, `/v1/path`, `/v1/today`, `/v1/activity` and `/v1/catalog`, `/v1/events`, `/v1/stream` (SSE), `/v1/onboarding/*` (M3, section 3.9),
`/v1/tickets/:id/*` (bundle, progress, written hints; M2 routes in section 3.8), `/v1/hints/ai`,
`/v1/items/:id/*` (writing, quiz, story and feedback; it replaces the planned `/v1/quiz` and `/v1/writing`),
`/v1/practice`, `/v1/belt`, `/v1/checks`, `/v1/inbox/*`, `/v1/push/*`, `/v1/me/notifications` (M4, section 3.10),
`/v1/labs` (hosted start, current lab and stop from M5a, section 3.11; the terminal WebSocket in M5b, section 3.12), `/v1/exams/*`, `/v1/record` and `/v1/records/{token}` (M6a, section 3.13), `/v1/billing/*`,
`/v1/reports`, `/v1/telemetry`, `/v1/webhooks/{stripe,ses}`, `/v1/health`.

`POST /v1/telemetry` takes a JSON body of at most 8 KB: `cli_version` and `os` once, and `events`, 1 to 20 of
`{command, result, duration_ms}` (`command` and `result` are 1 to 32 of `a-z0-9_-` starting with a letter, `duration_ms`
an integer from 0 to 86400000); unknown fields are refused. It answers `204` with no body, `400 bad_request` for any
invalid body or content type, `401 unauthenticated` for a bad bearer token, `403 csrf_rejected` for a cookie call
without the CSRF header, `429 rate_limited` with `Retry-After`, `500 server_error`. With no credential the events are
stored with a null learner; a cookie or bearer principal links them; a learner with `usage_stats` off, or suspended,
gets `204` and nothing is stored. The server stamps `at` and stores no IP address.

There are no operator routes under `/v1`. The edge answers a real 404 (not the SPA fallback) for
`/admin*` and `/review`: a Caddy rule locally, a CloudFront Function on viewer request in AWS. The
edge integration test checks it against Caddy.

### 3.7 Operator service

Decided 2026-11-21, ADR 0002. Operator work is the highest-value target in the product: a role
pass, a plan, the pass gate. It gets its own binary, database role and network path.

- **Binary.** `cmd/dojo-admin`, same repo, reusing `internal/server/service` for the domain logic
  (so a GDPR delete runs the same code as S1). Handlers and server-rendered HTML templates live in
  `internal/admin`, which `cmd/dojo-api` never imports; a build test fails if it does. No admin
  screen is in the public SPA bundle.
- **Network.** `pre` and `pro`: an ECS service in a private subnet, no load balancer, not a
  CloudFront origin, desired count 0, `enableExecuteCommand` on. The operator raises the count to
  1 and opens a port-forward through ECS Exec (`AWS-StartPortForwardingSessionToRemoteHost`
  against the task) to `http://127.0.0.1:8090`. The operator's IAM role needs MFA, may call
  `ecs:UpdateService` on that one service (to raise the count), `ecs:ListTasks` and
  `ecs:DescribeTasks` to find the task, and `ssm:StartSession` with that port-forwarding document
  only; it is denied `ecs:ExecuteCommand`,
  so nobody gets a shell in the task (a shell would expose the database credentials). The task
  role carries the `ssmmessages` permissions ECS Exec needs; the private subnet reaches SSM
  through VPC endpoints. Outbound, the task's security group allows Postgres and HTTPS to GitHub
  for sign-in (the same NAT path as the API); it has no route to the runner and sends no email. A
  scheduled job sets the count back to 0 every night. Locally: a compose service published on
  `127.0.0.1:8090`, not behind Caddy.
- **Sign-in.** A GitHub OAuth App of its own (callback on `http://127.0.0.1:8090`; OAuth Apps
  accept a loopback callback), so the public app's credentials can never mint an admin session.
  The OAuth `state` and PKCE verifier travel in a short-lived pre-session cookie signed with an in-memory HMAC key (HttpOnly, Lax, 5 minutes); a start keeps no server state, so unauthenticated starts cannot fill a table and block operator sign-in. A callback burns its cookie in a capped in-memory set; a restart only costs the operator a second click. The GitHub id
  must be in `operators` (not revoked) and the account must have 2FA. The admin app asks for
  `read:user`, which makes `GET /user` return the private profile with the boolean
  `two_factor_authentication` (GitHub REST docs, checked 2026-11-21). Sign-in goes on only when the
  token's scopes include `read:user` or `user` and that field is exactly `true`; missing, `null` or
  `false` refuses. GitHub's 2FA mandate covers only selected accounts, so the check is not moot;
  GraphQL has no equivalent field. One live probe against a real OAuth App confirms the field
  before the operator service first runs in `pre` (M0b). The GitHub token is revoked after
  sign-in, as in the public flow.
- **Sessions.** `admin_sessions`: random 256-bit id stored hashed, one hour from sign-in with no
  sliding. The cookie is named `dojo_admin_session`, has no `Domain` attribute, is `HttpOnly` and
  `SameSite=Lax`. It cannot be `Secure`: the service is reached over plain HTTP inside the tunnel.
  The service answers only requests whose `Host` is `127.0.0.1:8090`, which stops DNS rebinding
  through the loopback port-forward. Cookies ignore ports, so the name differs from the public session cookie and locally the admin
  is used on `127.0.0.1` while the public app is on `localhost`. The operator check runs on every
  request, not only at sign-in, so a revoked operator is out at the next click. The
  screens are plain HTML forms, so every state-changing form carries a per-session CSRF token
  checked on submit, on top of `SameSite=Lax`. The token is HMAC-SHA256 keyed by the raw session token
  (which only the cookie holds) over a fixed label: nothing is stored, it dies with the session, and it is
  sent as the `csrf_token` form field or the `X-CSRF-Token` header. A request whose `Sec-Fetch-Site` is
  not same-origin or whose `Origin` is not the service's own is refused first; both answer `403` with an
  empty body, and the session is left alone. The three reads that write an audit row from a `GET` (learner search, learner view, review attempt) refuse a request whose `Sec-Fetch-Site` is `cross-site` or `same-site` with the same `403`, so another page cannot plant an audit row with a reason of its choice by navigating the operator's browser; a typed or bookmarked address (`none`) and in-app links (`same-origin`) work, and so does a request with no `Sec-Fetch-Site` at all (an old or non-browser client), which the `SameSite=Lax` cookie already limits to top-level navigation. `admin.WithAudit` runs an action and its audit row in one
  transaction (rolled back on an error or a panic; the action must write only through the given
  transaction) and refuses, before writing, an entry that breaks the audit shape: before and after are
  flat maps of nil, bool, number or string values (no map, slice or struct) whose keys are 1 to 64
  ASCII letters, digits, `_`, `.` or `-` (so no lookalike or invisible character hides a word); only changed fields appear
  (a key with the same value on both sides is refused); a key whose name, lower-cased with `_ - .` and
  spaces removed, contains email, mail, username, login, handle, address or phone, or is or ends in
  name, may hold only `changed` or nil (so `last_login_at` and `hostname` are refused too, on purpose);
  and no string value under any other key may look like an email address.
- **Database roles.** The migration role owns every table. Grants are column-level for both
  `INSERT` and `UPDATE`, so a column that is not granted keeps its default on insert. Migrations
  create `dojo_api` and `dojo_admin` as `NOLOGIN` roles and never hold a password; a one-off
  `db-roles` job run after the migrations turns on login and sets each password from the
  environment, passed as a psql variable so it never shows in process arguments, and with
  statement logging off for that session (locally the fixed values in `.env.example`; in AWS,
  from Secrets Manager or RDS IAM authentication, settled in M0b).
  - `dojo_api` has no grant on `operators`, `admin_sessions` or `admin_audit`; select only on
    `comp_grants` and `system_flags`; on `email_outbox` it may insert (its own E1 to E8) and select;
    the sender marks a row sent only through `mark_email_sent`. It may not insert or update the
    publication columns of `exam_attempts` (`result`, `grade_status`, `items_passed`,
    `published_at`, `retry_after`), so a new attempt always starts unpublished; may not insert
    into `role_passes`; may not move an attempt into `published` or `voided` (the trigger below); may not set the override columns of `exam_item_results`
    (`overridden_by`, `override_note`); may insert an appeal with `attempt_id` and `reason` only
    (its `state` defaults to `open`, and its insert trigger copies `org_id` from the attempt, section 3.14) and may not update its decision columns (`state`,
    `resolved_by`, `resolution_note`, `resolved_at`); may not set `learners.suspended_at`.
  - Every move of an attempt into `published` or `voided`, every write of its publication
    columns (`retry_after` included) and every write or delete of `role_passes` goes through a
    `SECURITY DEFINER` function with a pinned `search_path`, owned by the migration role. A
    trigger on `exam_attempts` refuses those writes unless `current_user` is the migration role
    (that is, inside one of these functions), and refuses any other move out of `published`,
    `voided` or `lost` (section 3.13, R68), with one exception: `published` to `appealed`, made by a `SECURITY DEFINER` insert
    trigger on `exam_appeals`, so `dojo_api` needs no grant on `state` for it. Inside a definer
    function `current_user` is always the owner, so no function tells its callers apart: each
    caller gets its own function and its own `EXECUTE` grant. The functions:
    - `publish_attempt(attempt_id)`: recomputes each item as `coalesce(override_passed, passed)`
      from `exam_item_results`, then sets `items_passed`, `result`, `grade_status`, `state`
      (`published`), `published_at` and `retry_after`, writes the role pass on a pass and queues E2
      or E3. Scoring writes only `provisional_result` (jsonb: each item and the count) and the item
      rows. Granted to `dojo_api`; it refuses unless the attempt is `submitted`, `defend_closed_at` is set
      and all five item rows are present, publishes a Not yet, and refuses a pass while
      `pass_review_required` is on (the API then moves the attempt to `grade_pending`).
    - `admin_publish_attempt(attempt_id, operator_id, expected)` (M6b, with A1, section 3.14 R84), `dojo_admin` only: the same recompute and writes for an
      attempt in `grade_pending` (a pass waiting for review), regardless of the flag; it accepts no
      other state.
    - `resolve_appeal(appeal_id, decision, note, operator_id, expected)`, `dojo_admin` only: upheld puts the attempt back
      to `published`; overturned recomputes as above, writes the role pass, clears `retry_after`,
      voids every later attempt of the same role as `void_attempt` does and queues the
      corrected E2 (section 3.14, R85, R86).
    - `override_item(attempt_id, item_code, passed, note, operator_id, expected)`, `dojo_admin` only (M6b, section 3.14, R84):
      sets or clears an item's override while the attempt is `grade_pending` or `appealed`.
    - `void_attempt(attempt_id, reason, expected_state)`, `dojo_admin` only (migration 00043): drops the result and the
      `retry_after`, deletes the attempt's role pass if it has one, and ends the attempt's machine
      through `stopping` (section 3.13, R46; `teardown_jobs` arrive with evidence volumes in M6b).
    - `delete_learner(learner_id)`: the S1 transaction (section 3.5), called by `dojo_api` for the
      signed-in learner and by `dojo_admin` from A2.
    - `mark_email_sent(id)`, `dojo_api` only: as described for `email_outbox` (section 3.3).
    - `trip_ai_cap()`, `dojo_api` only: writes the current month to `ai_cap_month` (section 1.4)
      and nothing else.
    - `prune_admin_audit()`: deletes audit rows past the retention period. Granted to no service
      role; run by a nightly scheduled task with the migration role (the same scheduler that
      scales the operator service to 0), and by a compose job locally. `prune_telemetry()`
      (section 3.3, built) runs in the same job: locally the `prune` compose service (`make prune`)
      runs `db/jobs/nightly.sql` on demand; the AWS schedule (EventBridge and an ECS scheduled task
      running the same SQL with the migration role) is M0b. `prune_admin_audit()` and `prune_events()` (section 3.3, M2: a fixed 12 months, granted to no service role) are added to that file.
  - `dojo_admin` may, beyond selecting what the screens show: execute `admin_publish_attempt`, `resolve_appeal`, `override_item`, `void_attempt` and
    `delete_learner`; set the override columns of `exam_item_results` (`override_passed`,
    `overridden_by`, `override_note`) through `override_item` only, with no column grant (section 3.14, R84); insert `comp_grants` and set their `revoked_at` and
    `revoked_by`; update `learners.suspended_at`; insert `email_outbox`;
    update `system_flags`; insert and update `operators` and `admin_sessions`; insert and select
    `admin_audit`. Nothing else.
  - What this does not stop: a compromised `dojo_api` can still write billing tables (Stripe
    webhooks land there), so it could forge an hour pack or a subscription, and it can mark
    practice tickets passed (practice is self-reported anyway, section 3.2). It can also call
    `delete_learner` for any learner, as the S1 path needs it: that is a loss of availability,
    restored from backup, not an escalation. Likewise `mark_email_sent` on any outbox row could
    suppress a mail, and through `exam_item_results` and `publish_attempt` it could turn a
    submitted attempt into a published Not yet (or set `defend_closed_at` early so it does not wait
    for defend): the attempt is spent, a 7-day retry wait starts and E3 goes out. That is griefing, undone by an appeal or a void, not an escalation. It cannot create an
    operator, publish a pass or override a grade while review is on, decide an appeal, write a role pass,
    comp anyone or change a flag beyond tripping the AI cap.
  - An integration test connects to Postgres as `dojo_api` and asserts each refused write is
    refused, including inserting a published attempt and a decided appeal. Every new table's
    migration states the grants for both roles.
- **Audit.** Every action writes an `admin_audit` row in the same transaction as the change.
  Destructive actions (void, delete, suspend, unsuspend, revoke an operator, any flag) show what will change
  and need a written reason before the confirm button works.
- **Screens in v1:**
  - A1 review queue (section 2.7): passes to confirm and appeals. Confirm a pass, override an
    item with a note, resolve an appeal.
  - A2 learner lookup by username, GitHub login or email: plan, comps, hosted hours, progress,
    exam attempts, last doctor report. Actions: give hours or Supporter and take them back
    (`comp_grants`), void an attempt (it drops the result and the retry date, so the learner can
    start again at once, for example after a machine failure), suspend (the API refuses that
    learner's sessions and CLI tokens), unsuspend (clears `suspended_at`, with a written reason,
    audited like suspend), delete (the S1 path, section 3.5). Reading is audited too: a search
    writes a `learner.search` row (the field searched by, never the query, which may be an email)
    and opening a learner writes a `learner.view` row naming the learner, in the same request, with
    the reason optional. No rename: the learner
    renames in S1, and an abusive name is a suspend. No separate retry-date edit: voiding covers
    the case it was for.
  - A3 system switches: every `system_flags` key, its current value and the last change from the
    audit. Before A3 lands (M5b) the flags keep their migration seed values; there are no learners
    before launch.
- **Not built:** refunds (the Stripe dashboard does them), analytics (PostHog), content edits
  (they stay in git, in `kibanyadev/dojo-katas`), email (Mailpit locally, the SES console in
  AWS). Restoring an account from backup is a written runbook, not a screen.
- **First operator.** `dojo-admin bootstrap <github-login>` runs once as a one-off task with the
  migration role and writes the first `operators` row and its audit row. Later operators are added
  from the service itself. The command reads the migration role's DSN from `BOOTSTRAP_DATABASE_URL`
  (never the service's `DATABASE_URL`, and it refuses to run without it), checks the login's shape
  before any network call, and resolves it to a GitHub id with the public `GET /users/{login}`, so
  it holds no OAuth credentials. In one transaction it refuses if an active operator exists (exit
  non-zero, nothing written), inserts the operator (`added_by` NULL) and writes the audit row
  (`operator.bootstrap`, target the new operator, `after` markers `"changed"` for `github_id` and
  `github_login`, never the values). When only revoked operators remain (the sole operator was
  revoked), bootstrapping a different account is the intended recovery path; bootstrapping a
  revoked account itself is refused, because revocation is one-way. It prints the operator id and a success line only. Locally,
  `make admin-bootstrap LOGIN=ada` runs it as the one-off `admin-bootstrap` compose service
  (profile `jobs`) against the dev stack.

### 3.8 Ticket, bundle, event and stream contracts (M2)

Decided 2026-11-23 (issue 109). Each contract is small on purpose: later milestones add fields and
event types and do not rewrite these. Everything here is checked by integration tests on the local
stack (section 1.7): RustFS (S3 API) for bundles, Caddy in front for the stream.

**`ticket.yaml`.** One file per ticket in the catalog repo, at `<role-slug>/<ticket-slug>/`. It
replaces the old `kata.yaml` (`belt` and `summary` go; `role`, `order`, `est_minutes`, `tags` come
in). The decoder stays strict: an unknown key is an error, so a typo like `hint:` cannot drop the
hints.

| Field | Rule |
|---|---|
| `id` | `<role-slug>/<ticket-slug>`, each part `[a-z0-9]+(-[a-z0-9]+)*`, 3 to 64 characters in all. Equals the directory path. |
| `title` | 1 to 80 characters, one line. |
| `role` | A role slug listed in `catalog.yaml`. Equals the first part of `id`. |
| `order` | Integer 1 to 999, unique within the role. Becomes `catalog_items.position`. |
| `est_minutes` | Integer 1 to 240. |
| `tags` | 0 to 8 distinct values of `[a-z0-9-]{1,24}`. |
| `brief` | Markdown, 1 to 8,192 bytes. Raw HTML is not rendered. |
| `hints` | 1 to 3 strings, each 1 to 1,000 characters, least specific first. |

There is no field for the wrong-fix test. It lives in the private repo next to the ticket (a
`wrong-fix/` directory the catalog's CI runs against `check.sh`, which must fail) and the bundle
build never copies it. The deploy job and the CLI validate with the same Go code. At deploy, `title`,
`order`, `est_minutes`, `tags`, `brief` and `hints` are copied into `catalog_items` (`position`,
`est_minutes`, `tags`, `brief`, `hints`), so the API never parses YAML per request and the CLI
reads its copy from the bundle.

**Catalog source.** The catalog repo has a top-level `catalog.yaml` with three lists, decoded as
strictly as `ticket.yaml`: `paths` (`slug`, `title`, `position`, `status` of `available` or
`planned`), `roles` (`slug`, `title`, `summary`, `kind` of `foundations` or `role`, `has_exam`, optional
`advanced`, default false; `summary` is required, one line of at most 120 characters, shown under the
role title on the Path page, and a load that lacks it or exceeds it fails naming the role) and `path_roles` (`path`, `role`, `position`; a role that several paths
share, like Foundations, appears once in `roles` and once per path here, and this list alone says
which roles a path has and in what order). The load fills `paths`, `roles`, `path_roles` and
`catalog_state` from it, validates every `ticket.yaml` `role` against it, and sets `kind` to
`ticket` on every item it reads from a `ticket.yaml`. It runs as a one-off task with the migration
role and its own S3 credentials, which can only put objects under `bundles/` and `exams/` (3.13; the API's credentials
can only read them). It is one transaction: it upserts everything, then refuses and rolls back
if any `catalog_items` row that has `ticket_progress` or `hint_opens` rows would disappear, found
by a `NOT EXISTS` check inside that transaction (so a concurrent first start cannot slip past it). Loads are serialized by `pg_advisory_xact_lock(3, 0)`, taken first in the transaction (class 3 is the catalog load).

**Bundle.** A `tar.gz` with `ticket.yaml`, `setup.sh`, `check.sh` and an optional `files/` tree at
the archive root (no leading directory). Solutions, wrong-fix tests and anything else in the
ticket's directory are left out.

- **Reproducible:** entries sorted bytewise by path, only regular files and directories (a
  symlink, hard link or device fails the build), mtime 0, uid and gid 0, empty user and group
  names, mode 0755 for directories and `.sh` files and 0644 for the rest, gzip header with no
  name and mtime 0, one fixed compression level, built by the pinned Go tool in the deploy job
  using only the standard library. The same ticket built twice gives the same bytes. A change of
  the build tool may change every hash; it is recorded, never assumed.
- **Caps:** at most 1 MiB compressed, 4 MiB unpacked, 64 entries. The build fails over a cap; the
  CLI checks them again before it unpacks and refuses a path that is absolute, holds `..` or a
  backslash, or any link.
- **Content rules:** `ticket.yaml`, `setup.sh` and `check.sh` enter with LF line endings (CRLF is
  turned into LF). Everything under `files/` is byte-exact, so authors commit it with LF (the
  catalog repo carries a `.gitattributes` with `* text=auto eol=lf`). Names are printable ASCII, at
  most 100 bytes, and no two entries may be equal once lower-cased, so a bundle extracts the same on
  a case-insensitive disk; the build and the CLI both refuse a collision. The build also refuses any
  path under `files/` with a segment that starts with `wrong` or `solution`, so neither can ship by
  being left in the wrong place. The decoder refuses YAML merge keys and non-integer numbers. A
  failed extraction removes what it wrote, so a retry starts clean.
- **Key and hash:** the object key is `bundles/<role-slug>/<ticket-slug>/<sha256>.tar.gz`, the
  sha256 of the archive in lower-case hex. Keys are immutable (content addressed), so a ticket
  that did not change keeps its object across loads and a rollback is a new `catalog_items` row
  pointing at an old key. `catalog_items` records `bundle_key`, `bundle_sha256` and `bundle_bytes`.
- **`catalog_version`:** the first 12 characters of the catalog repo commit the load was built
  from, written on every row the load touched and in `catalog_state` (the load itself is described
  above). It reaches a client in the bundle answer, in `GET /v1/catalog` (from `catalog_state`, the
  last successful load) and in the `ticket.started` payload. `ticket_progress` has no column for
  it, on purpose: a row never claims a version the learner may no longer have.
- **Fetch:** `GET /v1/tickets/{id}/bundle`, bearer or cookie, any active learner, any ticket (no
  gating in v1). It answers `200` with `Cache-Control: no-store` and
  `{"item_id", "catalog_version", "sha256", "bytes", "url", "expires_at"}`, where `url` is a
  presigned `GET` valid 10 minutes. The CLI downloads it, checks size and sha256, and keeps the
  file as `DOJO_HOME/bundles/<sha256>.tar.gz` for offline starts, with a sidecar
  `DOJO_HOME/bundles/<sha256>.json` holding `item_id`, `sha256`, `bytes` and the `catalog_version`
  of the answer; `ticket.started` reads its `catalog_version` from the sidecar. An online
  `dojo start` always asks this route (it is cheap) and downloads again when the `sha256` is not
  the cached one, so a corrected ticket reaches learners; it rewrites the sidecar from every answer
  (a new `catalog_version` with the same `sha256` included) and deletes the older bundle and sidecar
  of that item after a new download, so one item has one cached bundle. An offline start uses the
  cached bundle and its sidecar as they are; a bundle without a readable sidecar counts as not
  cached. Errors: `401 unauthenticated`,
  `403 account_suspended`, `404 not_found` (unknown id, or a kind that has no bundle),
  `429 rate_limited` (30 a minute per learner), `500 server_error`. An offline `dojo start`, or one
  logged out, does not call it (section 2.5).

**`POST /v1/events`.** Bearer only: a cookie or no credential is `401 unauthenticated`, a suspended
learner `403 account_suspended`. Body `Content-Type: application/json`, at most 1 MB:

```json
{"events": [
  {"id": "0194f0f2-6c1e-7d3a-9b7e-2f4a1c8e5d10", "type": "ticket.started",
   "at": "2026-11-23T10:15:02Z", "item_id": "support-l1/perms-03", "lab": "local",
   "catalog_version": "a1b2c3d4e5f6"},
  {"id": "0194f0f2-9a40-7b11-8c02-51d3e7a9f6b2", "type": "check.run",
   "at": "2026-11-23T10:31:40Z", "item_id": "support-l1/perms-03", "result": "fail",
   "passed": 3, "total": 5, "duration_ms": 2210, "output": "..."}
]}
```

- **Batch:** 1 to 50 events, each at most 64 KB of JSON as sent on the wire, `output` included;
  the 1 MB body limit is the outer bound. Unknown fields are refused. The
  validation covers the whole batch before anything is written, and the write is one transaction,
  so a batch is stored whole or not at all.
- **Common fields:** `id` is a UUID in the canonical 8-4-4-4-12 form, generated by the CLI when it
  records the event (the queue keeps it, so a retry resends the same id). `type` is one of the
  table below. `at` is an RFC 3339 UTC time. The server stamps its own clock in `events.at`; the
  client time goes to `events.client_at`. It is used for exactly two things, both under
  `ticket_progress` below: ordering the lab state and the last check, and `passed_seconds`. It is
  stored as sent, but those rules clamp it to the server time at which the event arrived.
- **Types accepted from the CLI:**

| `type` | Fields besides `item_id` | Sent by |
|---|---|---|
| `ticket.started` | `lab` (`local` or `hosted`), `catalog_version` | `dojo start`, before the lab boots |
| `lab.started` | none | `dojo start`, once `setup.sh` has run |
| `lab.failed` | `reason` (`disk`, `memory`, `vm`, `setup`, `other`; M2.4c maps the errors of `internal/lab` to it, and anything unmapped is `other`), optional `detail` (at most 512 characters) | `dojo start` |
| `lab.stopped` | none | `dojo stop` |
| `check.run` | `result` (`pass` or `fail`), `duration_ms` (0 to 86400000; the duration of the `check.sh` run, not the reboot before it), optional `passed` and `total` (integers 0 to 1000, both or neither, `passed` at most `total`), `output` (UTF-8, at most 16,384 bytes) | `dojo check`; `dojo check --quick` sends no `check.run`, because it skips the reboot and is not a verdict |

- **Output:** the CLI keeps the last 16 KB of the check output, cut on a character boundary, and
  cuts further, still keeping the tail, if the whole event would pass 64 KB. The API refuses a
  longer `output` rather than cut it (the 16,384 bytes are counted after the next rule). The API
  replaces each NUL in `output` and in a `lab.failed` `detail` with U+FFFD, because Postgres text
  cannot hold NUL, rather than refuse the batch. It is stored only in `ticket_progress.last_check_output`;
  the `events` row keeps the payload without it, and the API never writes it to a log.
- **`hint.opened` is server-side only.** It is written by `POST /v1/tickets/{id}/hints/{n}` (below)
  and a CLI that sends it gets `400 bad_request`, as does any other unknown type.
- **Idempotency:** `(learner_id, client_event_id)` is unique (the wire field `id`). A repeated id is counted as a duplicate and
  projects nothing, so a retry after a timeout never counts a check twice.
- **Unknown items:** an event whose `item_id` is not a ticket in `catalog_items` (retired, or a
  `DOJO_KATAS` development ticket) is stored, projects nothing and counts as `ignored`. A
  `check.run` or `lab.*` event for a ticket with no `ticket_progress` row is not ignored: it
  creates the row as `started` with `first_started_at` set to that event's `client_at`, so a pass
  is never lost when an earlier `ticket.started` did not arrive.
- **Answer:** `200 {"accepted": n, "duplicates": d, "ignored": i}` (`accepted` counts the new
  events, ignored ones included). Errors, all `{"error": "<code>"}`: `400 bad_request` (not JSON,
  wrong content type, over a limit, a field out of its rules; it adds `"index"`, the position of
  the first bad event, when one is to blame), `401 unauthenticated`, `403 account_suspended`,
  `429 rate_limited` with `Retry-After`, `500 server_error`.
- **Limits:** `POST /v1/events` takes 60 requests a minute per learner, shared by their devices,
  and the reads below share 120 a minute, all taken after authentication like the other
  per-learner limits (section 3.1).
- **CLI queue:** the same pattern as telemetry (section 2.5), in `events-queue.json` in
  `DOJO_HOME` (0600, atomic writes, at most 500 events, the oldest dropped past that), flushed in
  batches of at most 50 events and at most 900 KB of JSON, whichever comes first, within 2 s at
  the end of a command. `200` and `400` drop the batch;
  `429` and other failures keep it and hold sending (`Retry-After` or one minute, at most an
  hour). A `401` keeps the queue and holds sending: these events are progress, so they wait for
  the next `dojo login`, and a login as a different account drops the queue first. A `403
  account_suspended` keeps the queue with the usual backoff and prints "This account is suspended:
  your progress stays on this computer and is sent once it is restored." on stderr. `dojo status`
  says how many events are waiting.

**`ticket_progress`.** One row per learner and ticket, written by the API in the same transaction
that inserts the event (the columns are in section 3.3). A per-learner advisory lock
(`pg_advisory_xact_lock(1, hashtext(learner_id::text))`) serializes a learner's batches, so two
devices cannot deadlock on rows. Advisory locks use the two-integer form, the first being a
constant per purpose (1 for a learner's progress, 2 for the expiry sweeper), so purposes never
collide. Registry of classes in use: 1 learner progress, `(1, hashtext(learner_id::text))`; 2 expiry
sweeper, `(2, 0)`; 3 catalog load, `(3, 0)`; 5 email outbox row claim (the sender's, set by the email
PR); 6 a learner's story push (M4, section 3.10), `(6, hashtext(learner_id::text))`; 4 machine admission and pool sizing, `(4, 0)`, the machine reconciler, `(4, 1)` (M5a, section 3.11), and the activity poll, `(4, 2)` (M5b, section 3.12); 7 the exam sweeper, `(7, 0)` (M6a, section 3.13, R58). Anything later takes the next free class and adds
it here. Work that several tasks can share, like the commit verifier (section 3.9), claims rows with
a lease instead of taking a class. Row locks follow one order: any path that touches a learner and
its `email_outbox` rows locks the learner row first (`delete_learner`, the sign-in inserts and
`mark_email_sent` since migration 00024), so account deletion and the sender cannot deadlock.

- `state`: no row is not started. `started`, `passed`, and `revisit`, a passed ticket that was
  started again. `revisit` counts as passed everywhere (the path, the Foundations rule, exam
  eligibility); it only changes what L3 draws. Setting it never touches `first_passed_at`,
  `passed_seconds`.
- `lab_state`: `starting`, `running`, `failed`, `stopped`, `expired`.
- **Ordering.** A queue replayed after being offline must not overwrite newer state with older.
  The lab events (`ticket.started`, `lab.started`, `lab.failed`, `lab.stopped`) move `lab_state`
  only when their `client_at` is at or after `lab_state_at`, and then set it; an older one is
  stored in `events` and changes nothing. `check.run` does the same for the `last_check_*` fields
  against `last_check_at`. Counters and transitions that cannot go backwards (`check_count`, a
  pass) apply whatever the order. A `client_at` later than the server
  clock at arrival counts as that clock.
- How an event projects (in array order; `now` is the server clock):

| Event | Effect |
|---|---|
| `ticket.started` | No row: insert with `state` started, `first_started_at` the event's `client_at`. A `passed` row becomes `revisit` only when the event's `client_at` is after `first_passed_at`; an older one (replayed from a queue, sent before the pass) updates the lab fields by the ordering rule and nothing else. `started` and `revisit` stay. Sets `lab` and `lab_state` starting together, both only under the ordering rule, so an older event changes neither. |
| `lab.started` | `lab_state` running (ordering rule). |
| `lab.failed` | `lab_state` failed (ordering rule). |
| `lab.stopped` | `lab_state` stopped (ordering rule). |
| `check.run` | `check_count` plus 1; sets `last_check_at` (the `client_at`), `last_check_ok`, `last_check_passed`, `last_check_total`, `last_check_output` by the ordering rule. On `pass` with `state` started: `state` passed, `first_passed_at` now, `passed_seconds` as below. On `pass` with `state` revisit: back to passed, nothing else. A `fail` never changes `state`. A late `pass` that was recorded before a revisit start but arrives after it also sets `state` back to passed; this is accepted, L3 then shows passed, and `first_passed_at` is unchanged. |
| `hint.opened` | Inserts `(learner, item, n)` into `hint_opens` (a repeat changes nothing). Never touches `ticket_progress`: no row is created and `state` and `last_seen_at` stay as they are. |

  Every projected event except `hint.opened` sets `last_seen_at` to now. `passed_seconds` is the pass's `client_at`
  minus `first_started_at`, clamped to between 0 and the server time since the row was created
  (`now` minus `created_at`), so an offline pass reads as the learner lived it and a wrong clock
  cannot report more time than the server saw. It is a rough figure for L3, not a score.
- **Expiry:** a sweeper in the API (every 10 minutes, `DOJO_EXPIRY_INTERVAL_SECONDS` to change it, one task at a time through
  `pg_try_advisory_xact_lock(2, 0)`) sets `lab_state`
  expired on rows in `starting` or `running` whose `last_seen_at` is more than 7 days old, and
  notifies each learner (stream below). `lab_state_at` is set to the expiry instant (`last_seen_at`
  plus 7 days), so any later event wins the ordering rule. It sweeps once at startup, then every
  10 minutes. It works through the rows in small batches (100 rows), each batch its own transaction
  that takes the lock inside itself (the sweep stops when another task holds it), ordered by
  `(learner_id, item_id)`, and takes that learner's progress lock (class 1) before it touches the
  learner's rows, so it cannot deadlock with a projection. Only an event
  counts as a sign of life: a CLI command that reports nothing does not. A later `ticket.started`
  leaves `expired`. `failed` and `stopped` do not expire.
- **Foundations rule:** a role with `has_exam` false (Foundations) is passed when every catalog
  item of that role with `kind` ticket has a `ticket_progress` row in `passed` or `revisit`. It is
  derived on read, never stored, and `GET /v1/path` returns it as `passed` per role. Quizzes and
  writing tasks do not count (they never block, section 2.2). Support L1's "passed every ticket"
  start rule (section 2.7) uses the same predicate.
- **Written hints:** `GET /v1/tickets/{id}` answers the ticket (`title`, `brief`, `est_minutes`,
  `tags`, `hint_count`), the learner's own `ticket_progress` row (or null), including
  `last_check_output`, and the text of the hints already opened, read from `hint_opens` (all of
  them when `state` is passed or revisit).
  `POST /v1/tickets/{id}/hints/{n}` (cookie with the CSRF headers, or bearer) opens hint `n`: it
  answers `200 {"n", "text"}`, and when `n` was not yet open it inserts the `hint_opens` row and
  writes a `hint.opened` event with a server-made id, in one transaction. A hint never gates
  anything and nothing gates it: a ticket that was not started can still open its hints, and doing
  so does not create a `ticket_progress` row or mark the ticket started. Errors: `404 not_found` (unknown ticket, or `n` outside 1 to `hint_count`),
  `409 hint_locked` (`n` above 1 and hint `n - 1` not open; the order check is skipped when the ticket's `state` is passed or revisit), plus the
  usual `401`, `403`, `429` (it shares the events budget) and `500`.

**Read routes.** `GET /v1/catalog`, `/v1/path`, `/v1/today`, `/v1/activity` and `/v1/tickets/{id}` take the cookie
or the bearer of an active learner and share a budget of 120 reads a minute per learner. Errors,
all `{"error": "<code>"}`: `401 unauthenticated`, `403 account_suspended`, `404 not_found` (only
the ticket route), `400 bad_request` (only the activity route, an invalid `tz`), `429 rate_limited` with `Retry-After`, `500 server_error`. Answers are
`Cache-Control: no-store`. Examples, trimmed to one item:

`GET /v1/catalog` is the public catalog (no brief, no hints, no learner data):

```json
{"catalog_version": "a1b2c3d4e5f6",
 "paths": [{"slug": "systems-devops", "title": "Systems and DevOps", "status": "available",
            "position": 1},
           {"slug": "security", "title": "Security", "status": "planned", "position": 2}],
 "roles": [{"slug": "foundations", "title": "Foundations",
            "summary": "Linux, networks, git, English for tickets", "kind": "foundations",
            "has_exam": false, "advanced": false},
           {"slug": "support-l1", "title": "Support L1",
            "summary": "Tickets, users, permissions, a calm reply", "kind": "role",
            "has_exam": true, "advanced": false}],
 "path_roles": [{"path": "systems-devops", "role": "foundations", "position": 1},
                {"path": "systems-devops", "role": "support-l1", "position": 2}],
 "items": [{"id": "support-l1/perms-03", "role": "support-l1", "order": 3, "kind": "ticket",
            "title": "Fix the shared folder", "est_minutes": 20, "tags": ["permissions"]}],
 "marks": [{"slug": "written-english", "belt": "white", "title": "Written English for tickets",
            "summary": "Write a ticket reply a colleague does not need to ask about", "position": 1}]}
```

`GET /v1/path` is the learner's path with their state. With no `chosen_path_id` it returns the only
available path and `"chosen": false` (section 2.1). A role is `locked` when its path is `planned` or it has no ticket items yet
(`tickets_total` 0). `items` lists the role's `ticket` items only, and `catalog.items` lists every item that has a role (practice items have none). Until the exam tables exist (M5), a role with `has_exam` true is never `passed`. With no `available` path the answer is `{"path": null, "chosen": false, "roles": []}`. Foundations' `passed` is the rule above, derived here:

```json
{"path": "systems-devops", "chosen": false,
 "roles": [{"slug": "foundations", "title": "Foundations",
            "summary": "Linux, networks, git, English for tickets", "locked": false, "passed": false,
            "tickets_passed": 4, "tickets_total": 6,
            "items": [{"id": "foundations/terminal-01", "title": "Find the log", "order": 1,
                       "state": "passed", "lab_state": "stopped"},
                      {"id": "foundations/terminal-05", "title": "Free the disk", "order": 5,
                       "state": null, "lab_state": null}]},
           {"slug": "systems-l2", "title": "Systems L2", "summary": "...", "locked": true,
            "passed": false,
            "tickets_passed": 0, "tickets_total": 0, "items": []}]}
```

`GET /v1/today` answers what L1 draws. `current` is the started ticket with the latest
`last_seen_at` that is not passed (`null` if none); `next` is the first ticket, in path order, with
no progress or only `started`, other than `current` (`null` if none); `role` is the progress of
the role that holds `current`, or else `next`. When every ticket of every open role is passed
(`state` passed or revisit), `current` and `next` are both `null`, `all_passed` is `true` and
`role` is the last role in path order:

```json
{"current": {"id": "foundations/terminal-04", "title": "Count the lines", "state": "started",
             "lab_state": "running"},
 "next": {"id": "foundations/terminal-05", "title": "Free the disk", "state": null,
          "lab_state": null},
 "role": {"slug": "foundations", "title": "Foundations", "tickets_passed": 3, "tickets_total": 6},
 "all_passed": false}
```

`GET /v1/activity` backs the activity panel of L1 Today: a 20-week by 7-day graph of passes and the
latest three pass lines, without one ticket read per pass. It counts first passes (`first_passed_at`,
which a revisit never changes) of tickets, never quizzes, for the calling learner only. `from` and `to`
are the 140 days ending today, inclusive. A day is a calendar day in the zone given by the optional
`tz` query parameter, an IANA name such as `Europe/Madrid` (at most 64 characters, `UTC` when absent;
an unknown name or `Local` answers `400 bad_request`); the app sends the browser's zone. The api binary embeds Go's tz database (`time/tzdata`, about 450 KB) because the image is `FROM scratch`; a name Go accepts but Postgres rejects also answers `400 bad_request`. `days` lists
only the days with `count` above 0, ascending. `total` counts every first pass ever, not only the
window. `recent` is the last three by `first_passed_at`, newest first, with the ticket's catalog title;
`commit` is `passed_commit`, `null` until M3. The three reads use the `ticket_progress` primary key
(`learner_id, item_id`); no extra index is needed at a catalog of hundreds of tickets per learner.

```json
{"from": "2026-07-09", "to": "2026-11-25",
 "days": [{"day": "2026-11-23", "count": 1}, {"day": "2026-11-24", "count": 2}],
 "total": 9,
 "recent": [{"ticket_id": "foundations/terminal-04", "title": "Count the lines",
             "at": "2026-11-24T21:30:00Z", "commit": null}]}
```

`GET /v1/tickets/{id}` is L3. `hints` holds only the opened ones, as `{n, text}`; a locked hint is
absent, and `hint_count` says how many exist. `role` is null for a practice ticket (one with no role).
A ticket never started has `"progress": null`:

```json
{"id": "support-l1/perms-03", "title": "Fix the shared folder", "role": "support-l1",
 "est_minutes": 20, "tags": ["permissions"], "brief": "Ada cannot write to ...",
 "hint_count": 3, "hints": [{"n": 1, "text": "Look at who owns the directory."}],
 "progress": {"state": "started", "lab": "local", "lab_state": "running", "check_count": 2,
              "last_check_ok": false, "last_check_at": "2026-11-23T10:31:40Z",
              "last_check_passed": 3, "last_check_total": 5, "last_check_output": "...",
              "first_passed_at": null, "passed_seconds": null, "passed_commit": null}}
```

`last_check_output` is returned here and nowhere else, is always rendered escaped, and is never
written to a log, a trace or an error report.

**`GET /v1/stream` (SSE).** One-way, as chosen in section 1.1.

- **Auth:** the `dojo_session` cookie (an `EventSource` sends it and cannot set headers). No
  cookie principal is `401 unauthenticated`; a bearer is `403 forbidden` (the CLI has no use for it);
  a suspended learner `403 account_suspended`. It is a `GET`, so no CSRF header. The API re-checks
  the session at every heartbeat and closes the stream when it is revoked or the learner is
  suspended; the page's next connect then gets the `401` and goes to sign-in.
- **Headers:** `Content-Type: text/event-stream`, `Cache-Control: no-cache, no-transform`,
  `X-Accel-Buffering: no`, and a first line `retry: 3000`. The handler flushes after every write
  and clears its write deadline (`http.ResponseController`), so the server's write timeout does
  not cut it.
- **Events:** `event: ready` (data `{}`) is sent once, as the first message, after the task has
  its `LISTEN` in place, so nothing committed after it can be missed. `event: resync` (data `{}`)
  tells the page its listener lost messages (see Fan-out below). `event: progress` with `data: {"item_id", "state", "lab_state", "lab",
  "check_count", "last_check_ok", "last_check_at"}` (a null where unset; no output, so the
  message stays small), sent whenever a projection or the sweeper changes that ticket's row, once
  per ticket per transaction. `event: heartbeat` with `data: {"at": "<RFC 3339>"}` every 25 s
  (`STREAM_HEARTBEAT_SECONDS`, 25 by default, shorter in tests): under CloudFront's 30 s origin
  read timeout and the ALB's 60 s idle timeout. Later milestones add event names (O2's `login` in
  M3); a page ignores a name it does not know.
- **Reconnect:** no `id:` and no replay. The payload is the current state, not a log, so the
  page refetches `GET /v1/path` (and `GET /v1/tickets/{id}` on L3) on `ready`, which comes on
  every open including the first, and again on `resync`, then carries on; the browser reconnects
  after 3 s by itself. A page that sees nothing for 60 s
  closes and reconnects. The 10 s polling fallback of section 1.1 stays for a browser that cannot
  hold the stream; it fits the 120 reads a minute together with the refetches on `ready` and
  `resync`.
- **On the page:** on `progress` the page patches the open L3 from the payload and refetches
  `GET /v1/path` or `GET /v1/today`, whichever it shows, debounced by 500 ms so a burst makes one
  read; on `ready` and `resync` it refetches everything it shows. A `429` on a read waits for
  `Retry-After` before the next read; several tabs under steady checks can reach the read budget,
  one tab does not.
- **Fan-out:** `progress` is sent with `pg_notify` on the channel `dojo_learner_<learner id, no
  dashes>`, at commit, so it carries only committed rows. Each API task keeps one dedicated
  listener connection (not from the pool): it `LISTEN`s to a learner's channel while that learner
  has an open stream on the task and `UNLISTEN`s when the last one closes. If that connection
  drops, the task reconnects, `LISTEN`s to every channel it had, and sends `resync` to all its
  open streams, because notifications sent meanwhile are gone. A payload is at most 8,000 bytes
  (Postgres' limit); ours is far smaller.
- **Limits:** at most 5 open streams per learner per API task; a sixth is refused with
  `429 too_many_streams` and nothing is evicted, so a tab that was refused falls back to the 10 s
  polling of section 1.1. At most 30 connections a minute per learner, `429 rate_limited` with
  `Retry-After`; an `EventSource` does not reconnect after a non-`200`, so the page recreates it
  after 30 s when it sees that one. Both caps are per API task in M2, with no
  shared counter; revisited at M5a (section 3.11, R15), they stay per task until the API runs more than one task.
- **Edge:** Caddy proxies `/v1/stream` with `flush_interval -1`; in AWS the `/v1/*` behavior has
  caching disabled and forwards the cookie, and CloudFront and the ALB pass the stream through.
  An edge integration test opens the stream through Caddy, posts an event with the bearer and
  reads `ready`, then the `progress` message, then a `heartbeat`; a second test kills the
  listener connection and expects `resync`.

### 3.9 Onboarding contracts (M3)

Decided 2026-11-25. Same rule as 3.8: later milestones add fields and event types and do not
rewrite these. Everything is checked by integration tests on the local stack (section 1.7): the
fake GitHub for the learner's GitHub data, a bare git repository for the practice repo, Mailpit
for E1. Migrations are numbered from 00018: 00017 belongs to the email PR (`email_log` and
`mark_email_sent`). Every new route answers errors as `{"error": "<code>"}` with the usual
`401 unauthenticated`, `403 account_suspended`, `403 csrf_rejected`, `429 rate_limited` with
`Retry-After` and `500 server_error`; only the codes that are new are listed.

**O0: the path choice.** A signed-out visitor has no account to store a choice on, so the choice
lives in a cookie until first sign-in.

- **Cookie `dojo_path`:** `Path=/v1`, `HttpOnly`, `SameSite=Lax`, `Secure` whenever `PUBLIC_ORIGIN` is
  `https`, 24 hours. The value is `base64url(json).base64url(hmac)`, the HMAC-SHA256 of the JSON
  under the state key (section 3.1) with its own label `dojo-path-v1.`, so a state cookie can never
  pass as a path cookie. The JSON is `{"v": 1, "path": "<slug or omitted>", "waitlist": ["<slug>"],
  "issued": <unix>}`: at most one available path and at most 3 planned ones, slugs only. It is signed,
  not encrypted, and holds nothing else. A cookie that fails the MAC, the version or the 24 hours is
  ignored, never an error.
- **Binding to the OAuth state:** `POST /v1/auth/github/start` reads and verifies `dojo_path` (the
  browser sends it, same origin) and copies the verified `path` and `waitlist` into the sealed
  `dojo_oauth` state cookie as optional fields, next to the age and terms ticks. The callback trusts
  only the sealed state, so a cookie swapped between start and callback has no effect, then deletes
  `dojo_path`. The state's `v` stays 1: an older verifier ignores the new fields.
- **Applying it:** in the transaction that creates the learner the callback sets
  `learners.chosen_path_id` (when the path still exists with status `available`) and inserts the
  `path_waitlist` rows (planned paths only; one that vanished or became available is skipped). For a
  returning learner it sets `chosen_path_id` only when it is null (a stale cookie never overwrites a
  choice) and inserts missing waitlist rows. With no path in the cookie the column stays null and
  the learner lands on O0 (section 2.1). `GET /v1/path` returns `"chosen": true` once it is set.
- **`POST /v1/onboarding/path`**, body `{"path": "<slug>"}`, JSON with `X-Dojo-Csrf` for every
  caller. Signed out it sets `dojo_path` (replacing `path`, keeping `waitlist`); signed in (cookie or
  bearer) it sets `chosen_path_id` (S1 "Switch path" uses it too). `204`. Errors: `400 bad_request`,
  `404 not_found` (unknown slug), `409 path_planned` (a planned path cannot be chosen).
- **`POST /v1/onboarding/waitlist`** and **`DELETE /v1/onboarding/waitlist/{slug}`**, same
  conventions. `POST` takes `{"path": "<slug>"}` of a planned path ("Tell me when"); signed out it adds
  the slug to the cookie list (a fourth is `400 bad_request`), signed in it inserts the row
  (idempotent), email or not. `DELETE` removes it from the cookie or the table. `204`. Errors:
  `404 not_found`, `409 path_available` (an available path has no waitlist). A learner with a
  waitlist row and no email on file sees the email prompt (below) on O0 and Today, so the list has
  a way to reach them.
- **Limits:** signed out, the per-IP limit of the auth routes; signed in, the shared budget of 10
  writes a minute (section 3.1).
- **Where it lives:** `learners.chosen_path_id` (uuid, references `paths (id)`, `ON DELETE SET
  NULL`) and `path_waitlist (learner_id, path_id)`, unique together, both cascading. The M2 rule
  "no choice means the only available path" stays for a learner with no choice.

**`GET /v1/onboarding`.** Cookie or bearer of an active learner, `no-store`, shares the 120 reads a
minute. One read for O2 to O5 and for routing a signed-in learner (section 2.1). It grows with the
PRs: PR 2 returns `next_step` (`o0`, `o2`, `o5` or `done` only), `env`, `public_origin`, `path`,
`cli_connected`, `agents_md` and `first_ticket`; PR 3 adds `checks` and the `o3` and `o4` steps to
`next_step` (and `github_id` to `GET /v1/me`, which the `git_identity` fix text needs); PR 4 adds
`hosted_default` (and the `o3` skip). The full shape:

```json
{"next_step": "o3", "env": "local", "public_origin": "http://localhost:8080",
 "path": {"slug": "systems-devops", "chosen": true},
 "waitlist": ["backend", "security"],
 "hosted_default": false, "cli_connected": true,
 "checks": [{"id": "memory", "group": "machine", "status": "ok", "text": "16 GB RAM", "fix": "",
             "source": "cli", "checked_at": "2026-11-26T09:00:00Z"}],
 "agents_md": "# Mentor rules\n...",
 "first_ticket": {"id": "foundations/terminal-01", "title": "Find the log",
                  "state": "passed", "commit_state": "pending"}}
```

- `next_step` is derived on every read, never stored, in this order. `done` first: the learner has a
  ticket in `passed` or `revisit`, and it stays `done` whatever happens after (a sign-out, a revoked
  token, a check id added later never sends a working learner back into onboarding). Otherwise `o0`
  with no `chosen_path_id`; `o2` with no non-revoked CLI token (`cli_connected` false); `o3` unless
  the machine step is ready or `hosted_default` is true; `o4` unless the O4 step is ready; `o5`
  after that. A step is ready only when every id it requires (the Readiness bullet below) has a
  row, so with no `doctor_results` rows neither is ready. Pages before O2 are signed-in only, O0 aside.
- `checks` is the latest result per check id (below); `agents_md` is `mentor.AgentsMD()` from
  `internal/mentor`, so the O4 copy block and the file `dojo start` writes are one text.
  `first_ticket` is the first ticket in path order of the learner's path, independent of progress,
  so it never changes for that path and O5 never hardcodes an id. `state` is the learner's progress
  state on it (`started`, `passed`, `revisit`; null with no progress row, as in `GET /v1/path`) and
  `commit_state` its passed commit state (`pending`, `verified`, `unverified`; null otherwise).
  It is null only when the path has no tickets. `waitlist` is the sorted slugs of the planned paths the
  learner has a `path_waitlist` row for, always an array (`[]`, never null); a path that became
  available drops out of the list and keeps its row. O0 shows "You're on the list" from it and
  decides the email prompt (a row and no email).
  `env` is `DOJO_ENV` and `public_origin` is `PUBLIC_ORIGIN`.

**O2: the `login` event.** `POST /v1/auth/cli` writes the token and, in the same transaction, a
`pg_notify` on the learner's channel (section 3.8) with an `event` key. A stream message with no
`event` key is `progress`, as before. The stream sends `event: login`, `data: {"device_name",
"os", "cli_version", "at"}` (the new token's row; no token, no hash). The page marks the step green
on `login` and also on `ready` when `GET /v1/onboarding` says `cli_connected`, so a login made before
the stream opened still counts. Nothing replays (section 3.8).

- **Install line (decision of 2026-11-25):** O2 shows the real `curl -fsSL <public_origin>/install | sh`
  under macOS, Linux and Windows tabs; the Windows tab adds "open your WSL2 terminal first" and the
  same line. When `env` is `local` it also says "Local stack: build the CLI (`make build`) and put
  `bin/dojo` on your PATH", because the installer is served from M0b on. Then `dojo login`.

**O3 and O4: how `dojo doctor` reports.** A new event type on `POST /v1/events`, not its own
endpoint: it gets the idempotent id, the offline queue, the per-learner budget and the bearer rules
of section 3.8 for free, and a doctor result is progress (section 3.2), nothing more.

```json
{"id": "0194f1a2-...", "type": "doctor.run", "at": "2026-11-26T09:00:00Z",
 "checks": [{"id": "memory", "status": "ok", "text": "16 GB RAM", "fix": ""},
            {"id": "ruleset", "status": "fail", "text": "main has no ruleset",
             "fix": "Settings > Rules > New branch ruleset ..."}]}
```

- **Fields:** no `item_id` (the only type without one). `checks` has 1 to 20 entries with distinct
  `id` from the table below (an unknown id, or `two_factor` or `secret_scanning`, which only the
  learner confirms, is `400 bad_request`); `status` is `ok`, `warn`, `fail`
  or `unknown` (the CLI could not tell: GitHub unreachable or rate limited, git silent); `text` 1 to
  200 characters; `fix` 0 to 600, may hold newlines. The CLI replaces its home directory with `~` in
  both, and `git_identity` text never carries the name or email ("git identity is set"). Both are
  stored as sent, untrusted, and always rendered escaped.
- **Projection:** one row per learner and check id in `doctor_results`, upserted only when the event's
  `client_at` is at or after the row's `checked_at` (the ordering rule of 3.8, `client_at` clamped
  to the server clock). A run lists only the ids it evaluated: an id it could not evaluate is left
  out and its row stays. The `events` row keeps the payload without `text` and `fix`.
- **Offline:** the same `events-queue.json` and rules as 3.8, with one addition: recording a
  `doctor.run` first drops any unsent `doctor.run`, because an older result is stale. Logged out, the
  machine and local checks still run and queue; the GitHub checks need the login (the CLI reads
  `github_login` from `GET /v1/me`), so they are skipped with a line "log in to check your GitHub
  steps". The page shows "Waiting" until a row exists.
- **SSE:** `event: doctor`, `data: {"checks": [{"id", "status"}]}` for the ids a projection changed
  (text and fix are not sent). The page patches the lines and refetches `GET /v1/onboarding`
  debounced by 500 ms, and refetches it on `ready` and `resync`.
- **Readiness:** a step is ready when each id it requires has a row and none of those rows is `fail`;
  `warn` (amber) and `unknown` (grey) do not block, so a GitHub rate limit never traps a learner.
  O3 requires `memory`, `disk`, `cpu`, `virtualization`, `vm_manager` and `git`. O4 requires
  `ssh_key`, `git_signing`, `key_signing`, `key_auth`, `repo`, `ruleset` and `agents_md`. Because only
  `fail` blocks, an undone O4 step reports `fail` (today `ssh_key` and `git_signing` report `warn`);
  the CLI's exit code still looks at the machine group only, so `dojo doctor` exits as it does now.
  Code change in `internal/doctor` and `internal/cli`: `doctor.Result` gains `ID` (the check id) and
  `Group` (`machine`, `key`, `repo` or `advisory`); `Ready` and `dojo doctor`'s exit code count only
  `machine` results; in `ssh.go` the `ssh_key` miss (no key found, unusable key) and the
  `git_signing` miss (not configured, wrong format, `gpgsign` off, git too old) change from `Warn` to
  `Fail`, while "git signs with a different key than dojo uses" stays `Warn`; `git_email_github` and
  the other advisory ids stay `Warn`. Tests to update: `doctor_test.go` lines 253, 254, 256 to 258 and 262 (the `no
  key`, `unusable chosen key`, `signing not configured`, `format is gpg`, `gpgsign off` and `git too old` rows now
  want `Fail`; `no ssh-keygen` on line 255 stays `Warn`) and `cli_test.go` lines 446 and 461 (`TestDoctorReady` and `TestDoctorNotReady`, which
  must still exit 0 and `ErrNotReady` from the machine group alone), plus a case with a failing key
  group and a good machine that exits 0.
  `ssh_keygen`, `editor`, `git_identity` and `git_email_github` are advisory and never block.
  `two_factor` and `secret_scanning` are advisory too: shown, confirmable, never gating.

| Check id | Group | What it tests (and how, with no token) |
|---|---|---|
| `memory`, `disk`, `cpu`, `virtualization` | machine | `internal/doctor` today: thresholds in `Evaluate` |
| `vm_manager` | machine | Lima ready, or WSL2 on Windows (a `fail` until WSL2 lands) |
| `git`, `git_identity` | machine | git installed and answering; name and email set. The `git_identity` fix recommends the learner's GitHub noreply address, `<id>+<login>@users.noreply.github.com` (the id and login come from `GET /v1/me`, which gains `github_id`), because a commit email GitHub does not know shows as Unverified |
| `git_email_github` | key | `warn` when `user.email` is not that noreply address (the older `<login>@users.noreply.github.com` also passes). Verified emails cannot be read without a token, so this only suggests; it never blocks |
| `editor` | machine | `code` on the PATH; `warn` at worst |
| `ssh_key` | key | A usable private key exists locally (`sshconfig.ResolveKey`) |
| `ssh_keygen` | key | `ssh-keygen` on the PATH (always reported; today only when missing); advisory |
| `git_signing` | key | `gpg.format ssh`, `user.signingkey` and `commit.gpgsign true` set, git 2.34 or newer |
| `key_signing` | key | The public key git signs with (the dojo key when none is set) is in the account's signing keys: `GET /users/{login}/ssh_signing_keys` |
| `key_auth` | key | Applies only when the practice clone's `origin` is an SSH URL, or no clone exists yet and the default clone would be made over SSH. Then a key that `ssh` offers for github.com (the `identityfile` entries of `ssh -G github.com` with their `.pub` files, and `ssh-add -L` when an agent answers; not `user.signingkey`) must be in `GET /users/{login}/keys`. GitHub keeps signing and authentication keys apart, so one key is added twice. An HTTPS clone reports `ok` with "Not needed: your clone uses HTTPS" |
| `repo` | repo | `GET /repos/{login}/dojo` answers `200` with `private` false; a private or missing repo is the same `404` to an anonymous caller, so the fix says "create it, public" |
| `ruleset` | repo | `GET /repos/{login}/dojo/rules/branches/main` lists `required_signatures`, `non_fast_forward` and `deletion` |
| `agents_md` | repo | `GET /repos/{login}/dojo/contents/AGENTS.md` answers `200` |
| `two_factor`, `secret_scanning` | repo | Not verifiable: GitHub shows a user's 2FA and a repo's secret scanning only to its owner with a token. The page draws them as advisory steps the learner confirms; they never gate O4 |
| `mcp` | advisory | An AI client opened `dojo mcp` in the last 30 days (`DOJO_HOME/mcp-seen.json`, written on `initialize`, section 3.10); `warn` otherwise, never `fail`, never gating O3 or O4 |

- **Self-confirmed steps:** `PUT /v1/onboarding/confirmations/{step}` and `DELETE` the same path
  (`step` is `two_factor` or `secret_scanning`; `404 not_found` otherwise) write or remove the
  `doctor_results` row with `source` `learner`, status `ok`, text "Confirmed by you". `204`; the
  shared write budget; an `unconfirm` is allowed so a mis-click is not permanent.
- **Why this ruleset:** the CLI pushes to `main` directly (below), so a pull-request rule would reject
  it. `required_signatures` makes GitHub enforce what the pass commit promises, `non_fast_forward` and
  `deletion` protect the history. The page's steps and the `fix` text name exactly these three. The
  rules endpoint on a public repo without a token is GitHub's documented behavior; confirm it with
  one live probe in M0b, like the admin 2FA field.
- **GitHub reads from the CLI:** unauthenticated `GET`s to `DOJO_CLI_GITHUB_API_URL` (default
  `https://api.github.com`, the same bare-origin rule as `GITHUB_API_URL` in 3.1; a new name because
  `DOJO_GITHUB_API_URL` already feeds the API container in `compose.yaml`), 5 s timeout each, at
  most 7 calls per run, never a token. GitHub allows 60 anonymous calls an hour per IP; a `403` or
  `429` with `X-RateLimit-Remaining: 0` makes the GitHub checks `unknown` with "GitHub is limiting
  requests, try again in N minutes" from `X-RateLimit-Reset`. A network failure is `unknown`, never `fail`.
- **fake-github serves these** (the local stack points `DOJO_CLI_GITHUB_API_URL` and the API's
  `GITHUB_API_URL` at it): `GET /user/{id}` (the public account lookup by numeric id, `login` and
  `id`), `GET /users/{login}/keys`
  and `/users/{login}/ssh_signing_keys` (`[{"id", "key"}]`, plus `title` and `created_at` on the
  second), `GET /repos/{owner}/{repo}` (`name`, `full_name`, `private`, `default_branch`, `html_url`),
  `GET /repos/{owner}/{repo}/rules/branches/{branch}` (`[{"type", "ruleset_id"}]`),
  `GET /repos/{owner}/{repo}/contents/{path}` (`type`, `name`, `path`, `sha`), `GET
  /repos/{owner}/{repo}/commits/{sha}` (`sha`, `commit.message`, `commit.verification.verified` and
  `reason`) and `GET /repos/{owner}/{repo}/compare/{base}...{head}` (`status`, `ahead_by`,
  `behind_by`). A private repo, an unknown login or an unknown path is `404`. Each answer carries
  `X-RateLimit-Remaining` and `X-RateLimit-Reset`; `FAKE_GITHUB_RATE_LIMIT=<n>` per remote address
  turns on the `403` of the rate-limit test. Users are seeded with `Keys`, `SigningKeys` and `Repos`
  (name, visibility, rules, files) and changed in a test through `/_fake/` control routes. The
  commit and compare answers are read from a bare repository under `FAKE_GITHUB_GIT_ROOT`
  (`<login>/dojo.git`, a volume shared with the CLI test) with `git`; `verified` is true when
  `git verify-commit` accepts the signature against an allowed-signers file built from that user's
  seeded signing keys.

**O3 blocked: hosted by default.** `learners.hosted_default` (boolean, default false) is set through
`PATCH /v1/me` with `{"hosted_default": true}` (or false; S1 uses it too), a `400 bad_request` for a
non-boolean, on the shared write budget; `GET /v1/me` returns it. "Use a hosted lab" sends it and goes to O4 (`next_step` skips
`o3` while it is true). Before the learner chooses it, O3 says plainly that hosted labs arrive later,
and what they can do meanwhile: fix the failing lines, or go on with O4 so the repo and keys are
ready, and start labs once hosted ones open. Until hosted labs open to learners (`hosted_open` on
`GET /v1/me`, section 3.11; opened in M5b), `dojo start` with `hosted_default` true, and
`dojo start --hosted` whatever the default, print "Hosted labs are coming soon. Turn off the hosted
default in Settings to use a local lab." (the second half only when the default is on) and exit
1 before it fetches a bundle or sends an event. The CLI reads the flag from `GET /v1/me` at login and
on every online start and keeps the last value in its state file for offline starts.

**Signed commit on a pass.** Decided 2026-11-25: the CLI commits, signed, in the learner's local
clone and pushes with the learner's own git; the API stores the sha and checks it in the public repo.
We never hold write access to their GitHub.

- **The clone:** the push goes to the clone's own `origin`, whatever its URL (a learner who cloned
  over HTTPS with a credential helper pushes over HTTPS; nothing forces SSH). Only when the CLI
  makes the default clone itself does it choose a URL: `<DOJO_GITHUB_GIT_URL><login>/dojo.git`, where
  the base defaults to `git@github.com:` and is a default, not a requirement (the local stack points
  it at `file://` bare repos). The default path is `$HOME/dojo`; `dojo check --repo PATH` chooses
  another and remembers it as `repo` in the state file, like `dojo start --key`. A path that is set
  and gone is an error naming it. If the path is unset and the default is absent, the first pass
  clones there; if the default exists but is not a clone of that repo (origin differs, case aside),
  the CLI leaves it alone and skips the commit.
- **On a pass** (`dojo check` with `result` pass, when the state file's `commits` map has no sha for
  the ticket, or the API last said this ticket's commit is `unverified`, which the CLI reads from
  `GET /v1/tickets/{id}` when online; so a plain revisit pass adds none, a retry after a failed
  commit still makes one, and a learner who fixed their key or email can recover): the CLI queues
  the `check.run` as before, then in the clone, never touching the learner's other files:
  `git pull --ff-only` (a failure here is not fatal), write `<role-slug>/<ticket-slug>/RESULT.md`,
  `git add` that path only, `git commit -S --only -- <path>` (with `--allow-empty` when `RESULT.md`
  is unchanged, as in a recommit), then `git push origin main`. The branch must be `main`, else no
  commit and a message.
- **Non-interactive:** `git commit -S` and `git push` each run with no terminal and stdin closed,
  `GIT_TERMINAL_PROMPT=0`, `GIT_SSH_COMMAND="ssh -o BatchMode=yes"` (left alone when the learner set
  `core.sshCommand`), and a 20 s limit each, so a passphrase or host-key prompt fails fast instead
  of hanging `dojo check`.
- **The commit:** `RESULT.md` holds the title as a heading, then the lines `Passed: <RFC 3339>`,
  `Checks: <passed> of <total>` (omitted when unknown), `Catalog version: <12 characters>` and
  `Dojo CLI: <version>`; no check output. The message is `pass: <item id>`, a blank line, then the
  trailers `Dojo-Ticket: <item id>` and `Dojo-Event: <the check.run event id>`.
- **Signing is required:** `-S` makes git refuse when no key or agent answers, and then no commit
  exists; the pass still counts (it is self-reported, section 3.2) and the CLI prints "Passed. The
  signed commit was not made: <reason>. Run dojo doctor." plus, for a locked key, how to load it
  (`ssh-add <key>`) and run `dojo check` again. The CLI never commits unsigned.
- **A failed push does not block the pass.** The commit stays local, the state file sets `push_pending`
  and the CLI retries `git push` at the end of `dojo check`, `dojo start` and `dojo status` (each
  with the same limit) until it succeeds; `dojo status` says "1 signed commit waiting to be pushed".
- **How the sha reaches the API:** a separate event, `ticket.commit`, with `item_id` and `commit`
  (40 lower-case hex), queued right after the commit is made and whether or not the push worked.
  It is separate because the sha exists only after the pass event was recorded and because the push
  can finish much later. Projection, under the learner's class-1 lock like every projection: on a
  ticket in `passed` or `revisit` whose `commit_state` is null, `pending` or `verified` the first
  sha wins (a repeat or a different sha is stored in `events` and changes nothing); on `unverified`
  a new sha is accepted. Accepting sets `passed_commit`, `commit_state` `pending`, `commit_tries` 0,
  `commit_at` now and `commit_next_at` now plus 5 s. A `ticket.commit` for a ticket with no pass
  yet (the pass event was lost or is still queued behind it) is kept in `pending_commits` and applied
  when that pass projects, then deleted.
- **Verification** (a lease, not a global lock, so several API tasks share the work and a crashed
  task loses nothing): every tick (`DOJO_COMMIT_VERIFY_INTERVAL_SECONDS`, default 60) each task claims up to
  `DOJO_COMMIT_VERIFY_BATCH` rows (default 20) with one statement,
  `UPDATE ticket_progress SET commit_next_at = now() + interval '5 minutes' WHERE (learner_id,
  item_id) IN (SELECT learner_id, item_id FROM ticket_progress WHERE commit_state = 'pending' AND
  commit_next_at <= now() ORDER BY commit_next_at LIMIT <batch> FOR UPDATE SKIP LOCKED) RETURNING
  learner_id, item_id, passed_commit, commit_tries`. The lease lasts 5 minutes, so a task that dies
  mid-check is simply retried later. The GitHub calls run outside any transaction. The result is
  written in a short transaction that updates only the commit columns, `WHERE ... commit_state =
  'pending' AND passed_commit = <the sha it read>`, so a recommit that landed meanwhile is never
  overwritten. It takes no class-1 lock: the projection touches the commit columns only for
  `ticket.commit` (which holds class 1), the verifier touches nothing else, and each verifier
  transaction locks one row and waits on nothing, so the two cannot deadlock.
- **What it checks**, reading the public repo through the GitHub adapter without the learner's
  credentials: `GET /repos/{github_login}/dojo/commits/{sha}` answers `200`,
  `commit.verification.verified` is true, the message carries `Dojo-Ticket: <item id>`, and `GET
  .../compare/main...{sha}` says `behind` or `identical` (the commit is on `main`). All four:
  `verified`, `commit_checked_at` now. A `404`, an unpushed commit or `verified` false: stays
  `pending`, `commit_tries` plus 1 and `commit_next_at` moves on the schedule 5 s, 1 min, 5 min,
  30 min, 2 h, 6 h, then every 24 h; 7 days after `commit_at` it becomes `unverified` whatever the
  last answer was (a `404`, a failed signature, or a GitHub error), and the learner is not blocked.
  A GitHub `5xx`, a network error or a rate-limit `403` is not a try: the lease (5 minutes) is the
  wait, and only the 7-day rule ends it. On a `404` for the repo or the commit, before counting the try, the
  verifier refreshes `learners.github_login` once from `GET /user/{github_id}` (public, by the stable
  numeric id), because a renamed account would otherwise fail for good, and retries the read.
- **GitHub access from the API:** the adapter is pinned to the configured GitHub API origin
  (`GITHUB_API_URL`): it builds every URL itself from a login that matches `[A-Za-z0-9-]{1,39}` and a
  40-character hex sha, refuses a path that leaves the origin, and does not follow redirects (so the
  token can never go to another host). `DOJO_GITHUB_READ_TOKEN` is ours, with no scopes, optional
  locally, required in `pre` and `pro`: it lifts the anonymous limit of 60 calls an hour, which one
  IP would exhaust. The `DOJO_` prefix keeps GitHub Actions' own `GITHUB_*` variables out of compose.
- **What the learner sees:** `ticket_progress` gets `commit_state`, `commit_tries`, `commit_next_at`
  `commit_checked_at` and `commit_at` (migration below). `GET /v1/tickets/{id}` `progress` adds
  `passed_commit_state` (`null`, `pending`, `verified`, `unverified`) and `passed_commit_url`
  (`https://github.com/<login>/dojo/commit/<sha>`, only when `verified`); `passed_commit` is the sha
  once set. L3 says "Commit pending" (with the push hint when `dojo status` has one), "Verified" with
  the link, or for `unverified` "Could not verify the commit: check that your signing key is on
  GitHub, that your git email is one GitHub knows (the noreply address works), and the `main`
  ruleset, then run `dojo check` again"; O5 turns green on `pass` and shows the same line. The `progress` stream payload adds
  `passed_commit_state`; `GET /v1/activity` `recent[].commit` is `passed_commit` when `verified`, else null.
- **Fake GitHub's role:** the integration test pushes to the bare repo, the fake answers the four
  reads from it, and a test covers pending (not yet pushed), verified, a commit signed by an unknown
  key (`verified` false) and an unpushed commit.

**Mentor files and `dojo mcp`.** `internal/mentor` stays the one source of the rules.

- **Files:** `dojo start` writes `AGENTS.md` (`mentor.AgentsMD()`) and `CLAUDE.md` (`@AGENTS.md`) into
  the lab home, as today (6d). New: it writes the same two files into the local clone of
  `<login>/dojo` when the clone exists and neither file is there; it never overwrites a file, and the
  pass commit stages only `RESULT.md`, so these stay local. The copy of `AGENTS.md` in the GitHub repo
  is the learner's, added at O4 from the page's copy block (`agents_md` above); `agents_md` checks presence
  only, not content.
- **Tools** (no arguments, read-only, plain text answers, `isError` on failure; the server's
  instructions are `mentor.Rules`; none returns a solution, `setup.sh`, `check.sh` or a hint the
  learner has not opened):

| Tool | Answer | M3 change |
|---|---|---|
| `current_ticket` | Id, title and brief of the ticket in progress, and "passed on <date>" when it is | none |
| `last_check` | The output of the last `dojo check` kept locally | none |
| `hints_opened` | The written hints the learner opened, each as `Hint n/N: text` | Reads `GET /v1/tickets/{id}` with the CLI token (hints open on the web, section 3.8, so the local counter never moves); offline or logged out it says it cannot read them. With `DOJO_KATAS` it keeps the local counter |

  On a ticket in `passed` or `revisit`, `hints_opened` lists every hint, because the ticket reveals
  them all (section 3.8).

  The "docs links" tool of section 2.5 is dropped from M3: `ticket.yaml` has no field for links, and
  adding one changes the 3.8 contract. A later milestone adds a tool with its source.

**The report form.** `POST /v1/reports`, cookie (with the CSRF headers) or bearer, active learner.
Body at most 8 KB:

```json
{"kind": "broken_ticket", "item_id": "support-l1/perms-03",
 "message": "The check fails even after I fixed the owner.", "include_output": true}
```

- **Fields:** `kind` is `broken_ticket` or `setup_help` (the "Report a broken ticket" link on L3 and
  "I'm stuck: get help" on O3); `item_id` is required for `broken_ticket` and optional for
  `setup_help`, and must be a ticket in `catalog_items`; `message` is 1 to 2,000 characters, trimmed,
  no NUL; `include_output` (default false) asks the API to copy the learner's own
  `ticket_progress.last_check_output` for that ticket, never text from the client. For `setup_help`
  the API copies the learner's `doctor_results` that are not `ok` as `<id>: <text>` lines (at most
  2,000 characters) into `doctor_summary`. `cli_version` is the most recently used non-revoked
  device's. Answer `201 {"id": "<uuid>"}`. Errors: `400 bad_request` (also a missing `item_id` for
  `broken_ticket`), `404 not_found` (unknown item), `429 rate_limited`.
- **Limits:** 5 reports an hour and 20 a day per learner, counted from `ticket_reports.created_at`
  so every API task agrees; the `Retry-After` is the time until the oldest counted report leaves the window.
- **Email to us, without a new outbox kind:** `email_outbox` is the ledger of mail to learners (its
  `kind` CHECK is E1 to E8, `mark_email_sent` writes `email_log`, and the address is cleared on send);
  a report is an internal notice, so its own reader claims rows with `SELECT ... FOR UPDATE SKIP
  LOCKED` on `ticket_reports` where `emailed_at` is null (a few at a time), sends each, and sets
  `emailed_at` in that same transaction, so two tasks never send one report twice and a failed
  send leaves the row for the next pass. It sends to `DOJO_REPORTS_TO` (required in `pre` and `pro`, Mailpit locally) with
  subject `[dojo report] <kind> <item id or -> <first 8 characters of the id>`, `Reply-To` the learner's
  email when there is one (the form says "we reply to your sign-in email"), and a text body with
  the message, `github_login`, `cli_version`, the doctor summary and the output in a fenced block.
  An unsent row of a deleted learner is gone with the cascade, so no personal data outlives the account.

**First run on Today.** First run is data, not a flag the CLI sets: the learner has at least one
ticket in `passed` or `revisit` and `learners.first_run_seen_at` is null. `GET /v1/today` adds
`"first_run"`, null or `{"id", "title", "first_passed_at", "passed_commit_state"}` for the learner's
earliest first pass. L1 then draws "day one done" with that ticket and its commit line, the `next`
ticket and the role progress. The page sets `first_run_seen_at` when the learner leaves it through
"Start the next one" or "Continue", with `PATCH /v1/me {"first_run_seen": true}` (only `true` is
accepted, once; a repeat is a `200` and changes nothing). A learner with no pass never gets
`first_run`: if `next_step` is not `done` the app routes to that step instead of an empty Today.

**E1 and the email prompt (issue 67).**

- **E1:** queued in `email_outbox` (`kind` `E1`, `ref` the learner id, address copied). The email
  PR queues it when the learner is created with an address. PR 8 adds the later triggers: the email
  prompt below, and a later sign-in that brings the learner's first address. Every insert is `ON
  CONFLICT (kind, ref) DO NOTHING`, so it goes once however many triggers fire. There is no
  suppression lookup yet: `email_suppressions` has no migration, and it arrives with the bounce work
  (SNS, M0b to M9), which adds the check to every trigger. It is plain text with an HTML alternative, English in M3.
- **Subject:** "Welcome to Dojo" (the path title is in the body, so a subject never depends on a
  choice made later). **Body:** greets by `username`; names the chosen path (or the only available
  one when none) and its first role; the three things to do next with the real line `curl -fsSL
  <PUBLIC_ORIGIN>/install | sh`, `dojo login` and `dojo doctor`; a link to the app (`PUBLIC_ORIGIN/app`);
  one line that labs run on their computer and the work stays in their own `<login>/dojo` repo; "If you did not sign up, ignore this
  message." No tracking pixel, no streak language (section 2.9).
- **Prompt:** when `GET /v1/me` has `"email": null`, the app shows an in-app prompt (a banner on O2
  and on Today, and the email step before "Tell me when") asking for an address for welcome and
  account email. `PATCH /v1/me {"email": "<address>"}` saves it only while the stored email is empty:
  3 to 320 characters, one `@`; the local part only letters, digits and `. _ % + -` (no quotes,
  spaces, commas, angle brackets or control characters, so it can never carry a header or a second
  recipient); the domain labels `[a-z0-9-]`, at least one dot, lower-cased; no verification mail in
  M3. Errors: `400 invalid_email`, `409 email_set` (an address is
  already on file; the settings change comes in M9, issue 69). It sets `learners.email_source` to
  `learner` and queues E1 in the same transaction. A GitHub email that arrives at a later sign-in
  replaces a learner-set one and sets `email_source` back to `github`, as 3.1 says today; M9's
  learner setting is what stops that. Accepted risk: an address nobody confirmed can make us send one
  welcome mail per GitHub account to a stranger, and the same holds for a future waitlist notice;
  the risk stands until the suppression lookup exists.
  E1 carries nothing private and goes once per account, and the account is a GitHub login, which
  bounds the abuse.

**SMTP only.** Decided 2026-11-25. Email goes through the email PR's SMTP adapter
(`internal/mail`), configured by `DOJO_SMTP_HOST`, `DOJO_SMTP_PORT`, `DOJO_SMTP_USERNAME`,
`DOJO_SMTP_PASSWORD` and `DOJO_EMAIL_DOMAIN`; the From address is `carmen@<DOJO_EMAIL_DOMAIN>`, and
STARTTLS is required whenever credentials are set. Locally that is the `mailpit` compose service
(SMTP on 1025, inbox on 8025, no credentials). SES is the same adapter pointed at its SMTP endpoint
in M0b, configuration and no code, so M3 has no SES work. The sender, `email_log` and
`mark_email_sent` are the email PR's (00017); this section adds the E1 triggers and template and the
report reader.

**Tables and migrations.** Each migration states its grants like the others (section 3.7); every
new table has `org_id`, `created_at`, `updated_at` and cascades on `learner_id`.

| Migration | Change | `dojo_api` | `dojo_admin` |
|---|---|---|---|
| 00017 | Reserved: `email_log`, `mark_email_sent` (email PR) | | |
| 00018 (PR 1) | `learners.chosen_path_id`; `path_waitlist (learner_id, path_id)`, primary key on both | `learners`: `INSERT (chosen_path_id)` added to the sign-in list and `UPDATE (chosen_path_id)`; `path_waitlist`: `SELECT`, `INSERT (org_id, learner_id, path_id)`, `DELETE` | `SELECT` on both (A2 shows the choice; the waitlist counts are the signal for the next path) |
| 00019 (PR 3) | `doctor_results (learner_id, check_id, status, text, fix, source, checked_at)`, primary key `(learner_id, check_id)`; CHECKs on `status` (`ok`, `warn`, `fail`, `unknown`), `source` (`cli`, `learner`) and the text lengths of this section; the `events.type` CHECK is dropped and recreated with `doctor.run` added (`ALTER TABLE events DROP CONSTRAINT events_type_check`, then `ADD CONSTRAINT events_type_check CHECK (type IN ('ticket.started', 'lab.started', 'lab.failed', 'lab.stopped', 'check.run', 'hint.opened', 'doctor.run'))`) | `SELECT`; `INSERT (org_id, learner_id, check_id, status, text, fix, source, checked_at)`; `UPDATE (updated_at, status, text, fix, source, checked_at)`; `DELETE` (only the unconfirm route uses it) | `SELECT` |
| 00020 (PR 4) | `learners.hosted_default` (boolean, default false) | `UPDATE (updated_at, hosted_default)` on `learners` (a new learner takes the default) | `SELECT` |
| 00021 (PR 5) | One feature, these statements: `ALTER TABLE ticket_progress` adds `commit_state` (`pending`, `verified`, `unverified`), `commit_tries` (default 0), `commit_next_at`, `commit_checked_at`, `commit_at`, plus a CHECK on `passed_commit` (`^[0-9a-f]{40}$`) and a partial index on `commit_next_at` where `commit_state = 'pending'`; `CREATE TABLE pending_commits (id, org_id, learner_id` references `learners` `ON DELETE CASCADE`, `item_id` references `catalog_items (id)` with no cascade like `events`, `commit` with the same CHECK, `client_at`, `created_at, updated_at)`, unique `(learner_id, item_id)`, for a sha that arrives before its pass; `events_type_check` dropped and recreated as in 00019 with `doctor.run` and `ticket.commit` both in the list; `prune_pending_commits()`, fixed 30 days, one `DELETE`, `EXECUTE` revoked from everyone, called from `db/jobs/nightly.sql` next to `prune_events()` | `ticket_progress`: `UPDATE (commit_state, commit_tries, commit_next_at, commit_checked_at, commit_at, passed_commit)` added to the projected list; `pending_commits`: `SELECT`, `INSERT (org_id, learner_id, item_id, "commit", client_at)` (`commit` is quoted in the migration and sqlc queries; a repeat is `ON CONFLICT DO NOTHING`, so the first sha wins; no `UPDATE`), `DELETE` (the projection removes a row in the transaction that applies it); `learners.github_login` is already updatable | `SELECT` on `pending_commits` |
| 00022 (PR 7) | `ticket_reports (id, learner_id, item_id, kind, cli_version, last_check_output, message, doctor_summary, emailed_at)`; no foreign key on `item_id`, so retiring a ticket never blocks a catalog load; index on `(learner_id, created_at)` and a partial one on `emailed_at IS NULL` | `SELECT`; `INSERT (org_id, learner_id, item_id, kind, cli_version, last_check_output, message, doctor_summary)`; `UPDATE (updated_at, emailed_at)` | `SELECT` |
| 00023 (PR 8) | `learners.email_source` (`github` or `learner`, null with no email; existing rows with an email become `github`), `learners.first_run_seen_at` | `INSERT (email_source)` added to the sign-in list; `UPDATE (email_source, first_run_seen_at)` (`email` is already updatable) | `SELECT` |

Section 3.3 carries the column lists; the grants test (M1) covers each new table and column.

### 3.10 Between-tickets contracts (M4)

Decided 2026-11-27 (epic 35). Same rule as 3.8 and 3.9: later milestones add fields, kinds and event
names and do not rewrite these. Everything is checked by integration tests on the local stack
(section 1.7): the deterministic AI stand-in for reviews and the `fake-push` service for Web Push. M4
sends no new email. Migrations are numbered from 00025 (00024 is the M3 lock-order fix). Every new
route answers errors as `{"error": "<code>"}` with the usual `401 unauthenticated`,
`403 account_suspended`, `403 csrf_rejected`, `429 rate_limited` with `Retry-After` and
`500 server_error`; only the codes that are new are listed. A write takes the cookie with the CSRF
headers or the bearer, as in 3.9, unless its route says otherwise. Where the canvas names something
(mark titles, inbox lines, settings toggles), the name here is the canvas's.

**What it covers.** Four item kinds that sit in a role between its tickets: writing tasks (L9),
quizzes (L11), story moments (L4) and the feedback round (drawn on L4, reviewed like L9). Around them:
practice scenarios (R6), belt marks (L7, L8), the inbox (N1), notifications (S3, W2, W3), Your AI (S4)
and the PWA (W1 to W5). None of it blocks anything: a role is passed by its tickets and its exam
alone (the Foundations rule of 3.8 counts `kind` ticket only), and a non-ticket item is never `next`.

**Catalog: the four kind files.** Decided 2026-11-27. Every non-ticket item lives in
`<role-slug>/<item-slug>/` with exactly one of `writing.yaml`, `quiz.yaml`, `story.yaml` or
`feedback.yaml`; the file name is the kind. Two kind files in one directory, or a kind file next to a
`ticket.yaml`, is an error naming the directory. The shared fields are those of `ticket.yaml`
(section 3.8) with the same rules: `id` (equals the directory path), `title`, `role` (equals the first
part of `id`, listed in `catalog.yaml`), `order`, `est_minutes`, `tags`. `order` is unique within the
role across every kind, tickets included, and becomes `catalog_items.position`, so one number places
a quiz between two tickets. The decoder is the strict one of 3.8 (unknown keys, duplicate keys, merge
keys and floats refused, every problem of a file reported at once), in `internal/catalog`, and the CLI
validate and the deploy load run the same Go code.

| Kind | Field | Rule |
|---|---|---|
| writing | `prompt` | Markdown, 1 to 8,192 bytes, raw HTML not rendered (as `brief`). |
| writing | `rubric` | 2 to 6 criteria `{id, text}`. `id` is `[a-z0-9]+(-[a-z0-9]+)*`, at most 32 characters, distinct within the item; `text` is 1 to 120 characters, one line. |
| writing | `awards_mark` | Optional. A mark slug from `catalog.yaml` `marks`. |
| quiz | `questions` | 3 to 10 `{id, text, choices, answer, explain}`. `id` as a rubric id, distinct; `text` markdown, 1 to 1,000 bytes; `choices` 2 to 5 `{text, note}`: `text` one line of 1 to 200 characters, inline markdown (so a choice can be `` `last` ``), distinct within the question; `note` 1 to 300 characters, inline markdown, what that choice does (L11 Answered: "past logins, from /var/log/wtmp"); `answer` the 0-based index of the right choice; `explain` optional, markdown, 1 to 1,000 bytes, the question-level explanation. |
| story | `from` | `{name, role}`, who sends the scene (for example `Elena`, `Finance`): each 1 to 40 characters, one line. L4 draws it as the chat header. |
| story | `scene` | Markdown, 1 to 4,096 bytes: the message from `from`. |
| story | `choices` | 2 to 4 `{id, text, verdict, reaction}`. `id` as a rubric id, distinct; `text` 1 to 300 characters, one line; `verdict` `good`, `okay` or `poor`, authored, drawn as the badge of L4's panel ("good reply"); `reaction` markdown, 1 to 1,000 bytes, the panel's text. No AI is involved, and there is no trust state (decided 2026-11-27: the canvas's "+1 trust with Lucía" line is out). |
| feedback | `from` | As story: Carmen or a team lead. |
| feedback | `scene` | Markdown, 1 to 4,096 bytes: the feedback from `from`. |
| feedback | `rubric`, `awards_mark` | As writing. |

- **Stored as:** the load copies the shared fields into `catalog_items` as for tickets, sets `kind`,
  leaves `brief`, `hints` and the bundle columns null, and writes the kind fields into a new column
  `catalog_items.payload` (jsonb): `{"prompt", "rubric"}`, `{"questions"}`, `{"from", "scene",
  "choices"}` or `{"from", "scene", "rubric"}`, in the decoder's normalized form. `awards_mark` goes to its existing column.
  The deep shape is checked by the Go decoder; the database checks only that `payload` is an object of
  at most 64 KB, present exactly for the four kinds, and that `awards_mark` is set only on writing and
  feedback.
- **What the API never sends:** a quiz question's `answer`, its choices' `note`s and its `explain`
  before the learner answered that question, and the `verdict` and `reaction` of the story choices
  the learner did not pick. Decided: a rubric has no internal text. L9 draws every criterion, so the
  whole rubric is sent; a rubric is a writing guide, not an answer key.
- **Reserved slugs:** the item-route action words `draft`, `submit`, `answers` and `choice` are refused
  as the second part of any id (ticket, practice or item), so a path can never read both as an item
  and as an action. The dispatcher does not rely on it: it splits by segment count (below).
- **The upsert, every kind:** one `INSERT ... ON CONFLICT (id) DO UPDATE` per item, in the load
  transaction of 3.8, that sets `role_id`, `kind`, `position`, `title`, `est_minutes`, `tags`,
  `catalog_version`, `brief`, `hints`, `payload`, `awards_mark`, `difficulty` and the three bundle
  columns on every load, writing null into each column the kind lacks: tickets and practice set
  `brief`, `hints` and the bundle columns and null `payload` and `awards_mark` (practice may set
  `difficulty`, a ticket nulls it); the four other kinds set `payload` (and `awards_mark` for writing
  and feedback) and null `brief`, `hints`, `difficulty` and the bundle columns. So a row never keeps a
  column from an earlier kind, and the CHECKs of 00025 hold after every load.
- **Load rules,** inside the transaction and lock of 3.8: an id that leaves the catalog, of any kind,
  is refused when it has learner rows (`ticket_progress`, `hint_opens`, `item_completions`,
  `quiz_answers`, `story_choices`, `written_work`); so is an id that keeps its name but changes kind,
  because the stored answers would no longer fit it; with no learner rows, a kind change is the plain
  upsert above. The drop and kind-change checks in `internal/catalogload` cover every kind and read the
  learner tables named in one list (`learnerTables`); today it holds `ticket_progress`, `hint_opens`
  and `item_completions`, and each later table is added to it with its migration. `internal/server/catalog_tables_integration_test.go` inserts
  practice rows that 00025's practice CHECKs refuse (no bundle columns, and one with a role); the
  migration PR (PR 3) updates them. A quiz may gain,
  lose or reword questions: answers to a question id that is gone are kept and ignored, and a
  completed quiz stays completed.

**Practice.** Decided 2026-11-27. A practice scenario is a role-less ticket in the reserved top-level
directory `practice/<slug>/`, with a `ticket.yaml` that has no `role` and no `order` (either key is an
error there) and the usual `setup.sh` and `check.sh`. It alone may carry an optional `difficulty`
(`easy`, `medium` or `hard`; the key is an error in a role ticket), stored in a new
`catalog_items.difficulty` column (null for every other item). There is no quote or teaser field. Its `id` is `practice/<slug>`; `practice` is
refused as a role slug in `catalog.yaml`, and only `ticket.yaml` is allowed under `practice/`. The load
writes it with `kind` practice, `role_id` null, and `position` numbered 1, 2, 3 in id order (at most
999 practice items), and builds its bundle exactly as a ticket's
(`bundles/practice/<slug>/<sha256>.tar.gz`).

- **Everything ticket-shaped accepts it:** `GET /v1/tickets/{id}` (with `role` null, as 3.8 already
  shows), the bundle route, written hints, `POST /v1/events` (an event for a practice id projects into
  `ticket_progress` like a ticket's), the report form and `dojo start practice/<slug>`. The queries
  that filter `kind = 'ticket'` for those routes become `kind IN ('ticket', 'practice')`.
- **Nothing role-shaped counts it:** `GET /v1/path`, the Foundations rule, `tickets_passed`, the exam
  start rule and Today's `current` and `next` read only role tickets, as today. `GET /v1/activity`
  counts practice first passes too (decided: the graph shows lab work done, and practice is lab work);
  `first_run` stays ticket only.
- **R6:** `GET /v1/practice`, cookie or bearer, the read budget, `no-store`. It lists every practice
  item (by `position`), then every ticket of the roles that are not `locked` on the learner's path (in
  path order), each with the learner's state, so a passed ticket shows as a revisit:

```json
{"items": [{"id": "practice/disk-full", "kind": "practice", "role": null,
            "title": "Disk full at 3 a.m.", "est_minutes": 20, "tags": ["storage"],
            "difficulty": "medium", "state": null, "lab_state": null},
           {"id": "support-l1/perms-03", "kind": "ticket", "role": "support-l1",
            "title": "Fix the shared folder", "est_minutes": 20, "tags": ["permissions"],
            "difficulty": null, "state": "passed", "lab_state": "stopped"}]}
```

  The page filters on the client with chips by kind (practice or ticket), role, tag and difficulty
  (the canvas's Easy, Medium and Hard chips). Each card copies `dojo start <id>` with the full id
  (`dojo start practice/disk-full`, not the canvas's bare slug).

**Belt marks.** Decided 2026-11-27. `catalog.yaml` gains a fourth list, `marks`, decoded as strictly
as the others: `slug` (as a role slug), `belt`, `title` (1 to 80 characters, one line) and `summary`
(1 to 200 characters, one line). Slugs are distinct; a mark's place within its belt is its order in the
list. Belts are not catalog data: they are the fixed list of seven from the design (white, yellow,
orange, green, blue, brown, black) in `internal/catalog`, and `belt` must be one of them. Every
`awards_mark` must name a listed mark, and every listed mark must be awarded by at least one writing or
feedback item of the same load, so a mark is never unreachable. The load fills `belt_marks` (upsert by
slug) before the items that point at it, and refuses to drop a mark that a learner holds.

- **The white belt in M4:** four marks, all reachable. The titles are the canvas's (R1, R4, L7, L8);
  the slugs and the earning items are this section's:

| `slug` | `title` (canvas) | `summary` (from L8) | Earned by |
|---|---|---|---|
| `written-english` | Written English for tickets | Write a ticket reply a colleague does not need to ask about | a writing task: a ticket reply |
| `clear-handoff` | A clear handoff | Hand over a shift so the next person can carry on | a writing task: a shift handoff |
| `standup-update` | Standup update in English | Say what is done, what is not and what comes next | a writing task: a status update |
| `feedback-round` | Feedback round with Carmen | Take feedback from Carmen and answer it | the feedback round |

- **Award:** on submit only (writing or feedback with `awards_mark`), never on the review's outcome,
  once per learner and mark: in the submit transaction an `INSERT INTO belt_awards ... ON CONFLICT DO
  NOTHING`; a new row adds a `mark` inbox item. When that award makes the learner hold every mark the
  catalog lists for that belt, the same transaction adds a `belt` inbox item (unique per belt, so it
  is written once). A belt is held when every mark of it is held, derived on read, never stored.
  Both items are inserted with the url `/celebrate` and pointed at `/celebrate/<id>` in the same
  transaction (an inbox id cannot be inserted), so no row commits with the placeholder. A `belt`
  entry of `awarded` carries the belt's name as its `slug`; the last belt, with no next one, reads
  "<n> marks. Black belt complete."
- **`GET /v1/belt`,** cookie or bearer, the read budget, `no-store`. The current belt is the first in
  the fixed order that has marks and is not held, and `next_belt` the one after it in the fixed order;
  when every belt with marks is held, it is the last of them with `"complete": true` and
  `"next_belt": null`. `title` is the belt's name with " belt" after it ("White belt"), `held` and
  `total` count that belt's marks, and `marks` follow their position in the belt, each with the
  `awarded_at` of this learner's award in RFC 3339 UTC or null. A catalog with no marks at all reads
  as the first belt with `"total": 0`, `"held": 0`, `"marks": []` and `"next_belt": "yellow"`; a belt
  with no marks in between is skipped, and `next_belt` is always the next one in the fixed order even
  when it has no marks:

```json
{"belt": "white", "title": "White belt", "complete": false, "held": 2, "total": 4,
 "next_belt": "yellow",
 "marks": [{"slug": "written-english", "title": "Written English for tickets",
            "summary": "Write a ticket reply a colleague does not need to ask about",
            "held": true, "awarded_at": "2026-12-02T18:10:00Z"},
           {"slug": "standup-update", "title": "Standup update in English", "summary": "...",
            "held": false, "awarded_at": null}]}
```

- **L7, L8 and `/celebrate/:id`:** `:id` is the inbox item id. The submit answer names the new inbox
  items (below); the app opens `/celebrate/<id>` once, for the `belt` item when there is one, else the
  `mark` item, and opening it marks it read. After that it lives in the inbox like any item. L8 reads
  "Four marks. Yellow belt tied on." from `next_belt`. `GET /v1/catalog` adds `marks` (the list above,
  with `position`).

**Items API.** One route family for the four kinds, like `/v1/tickets/*` (the id holds a slash, so
the routes are the subtree and a dispatcher splits the path). It replaces the `/v1/quiz` and
`/v1/writing` groups of 3.6. The dispatcher splits the path after `/v1/items/` by segment count: two
segments are an item id (`GET`), three are an item id and an action (`draft`, `submit`, `answers`,
`choice`); any other count, an unknown action or a malformed id is `404 not_found`. A ticket or
practice id is `404 not_found` here, and an action the kind does not have (answers on a writing task,
a draft on a quiz) is `404 not_found` too. Every write has a JSON body; for the body-less `POST`s of
the inbox the app still sends `Content-Type: application/json` and `X-Dojo-Csrf`, as the CSRF rule
of 3.1 requires of every cookie write.

- **`GET /v1/items/{id}`,** cookie or bearer, the read budget, `no-store`. Every answer has `id`,
  `kind`, `role`, `title`, `est_minutes`, `tags` and `done`, then the kind's own fields:

```json
{"id": "support-l1/write-01", "kind": "writing", "role": "support-l1",
 "title": "Tell Elena what happened", "est_minutes": 10, "tags": ["writing"], "done": true,
 "prompt": "Elena asked why the shared folder broke ...",
 "rubric": [{"id": "found", "text": "What you found"}, {"id": "next", "text": "What she does now"}],
 "awards_mark": {"slug": "written-english", "title": "Written English for tickets", "held": true},
 "work": {"draft": "Hi Elena, ...", "draft_saved_at": "2026-12-02T18:09:40Z",
          "body": "Hi Elena, ...", "submitted_at": "2026-12-02T18:10:00Z", "submit_count": 1,
          "review_state": "done", "reviewed_at": "2026-12-02T18:10:06Z",
          "review": {"criteria": [{"id": "found", "text": "What you found", "met": true,
                                   "evidence": "The team group now owns /srv/shared", "note": ""},
                                  {"id": "next", "text": "What she does now", "met": false,
                                   "evidence": "", "note": "Nothing tells her she can try again."}],
                     "next_step": "Add one line: what Elena should do now."}}}
```

  A feedback item has `scene` instead of `prompt`. `work` is null until the first draft or submit;
  `review` is the last finished review and stays visible while a new one is pending. A quiz:

```json
{"id": "support-l1/quiz-02", "kind": "quiz", "role": "support-l1", "title": "Users and logs",
 "est_minutes": 5, "tags": [], "done": false, "answered": 2, "total": 8, "first_try_correct": 1,
 "questions": [{"id": "who-last", "text": "Who logged in to web-02 last night?",
                "choices": ["`who`", "`last`", "`w`", "`journalctl -u ssh`"],
                "answer_state": {"first_choice": 0, "first_correct": false, "last_choice": 1,
                                 "last_correct": true, "answer": 1,
                                 "notes": ["who is logged in right now",
                                           "past logins, from /var/log/wtmp",
                                           "who is logged in and what they run",
                                           "the ssh service log"],
                                 "explain": "`who` only shows who is logged in now ..."}},
               {"id": "sudo-group", "text": "...", "choices": ["..."], "answer_state": null}]}
```

  `choices` is always the texts only; `notes` (one per choice, same order) and `explain` (null when
  the question has none) come inside `answer_state`, which is null until the question is answered.
  A story or feedback item carries `from` (`{"name", "role"}`) and `scene`; a story adds `choices` as
  `{id, text}` only and `chosen`, null or `{"id", "verdict", "reaction", "chosen_at"}`.
- **`PUT /v1/items/{id}/draft`** (writing, feedback), body `{"body": "<text>"}`, 0 to 4,000
  characters, no NUL (`400 bad_request` otherwise). It upserts `written_work.draft` and answers
  `200 {"draft_saved_at"}`. The page saves 2 s after typing stops and at most every 10 s, and shows
  "Saved 18:09"; a failed save keeps the text in the page and says so.
- **`POST /v1/items/{id}/submit`** (writing, feedback), "Ask for review", body `{"body": "<text>"}`,
  1 to 4,000 characters after trimming, no NUL. In one transaction, under the learner's class-1 lock
  (3.8), so awards and completions serialize with the event projection: it writes the body (and the
  draft) to `written_work`, sets `submitted_at` now, `first_submitted_at` on the first submit,
  `submit_count` plus 1, `review_tries` 0, `review_next_at` now, and `review_state` pending (or capped,
  below); inserts the `item_completions` row on the first submit; awards the mark. It answers `200
  {"item": <the item view>, "awarded": [{"kind": "mark", "inbox_id": "...", "slug":
  "written-english"}]}`, where `awarded` lists the `mark` and `belt` inbox items this submit created
  (often `[]`). A resubmit while a review is pending is allowed: the older result is discarded when
  it arrives (below).
- **`POST /v1/items/{id}/answers`** (quiz), body `{"question": "<id>", "choice": <0-based index>}`.
  Checked on the server against `payload`, never by the page. One transaction, under the learner's
  class-1 lock (3.8) like the submit, taken before anything is read, so two answers racing on the last
  question cannot both miss (or both write) the completion. The first answer to a question writes
  `first_choice`, `first_correct` and `first_at`, which never change (the grants refuse an update);
  every answer, the first included, writes `last_choice`, `last_correct` and `last_at`. When the
  learner has a first answer for every question the item lists now, the same transaction inserts the
  `item_completions` row. It answers `200 {"correct", "answer", "notes", "explain", "done",
  "answered", "total", "first_try_correct"}`. Errors: `404 not_found` (unknown question),
  `400 bad_request` (choice out of range). A wrong answer never blocks: the page marks the learner's
  pick and the right one, shows every choice's note and the explanation, can bring a missed question
  back later in the same run (L11 Answered), and the done screen (L11 Done) shows "7 of 8" from `first_try_correct` and offers again the questions whose last
  answer is still wrong. Retakes are just more answers: the first answers keep the stats.
- **`POST /v1/items/{id}/choice`** (story), body `{"choice": "<id>"}`. In one transaction under the
  learner's class-1 lock, inserts `story_choices` and the `item_completions` row, and answers
  `200 {"chosen": {"id", "verdict", "reaction", "chosen_at"}}` with that choice's verdict and reaction
  only. The choice is final: the same id again is a `200` with the stored answer, a different one
  `409 already_chosen`. Errors: `400 bad_request` (not JSON, a missing or non-string `choice`),
  `404 not_found` (unknown choice).
- **Done** is a row in `item_completions`: writing or feedback submitted (whatever the review says),
  quiz completed, story chosen. It is written once and never removed.
- **SSE:** a new completion sends `event: item`, `data: {"item_id", "kind"}` at commit, so another
  tab or device refetches Today, Path or the item.

**Today and Path.** Backward compatible: `next`, `current` and every role's `items` stay ticket-only.

- **Unlocking ticket:** a non-ticket item's unlocking ticket is the ticket of the same role with the
  highest `position` below the item's. An item placed before the role's first ticket has none and is
  unlocked from the start; an item after the role's last ticket is unlocked by that last ticket. An
  item is unlocked when it has no unlocking ticket or its unlocking ticket is `passed` or `revisit`.
  The inbox's unlock items (below) use the same rule.
- **`GET /v1/today`** adds `between`: walking the roles of the learner's path in path order (locked
  roles skipped) and each role's non-ticket items in `position` order, the first item that is unlocked
  and has no `item_completions` row; null when there is none. It is not tied to the role of `current`
  or `next`, so a trailing item of an earlier role is still offered after the learner moved on. Never
  blocking, so there is no skip state (the canvas draws none). `between` carries its `role`:

```json
{"current": null, "next": {"id": "support-l1/perms-04", "title": "...", "state": null,
                           "lab_state": null},
 "role": {"slug": "support-l1", "title": "Support L1", "tickets_passed": 3, "tickets_total": 12},
 "all_passed": false, "first_run": null,
 "between": {"id": "foundations/quiz-03", "kind": "quiz", "role": "foundations",
             "title": "Logs and permissions", "est_minutes": 5}}
```

- **`GET /v1/path`** adds `between_items` to every role, in `position` order: `[{"id", "kind",
  "title", "order", "done"}]`, `[]` for a role with none. `tickets_passed`, `tickets_total`, `locked`
  and `passed` keep counting tickets only. W5 "Got two minutes?" draws from it.

**Reviews (writing and feedback).** Decided 2026-11-27. Asynchronous, through the review side of the
AI adapter of section 1.4. Feedback only: a review never changes `done`, a mark, a role or anything
else.

- **The adapter call:** `internal/ai` gets one interface for both uses (hints arrive in M7) and three
  implementations chosen by `DOJO_AI_ADAPTER`: `standin` (the default locally and in every test),
  `bedrock` (pre and pro; the API refuses to start there with `standin`), `ollama` (the optional
  profile of 1.7). The request is the prompt or scene, the rubric and the learner's body, the body
  wrapped in a delimiter and treated as data; the rules (judge each criterion, quote the learner's
  line, one next step, never rewrite the text for them) are in the system prompt. Input is capped at
  6,000 tokens (estimated as bytes divided by 3 before the call; over it the row goes to `failed`
  without a call, which the field caps make unreachable in practice) and output at 800 tokens.
- **The reply is strict JSON,** refused unless it is exactly `{"criteria": [{"id", "met", "evidence",
  "note"}], "next_step"}`: no unknown fields; every rubric id exactly once; `met` a JSON boolean;
  `evidence` 0 to 300 characters: 1 to 300 when `met` is true, and then `normalize(evidence)` must be
  a substring of `normalize(body)`; empty when `met` is false; `note` 0 to 200 characters; `next_step` 1 to 300 characters,
  empty only when every criterion is met. Anything else is an `invalid` reply. The stored review copies
  each criterion's `text` from the rubric at review time, so a later rubric edit never breaks an old
  review. All of it is rendered escaped, as plain text.
- **`normalize`,** defined once in `internal/ai` and used by the validator and the stand-in alike:
  split the text on Unicode whitespace (Go's `strings.Fields`) and join the parts with one space, so
  runs of spaces, tabs and newlines become one space and the ends are trimmed. Nothing else changes
  (no case folding, no Unicode normalization).
- **The stand-in** is deterministic: a criterion is met when the body contains its `id` as a whole
  word (case-insensitive); `evidence` is `normalize` of the first line that contains it, cut to at
  most 300 characters at a space of that normalized text (or at 300 when the first word is longer), so
  it is still a substring of `normalize(body)` and passes the validator; `note` is empty when met and
  "Not found: <criterion text>" otherwise, `next_step` is "Add: <first unmet criterion text>" or empty;
  `model` is `standin`, `tokens_in` the body length divided by 4, `tokens_out` 50. A body containing
  `[[standin:error]]` makes it fail and `[[standin:invalid]]` makes it answer invalid JSON, so the
  retry path has tests.
- **The worker** is a lease, like the commit verifier of 3.9: every tick
  (`DOJO_REVIEW_INTERVAL_SECONDS`, default 10) each API task reads `ai_reviews_enabled` and, when it
  is true, claims up to `DOJO_REVIEW_BATCH` rows (default 5) with one statement, `UPDATE written_work
  SET review_next_at = now() + interval '5 minutes' WHERE (learner_id, item_id) IN (SELECT learner_id,
  item_id FROM written_work WHERE review_state = 'pending' AND review_next_at <= now() ORDER BY
  review_next_at LIMIT <batch> FOR UPDATE SKIP LOCKED) RETURNING learner_id, item_id, body,
  submit_count, review_tries`. Before calling it applies the daily cap (below), writing `capped` with
  the same guard as a result. The call runs outside any transaction, 60 s timeout. The result is written in one short transaction: an `ai_reviews` row
  (always, with `learner_id` read through a subselect so a learner deleted meanwhile gives null and the
  insert cannot fail), then, for a valid reply, `UPDATE written_work SET review_state = 'done',
  review = ..., reviewed_at = now() ... WHERE learner_id = ... AND item_id = ... AND review_state =
  'pending' AND submit_count = <the count it read>`, so a resubmit that landed meanwhile is never
  overwritten. When that update hits a row the transaction upserts the `review_ready` inbox item and
  sends `event: review`. A review gets at most 5 attempts. An adapter error or an invalid reply on an
  attempt adds 1 to `review_tries` (the failed attempts so far) and, with the same guard, moves
  `review_next_at` by the delay after that attempt: 30 s after the first, 2 min after the second,
  10 min after the third, 1 h after the fourth; a failed fifth attempt sets `failed` and sends
  `event: review`. A throttling answer from Bedrock is not an attempt: the 5-minute lease is the wait. The worker takes no class-1 lock
  and each transaction locks one `written_work` row, so it cannot deadlock with a submit.
- **States the learner sees:** `review_state` null (never submitted); `pending` ("Carmen is reading
  it"); `paused`, derived on read while `ai_reviews_enabled` is false and the row is pending, never
  stored ("Reviews are paused, your work is saved"); it resumes by itself when the flag returns;
  `done`; `capped` ("No more reviews today. Your work is saved; ask for a review again tomorrow.");
  `failed` ("The review could not run. Your work is saved; ask again."). A new submit from `capped` or
  `failed` starts over.
- **Hidden daily cap:** 20 reviews per learner per UTC day, counted from that learner's `ai_reviews`
  rows of today with `outcome` ok or invalid (a call that never reached the model is not counted).
  The submit checks it and sets `capped` at once; the worker checks again before calling, for two
  racing submits. The cap is soft: rows already claimed by several tasks at the moment the count
  reaches 20 still run, so a learner can go a few calls over (at most one batch per task); the spend
  cap (M7) and the AWS Budget alarm (1.4) are the hard limits. The number is never shown.
- **Spend:** decided, a table `ai_reviews` and not columns on `written_work`, because one submit can
  make several calls (retries, resubmits) and each one spends tokens; the daily cap counts calls; and
  M7's monthly estimate sums `ai_hints` and `ai_reviews` the same way, excluding exam rows (`item_id` `exam:%`, section 3.14, R80). It holds no learner text.
  `ai_reviews_enabled` lives in `system_flags`, which M4 creates (no migration made it yet) with that
  one key seeded true; the hint flags arrive with M7 and A3 with M5b. The API caches the flag 30 s.

**Inbox (N1).** Decided 2026-11-27. One row per learner, kind and `ref` (unique together), so every
kind is bounded: at most one per mark, belt, item or ticket. The title, body and in-app URL are written
with the row (English, the canvas's words), so a read is one query. An item's URL follows its kind:
writing `/w/<id>`, story and feedback `/story/<id>`, quiz `/quiz/<id>`, ticket and practice
`/t/<id>`, mark and belt `/celebrate/<inbox id>` (the SPA routes of 2.2, without the `/app` prefix).

| `kind` | Written when | `ref` | Title, body, URL | Repeats | Push |
|---|---|---|---|---|---|
| `mark` | A submit awards a mark | mark slug | "Belt mark: <title>", `summary`, `/celebrate/<id>` | never | no |
| `belt` | That award completes a belt | belt | "Four marks. <Next> belt tied on." (the count is the belt's), "<Belt> belt, <n> of <n> marks", `/celebrate/<id>` | never | no |
| `review_ready` | The worker stores a review | item id | "Review ready: <item title>", "<met> of <n> criteria", `/w/<id>` (writing) or `/story/<id>` (feedback) | each new review (upsert, unread again) | no |
| `story` | A first pass unlocks a story or feedback item (below) | item id | "<from name> sent you a message" (feedback: "<from name> sent you feedback"), the item title, `/story/<id>` | never | `story` |
| `quiz` | A first pass unlocks a quiz | item id | "Quiz ready: <title>", "<n> questions, about <est> minutes", `/quiz/<id>` | never | no |
| `check` | A `check.run` updates a ticket's or practice item's last check (3.8 ordering rule) | ticket id | "Ticket passed · <slug>", "Your fix survived the reboot." or "Check failed · <slug>", "<n> of <total> checks still red." ("Open the ticket to see the output." when the counts are unknown), `/t/<id>` | each newer check (upsert, unread again) | `check` |

- **Unlocking:** when a projection moves a role ticket from started to passed (its first pass), the
  same transaction finds the story, feedback and quiz items whose unlocking ticket (Today and Path,
  above) is that ticket: the items of its role after it and before the role's next ticket, or every
  item after it when it is the role's last ticket. For each one without an `item_completions` row it
  inserts the `story` or `quiz` item (`ON CONFLICT DO NOTHING`). Items placed before a role's first
  ticket are unlocked from the start and get none; they show as `between` on Today. Writing tasks get
  no inbox item (the canvas draws none). An item that a later catalog load places after a ticket the
  learner already passed is unlocked on read (`between`, `between_items`) but gets no inbox item or
  push: intended, the unlock event is the first pass and it is not replayed.
- **Never:** a streak, a reminder or a "you have not practiced" item. The `kind` CHECK lists the six
  kinds above, so adding one is a migration and a review. M6 adds the exam kinds the canvas draws
  ("Your Support L1 exam opens after your last ticket").
- **Routes,** cookie or bearer. `GET /v1/inbox?limit=20&before=<cursor>` (read budget, `no-store`;
  `limit` 1 to 50). Rows are ordered by `(updated_at, id)` descending, and a page is the rows strictly
  after the cursor in that order (`(updated_at, id) < (<t>, <id>)`), so ties never repeat or skip a row. An upsert (`check`, `review_ready`) moves its row to the top, so a
  walk already past it never shows it twice but can miss its new state until the next first page; read
  and read-all set `read_at` only and never touch `updated_at`, so reading never reorders the list.
  `updated_at` is written only by those upserts; the push worker's result write leaves it too. `next` is an opaque cursor, the unpadded base64url of
  `<updated_at as RFC 3339 with microseconds>|<id>` of the page's last row, null on the last page; a
  cursor that does not decode to that shape is `400 bad_request`, as is a bad `limit`:

```json
{"unread": 2, "next": null,
 "items": [{"id": "0194...", "kind": "check", "ref": "support-l1/perms-02",
            "title": "Ticket passed · perms-02", "body": "Your fix survived the reboot.",
            "url": "/t/support-l1/perms-02", "read": false, "at": "2026-12-02T10:42:00Z"}]}
```

  `GET /v1/inbox/{id}` (read budget, `no-store`) answers one item, plus `detail` for `mark`
  (`{"slug", "title", "summary", "belt", "held", "total"}`) and `belt` (`{"belt", "title",
  "next_belt"}`), which L7 and L8 draw. `held` is true when the learner has a `belt_awards` row for the
  mark (PR 21; before it was always false) and the mark's `total` is the count of `belt_marks` rows for
  its belt; `awards_mark.held` in the item view reads the same way. `held` is a boolean here: a page that
  shows "n of 4" reads the counts from `GET /v1/belt`. An id that is not a canonical UUID, an unknown id and another
  learner's id are the same `404 not_found`, on this route and on `POST /v1/inbox/{id}/read`.
  `POST /v1/inbox/{id}/read` and `POST /v1/inbox/read-all` answer `204` (the between-tickets budget);
  "Mark all read" is the second. Both have no body, and the app sends the JSON content type and
  `X-Dojo-Csrf` (Items API, above).
- **SSE:** every insert, upsert or read that may change the unread count sends `event: inbox`,
  `data: {}` at commit. It carries no count, so a message that arrives out of order can never show a
  stale number: the bell and the phone tab badge refetch `GET /v1/inbox?limit=1` (its `unread`),
  debounced by 500 ms, and the list when it is open; `ready` and `resync` refetch it too.

**Notifications and push (S3, W2, W3).** Decided 2026-11-27. Web Push with our own VAPID key, no
third-party service (section 1.1). The preference kinds are the canvas's S3 toggles, less one:
decided 2026-11-27, S3 has no "New story moment" email toggle, because no E-code sends one and a
toggle that does nothing is worse than none. The toggles that act in M4 are the two push ones,
"dojo check results" and "Story tickets"; the others are stored now and acted on by the milestone
named in the last column.

| Pref `kind` | Push | Email | Default | Sent in M4 |
|---|---|---|---|---|
| `check` ("dojo check results") | yes | no | on | push |
| `story` ("Story tickets") | yes | no | on | push |
| `role_passed` | yes | yes | on, on | E2 and the push of a pass (M6a PR 16) |
| `exam` ("Role exams") | yes | no | on | push of a Not yet, a void and a lost attempt (M6a PR 16) |
| `weekly` ("Weekly summary", E7) | no | yes | on | nothing; M9 |
| `news` ("Product news") | no | yes | off (2.9) | nothing in v1 |

- **Prefs:** `notification_prefs` holds one row per learner and kind the learner changed; a missing
  row is the default. `GET /v1/me/notifications` (read budget, `no-store`) answers `{"time_zone": "Europe/Madrid",
  "quiet_hours": {"from": "22:00", "to": "08:00"}, "prefs": [{"kind": "check", "push": true, "email":
  null}, ...]}` with every kind, `null` for a channel the kind does not have. `PUT
  /v1/me/notifications` takes `{"prefs": [{"kind", "push"?, "email"?}]}` (1 to 6 entries, booleans),
  upserts and answers like the `GET`; a channel the kind lacks, an unknown kind, a repeated kind, an
  entry that names neither channel, a non-boolean or an unknown field is `400 bad_request` and writes
  nothing; shared write budget. The entries are upserted in one transaction, only the kinds and channels
  sent: a missing channel (or a `null`) keeps what the row holds, so `{"kind": "role_passed", "email":
  false}` never resets `push`. `time_zone` in the answer is `"UTC"` while none is set. Cookie or bearer;
  a cookie write needs the CSRF header like the other writes (3.1). E1 and E8 are account mail and have no toggle. Quiet hours
  are fixed at 22:00 to 08:00 in the learner's zone, as the canvas says; there is no setting.
- **Zone:** `learners.time_zone`, an IANA name validated like the `tz` of 3.8 (at most 64 characters,
  not `Local`, accepted by Go and by Postgres), set by the push subscription below and by `PATCH
  /v1/me {"time_zone": "<name>"}` (`400 bad_request` otherwise; a `null` counts as absent, so a zone
  cannot be cleared; the body of `GET /v1/me` comes back); the app sends the browser's zone when it
  differs. Null means UTC. Go checks the shape and Postgres has the last word (`22023` is the same
  `400`), one check shared by the subscription and the `PATCH`.
- **Subscriptions,** cookie only (a bearer is `403 forbidden`, as on the stream). `GET /v1/push/key`
  (read budget, `no-store` like every GET of this section) answers `{"public_key": "<base64url, 65 bytes>"}`. `POST /v1/push/subscriptions` takes
  the browser's `PushSubscription` plus two fields: `{"endpoint", "keys": {"p256dh", "auth"},
  "device_label": "Safari on iPhone", "time_zone": "Europe/Madrid"}`; `p256dh` must decode to 65 bytes
  and `auth` to 16; `device_label` is 1 to 64 printable characters the page builds from the user
  agent. It sets `learners.time_zone`, deletes any row with the same `endpoint` (a browser belongs to
  whoever subscribed last on it) and inserts, keeping at most 10 per learner (the oldest goes), and
  answers `201 {"id"}`. `GET /v1/push/subscriptions` lists `{id, device_label, created_at,
  last_success_at}` for S3 "On this phone"; `DELETE /v1/push/subscriptions/{id}` ("Turn off on this
  phone", the page also calls `unsubscribe()`) answers `204` or `404 not_found`. Writes take the
  shared write budget. Errors: `400 bad_request`, `400 endpoint_not_allowed`.
- **Endpoint allowlist:** the API makes outbound requests to a URL the client chose, so the endpoint
  must be `https`, port 443 (explicit or implied), no userinfo, at most 1,024 characters, on a host
  that `DOJO_PUSH_ALLOWED_HOSTS` allows (default `fcm.googleapis.com`,
  `updates.push.services.mozilla.com`, `web.push.apple.com`, `*.notify.windows.com`). Hosts are
  compared lower-cased, without a trailing dot. A plain entry matches that host exactly. A `*.`
  entry matches one or more whole labels in front of its suffix (`wns2-db5p.notify.windows.com`),
  compared on label boundaries (`evilnotify.windows.com` does not match), and never the bare suffix
  (`notify.windows.com` does not match). An IP-literal host is refused at once, as a fast pre-check;
  the real guard is at connect time: the sender's dialer checks every resolved address in its
  `Control` hook as the connection is made, and refuses a private, loopback, link-local, multicast or
  unspecified one, so a name that resolves elsewhere between validation and send (DNS rebinding)
  still cannot reach our network. It follows no redirect and times out at 5 s. Locally
  `DOJO_PUSH_ALLOWED_ORIGINS` adds `http://fake-push:8080` and turns the dial guard off for that origin
  only; the API refuses to start in pre or pro with it set.
  Details decided in PR 28: the API stores the endpoint with its host normalized (lower case, no trailing dot,
  no `:443`), so two spellings of one endpoint are one row; a missing `endpoint` is `400 bad_request`, a
  present one the policy refuses is `400 endpoint_not_allowed`. `time_zone` and `device_label` are required
  on `POST`, `p256dh` must also be a valid P-256 point, base64url is strict and unpadded, and the browser's
  `expirationTime` field is accepted and ignored. Postgres has the last word on the zone name (a name Go
  accepts and it rejects is `400 bad_request`). One subscribe runs in one transaction under the learner's
  class-1 lock, which keeps the cap of 10 exact; two learners racing on one endpoint can collide on the unique
  index, so that transaction is rerun up to 3 times. `DOJO_PUSH_ALLOWED_HOSTS` is a comma list that replaces
  the default hosts. A request value (endpoint, label, zone, id) never reaches an error string or a log line:
  a failed request logs its route and, for a database error, the SQLSTATE.
- **Sending:** an inbox item of kind `check` or `story` is written with `push_state` pending; the
  others with `none`. A worker claims pending rows with the same lease statement as the review worker
  (on `inbox_items.push_next_at`, batch 20, every `DOJO_PUSH_INTERVAL_SECONDS`, default 5), then
  decides per row, reading the learner's prefs, zone and subscriptions: `skipped` when the pref is off,
  there is no subscription, it is quiet hours in the learner's zone (a skipped push is not sent later;
  the inbox keeps the item), the row is older than its TTL (1 hour for `check`, 12 hours for `story`),
  or, for `story`, another `story` item was pushed on the same local day (at most one a day). Else it
  sends to every subscription, in parallel, 5 s each. A `201` sets `last_success_at`; `404` or `410`
  deletes that subscription; `429`, `5xx` or a network error makes the row's attempt fail; any other
  `4xx` is logged and not retried. One success makes the row `sent` with `pushed_at`. A row gets at
  most 4 attempts: after a failed one `push_tries` grows by 1 and `push_next_at` moves by 1 min after
  the first, 5 min after the second, 30 min after the third; a failed fourth sets `failed`. The result
  write is guarded by the row's `updated_at`, so a newer `check` upsert that reset the row is never
  marked sent.
  Details decided in PR 30 (`check` rows; `story` joined in PR 31, below): `DOJO_PUSH_INTERVAL_SECONDS` is 1 to 3600 (default 5, the integration
  stack sets 3600 and the tests run the worker in process); the batch of 20 is a constant. The lease also
  filters on the kinds the worker handles. The TTL age is measured by the database (`now() - updated_at`),
  so one clock decides it; the quiet-hours clock is injectable. A learner whose plan cannot be read leaves
  the row to its lease. A row whose subscriptions all answered 404 or 410 is `skipped` (nothing is left to
  deliver to, as with no subscription); one whose attempts were refused with another `4xx` and none
  delivered or failed transiently is `failed` at once with `push_tries` raised by 1; a transient failure on
  any subscription with none delivered counts as a failed attempt. The result write never touches
  `updated_at`, so the inbox order does not move. The message `TTL` is the kind's fixed TTL (3600 for
  `check`); a payload over 3,000 bytes has its body halved until it fits. Logs carry constant messages, the
  kind, the state, an HTTP status or an SQLSTATE, never an endpoint, id or learner text.
  Details decided in PR 31 (`story`): the worker claims `check` and `story` rows. A `story` row goes through the
  same `prepare` (TTL, pref, subscription, quiet hours, payload) and `send` steps as a `check`, but the send sits
  inside the class-6 transaction. The skip rules that need no send run before the lock, so a skipped row never
  takes it. "The same local day" is the learner's calendar day from local midnight to the next (23 or 25 hours on
  a clock change; a null or unloadable zone is UTC), the same zone as the quiet hours. Inside the lock the worker
  asks whether another `story` row of the learner has `pushed_at` in that day; if so the row is `skipped` and is
  not sent later. A story's `pushed_at` is written from the worker's clock (a `check`'s stays the database's
  `now()`), so the day rule and the injectable clock read one clock. A row whose lock is held has its lease moved
  to now plus 5 s and nothing is written; if the lease move fails the original 5-minute lease is the wait. The
  transaction holds one pool connection through the sends (5 s per subscription, in parallel), so the sends stay
  bounded and a learner has at most one such transaction at a time. If the send succeeds but the commit fails,
  the row stays `pending` and is sent again when its lease ends (at least once, like the email outbox). Clock
  skew between tasks only moves a story across local midnight by that skew, accepted.
- **One story a day, under a lock:** two tasks could otherwise each claim one of a learner's story
  rows and both send. So a `story` row is handled in one transaction that first takes
  `pg_try_advisory_xact_lock(6, hashtext(learner_id::text))` (class 6, the learner's story push, added
  to the registry of 3.8); when another task holds it, the row's lease is moved to now plus 5 s and the
  worker goes on. Inside that transaction it rechecks the one-a-day rule against the other `story`
  rows' `pushed_at`, then sends and writes the result before it commits, so a learner's story rows are
  sent one at a time. The transaction holds only the advisory lock and the claimed row (no other row
  lock) for at most the 5 s of the parallel sends. `check` rows take no lock.
- **The message:** RFC 8030 `POST` with `TTL`, `Urgency: normal` and a `Topic` (the first 32
  characters of the base64url sha256 of `kind:ref`, so a newer check replaces an undelivered older one),
  the payload encrypted per RFC 8291 (`aes128gcm`, one record) and the VAPID header of RFC 8292
  (`Authorization: vapid t=<ES256 JWT>, k=<public key>`, `aud` the endpoint's origin, `exp` 12 hours,
  `sub` `mailto:hello@<DOJO_EMAIL_DOMAIN>`). The payload is `{"title", "body", "url"}` from the inbox
  row, at most 3,000 bytes; the service worker shows it with the target URL as `tag` (the payload carries no `kind`, and the url names the ticket or item, so a newer notification about it replaces the older one) and opens `/app<url>` on
  a click (W3: "every notification opens the screen it talks about").
- **Keys and code:** `DOJO_VAPID_PRIVATE_KEY` is a base64url P-256 private scalar, required in pre
  and pro, a fixed test value in `.env.example`; the public key is derived from it. In pre and pro the
  API refuses to start without a valid key or with the `.env.example` value, which the binary knows
  as a constant. Rotating the key invalidates every subscription, since a subscription is bound to the
  key it was made with: the rotation runs a one-off `DELETE FROM push_subscriptions` with the migration
  role, and on the next visit the app, seeing `Notification.permission` granted while its endpoint is
  not in `GET /v1/push/subscriptions` or its subscription's `applicationServerKey` differs from
  `GET /v1/push/key`, calls `unsubscribe()` and subscribes again with the new key, with no new prompt. `internal/webpush` implements the encryption and the JWT with the
  standard library only (`crypto/ecdh`, `crypto/ecdsa`, `crypto/hkdf`, `crypto/aes`, `crypto/cipher`),
  tested with the RFC 8291 appendix vector: no new dependency (section 1.2).
- **`fake-push`** is ours, like the fake GitHub (`cmd/fake-push`, a compose service on the internal
  network): `POST /push/{token}` records headers and body and answers `201`, `POST /_fake/gone/{token}`
  makes that endpoint answer `410`, `GET /_fake/pushes/{token}` lists what arrived. The integration
  test plays the browser: it makes its own P-256 key and auth secret, subscribes with
  `http://fake-push:8080/push/<token>`, posts a failing `check.run`, then reads the record, checks the
  JWT against `GET /v1/push/key` and decrypts the payload with its own key.

**S4 Your AI.** The config blocks are static text in the app (`app/src/lib/mcpConfig.ts`), one tab per
tool (Claude, VS Code, Cursor, as the canvas tabs), each with a copy control, all running
`dojo mcp` over stdio. This section does not fix the snippet shapes: the tools differ in file name
and top-level key, and the S4 PR writes each snippet from that tool's current documentation and links
the page it checked in the PR. "Test the connection" adds no route and no event type: it is a new
`dojo doctor` check, `mcp`, group `advisory` (never gating O3 or O4), reported in the `doctor.run`
event of 3.9 and stored in `doctor_results`.

- **How the CLI knows:** `dojo mcp` writes `DOJO_HOME/mcp-seen.json` (0600, atomic) on every
  `initialize`, holding `clientInfo.name` (printable ASCII, cut to 40 characters, `unknown` when
  absent) and the time. `dojo doctor` reports `ok` "Your AI connected: <client>, <date>" when that file
  is less than 30 days old, else `warn` "No AI has connected to dojo mcp yet" with the fix "Add the
  config from Settings > Your AI, restart your AI, then run dojo doctor again".
- **Code change:** `"mcp": "advisory"` joins the id registry in `internal/server/repo/doctor.go` (a
  `doctor.run` from an older API refuses the unknown id with `400`, so this API change ships before
  the CLI change). S4 reads the row from `checks` in `GET /v1/onboarding` and patches it on
  `event: doctor`; the button says "Run dojo doctor in your terminal after your AI has started" and
  shows "Waiting" until the row is newer than the click.

**PWA (W1 to W5).** Decided 2026-11-27: a hand-written service worker in `app/`, no new dependency
and no Vite plugin.

- **Files:** `app/public/manifest.webmanifest` (name "Dojo", `start_url` `/app/today`, `scope`
  `/app/`, `display` standalone, the AppIcons board's 192, 512 and maskable icons under
  `app/public/icons/`), `app/public/sw.js`, `app/public/offline.html`. `main.tsx` registers
  `/app/sw.js` with scope `/app/` in production builds only. Caddy serves `/app/sw.js` with
  `Cache-Control: no-cache` and never answers it with the SPA fallback.
- **Shell:** on install the worker fetches `/app/index.html`, caches it and every `/app/assets/` URL
  it references, plus `offline.html`. Navigations are network first, refreshing the cached
  `index.html`, and fall back to it, then to `offline.html` (W4) when nothing is cached.
  `/app/assets/*` is cache first: the names are content hashed. The cache name carries a version
  constant bumped when the worker's own logic changes; activation deletes other versions.
- **Data:** network first for `GET /v1/me`, `GET /v1/today` and `GET /v1/tickets/{id}` (not the
  bundle), keeping the last good answer of the first two and of the last 3 tickets. Offline, the cached
  copy comes back with `X-Dojo-Offline: 1`, and the page shows the W4 banner and the current ticket
  with its opened written hints, and disables every write and "Ask Carmen". Nothing else is cached;
  `/v1/stream` and every write go straight to the network. There is no offline write queue on the web:
  the CLI queues its own events (2.10). A `401` from any route deletes the data cache, and sign-out and
  account deletion post `{"type": "clear"}` to the worker first, so no learner data stays on a shared
  device. Web sign-out also deletes this browser's push row and unsubscribes the browser
  first (best effort), so a shared device stops getting the learner's pushes. The whole cleanup is capped at
  3 s (the row delete is aborted at the cap), and the logout request always follows. Residual gap: a session
  that expires or is revoked without an explicit sign-out keeps its push row, so the server still sends that
  learner's notifications to the browser; tracked in a follow-up issue.
- **W1 install sheet:** on a phone-width screen not already standalone, once the learner has a first
  pass; "Not now" is remembered 30 days (local storage). Android and desktop Chrome use
  `beforeinstallprompt`; iPhone gets the Share, Add to Home Screen line.
- **W2 notification ask:** the first time a `progress` event shows `check_count` rising while the app
  is visible, never on a first visit, asked once (local storage). "Notify me" calls
  `Notification.requestPermission()`, `pushManager.subscribe()` with the key from `GET /v1/push/key`,
  then `POST /v1/push/subscriptions`. A denied permission makes S3 explain how to turn it on.
- **W3:** the texts are the inbox rows above.
- **W5 Today on the phone:** the lab state, a list of recent check runs and "Got two minutes?" (the
  unlocked, not-done `between_items`, up to three, and the `next` ticket to read ahead), with no peer
  message and no run numbers. `GET /v1/checks` (read budget, `no-store`) answers the learner's last 10
  `check.run` events, newest first, from `events` (no output, which `events` never keeps); `passed`
  and `total` are null when the CLI sent neither (3.8), and `title` is null for an item no longer in
  the catalog. `at` is the server time, and equal times order by event id, newest first. An empty list answers
  `{"checks": []}`. Migration 00031 adds the partial index it reads.

```json
{"checks": [{"item_id": "support-l1/perms-03", "title": "Fix the shared folder", "result": "fail",
             "passed": 2, "total": 3, "duration_ms": 72000, "at": "2026-12-02T10:41:00Z"},
            {"item_id": "support-l1/sudo-01", "title": "Give Ada sudo", "result": "pass",
             "passed": null, "total": null, "duration_ms": 65000, "at": "2026-12-01T19:02:00Z"}]}
```

**Routes, limits and errors.** M4 adds one budget: the between-tickets writes, 60 a minute per
learner across routes and devices, taken after authentication like the others (3.1). Autosave at most
every 10 s and one answer per click stay far under it.

| Route | Credential | Budget | Answer | New errors |
|---|---|---|---|---|
| `GET /v1/practice` | cookie or bearer | reads (120) | `200` | |
| `GET /v1/belt` | cookie or bearer | reads | `200` | |
| `GET /v1/items/{id}` | cookie or bearer | reads | `200` | `404 not_found` |
| `PUT /v1/items/{id}/draft` | cookie or bearer | between (60) | `200 {"draft_saved_at"}` | `404 not_found`, `400 bad_request` |
| `POST /v1/items/{id}/submit` | cookie or bearer | between | `200 {"item", "awarded"}` | `404 not_found`, `400 bad_request` |
| `POST /v1/items/{id}/answers` | cookie or bearer | between | `200` | `404 not_found`, `400 bad_request` |
| `POST /v1/items/{id}/choice` | cookie or bearer | between | `200 {"chosen"}` | `400 bad_request`, `404 not_found`, `409 already_chosen` |
| `GET /v1/belt` | cookie or bearer | reads | `200` | |
| `GET /v1/checks` | cookie or bearer | reads | `200` | |
| `GET /v1/inbox`, `GET /v1/inbox/{id}` | cookie or bearer | reads | `200` | `400 bad_request`, `404 not_found` |
| `POST /v1/inbox/{id}/read`, `POST /v1/inbox/read-all` | cookie or bearer | between | `204` | `404 not_found` |
| `GET /v1/me/notifications` | cookie or bearer | reads | `200` | |
| `PUT /v1/me/notifications` | cookie or bearer | writes (10) | `200` | `400 bad_request` |
| `PATCH /v1/me` with `time_zone` | as 3.1 | writes | `200` | `400 bad_request` |
| `GET /v1/push/key`, `GET /v1/push/subscriptions` | cookie only | reads | `200` | `403 forbidden` |
| `POST /v1/push/subscriptions` | cookie only | writes | `201 {"id"}` | `403 forbidden`, `400 bad_request`, `400 endpoint_not_allowed` |
| `DELETE /v1/push/subscriptions/{id}` | cookie only | writes | `204` | `403 forbidden`, `404 not_found` |

Plus the hidden cap of 20 reviews a day, which never answers an error: the review goes `capped`.

**SSE events added.** All sent with `pg_notify` on the learner's channel with an `event` key, at
commit (3.8, 3.9); a page ignores a name it does not know.

| Event | Data | Sent when | The page |
|---|---|---|---|
| `item` | `{"item_id", "kind"}` | a new `item_completions` row | refetches Today or Path (debounced 500 ms) and the open item |
| `review` | `{"item_id", "review_state"}` | the worker writes `done`, `capped` or `failed` | refetches the open L9 or L4 item |
| `inbox` | `{}` (no count) | an insert, upsert or read that may change the unread count | refetches the unread count (debounced 500 ms) and the open list |

**Deleting an account.** Every new learner table has `learner_id` with `ON DELETE CASCADE`
(`item_completions`, `quiz_answers`, `story_choices`, `written_work`, `belt_awards`, `inbox_items`,
`push_subscriptions`, `notification_prefs`), so `delete_learner` (3.5) needs no change. `ai_reviews`
is the exception, decided: `learner_id` is `ON DELETE SET NULL`, because what remains (item id,
model, tokens, outcome, time) is not personal and the month's spend estimate needs it; it is pruned
after 12 months. A review or push in flight when the learner is deleted writes nothing: the guarded
updates find no row, and the `ai_reviews` insert reads `learner_id` through a subselect. A push already
handed to the push service cannot be recalled. The browser's caches go with the `clear` message above.

**Tables and migrations.** Each migration states its grants (3.7); every new learner table has
`org_id`, `created_at`, `updated_at`. `item_id` references `catalog_items (id)` with no cascade, so a
catalog load cannot drop an item with learner rows. The numbers are the plan: PRs in parallel lanes
merge in migration order, and a PR whose number is lower than one already on `main` renumbers to the
next free one before it merges (goose refuses an older version after a newer one).

| Migration | Change | `dojo_api` | `dojo_admin` |
|---|---|---|---|
| 00025 (PR 3) | `catalog_items.payload` (jsonb, an object of at most 64 KB) and `catalog_items.difficulty` (`easy`, `medium`, `hard` or null, set only on practice) with CHECKs: `payload` present exactly when `kind` is writing, quiz, story or feedback; `awards_mark` only on writing and feedback; `(role_id IS NULL) = (kind = 'practice')`; a practice item complete like a ticket (`brief`, `hints` and the bundle columns not null). `belt_marks (id, slug unique, belt, title, summary, position)`, CHECKs on `belt` (the seven) and the lengths, unique `(belt, position)` deferrable. `catalog_items.awards_mark` references `belt_marks (slug)`. `item_completions (learner_id, item_id, completed_at)`, primary key on the first two | `belt_marks`: `SELECT`; `item_completions`: `SELECT`, `INSERT (org_id, learner_id, item_id)`; `payload` is covered by the table `SELECT` of 00012 | `SELECT` on `belt_marks` and `item_completions` (A2 progress) |
| 00026 (PR 7) | `quiz_answers (learner_id, item_id, question_id, first_choice, first_correct, first_at, last_choice, last_correct, last_at)`, primary key on the first three, choices 0 to 4; `story_choices (learner_id, item_id, choice_id, chosen_at)`, primary key on the first two | `quiz_answers`: `SELECT`, `INSERT (org_id, learner_id, item_id, question_id, first_choice, first_correct, first_at, last_choice, last_correct, last_at)`, `UPDATE (updated_at, last_choice, last_correct, last_at)` (the first answer cannot change); `story_choices`: `SELECT`, `INSERT (org_id, learner_id, item_id, choice_id)`, no `UPDATE` | none (learner answers) |
| 00027 (PR 15) | `system_flags (key primary key, value jsonb, updated_at)`, no org, seeded `ai_reviews_enabled = true`. `written_work (learner_id, item_id, draft, draft_saved_at, body, first_submitted_at, submitted_at, submit_count, review_state, review, review_tries, review_next_at, reviewed_at)`, primary key on the first two, `review_state` CHECK (`pending`, `done`, `capped`, `failed`, or null), `draft` and `body` at most 4,000 characters, a partial index on `review_next_at` where `review_state = 'pending'`. `ai_reviews (id, learner_id` `ON DELETE SET NULL`, `item_id` with no foreign key like `ticket_reports`, `submit_count, model, tokens_in, tokens_out, outcome` (`ok`, `invalid`, `error`)`)`, index on `(learner_id, created_at)`. `prune_ai_reviews()`, fixed 12 months, `EXECUTE` revoked from everyone, called from `db/jobs/nightly.sql` | `system_flags`: `SELECT`; `written_work`: `SELECT`, `INSERT (org_id, learner_id, item_id, draft, draft_saved_at, body, first_submitted_at, submitted_at, submit_count, review_state, review_next_at)`, `UPDATE (updated_at, draft, draft_saved_at, body, first_submitted_at, submitted_at, submit_count, review_state, review, review_tries, review_next_at, reviewed_at)`; `ai_reviews`: `SELECT`, `INSERT (org_id, learner_id, item_id, submit_count, model, tokens_in, tokens_out, outcome)` | `SELECT` on `system_flags` (its `UPDATE` comes with A3 in M5b); none on the other two |
| 00028 (PR 17) | `inbox_items (id, learner_id, kind, ref, title, body, url, read_at, push_state, push_tries, push_next_at, pushed_at)`, unique `(learner_id, kind, ref)`, `kind` CHECK (the six), `push_state` CHECK (`none`, `pending`, `sent`, `skipped`, `failed`), `url` a same-origin path (starts with one `/`, no `//` prefix, no backslash, no control characters), length CHECKs; indexes on `(learner_id, updated_at DESC, id DESC)` (the keyset order of `GET /v1/inbox`), a partial one on `push_next_at` where `push_state = 'pending'` and a partial one on `learner_id` where `read_at IS NULL` | `SELECT`, `INSERT (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at)`, `UPDATE (updated_at, title, body, url, read_at, push_state, push_tries, push_next_at, pushed_at)`, no `DELETE` | none |
| 00029 (PR 21) | `belt_awards (learner_id, mark_id, source_item_id, awarded_at)`, primary key on the first two, `mark_id` references `belt_marks (id)` with no cascade (the load refuses to drop a held mark), `source_item_id` with no foreign key | `SELECT`, `INSERT (org_id, learner_id, mark_id, source_item_id)` | `SELECT` |
| 00030 (PR 28) | `learners.time_zone` (text, 1 to 64 characters, null). `push_subscriptions (id, learner_id, endpoint unique, p256dh, auth, device_label, last_success_at)` with CHECKs: `endpoint` 1 to 1,024 characters starting with `https://` or `http://` (the local stub; the API's allowlist is the real rule), `p256dh` exactly 87 and `auth` exactly 22 characters of `[A-Za-z0-9_-]` (unpadded base64url of 65 and 16 bytes), `device_label` 1 to 64 characters. `notification_prefs (learner_id, kind, push, email)`, primary key on the first two, `kind` CHECK (the six), a CHECK that `push` is null for `weekly` and `news` and `email` is null for `check`, `story` and `exam` | `learners`: `UPDATE (time_zone)`; `push_subscriptions`: `SELECT`, `INSERT (org_id, learner_id, endpoint, p256dh, auth, device_label)`, `UPDATE (updated_at, last_success_at)`, `DELETE`; `notification_prefs`: `SELECT`, `INSERT (org_id, learner_id, kind, push, email)`, `UPDATE (updated_at, push, email)` | none |
| 00031 (PR 36) | `CREATE INDEX events_check_runs_idx ON events (learner_id, at DESC) WHERE type = 'check.run'` | none new | none new |

No migration changes `events_type_check`: M4 adds no event type (`mcp` rides on `doctor.run`). Section
3.3 carries the column lists; the grants test (M1) covers each new table and column, including the
refused `UPDATE` of `quiz_answers.first_choice` and of `story_choices`.

**Build order.** Small PRs, one concern each, under about 300 lines of code where possible, tests and
docs in each. The catalog PRs (1 to 4) go first, except that PRs 27, 33, 36 and 38 need none of
them (PR 14 needs only the decoders of PR 1); after PR 4 the lanes run in parallel (the dependencies are in the last column). The repo's "one PR open at a time" rule (CLAUDE.md) is relaxed to one open PR per lane
for M4.

| PR | Lane | Concern | Needs |
|---|---|---|---|
| 1 | catalog | `internal/catalog`: the four kind-file decoders and their field rules, the reserved action slugs | |
| 2 | catalog | `internal/catalog`: practice tickets (with `difficulty`), `marks`, the fixed belts, the cross-file checks in `catalog.Load`; CLI validate | 1 |
| 3 | catalog | Migration 00025 (columns, CHECKs, `belt_marks`, `item_completions`, grants and their test); updates the practice rows of `catalog_tables_integration_test.go` | |
| 4 | catalog | The load: the upsert for every kind, practice positions, marks, drop and kind-change refusals over every kind; `GET /v1/catalog` adds `marks` | 2, 3 |
| 5 | practice | Practice through the API: the kind filters (events, ticket view, reports, activity), `GET /v1/practice` | 4 |
| 6 | practice | R6 Practice page with chips | 5 |
| 7 | items | Migration 00026; the items dispatcher (segment count) and `GET /v1/items/{id}` for quiz and story | 4 |
| 8 | items | `POST .../answers` under the class-1 lock, completion, the between-tickets budget, `event: item` | 7 |
| 9 | items | `POST .../choice` | 8 |
| 10 | today | The unlocking rule, Today `between` and Path `between_items` | 4 |
| 11 | items | L11 quiz page (question, answered, done) | 8 |
| 12 | items | L4 story page | 9 |
| 13 | today | Today and Path UI for between items | 10 |
| 14 | reviews | `internal/ai`: the review interface, `normalize`, strict reply validation, token caps, the stand-in | 1 (no database) |
| 15 | reviews | Migration 00027 (`system_flags`, `written_work`, `ai_reviews`, `prune_ai_reviews()`); writing and feedback in `GET /v1/items/{id}`; `PUT .../draft` | 8 |
| 16 | reviews | `POST .../submit`: completion, the daily cap, the paused state | 14, 15 |
| 17 | inbox | Migration 00028; `GET /v1/inbox` (keyset paging), `GET /v1/inbox/{id}`, read and read-all, `event: inbox` | 8 |
| 18 | inbox | `check` items from the events projection | 17 |
| 19 | inbox | `story` and `quiz` unlock items on a first pass | 10, 17 |
| 20 | reviews | The review worker (lease, attempts, guarded write, `review_ready` item, `event: review`) | 16, 17 |
| 21 | inbox | Migration 00029; mark award on submit, `mark` and `belt` items, `awarded` | 16, 17 |
| 22 | inbox | `GET /v1/belt` | 21 |
| 23 | inbox | N1: bell dropdown and phone `/inbox` | 17 |
| 24 | inbox | L7 and L8 at `/celebrate/*` | 21, 22, 23 |
| 25 | reviews | L9 writing page (autosave, review states) | 16, 20 |
| 26 | reviews | The feedback reply on L4 | 12, 25 |
| 27 | push | `internal/webpush` (RFC 8291, VAPID, test vectors) and the `fake-push` service | |
| 28 | push | Migration 00030; `GET /v1/push/key`, subscriptions, the allowlist and the dial guard | 27 |
| 29 | push | Prefs routes and `time_zone` on `PATCH /v1/me` | 28 |
| 30 | push | The push worker for `check` rows (lease, prefs, quiet hours, attempts, gone endpoints) | 18, 29 |
| 31 | push | `story` rows under the class-6 lock, one a day | 19, 30 |
| 32 | push | S3 Notifications page | 29 |
| 33 | pwa | Manifest, icons, `sw.js` shell, `offline.html`, Caddy headers | |
| 34 | pwa | The data cache and its clearing (W4) | 33 |
| 35 | pwa | W1 install sheet and W2 notification ask (with the re-subscribe on a key change) | 28, 33 |
| 36 | pwa | Migration 00031; `GET /v1/checks` | |
| 37 | pwa | W5 Today on the phone | 10, 36 |
| 38 | your-ai | The `mcp` id in the API registry | |
| 39 | your-ai | The CLI marker in `dojo mcp` and the `mcp` doctor check | 38 |
| 40 | your-ai | S4 Your AI page | 39 |
| 41 | reviews | The Bedrock implementation of the adapter; it may move to M0b with the other AWS steps (section 8) without blocking M4, since compose and tests use the stand-in | 14 |

### 3.11 Runner and pool contracts (M5a)

Decided 2026-11-30 (PR 0 of M5a). Same rule as 3.8 to 3.10: later milestones add fields, states and
event names and do not rewrite these. Everything is checked by integration tests on the local stack
(section 1.7): the real runner, the real container backend on the Docker socket, real mTLS, no mocks.
Migrations are numbered from 00032. Every new API route answers errors as `{"error": "<code>"}` with
the usual `401 unauthenticated`, `403 account_suspended`, `403 csrf_rejected`, `429 rate_limited` with
`Retry-After` and `500 server_error`; only the new codes are listed. A write takes the cookie with the
CSRF headers or the bearer, as in 3.9 and 3.10.

**What M5a builds, and what it does not.** M5a builds the runner, the container backend, the warm
pool, the machine lifecycle, the queue behind the machine ceilings, the start rate limits and H1 (web
and CLI). It builds **only the container backend**. The `ec2` backend, the Packer AMI and the first
isolation test on real EC2 are M0b work (order note of section 8): the `Backend` interface below is
the seam they slot into, and nothing above it knows which backend runs. The SSH gateway, the browser
terminal, `dojo ssh` and `dojo check` on hosted machines, `hosted_sessions`, idle stop, hosted hours
and quotas, E4 and operator A3 are M5b. M5a is done when a learner with `hosted_default` (or
`dojo start --hosted`, or the start button on the web) asks for a hosted lab and: the API rate-limits
and ceiling-checks the start, queues it when a ceiling is hit (position = rank by `queued_at`), the
runner takes a warm machine from the pool or creates one, runs the ticket's `setup.sh` over SSH with
its own key, authorizes the learner's public key for that machine only, H1 (web and CLI) shows the
four steps live, stop and the lifetime cap end the machine, and the pool refills.

**Hosted stays closed to learners until M5b.** A ready machine that the learner cannot reach is a
dead end, and copy that promises a terminal "later" is not something a learner should read. So M5a
puts the whole flow behind a new flag, `system_flags.hosted_labs_open`, seeded `false`. While it is
false, learners see exactly what they see today (the 3.9 "Hosted labs are coming soon" copy in the
CLI, O3 and O5), `POST /v1/labs` answers `403 hosted_closed`, and nothing starts. Integration tests
and developers turn it on with the migration role (`make flag KEY=hosted_labs_open VALUE=true` on the
dev stack, PR 22). M5b opens it through A3 once the terminal works, so the first learner who sees a
ready machine can also use it. The ready state is drawn and tested in M5a, so M5b only adds the
terminal next to it.

**Rulings.** Each one is a decision of this section, with its reason.

| # | Ruling | Why |
|---|---|---|
| R1 | The API orchestrates; the runner executes. The API holds every machine's state in `machines`, decides the pool size, admits the queue and calls the runner one step at a time. The runner keeps no state across restarts and never calls the API. | One source of truth for who owns what (the database), and ADR 0001.4 (the API drives the runner, the runner never reads our database). A runner restart loses nothing. Section 1.1's "pool kept by the runner" now means the runner hosts the pool; the API sizes it. |
| R2 | The runner API is synchronous, one call per step (create, assign, setup, keys, destroy), each idempotent by machine id. The API writes the step to the row between calls. | Real progress for H1 without a second channel, mTLS stays one-way (API to runner), and a crashed API task is recovered by the next lease holder. |
| R3 | An assignment interrupted during `setup` or `key`, or hit by a runner error at any step, is never resumed: the worker destroys the instance, then gives the row a new `runner_id` and starts again from step `machine` (the restart sequence below). Interrupted `machine` or `boot` steps are resumed (create is idempotent by `runner_id`). | `setup.sh` is not idempotent, and a half-broken machine is worse than a slower start. |
| R4 | The CLI sends no lab events for a hosted lab. The API writes `ticket.started` (lab `hosted`), `lab.started`, `lab.failed` and `lab.stopped` itself with server-made ids, through the 3.8 projection. | A web start and a CLI start give the same progress, L3 and Today work unchanged, and the API is the only party that knows the machine's state. |
| R5 | One active hosted lab per learner. A start for the same ticket returns the active lab; a different ticket is `409 lab_open`. | Same model as the single local lab, and it bounds what one account can hold. |
| R6 | Every lab machine has a hard lifetime of 90 minutes from `ready_at` in M5a, on every plan. | The free session cap of 1.3; plans do not exist before M8, which may lengthen it for Supporters. Idle stop needs terminal activity and is M5b. |
| R7 | The runner enforces its own backstop: it destroys any lab instance created more than 3 hours ago, whatever the API says. The invariant is warm lifetime (1 h) + preparing cap (10 min) + lab cap (90 min) + margin (20 min) = 3 h, and the API claims only a warm machine whose `expires_at` is still ahead. | The hard cap of 1.3 must hold when the API or the database is down, and the oldest legal lab (a warm machine claimed at 59 minutes) must never be reaped while its learner is inside. The runner cannot know assignment time (Docker labels are immutable), so it keys on creation and the warm lifetime is short instead. A unit test asserts the sum against the constants, and a reaper test with an injected clock keeps a 2 h 39 min instance and destroys a 3 h 1 min one. |
| R8 | `max_free_lab_machines` applies to every lab machine in M5a. | Every learner is on the free plan until M8, which makes the ceiling free-only. Exam slots (M6a) are reserved outside it. |
| R9 | The setup step sends `setup.sh` only (bytes read by the API from the verified bundle), piped to `bash -s` as root, like a local lab. `files/` is not copied, as in a local lab today. | Hosted and local labs run a ticket the same way; whichever later PR copies `files/` into local labs does it for hosted ones too. The runner needs no object store access. |
| R10 | The learner's key comes from the CLI on `dojo start`, is stored on the calling CLI token, and a web start uses the newest token's key. No key on file is not an error: the `key` step is `skipped`. | The web has no key; the browser terminal (M5b) does not need one; `cli_tokens.ssh_public_key` was planned anyway (3.3) and moves here from the exam milestone. |
| R11 | Each machine container gets its own internal Docker network, shared only with the runner. | One shared internal network would let machines reach each other; `enable_icc=false` would also cut the runner off. |
| R12 | Machine SSH host keys are derived per machine from a runner secret (HKDF-SHA256 to an Ed25519 seed: secret = the 32-byte runner seed, no salt, info = `"dojo machine ssh host key v1:" + runner_id`, 32 bytes out) and pinned by the runner. | No trust on first use, nothing to store, and a runner restart still verifies every machine. A learner who reads their own machine's host key learns nothing about another. |
| R13 | The container backend talks to the Docker Engine API through a small client of our own over the Unix socket, limited to the calls listed below, with every request body built by our code from validated values. | The official client pulls dozens of modules for about ten endpoints (1.2 supply chain), and an allowlist in code is the only way to keep the socket's power narrow. |
| R14 | Machine containers and their networks and volumes carry the label `dojo.scope=<compose project>`; the runner lists and reaps only its own scope, and `make test-integration` and `make down` remove what carries their scope. | Containers made through the socket are not part of the compose project, so `compose down -v` would leave them behind, and parallel lanes (`IT_PROJECT=dojo-it-<lane>`) must not touch each other's machines. |
| R15 | Start rate limits stay in memory per API task, like every other budget. | The ceilings, the queue and the one-lab rule are global (Postgres) and are what protects the pool; the per-task limits only slow a single client. This answers the "revisit at M5a" of 3.8: shared counters come only when the API runs more than one task (M0b sizing). |
| R16 | Admission and pool sizing take the new advisory lock class 4, `(4, 0)`; the reconciler takes `(4, 1)`. No transaction holds class 4 and class 1 together. | One serialization point makes the ceiling count exact; keeping it apart from the progress lock rules out a deadlock with the events projection. |
| R17 | `hosted_sessions` and `machines.last_activity_at` are created in M5b, `machines.attempt_id` in M6a. | Columns arrive with the milestone that first writes them (3.3). Section 8 listed `hosted_sessions` under M5a; it opens when the terminal first opens (1.3), which is M5b. |
| R18 | systemd runs with `SecurityOpt: ["writable-cgroups=true"]` on top of the reduced capability set, with no `SYS_ADMIN` and never privileged. The runner re-applies each machine's memory, pids and CPU limits every 10 s, and at startup a probe container reads its own `pids.max` (a numeric value is the positive control), then tries to write it: a failed write means the limits are bound (judged by exit status, not by the shell's error text, which differs between shells); an accepted write (cgroup2 without `nsdelegate`) or an inconclusive probe (missing or non-numeric file, a missing shell, a killed probe) logs a warning, or refuses to start when `DOJO_RUNNER_REQUIRE_BOUND_LIMITS=true`. That variable is forwarded in `compose.yaml` (default `false` locally) accepts only `true` or `false` (anything else stops the runner), and is meant to default to on outside `DOJO_ENV=local` once the runner runs anywhere else. This is a local, development-only design. | The spike below: without the option the cgroup2 mount is read-only and systemd exits; with it systemd reaches `running`. The cost is that root inside can lift its own container's limits on a host whose cgroup2 has no `nsdelegate` (Docker Desktop has none); the re-apply is a repeating mitigation, not a bound (root can lift them again after each pass), acceptable only because this stack never holds real learners (`DOJO_ENV=local`, `hosted_labs_open` false). |
| R19 | A learner's lab row is never a pool row. A pool machine is a separate row; admission moves its instance into the learner's row (`runner_id`, `instance_id`, `private_ip`) and ends the pool row as `destroyed` (`absorbed`). | `lab.id` stays the same from `POST` to the end (H1 follows one id), a queued row turns into the running lab in place, and the R5 unique index never sees two rows for one learner. |
| R20 | A machine reaches `failed` or `destroyed` only after its instance is gone, except a pool row ending `absorbed` (R19), whose ids move to the learner's row in the same transaction. Every ending goes through `stopping` with its `end_reason` set; the destroy then writes the final state. | `stopping` counts against the ceiling, so a failed machine whose destroy did not run yet can never let the pool exceed `max_concurrent_machines`. |
| R21 | The runner's mTLS listener binds only to its address on the compose `runner` network, found at start, never a wildcard. | The runner joins every machine network; the spike showed a machine reaching a wildcard listener through its own network. |
| R22 | Machine networks take explicit `/29` subnets from a dedicated pool, `10.213.0.0/16`. A taken subnet is refused with `403 Pool overlaps` (not 409). | Docker's default address pools hold a few dozen networks per daemon; parallel integration lanes would run out. A `/29` holds the gateway, the runner and the machine. |

**Pieces.**

| Piece | Where | What it does |
|---|---|---|
| Runner binary | `cmd/dojo-runner` | `dojo-runner serve` (the mTLS API, the reaper), `dojo-runner certs -dir D` (the one-off local CA job), `dojo-runner healthcheck`. Config: `DOJO_ENV`, `DOJO_RUNNER_BACKEND` (default `container`), `DOJO_SCOPE` (the `dojo.scope` value, the compose project), `DOJO_RUNNER_PORT` (default 8443). `GET /v1/health` is also served in plain HTTP on a loopback-only listener (`127.0.0.1`, `DOJO_RUNNER_HEALTH_PORT`, default 8444) that carries no other route; `healthcheck` calls it, so the compose healthcheck needs no client certificate and nothing outside the runner's own network namespace can reach it. |
| Backend interface | `internal/runner/backend` | The interface below and its types; no Docker or AWS import. |
| Container backend | `internal/runner/container` | The Engine API client and the `Backend` implementation for compose. Refuses to start unless `DOJO_ENV=local`. |
| Control SSH | `internal/runner/control` | SSH exec with the runner's key and the pinned host key, used by every backend's `Exec`. |
| Runner server | `internal/runner` | Routes, validation, the reaper. |
| Wire types and mTLS | `internal/runnerapi` | Request and answer types, the TLS configs of both sides, the API's client. Imported by the runner and by `internal/server`. |
| API side | `internal/server` (`labs.go`, `machineworker.go`), `internal/server/repo` | The `/v1/labs` routes, the machine worker, the queries. The runner sits behind a `Runner` interface (1.2 adapter rule). |
| Lab image | `images/lab/Dockerfile` | The machine image, the container stand-in for the AMI. |

**The `Backend` interface.** The seam of 1.3, so the `ec2` backend (M0b) slots in unchanged.
`List` is added to the list of 1.3 for the reconciler.

```go
type Backend interface {
	Name() string // "container", later "ec2"
	// Create starts the machine for spec.ID, or returns the one that already exists for it, and returns
	// once the control SSH answers with the pinned host key.
	Create(ctx context.Context, spec Spec) (Instance, error)
	// Assign tags the instance with its owner for operators and cost tracking. Container: a no-op
	// (Docker labels are immutable and the database already holds the owner).
	Assign(ctx context.Context, inst Instance, owner Owner) error
	// Exec runs a script as root over the control SSH and returns its exit code and output tail.
	Exec(ctx context.Context, inst Instance, req ExecRequest) (ExecResult, error)
	Stop(ctx context.Context, inst Instance) error                        // M6b; ErrNotSupported until then
	DetachDisk(ctx context.Context, inst Instance) (Disk, error)          // M6b
	CheckDisk(ctx context.Context, d Disk, req CheckRequest) (CheckResult, error) // M6b
	// Destroy removes the instance and everything made for it; nil when nothing is left.
	Destroy(ctx context.Context, inst Instance) error
	// List returns every instance of this runner's scope, for the reconciler and the reaper.
	List(ctx context.Context) ([]Instance, error)
}
```

`Spec` is `{ID uuid, Kind "lab"}`; `Instance` is `{MachineID, InstanceID, PrivateIP, Kind,
CreatedAt}`; `Owner` is `{LearnerID, ItemID}`; `ExecRequest` is
`{Script []byte, Timeout}`; `ExecResult` is
`{ExitCode int, Output []byte (the last 16 KiB), Duration}`.

**The container backend.** Engine API version pinned (`/v1.44`, Docker 25 or later), over
`/var/run/docker.sock`. The only calls: image inspect, network create, list, inspect, connect, disconnect
and remove, volume create, list (label filter required) and remove, container create, start,
inspect (also the runner's self-inspect), archive upload (`PUT /containers/{id}/archive`, before
start only), remove (`force`), and list with a label filter (required). The client refuses any network or volume name outside `dojo-m-*`, so compose-project objects can never be a machine's network mode or `/etc`. Names are `dojo-m-<machine id>`
for the container and network and `dojo-m-<machine id>-state` for the volume; every object carries
`dojo.scope`, `dojo.machine` and `dojo.kind` labels. `Create`, in order:

1. Network `dojo-m-<id>`, `internal: true` (no route out), with an explicit subnet: the lowest
   `/29` of `10.213.0.0/16` that no network on the daemon uses (any scope, read from the network
   list); an overlap error from Docker (`403 invalid pool request: Pool overlaps with other one on this address space`, never 409; PR 7 keys on `docker.IsPoolOverlap`; a parallel lane took the subnet first) moves to the next free one, at
   most 5 tries. Then the runner's own container is connected to it.
2. Volume `dojo-m-<id>-state`, mounted at `/etc` (filled from the image on first mount). Support L1
   checks read file state (configs, enabled units, rotation rules), which lives under `/etc`; the M6b
   spike moved six more paths onto state volumes, seven in all (section 3.14, R70), and keeps an exam's
   volumes as evidence (R72). In M5a the volume is removed with the machine.
3. Container from `DOJO_LAB_IMAGE` (`dojo-lab:local`), never privileged: `CapDrop: ["ALL"]` and
   `CapAdd` exactly `CHOWN, DAC_OVERRIDE, FOWNER, FSETID, KILL, SETGID, SETUID, SETPCAP,
   NET_BIND_SERVICE, SYS_CHROOT, AUDIT_WRITE, SETFCAP` (Docker's default set without `NET_RAW` and
   `MKNOD`; no `SYS_ADMIN`), `CgroupnsMode: private`, `SecurityOpt: ["writable-cgroups=true"]`
   (R18), tmpfs on `/run` and `/run/lock` (`rw,nosuid,nodev,noexec`) and `/tmp` (`rw,nosuid,nodev`, exec allowed like a stock Ubuntu `/tmp`), the default seccomp profile (and AppArmor where
   the host has it; Docker Desktop has none), `PidsLimit` 512, 1 GiB memory with swap equal to it, 1 CPU, no bind mounts, no
   published ports, no `--add-host`, environment `container=docker` only, `StopSignal` `SIGRTMIN+3`.
   Learners are root inside, so `no-new-privileges` is not set (tickets use `sudo` and `su`).
4. Archive upload of `/usr/local/lib/dojo/`: `host_ed25519` (the derived host key, 0600),
   `control.pub` (the runner's control key) and an empty `learner.pub`.
5. Start, then poll the control SSH every 500 ms until it answers with the pinned host key, 120 s at
   most; then `systemctl is-system-running --wait` must report `running` or `degraded` (60 s).

`Destroy` removes the container (`force`), the volume and the network (the runner disconnects
itself first), each "not found" counting as done, and answers only once all three are gone. `List`
filters on `dojo.scope`. The calls above add container update (`POST /containers/{id}/update`) for
the limit re-apply of R18. At start the runner creates a probe container with the same options and
refuses to start unless its `/sys/fs/cgroup` mount reads `rw`, so a daemon that ignores
`writable-cgroups` fails loudly instead of booting machines without systemd. The `dojo.machine`
label holds the machine's `runner_id` (below), not the row id.

**Spike, 2026-11-30 (Docker Desktop, Engine 29.9.2, linux/arm64, cgroup v2, cgroupfs driver,
kernel 7.0.14-linuxkit).** A throwaway Ubuntu 24.04 image with systemd and sshd, built outside the
repo; containers named `dojo-spike-*`, all removed after. The reduced capability set and private
cgroup namespace as above in every run.

| Run | Extra options | Result |
|---|---|---|
| A | none | Exits 255 within seconds with no output. `/proc/self/mountinfo` shows `/sys/fs/cgroup ro,... - cgroup2`: systemd cannot create its cgroups. |
| B | `--security-opt writable-cgroups=true` | Up. Mount reads `rw`; `systemctl is-system-running` prints `running`; `systemctl is-active ssh` prints `active`. |
| E | as B, plus a named volume at `/etc` | Same as B: `running`, `active`; `/etc` is the volume. |

What root inside can then do (run C, as B with `--memory 1g --cpus 1 --pids-limit 512`):

- **Its own limits: yes, a finding.** `/proc/self/cgroup` is `0::/init.scope`; the namespace root is
  the container's own cgroup, so `echo max > /sys/fs/cgroup/memory.max` and the same for `pids.max`
  succeed, and `docker stats` then shows the limit as the VM's 7.7 GiB. `docker update --memory 1g
  --memory-swap 1g --pids-limit 512` puts both back (`memory.max=1073741824 pids.max=512`). Hence
  the 10 s re-apply of R18 (a mitigation, not a bound; it covers memory, pids and CPU, and cannot kill processes forked past the pids cap meanwhile). A host whose cgroup2 is mounted with `nsdelegate` (systemd hosts such as
  the CI runners) should refuse that write; PR 8 records which behavior it saw rather than assume it. The runner now checks this itself at startup (`LimitsBound`); any host that serves real learners must set `DOJO_RUNNER_REQUIRE_BOUND_LIMITS=true`. A per-machine parent slice was rejected: it needs a host-made slice (`HostConfig.CgroupParent` can reference one), which is host setup outside the runner.
- **Other cgroups: no.** Only its own subtree is visible; creating a child cgroup works (that is what
  systemd needs) and stays inside it.
- **Mounts and namespaces: no.** `mount -t tmpfs none /mnt` and remounting `/proc/sys` are "permission
  denied"; `unshare -m` and `unshare -U -r` are "Operation not permitted". `CapEff` is
  `00000000a00405fb` (the twelve capabilities listed).
- **Networks:** on its own internal `/29`, the internet (`1.1.1.1:443`), a second machine on another
  `/29`, and the runner's address on the `runner` network were all unreachable;
  `host.docker.internal` did not resolve. It **did** reach a listener on the runner's address on the
  machine's own network, and resolve the runner's container name there. With the listener bound to
  the runner-network address only (R21), the same probe was refused while a container on the
  `runner` network still connected.

What this does not prove, and who must: real isolation (security groups, IMDS, no instance role) and
the kernel-mount questions are the EC2 isolation test in M0b; the checker's read of the state volume
was the M6b spike (section 3.14, runs A to J). The container stand-in is for development and tests only: no real learner ever
reaches it, and the runner refuses the container backend outside `DOJO_ENV=local`.

**The lab image.** `images/lab/Dockerfile`, `FROM ubuntu:24.04` pinned by digest, the same Ubuntu LTS
as the local Lima labs so a ticket behaves the same: systemd as PID 1, `openssh-server`, `sudo`,
`logrotate`, `cron`, `rsyslog`, `vim-tiny`, `less`, `nano`, `procps`, `iproute2`. `sshd_config.d/dojo.conf`:
`PermitRootLogin prohibit-password`, `PasswordAuthentication no`, `KbdInteractiveAuthentication no`,
`HostKey /usr/local/lib/dojo/host_ed25519`, `AuthorizedKeysFile /usr/local/lib/dojo/control.pub
/usr/local/lib/dojo/learner.pub`, `AllowTcpForwarding no`, `X11Forwarding no`, `PermitTunnel no`.
The image's own host keys are deleted at build. For a clean boot under the R18 options the image
disables `ssh.socket` (sshd runs as `ssh.service`, so it sees the uploaded host key at start), turns off
rsyslog's `imklog`, and masks the udev units, `systemd-remount-fs` and the gettys; a machine then
reaches `running` with no failed unit. sshd's `StrictModes` refuses keys not owned by root: every file
the runner uploads under `/usr/local/lib/dojo` is `0:0` (`host_ed25519` 0600, the `.pub` files 0644)
and the directory stays 0755. Compose builds the image through a `lab-image` service
(`image: dojo-lab:local`, `entrypoint: ["/bin/true"]`, `network_mode: none`). Until the runner exists
it sits behind the `lab` profile, because an exited one-shot with no dependent fails
`docker compose up --wait`, and `make test-integration` builds it with `--profile lab build lab-image`.
PR 5 drops the profile (Compose refuses a `depends_on` on a service in an inactive profile) and the
runner declares `depends_on: lab-image: condition: service_completed_successfully`, so
`docker compose up --wait` builds and runs it with the stack. The CI job that builds it allows the Ubuntu archive
hosts in Harden Runner's egress list.

**Control access.** `internal/runner/control` dials `<private ip>:22` as `root` with the runner's
Ed25519 control key and checks the host key against the derived one; anything else aborts. A script
goes on stdin to `bash -s`; output is cut to the last 16 KiB on a UTF-8 boundary, NUL bytes become
U+FFFD, and it is never logged. Every call has a timeout (setup 120 s, keys 15 s). Output is stdout and stderr
merged into one tail. The runner also writes `learner.pub` through `control.WriteFile`: the data goes on
stdin to a fixed command (path from an allowlist, mode from a fixed set, at most 16 KiB) that writes a
temp file in the same directory as `root:root` and renames it over the target. Learner keys never travel
inside a script. The end of the timeout closes the socket, so no server can hold a call open. Nothing that comes
back from a machine is trusted: it is data returned to the API, never parsed as instructions.

**mTLS between the API and the runner.** Production path, local CA:

- **The `runner-certs` job:** a one-off compose service running `dojo-runner certs -dir /out` (our Go
  code, `crypto/x509`, no OpenSSL image). It makes an ECDSA P-256 CA, signs a server certificate
  (CN `dojo-runner`, DNS SAN `runner`, `ExtKeyUsage` server auth) and a client certificate (CN
  `dojo-api`, client auth), all valid 90 days, then **throws the CA key away**. It also writes the
  runner's Ed25519 control key and the 32-byte host-key seed. Two volumes keep the halves apart:
  `runner-tls-api` gets `ca.pem`, `api.pem`, `api-key.pem` (mounted read-only into the API);
  `runner-secrets` gets `ca.pem`, `runner.pem`, `runner-key.pem`, `control_ed25519`, `host-seed`
  (mounted read-only into the runner). `-dir` holds the two volumes as subdirectories: PR 5 mounts
  `runner-tls-api` at `/out/api` and `runner-secrets` at `/out/runner`. It does nothing when every
  file exists and no certificate (the CA included) expires within 7 days. Otherwise it renews the
  whole certificate set (new CA, both certificates) and prints "Runner certificates renewed: run
  docker compose restart api runner". Certificates are backdated 5 minutes for clock skew; the
  server certificate carries the single SAN `runner` (the API dials that name). `control_ed25519`
  (PKCS8 PEM) and `host-seed` are generated once and survive every renewal, because they pin running
  machines (R12); only a missing or unparsable one is regenerated, and then the job prints a warning
  that running machines must be recreated (no warning on a first run that died before the secrets).
  Every run also sweeps leftover temp files and puts modes and owners back; the job writes the
  secrets before the certificates.
- **Ownership.** The job runs as `user: "0:0"` (it must write fresh root-owned volumes). The API
  image is `scratch` with `USER 65532:65532`, so `runner-tls-api` is owned `65532:65532`: the
  directory 0500, `api-key.pem` 0400, `ca.pem` and `api.pem` 0444. The runner runs as root locally
  (the socket, below), so `runner-secrets` is owned `0:0`: directory 0500, `runner-key.pem`,
  `control_ed25519` and `host-seed` 0400, certificates 0444. The reader uids are job flags
  (`-api-uid 65532 -runner-uid 0`), so the `ec2` runner, which runs as 65532, needs no code change.
  PR 5's integration test reads each file as the service's own uid.
- **Read at start.** The API and the runner load the files once, at start, and log the expiry;
  `GET /v1/health` on the runner adds `cert_expires_at`. With 90-day certificates, a dev stack kept up
  for months needs that restart after a renewal; integration runs start from empty volumes.
- **Runner:** TLS 1.3 only, `RequireAndVerifyClientCert` against `ca.pem`, and refuses a client whose
  leaf CN is not `dojo-api`. It listens on port `DOJO_RUNNER_PORT` (8443) at **one** address (R21):
  at start it inspects its own container through the socket and takes its IPv4 address on the network
  labeled `dojo.network=runner-api` (the compose `runner` network carries that label); none, or more
  than one, refuses to start. A wildcard listen address is never used.
- **API:** `DOJO_RUNNER_URL` (`https://runner:8443`), `DOJO_RUNNER_CA`, `DOJO_RUNNER_CERT`,
  `DOJO_RUNNER_KEY`; TLS 1.3, verifies the server against `ca.pem` and the name `runner`. The API
  refuses to start with an `http://` runner URL, and in `pre` and `pro` refuses a missing one. With
  no runner configured locally, the `/v1/labs` routes are absent and `hosted_open` is false, like
  the other optional pieces of `server.New`.
- **PR 5 wiring.** The `runner` and `runner-certs` services share one build of the `dojo-runner` target, and
  the Dockerfile's runner stage copies `internal/runnerapi` (and `.dockerignore` lists it). The runner reads
  `runner-secrets` mounted at `/run/dojo-runner` (`DOJO_RUNNER_SECRETS_DIR`) and the daemon socket at
  `DOJO_DOCKER_SOCKET` (default `/var/run/docker.sock`); compose takes the host side from `DOCKER_SOCKET`.
  The `runner` network is `internal: true`. PR 5 does not give the API the `runner-tls-api` mount, the
  `DOJO_RUNNER_*` variables or the `runner` network: PR 13, the first PR whose code reads them, adds all three
  (the mount at `/run/dojo-runner-tls`; the API waits for `runner-certs` to finish, not for the runner, so it starts without hosted labs).
  The integration tests reach the runner from a throwaway container on `<project>_runner`.
- **Networks:** a new compose network `runner` joins only the API (from PR 13) and the runner. The runner is on
  no other compose network (not `default`, so the edge cannot reach it; not `operator`), has no
  published port, and never holds database or object store credentials. Only the runner mounts
  `/var/run/docker.sock`; the API never does. Locally the runner runs as root because the socket
  needs it; that privilege is local only (the `ec2` backend has no socket).
- **Image:** PR 1 adds the `dojo-runner` target to the repo `Dockerfile` (`scratch`, the binary and
  the CA bundle, `USER 65532:65532` like the others); compose overrides `user: "0:0"` for the
  `runner` and `runner-certs` services only, with a comment saying why.

**Runner API.** JSON, `Content-Type: application/json`, bodies at most 2 MiB, unknown fields refused,
`{id}` a canonical lower-case UUID (anything else is `400`). Errors are `{"error": "<code>"}`:
`400 bad_request`, `404 not_found` (no such machine), `502 backend_error` (Docker or the control SSH
failed; the detail is logged by the runner, never returned), `504 timeout`.

| Route | Body | Answer |
|---|---|---|
| `GET /v1/health` | | `200 {"backend": "container", "scope": "<scope>", "cert_expires_at": "<RFC 3339>"}` |
| `GET /v1/machines` | | `200 {"machines": [{"id", "instance_id", "kind", "created_at"}]}`, this scope only |
| `PUT /v1/machines/{id}` | `{"kind": "lab"}` | `200 {"id", "instance_id", "private_ip", "created_at"}` once the control SSH answers; the same answer for a machine that already exists. Up to 150 s. |
| `POST /v1/machines/{id}/assign` | `{"learner_id", "item_id"}` (`item_id` 3 to 64 characters of the 3.8 id rule) | `204` |
| `POST /v1/machines/{id}/setup` | `{"script": "<base64>"}`, decoded at most 1 MiB | `200 {"exit_code", "output", "duration_ms"}`; a non-zero exit is a `200`, not an error. 120 s timeout, then `504`. |
| `PUT /v1/machines/{id}/keys` | `{"keys": []}` or one key | `204`. Each key is parsed (`ssh.ParseAuthorizedKey`), options refused, re-marshaled in canonical form without its comment, and written atomically as `learner.pub`; an empty list empties it. |
| `DELETE /v1/machines/{id}` | | `204`, also when nothing exists |

The `{id}` of these routes is the row's `runner_id`, not its `id` (R19).

**The API's adapter** (PR 13). `server.Runner` has one method per route above and none more;
`runnerapi.Client` implements it over mTLS (TLS 1.3, https only, no proxy, redirects not followed).
Ids are checked as canonical lower-case UUIDs before a path is built, a script over 1 MiB and more than
one key are refused before sending, and every answer is read up to 1 MiB. The runner's errors map to
`runnerapi.ErrBadRequest`, `ErrNotFound`, `ErrBackend` and `ErrTimeout` (its `504` or our own deadline);
a failed connection, any other status or an undecodable answer is `ErrUnavailable`; the runner's
detail is never copied into an error. Client deadlines sit above the runner's own so its `504` arrives
first: create 160 s, setup 130 s, keys 20 s; the design gives none for the others, so health 5 s,
list 15 s, assign 15 s and destroy 60 s. At start the API calls `GET /v1/health` once and logs the
result, retrying for up to a minute while the runner starts (a failure is a warning).

**The reaper.** Every 60 s the runner lists its scope and destroys any `lab` instance created more
than 3 hours ago (R7), logging the machine id. Every 10 s it re-applies the memory and pids limits
of every other one (R18). It needs nothing from the API.

**Table `machines` (migration 00032).** The 3.3 row, made exact. Learner-facing words come from
`state` and `step`; the rest is for the worker and operators.

| Column | Rule |
|---|---|
| `id` | uuid, `uuidv7()`. The lab's id for H1 and the CLI; it never changes. |
| `runner_id` | uuid, the machine id the runner knows (its `dojo.machine` label and the `{id}` of its routes). Null on a `queued` row and on an ended one; set to a fresh `uuidv7()` before each create; moved from a pool row on absorption (R19). Unique where not null. |
| `org_id`, `learner_id` | Both null while the machine is in the pool (`creating`, `warm`) and set together on assignment; CHECK `(org_id IS NULL) = (learner_id IS NULL)`. `learner_id` cascades on delete (the reconciler then destroys the orphan instance, below). |
| `kind` | `lab` or `exam` (exam rows from M6a). |
| `item_id` | The ticket or practice item; no foreign key (like `ticket_reports`), so retiring an item never blocks a load. CHECK: a `lab` row with a learner has one. |
| `state` | `creating`, `warm`, `queued`, `preparing`, `ready`, `running`, `paused`, `stopping`, `checking`, `destroyed`, `failed`. M5a writes all but `running`, `paused` and `checking` (M5b, M6a, M6b). `creating` is new to 3.3: a pool machine being made. |
| `step`, `step_at` | The H1 step reached: `machine`, `boot`, `setup`, `key`, or null. |
| `from_pool` | true when a warm machine was taken. |
| `key_authorized` | true when the `key` step wrote a learner key. |
| `tries` | 0 to 2: fresh machines tried for this start (R3). |
| `lease_until` | The worker's lease. |
| `queued_at`, `assigned_at` | When the start was queued, when it got a machine. |
| `instance_id`, `private_ip` | From the runner; `instance_id` unique where not null. |
| `ready_at`, `expires_at` | `expires_at` is the hard lifetime: `ready_at` plus 90 minutes for a lab (R6), plus 1 hour for a warm machine (pool rotation, R7), `assigned_at` plus 10 minutes while preparing, `queued_at` plus 30 minutes while queued. |
| `ended_at`, `end_reason` | `stopped`, `canceled` (stopped while queued), `expired`, `setup` (the ticket's `setup.sh` failed), `start_failed`, `queue_timeout`, `lost` (the instance vanished), `suspended`, `rotated` (pool rotation), `absorbed` (a pool row whose instance moved to a learner's row, R19). `end_reason` is set when a row enters `stopping` and kept; `ended_at` when it reaches `destroyed` or `failed` (R20). `failed` is the final state for `setup`, `start_failed`, `queue_timeout` and `lost`; every other reason ends `destroyed`. |
| `failure_detail` | At most 16,384 characters: the setup output tail or the runner's error code. Never served to a learner; `dojo_admin` reads it for a broken-ticket report. |

Indexes: a partial unique index on `learner_id` where `kind = 'lab' AND state IN ('queued',
'preparing', 'ready', 'running', 'paused')` (R5; `stopping` is left out so the next start does not
wait for a teardown); `(queued_at)` where `state = 'queued'`; `(lease_until)` where `state IN
('creating', 'preparing', 'stopping')`; `(state, expires_at)` where `state = 'warm'`; a unique one on
`runner_id` where it is not null; `(learner_id, created_at DESC)`; `(ended_at)` where
`ended_at IS NOT NULL`. `prune_machines()` deletes rows ended more than 30 days ago (fixed, one
`DELETE`, `EXECUTE` revoked from everyone), called from `db/jobs/nightly.sql`.

Migration 00032 also writes the rules above as CHECKs: `end_reason` is set exactly when `state` is
`stopping`, `destroyed` or `failed`; `ended_at` exactly when it is `destroyed` or `failed`; `failed`
only with `setup`, `start_failed`, `queue_timeout` or `lost`, and `destroyed` with any other reason;
`absorbed` only on a row with no learner; `item_id` is 3 to 64 characters; `private_ip` is one IPv4
address (`inet`, no mask). `instance_id` is text, unique where not null. Both unique indexes are
checked per statement, so an absorption updates the pool row (ids to null, `absorbed`) before it sets
the same ids on the learner's row.
`instance_id` and `private_ip` are not in the INSERT grant, so a start admitted at once onto a warm
machine inserts its row first and takes the ids by UPDATE (R19). A queued row holds no instance and may
end directly (`destroyed` with `canceled`, `failed` with `queue_timeout`).

**Flags (seeded by 00032).** Values are JSON; the API reads them inside the admission transaction
(fresh), except `hosted_labs_open`, cached 30 s like `ai_reviews_enabled`, so opening or closing hosted
labs takes up to that TTL to reach every API task. A missing or malformed
value reads as closed or 0, so a bad flag stops starts and never lifts a ceiling.

| Key | Seed | Meaning |
|---|---|---|
| `hosted_labs_open` | `false` | Learners may start hosted labs (opened by A3 in M5b). |
| `max_concurrent_machines` | `10` | Every machine holding an instance (`creating`, `warm`, `preparing`, `ready`, `running`, `paused`, `stopping`, `checking`). |
| `max_free_lab_machines` | `8` | Lab machines held by learners (`preparing`, `ready`, `running`, `paused`, `stopping`); every learner in M5a (R8). |
| `warm_pool_size` | `1` | Spare machines kept warm (1.1 sizes it at 1, 3, 10; set per environment by A3). |

**Admission.** `POST /v1/labs` and the worker's admission step each run one transaction under
`pg_advisory_xact_lock(4, 0)`. Counts, read inside it: *held* is the rows in `creating`, `warm`,
`preparing`, `ready`, `running`, `paused`, `stopping` or `checking`; *labs held* is the `lab` rows with a
learner in `preparing`, `ready`, `running`, `paused` or `stopping`; a *usable warm row* is a `warm` row
whose `expires_at` is after now (R7).

- **Room for one start** means: labs held < `max_free_lab_machines`, and either a usable warm row
  exists or held < `max_concurrent_machines`.
- **A new start (`POST`)** is admitted only when no `queued` lab row exists and there is room;
  otherwise it is inserted as `queued` (`queued_at` now, `expires_at` now plus 30 minutes,
  `runner_id` null). Nobody jumps the line. `queued_at` (and `assigned_at`) come from `clock_timestamp()`,
  not `now()`: the rank is `(queued_at, id)` and must follow the order the lock was taken, while `now()` is
  the transaction's start.
- **The head of the line (worker).** The head is the `queued` row with the smallest `(queued_at,
  id)`. While the head exists and there is room, the head is admitted; the first time there is no
  room, the step stops. A row behind the head is never admitted before it, even if it would fit.
- **Admitting a row** (a new one or the head, R19): the row itself becomes `preparing`, with
  `assigned_at` now and `expires_at` now plus 10 minutes; `queued_at`, `id` and the `ticket.started`
  written when it was accepted stay as they are, so admission writes no event. If a usable warm row
  exists, the oldest one (`ORDER BY ready_at, id ... FOR UPDATE SKIP LOCKED`) is absorbed in the same
  transaction: the learner's row takes its `runner_id`, `instance_id` and `private_ip`, `from_pool`
  true and `step` `boot` (the first two steps done); the pool row is set to `destroyed`, `end_reason`
  `absorbed`, `ended_at` now, with `runner_id`, `instance_id` and `private_ip` cleared first (the
  unique indexes then never see the instance twice, and no `DELETE` is needed). With no usable warm
  row the learner's row gets a fresh `runner_id` and `step` null. Held is unchanged by an absorption
  (one row leaves the count, one enters).
- **Queue position** is the row's rank by `(queued_at, id)` among `queued` lab rows (1 is next).
  Every admission from the queue notifies each learner still queued, because their position moved.
- **Pool refill (worker only):** while `warm` rows plus `creating` rows are fewer than
  `warm_pool_size` and held is below `max_concurrent_machines`, insert a `creating` row with a fresh
  `runner_id`. The pool never holds capacity the ceiling does not allow.

**The machine worker.** In every API task, like the review worker (3.10): every
`DOJO_MACHINE_INTERVAL_SECONDS` (default 1) it first runs the timers, so an overdue row ends before it
can be admitted or rotated, then the admission step, then claims up to `DOJO_MACHINE_BATCH` (default 4) due rows
with one `UPDATE ... SET lease_until = now() + interval '3 minutes' WHERE id IN (SELECT ... FOR
UPDATE SKIP LOCKED) RETURNING ...`, works each one outside any transaction (a runner call has its own
timeout, at most 150 s), and writes each result with a guard on the state and `runner_id` it read, so
a stop that landed meanwhile is never overwritten.
Each write that changes a learner's row sends `event: machine` in the same transaction.

| Row | Work |
|---|---|
| `creating` | `PUT` the machine; on success `warm`, `instance_id`, `private_ip`, `ready_at`, `expires_at` (+1 h). A runner error moves it to `stopping` with `end_reason` `start_failed`; the refill makes another. |
| `preparing`, step null | Step `machine` (reserved). |
| `preparing`, step `machine` | `PUT` the machine; step `boot`, `instance_id`, `private_ip` when it answers. |
| `preparing`, step `boot` | `assign`, then the setup call: the API reads the item's bundle from the object store, checks size and sha256 against `catalog_items`, takes `setup.sh` from it in memory (`catalog.ReadBundle`, the same checks as the CLI's extraction) and calls `setup`. Exit 0: step `setup`. Non-zero: `stopping` with `end_reason` `setup` and the output tail in `failure_detail`; no restart (it is the ticket's fault). |
| `preparing`, step `setup` | `keys` with the learner's key (R10), or an empty list; step `key`, `key_authorized` set, then `ready`, `ready_at`, `expires_at` (+90 min), and the server-made `lab.started` event. |
| `stopping` | `DELETE` the machine (by `runner_id`; skipped when it is null). After the `204`, one guarded update clears `runner_id`, `instance_id` and `private_ip` and sets `ended_at` and the final state of R20 (`failed` with `lab.failed`, or `destroyed` with `lab.stopped` for a lab that had a learner). A failed `DELETE` leaves the row in `stopping`, still held, for the next lease. |

**The restart sequence (R3).** It applies to a `preparing` row whose lease ran out in step `setup` or
`key`, or whose runner call failed at any step:

1. `DELETE` the old `runner_id` and wait for its `204` (the runner answers only once the container,
   volume and network are gone). A failure here ends the attempt; the next lease starts again at 1.
2. One guarded update: `tries` plus one, a fresh `runner_id`, `instance_id` and `private_ip` cleared,
   `step` `machine`, `from_pool` false. The row stays `preparing` and so stays held: the ceiling never
   sees a free slot it does not have.
3. The next tick runs step `machine` with the new `runner_id`.

When `tries` would reach 2, step 2 instead sets `stopping` with `end_reason` `start_failed`, which ends
`failed` once the (already empty) destroy is confirmed. Between steps 1 and 2 the reconciler can see
only the old instance, already destroyed, or, if the `DELETE` half-failed, an instance whose
`runner_id` no row holds any more after step 2: an orphan it destroys.

Timers, each a guarded update in the same tick, and each only moves a row to `stopping` with its
reason (R20): `ready` past `expires_at` (`expired`); `preparing` past `expires_at` (`start_failed`);
a learner's row whose learner is suspended (`suspended`). A `queued` row past `expires_at` holds no
instance, so it goes straight to `failed` (`queue_timeout`). A `warm` row past `expires_at` is
rotated (`rotated`) by the pool step that runs right after the timers, not by a timer.

**Events the API writes for hosted labs (R4).** Through the 3.8 projection, with server-made UUIDv7
ids and `client_at` equal to the server time, each in its own short transaction after the machine
write (class 1 only, never inside class 4, R16):

| When | Event |
|---|---|
| A new start is accepted (`202`, queued or admitted); never on a `200` repeat | `ticket.started` with `lab` `hosted` and the item's `catalog_version` (M5a accepts the risk that it is lost: the commit comes first, and a failed event write is logged at error with the machine id while the `202` still answers; the reconciler does not re-emit it: it sees runner instances and rows, not events, and finding a missing event would mean a projection scan on every pass; the loss stays an accepted, logged risk) |
| The row reaches `ready` | `lab.started` |
| The row ends `failed` | `lab.failed`, `reason` `setup` for `setup`, `vm` for `start_failed` and `lost`, `other` with `detail` `queue_timeout` for a queue timeout |
| A lab with a learner ends `destroyed`, including a canceled queued start | `lab.stopped` |

**The reconciler.** Every `DOJO_RUNNER_RECONCILE_SECONDS` (default 60), one API task at a time
(`pg_try_advisory_xact_lock(4, 1)`): it calls `GET /v1/machines`, then destroys every instance whose
machine id matches no row's `runner_id` (an orphan: a deleted learner's machine, a crash between a
create and its write, the old instance of a half-failed restart). It moves to `failed` (`lost`, with
`lab.failed`) every held row that has an `instance_id`, was last updated over 2 minutes ago and is
missing from the list. Its container is already gone, but the network and volume the runner made for it
may not be, so for each such row the reconciler first calls `DELETE` on the runner by its `runner_id` (idempotent: the
runner removes whatever of the container, network and volume is left, and answers `204` when nothing is), and
only then marks the row, clearing the ids. A failed destroy keeps that row held for the next pass, so a crash or a
failure never leaks the machine's subnet or volume, and nothing is destroyed for a row that was not a candidate. It
never touches a row whose lease is live. Its transaction holds only the advisory lock while it calls the runner, never
a row lock; row updates run in their own short transactions.
Rows in `stopping` are the worker's: their destroy already runs and ends with their own reason. The list is
read first and the rows' runner ids after it, so an instance in the list already has its row. A failed list
does nothing. One pass is capped at 5 minutes, and `lab.failed` is written after the lock is released (R16).
`DOJO_RUNNER_RECONCILE_SECONDS` is 1 to 3600.
Mass-loss guard: when the list is empty and any row would be lost, or more than 3 rows would be lost in one
pass, or (with more than one) over half of the held rows that have an instance, the pass marks none lost and
logs an error with the counts and destroys none of those machines. A runner that lost its view is not the same as instances that died; the next
pass decides. Orphan destruction is unaffected, since it only ever destroys instances.

**Learner key.** Migration 00033 adds `cli_tokens.ssh_public_key` (text, at most 16 KiB, null).
`internal/sshkey` validates it, in the API and in the runner alike: one line, `ssh.ParseAuthorizedKey`
succeeds with no options and nothing after the comment; allowed types are `ssh-ed25519`,
`sk-ssh-ed25519@openssh.com`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521`,
`sk-ecdsa-sha2-nistp256@openssh.com`, and `ssh-rsa` of at least 3,072 bits; it is stored re-marshaled
without the comment. A CLI start stores it on the calling token (`UPDATE cli_tokens SET
ssh_public_key = ...` on that row only) inside the admission transaction, and only when the answer is
`202`: a refused start (any error) and a `200` repeat change nothing, the key included. A web start
uses the key of the learner's newest non-revoked token that has one, read when the `key` step runs. The key is authorized on that one machine only and on no other.

**API routes.**

| Route | Credential | Budget | Answer | New errors |
|---|---|---|---|---|
| `POST /v1/labs` | cookie or bearer | labs (below) | `202 {"lab"}` for a new start, `200 {"lab"}` when the same item's lab is already active | `400 bad_request`, `400 invalid_key`, `403 hosted_closed`, `404 not_found`, `409 lab_open` |
| `GET /v1/labs/current` | cookie or bearer | reads (120) | `200 {"lab"}`, `lab` null when there is none | |
| `DELETE /v1/labs/current` | cookie or bearer | writes (10) | `202 {"lab"}` (now `stopping`; a queued start, which holds no instance, ends `destroyed` with `canceled` at once), `204` when nothing is active | |

- **`POST /v1/labs` body:** `{"item_id", "ssh_public_key"?}`, at most 32 KB, unknown fields
  refused. `item_id` must be a `ticket` or `practice` item with a bundle (`404 not_found` otherwise).
  `ssh_public_key` is taken from a bearer call only (a cookie call that sends it is `400
  bad_request`); a key that fails `internal/sshkey` is `400 invalid_key`. `403 hosted_closed` when
  `hosted_labs_open` is not true. `409 lab_open` carries the active lab's `item_id`:
  `{"error": "lab_open", "item_id": "..."}`. Order of checks: authentication, the labs budget, the
  body, the flag, the item, then the admission transaction. Hosted labs run `ticket` and `practice`
  items alike: an event for a practice id projects into `ticket_progress` like a ticket's (3.8). The route never calls the runner.
- **`GET /v1/labs/current`** answers whatever `hosted_labs_open` says (it only reads) and is registered with
  `POST /v1/labs`, so without a configured runner both are `404`. For "current", `stopping` and `checking`
  rows count as active, and an active row wins over a `stopping` one.
- **A repeat for the same item** (`200`) returns the active lab as it is: no new row, no
  `ticket.started`, no key change. It still spends one start from the labs budget.
- **The labs budget:** 5 starts per learner, refilled one every 2 minutes, and 30 per client IP an
  hour (a school class behind one NAT, like sign-in), both taken after authentication and before the
  body is read; a refused start changes nothing, except that the per-IP
  check comes first, so a start refused by the learner's budget has already spent its IP token.
- **The `lab` object** (the same on all three routes and what H1 draws):

```json
{"id": "0194f0f2-...", "item_id": "support-l1/perms-03", "item_title": "Fix the permissions",
 "state": "preparing", "queue_position": null, "from_pool": true,
 "steps": [{"id": "machine", "state": "done"}, {"id": "boot", "state": "done"},
           {"id": "setup", "state": "active"}, {"id": "key", "state": "waiting"}],
 "created_at": "...", "ready_at": null, "expires_at": null, "ended_at": null, "end_reason": null}
```

  `state` is the learner's view: `queued`, `preparing`, `ready`, `stopping`, `ended`, `failed` (a
  `destroyed` row is `ended`; `creating` and `warm` never belong to a learner; M5b adds `running`).
  `queue_position` is set only while queued. Each step is `waiting`, `active`, `done`, `failed` or
  `skipped` (the `key` step with no key on file). `expires_at` is shown only once ready. `end_reason`
  is the column's value. "Current" is the learner's active row, or else their newest ended or failed
  row from the last 10 minutes (so H1 can draw the outcome), else null.
- **`GET /v1/me`** adds `hosted_open` (boolean): `hosted_labs_open` is true and a runner is
  configured. The CLI and the app use it to choose between the hosted flow and the coming-soon copy.

**SSE event added.** Sent with `pg_notify` on the learner's channel at commit, like 3.10's.

| Event | Data | Sent when | The page |
|---|---|---|---|
| `machine` | `{"id", "state"}` (the learner's view) | the learner's row changes state or step, or their queue position moves | refetches `GET /v1/labs/current` (debounced 500 ms) |

The `progress` event of 3.8 fires as usual from the server-made lab events, so L3 and Today follow.

**CLI.** `dojo start` with `hosted_default` true or `--hosted`:

- It reads `/v1/me` first (as today). `hosted_open` false: the 3.9 coming-soon message, exit 1, before
  any bundle fetch or event. Offline or logged out: "Hosted labs need a connection and dojo login."
  exit 1. `DOJO_KATAS` and a hosted start do not mix: refused with that message.
- It resolves the key as a local start does (`--key`, a key that cannot be used stops it), then
  `POST /v1/labs` with the public half. It runs nothing and sends no lab event
  (R4; M5b also fetches the bundle and sets the current ticket, R38); it writes the mentor files into the repo clone as a local start does.
- It polls `GET /v1/labs/current` every 3 s (or after `Retry-After`) and prints each change once:
  queued as "All hosted machines are busy. You are number N in line; we will start yours as soon as
  one frees up." (1.3), then one line per step done ("Found a machine", "Machine started", "Server
  broken on purpose", "Your key is on it", or "No SSH key on file, so none was added"). `from_pool`
  false adds "Starting a new machine, this can take up to a minute and a half." Ready prints "Your
  hosted machine is ready. It stops at 14:32." and exits 0 (M5b adds the `ssh dojo` entry and
  `dojo ssh`). Failed prints the reason in plain words and exits 1; `setup` adds "This ticket's setup
  failed on our side. Use dojo report to tell us, or try another ticket." Ctrl-C stops the waiting
  only, and says the machine keeps starting and `dojo stop` ends it. `409 lab_open` says which ticket
  holds the hosted lab and to run `dojo stop` first.
- The state file keeps `hosted_lab` (`id`, `item_id`) from a successful start. `dojo stop` with it
  calls `DELETE /v1/labs/current` and prints "Stopping your hosted machine. Your work in the repo is
  safe."; `dojo status` reads `GET /v1/labs/current` and prints the state, the ticket and the stop
  time. The `hosted_lab` entry is dropped once the API says the lab ended.

**Web.** H1 for a hosted lab is `/lab` (served at `/app/lab`; one lab at a time, so no id in the
route). The exam's `/exam/:role/machine` reuses the component in M6a. It reads `GET /v1/labs/current`
and follows `event: machine`, with the 10 s polling fallback of 1.1.

| State | H1 shows |
|---|---|
| none | "No hosted machine running." and a link to Today. |
| queued | "All hosted machines are busy. You are number N in line; we will start yours as soon as one frees up." and Cancel (the `DELETE`). |
| preparing | The four steps with their state: "Finding a machine", "Starting it", "Breaking the server on purpose", "Adding your key" (the canvas H1 board's words win where they differ; the ids stay). "Started from your terminal? This page and dojo start show the same progress." `from_pool` false adds "A new machine takes up to a minute and a half." |
| ready | "Your machine is ready." with the ticket title, "Stops at 14:32" and Stop. The terminal slot is M5b's; learners do not reach this state before it (the flag). |
| stopping, ended | "Your machine has stopped. Your work in the repo is safe." and Start again. `expired`: "It reached its 90 minute limit." |
| failed | `setup`: "This ticket's setup failed on our side." with Report (the 3.9 form, `broken_ticket`) and Try again. `start_failed` and `lost`: "The machine did not start." and Try again. `queue_timeout`: "No machine freed up in 30 minutes." and Try again. |

L3 for a learner with `hosted_default` and `hosted_open` gets "Start on a hosted machine" next to the
copy box, which sends the `POST` and opens H1; while `hosted_open` is false L3, O3 and O5 keep the 3.9
copy. A `lab_open` answer opens H1 on the lab that is running. Phone: H1 renders (it is a progress
page); the terminal stays desktop only (2.10).

**Deleting an account and suspension.** `machines.learner_id` cascades, so in M5b `delete_learner` (replaced in M6a, 3.13) needs no
change: the row goes, the reconciler destroys the orphan instance within a minute. The
`teardown_jobs` path of 3.5 arrives with M6b's evidence volumes (section 3.13, R46). A suspended learner's lab is stopped by the worker's
timer pass; their start is `403 account_suspended`.

**Tables and migrations.** Each migration states its grants (3.7). The numbers are the plan; the
renumbering rule of 3.10 applies.

| Migration | Change | `dojo_api` | `dojo_admin` |
|---|---|---|---|
| 00032 (PR 9) | `machines` with the columns, CHECKs and indexes above; `system_flags` rows `hosted_labs_open`, `max_concurrent_machines`, `max_free_lab_machines`, `warm_pool_size`; `prune_machines()`, called from `db/jobs/nightly.sql` | `SELECT`; `INSERT (org_id, learner_id, kind, item_id, state, runner_id, step, step_at, from_pool, queued_at, assigned_at, expires_at)`; `UPDATE (updated_at, org_id, learner_id, item_id, state, runner_id, step, step_at, from_pool, key_authorized, tries, lease_until, assigned_at, instance_id, private_ip, ready_at, expires_at, ended_at, end_reason, failure_detail)`; no `DELETE` | `SELECT` (A2 shows a learner's machine; A3 in M5b) |
| 00033 (PR 11) | `cli_tokens.ssh_public_key` (text, CHECK at most 16,384 characters, null) | `UPDATE (updated_at, ssh_public_key)` added | none (it has no grant on `cli_tokens`) |

No migration changes `events_type_check`: the hosted lab events are existing types. The grants test
covers both migrations, including the refused `DELETE` on `machines` (absorption and endings are updates, R19 and R20). Section 3.3 carries the column
lists.

**Build order.** Small PRs, one concern each, under about 300 lines of code where possible, tests and
docs in each; one open PR per lane, as in M4. Integration runs in parallel lanes pass
`IT_PROJECT=dojo-it-<lane>`, which also scopes their machines (R14). The API tests of PRs 14 to 21
open `hosted_labs_open` (and set the ceilings they need) with a direct `UPDATE system_flags` on the
migration-role connection, as the review tests flip `ai_reviews_enabled`; `make flag` (PR 22) is only
the developer's shortcut.

| PR | Lane | Concern | Needs |
|---|---|---|---|
| 1 | runner | `internal/runner/backend` (interface, types, `ErrNotSupported`), `cmd/dojo-runner` skeleton (`serve` with `/v1/health`, `healthcheck`, config, the local-only container guard), the `dojo-runner` target in the repo `Dockerfile` | |
| 2 | runner | The Docker Engine API client: the allowlisted calls over the socket (including container update and self-inspect), integration test against the real daemon | 1 |
| 3 | tls | `dojo-runner certs` (CA, both certificates, control key, host seed, owner and mode flags, idempotence and renewal) and the `internal/runnerapi` TLS configs, unit tests | 1 |
| 4 | runner | `images/lab/Dockerfile` and the `lab-image` compose service; the CI egress allowlist for the Ubuntu archive | |
| 5 | tls | Compose: `runner-certs`, `runner` (socket, the labeled `runner` network, `runner-secrets`), the API's `runner-tls-api` and `DOJO_RUNNER_*`; the listener bound by self-inspect (R21); scope cleanup in `make test-integration` and `make down`; integration tests: health over mTLS, a wrong or missing client certificate refused, each key file readable by its service's uid only | 2, 3, 4 |
| 6 | runner | `internal/runner/control`: SSH exec, output tail, timeouts, host key derivation (R12) and pinning; unit tests against an in-process SSH server | 1 |
| 7 | runner | Container `Create`, `Destroy`, `List`: subnet from the pool (R22), network, `/etc` volume, container options, uploads, waiting for SSH and systemd, the startup cgroup probe; integration test: a machine boots to `running` and is destroyed without leftovers. This test is the first check of `writable-cgroups` on the Linux CI runner (systemd cgroup driver); if it fails there, the PR records the error and stops for a ruling; it never adds `SYS_ADMIN` or privileged mode to make it pass | 5, 6 |
| 8 | runner | Isolation integration tests: the capability set, no egress (internet, `api`, `db`, another machine, DNS), scope isolation, the limit lift and its re-apply (recording whether the host refuses the write). The runner listener (R21) is covered by the unit tests of `runnerAddr` in `cmd/dojo-runner` plus the compose network layout (the real runner is not on machine networks in this harness), not by an integration probe | 7 |
| 9 | api | Migration 00032 (`machines`, the four flags, `prune_machines()`), the grants test | |
| 10 | catalog | `catalog.ReadBundle` (in memory, the same checks; `ExtractBundle` uses it) and `storage` `Get` for the API | |
| 11 | api | Migration 00033 and `internal/sshkey` | |
| 12 | runner | The runner routes (validation, `setup`, `keys`, `assign`) and the reaper (R7 with its invariant test, the limit re-apply) | 7, 11 |
| 13 | api | The `Runner` adapter over `internal/runnerapi` and the API config (`http://` refused, required in `pre` and `pro`); `hosted_open` on `GET /v1/me` | 5, 9 |
| 14 | api | `POST /v1/labs`: the labs budget, validation, admission under class 4 with absorption (R19), the queue insert, key storage, `ticket.started` | 11, 13 |
| 15 | api | `GET /v1/labs/current`, the `lab` object, `event: machine` | 14 |
| 16 | api | `DELETE /v1/labs/current` (cancel while queued, `stopping`) | 15 |
| 17 | api | The machine worker, happy path: lease, `creating` to `warm`, the four steps to `ready`, `stopping` to `destroyed`, `lab.started` and `lab.stopped`; integration test from start to ready on the real runner | 10, 12, 16 |
| 18 | api | Failure paths: the restart sequence (R3), `tries`, setup failure, the final states of R20, `lab.failed` | 17 |
| 19 | api | Pool refill and head-of-line admission from the queue, queue notifications | 17 |
| 20 | api | The timers: expiry, rotation, preparing and queue timeouts, suspension | 18 |
| 21 | api | The reconciler (orphans, `lost`) | 18 |
| 22 | cli | `dojo start` hosted flow, `dojo stop` and `dojo status` for a hosted lab, `hosted_open` in the gate; `make flag` | 15 (the contract), 19 (its integration test) |
| 23 | web | H1 at `/lab`, all states, `event: machine` | 15 |
| 24 | web | L3 "Start on a hosted machine", O3 and O5 copy keyed on `hosted_open` | 23 |
| 25 | api | End-to-end integration test: CLI hosted start through the queue at a ceiling, the pool refill, stop, expiry, the reconciler and the reaper | 19, 20, 21, 22 |

Lanes start in parallel at once: runner (1, 4), api (9, 11), catalog (10); tls starts after PR 1.
Migration order is 00032 (PR 9) then 00033 (PR 11); if PR 11 merges first it takes 00032 and PR 9
renumbers (3.10 rule). Size watch: PRs 7, 14, 17 and 18 are the largest; a builder who finds one over
about 300 lines splits it again along the same seams (for example the uploads out of PR 7) and
records the split here.

### 3.12 Gateway, terminal and hours contracts (M5b)

Decided 2026-12-03 (PR 0 of M5b). Same rule as 3.8 to 3.11: later milestones add fields, states and
event names and do not rewrite these. Everything is checked by integration tests on the local stack
(section 1.7): the real runner and gateway, real machines on the container backend, real mTLS, a real
SSH client, a real WebSocket through Caddy and Mailpit for E4, no mocks. Migrations are numbered from
00034. New API routes answer errors as in 3.11; only the new codes are listed. Rulings continue the
numbering of 3.11 (R23 on), because S1 to S4 are screen codes.

**What M5b builds, and what it does not.** M5b makes a ready hosted machine usable and metered: the
SSH gateway, the browser terminal, `dojo ssh` and `dojo check` on hosted labs, `hosted_sessions`, idle
stop, monthly hosted hours with the Supporter fair-use caps in the quota, `dojo status --quota`, E4,
and operator A3, through which `hosted_labs_open` is opened. It builds no plan, pack or Stripe code
(M8): every learner is Free, and the quota keeps the seam for the rest (R35). Exam machines, pause and
the clock are M6a; the `ec2` backend and the NLB are M0b. M5b is done when, on the local stack, an
operator opens hosted labs in A3 (with a reason, audited) and a learner starts a hosted lab, reaches it
with `dojo ssh` (and `ssh dojo`) through the gateway with their own key, runs `dojo check` there with
the result reported like a local one, and opens the browser terminal on `/lab`; the first connection
opens a `hosted_sessions` row and the lab shows `running`; 15 minutes without typing stop it (`idle`);
the month's time is counted and shown by `dojo status --quota`, H1 and `/v1/me`; a start with no hours
left is refused; a session stops when the hours run out (`quota`); and E4 reaches Mailpit at 80 and at
100 percent, once each. `hosted_labs_open` stays seeded `false`: `pre` and `pro` are opened from A3
after M0b.

**Rulings.** Each one is a decision of this section, with its reason.

| # | Ruling | Why |
|---|---|---|
| R23 | The browser terminal is a WebSocket to the API (`GET /v1/labs/current/terminal`), which opens one stream to the runner over mTLS and copies bytes both ways. No browser reaches the runner: no `term.` hostname, no `/term` path on Caddy, no terminal ticket. This replaces the route of 1.1 and 1.3. | The API already holds the cookie session, the Origin rule and the per-learner budgets; the runner stays behind mTLS (R1, R21), and no signing key is shared between the two. Terminal traffic is keystrokes and screen text, small next to what the API already serves. |
| R24 | The terminal stream is the one long-lived runner call. It sits outside R2: it changes no machine state, and a broken stream is closed and reopened by the page. | A terminal is a stream, not a step; nothing in the database depends on it. |
| R25 | The SSH gateway is a Go SSH server in the runner process, in its own package and on its own listener (`DOJO_GATEWAY_PORT`, default 2222), bound to the runner's address on the compose network labeled `dojo.network=gateway` (found at start as in R21), never a wildcard. The runner runs with `net.ipv4.ip_forward=0`. In `pre` and `pro` an NLB TCP listener on port 22 forwards to it with the client IP preserved. | The gateway needs exactly what the runner has (a route into every machine network and the control key), so a separate task would hold the same root-on-every-machine power. An internal compose network cannot publish a port, so the gateway network is a normal one; with forwarding off, a machine that routes through the runner reaches nothing. Fargate cannot hold an Elastic IP and a task's public IP changes on restart, which would break the pinned host entry (R28); the NLB costs about USD 18 a month per environment. Port 22 may be blocked on a school network: the browser terminal is the way in there. |
| R26 | The SSH user is the lab's `runner_id`. The gateway accepts a public key only if it equals, in canonical form, the `learner.pub` on that machine, read through the control SSH once per connection. An unknown or ended machine, an empty `learner.pub` and a wrong key are refused alike. The gateway keeps no key table. | The machine is the record: it holds the one key the API authorized for it (R10), a runner restart loses nothing (R1), and a stopped lab applies at the next connection. Routing by key alone would mix up two accounts that registered the same public key. |
| R27 | The gateway reaches the machine as root with the control key. It accepts `session` channels only, and on them `pty-req`, `window-change`, `shell`, `exec`, `signal` and the `sftp` subsystem; it refuses `env`, agent and X11 forwarding, every global request (`tcpip-forward`) and `direct-tcpip`. | `dojo ssh` opens a root shell (2.5) and `dojo check` needs `exec`; the machine has no egress, so forwarding could only open paths into our side. The learner's private key never leaves their computer. |
| R28 | The gateway host key is derived like a machine's (R12) with info `"dojo gateway ssh host key v1"`, served as `gateway_host_key` by the runner's health route, and pinned by the CLI in a dojo-owned known-hosts file. | No trust on first use and nothing to store; the seed already survives every certificate renewal. |
| R29 | Activity is measured in the runner, per machine: a session opening (SSH or terminal) and any byte the learner sends (keystrokes, a paste, an `exec` script). Output from the machine never counts. | A forgotten `top` or `watch` would otherwise hold a machine, and the learner's hours, for the full 90 minutes. |
| R30 | The runner keeps activity in memory only and serves it on the runner route `GET /v1/sessions`. One API task at a time (`pg_try_advisory_xact_lock(4, 2)`) polls it every `DOJO_MACHINE_ACTIVITY_SECONDS` (default 30, 5 to 300), writes `machines.last_activity_at`, opens sessions and decides idle stops, and only after a poll that succeeded. | The runner never calls the API (R1). A runner restart drops every connection anyway, so lost activity costs nothing; deciding only after a good poll means an unreachable runner never stops a learner who is typing. |
| R31 | A `ready` or `running` lab with no activity for 15 minutes stops with `idle`, counted from `ready_at` when nobody ever connected. An open but silent connection is idle too: only input and new connections count (R29). 15 and 90 minutes are constants, not flags. | Decided 2026-11-20 (1.3). The 90 minutes are part of R7's invariant, which a flag could break; the 15 minutes are a product rule that changes with a release, not a switch. |
| R32 | A hosted session opens when the runner first reports a session on the machine: the poll inserts the `hosted_sessions` row and moves the machine to `running` in one transaction. It closes in the same transaction as the machine leaving `ready` or `running` for `stopping`, `destroyed` or `failed`, through a trigger on `machines`. One open session per machine. | 1.3: a session opens with the terminal and closes when the machine ends. Every ending path (stop, timers, idle, quota, suspension, the reconciler) passes through that update, so the trigger cannot be skipped; the destroy that follows is not the learner's time. |
| R33 | A session counts entirely in the UTC calendar month of its `started_at`. | A session lasts at most 90 minutes, so the error is bounded, and the quota stays one sum per month. |
| R34 | Free hosted time is `system_flags.free_hosted_h` (seeded 10) hours a month. A start is refused with `403 hours_used` when less than 60 seconds are left. When a session opens, `machines.quota_ends_at` is `started_at` plus the seconds left; a timer stops a `running` lab at that time with `quota`. | A learner holds one lab (R5) and only their own session spends their hours, so checking once at the start and once at the open is exact. A flag lets the operator cut free time if spend spikes; a missing or malformed value reads as 0, which stops starts, like the flags of 3.11. |
| R35 | Until M8 every learner is Free. The quota resolves the plan in one function that returns `free` in M5b; the Supporter caps (`supporter_soft_cap_h` 60, `supporter_hard_cap_h` 100) are seeded and served, packs read as 0 seconds, and `403 fair_use_reached` is defined. Nothing reads `subscriptions`, `hour_packs` or `comp_grants`, which do not exist yet. Every M5b session is `counted_as = allowance`; M8 decides how a session that runs from the allowance into a pack becomes two rows (close one, open the next). | No plan code before the plans exist, but the wire shape is final, so the CLI, H1 and E4 do not change in M8. |
| R36 | E4 is queued by one SQL function, `queue_hours_mail(learner, at)`, called by the session-close trigger and by the poll for every open session. It queues only the highest threshold reached (80, or 100 once under 60 seconds are left, as R34 counts it) that has no row yet; `ref` is `<learner id>:<YYYY-MM>:<80 or 100>`. E4 is a service email with no S3 toggle, and until M8 it names the reset date and local labs, not packs or Supporter. | One rule for both callers, and `(kind, ref)` sends each mail once. Offering what cannot be bought yet is a broken promise. |
| R37 | `dojo check` on a hosted lab runs `check.sh` over the gateway without a reboot, and its result is a verdict like a local full check. | A reboot is a backend operation (a container restart, an EC2 reboot) with no runner step yet, and practice is self-reported (3.2); the exam reads its state outside the guest (M6b). A `reboot` step is the seam if a ticket needs it. |
| R38 | A hosted start in the CLI sets the current ticket and fetches and caches its bundle when the lab turns ready (not on the 202 or 200), as a local start does. Once the lab has ended, stopped or failed, the CLI removes the `ssh dojo` entry and `dojo_known_hosts`. | `dojo check` needs `check.sh`, and `dojo hint` and `dojo status` need the current ticket. This changes 3.11's "fetches no bundle"; the bundle route and its budget are unchanged. |
| R39 | A3 changes only the `value` of keys that already exist, through a typed registry (`internal/flags`) with a type and bounds per key; `supporter_soft_cap_h` may not exceed `supporter_hard_cap_h`. A change shows the current and new value, needs a reason, carries the value the form was drawn from (a change made meanwhile is refused), and writes `admin_audit` in the same transaction. A key outside the registry is shown read-only. | Flags gate money and capacity (3.7 counts any flag change as destructive). Keys arrive only with their migrations, so `dojo_admin` needs no insert or delete. |
| R40 | The terminal WebSocket takes the cookie session only. Its `Origin` must equal `PUBLIC_ORIGIN`, and its `Sec-Fetch-Site`, when sent, must be `same-origin`; either failing is `403 csrf_rejected`. A bearer is `403 forbidden`. | A browser cannot add the CSRF header to a WebSocket handshake, so the Origin check is the CSRF check. The CLI reaches the machine over SSH, never through this route. |
| R41 | The terminal is xterm.js: `@xterm/xterm` and `@xterm/addon-fit` only, at exact versions, loaded by a dynamic import on `/lab` only. The terminal lives on H1 (`/lab`) next to the ticket brief; L3 links to it. | Two packages and no other addon (1.2 supply chain), and no terminal code in another page's bundle. One page holds the one socket a lab needs. |
| R42 | The runner allows at most 4 open connections per machine, SSH and terminal together; the gateway at most 256 authenticated and 64 unauthenticated connections in all, 30 new connections a minute per client IP, and at most 4 connections from one client IP still in the handshake. | One learner with a few tabs and a check fits; a script that opens hundreds does not. |
| R43 | The API announces the gateway: `DOJO_GATEWAY_ADDR` (`host:port`; required in `pre` and `pro`, `localhost:2222` locally). Without it the lab object has no `ssh` block. | The address a learner dials is a public name the runner cannot know. A random published port cannot be announced, so integration lanes pick a free port and pass it to both sides. |

**Pieces.**

| Piece | Where | What it does |
|---|---|---|
| Gateway | `internal/runner/gateway` | The SSH server: listener, key check (R26), channel policy (R27), limits (R42). Imports only an interface for the instance lookup and the control SSH. |
| Activity | `internal/runner/activity` | The in-memory tracker of R29, fed by the gateway and the terminal route. |
| Terminal (runner) | `internal/runner/routes` | The terminal route: a pty session over the control SSH, bridged to a WebSocket. |
| Control SSH | `internal/runner/control` | Adds `ReadFile` (a fixed command that prints one allowlisted path, at most 16 KiB) and the gateway host key derivation. |
| Wire types | `internal/runnerapi` | Sessions and health additions, the terminal dial for the API. |
| API side | `internal/server` (`terminal.go`, `machineactivity.go`, `quota.go`, `email_e4.go`), `internal/server/repo` | The terminal route, the activity poll, the quota, the quota timer, E4. |
| Flag registry | `internal/flags` | Keys, types, bounds and the operator-facing effect line; read by the API's flag readers and by A3. |
| A3 | `internal/admin` (`flags.go`) | `/flags` screens. |
| CLI | `internal/cli` (`hostedssh.go`), `internal/sshconfig` | The hosted `lab.Backend` (`Shell` and `Run` through the system `ssh`), the gateway host entry and known-hosts file, `status --quota`. |
| Web | `app/src/components/Terminal.tsx` (lazy chunk), `app/src/pages/Lab.tsx` | The terminal and the new H1 states. |

**The gateway.** Public key authentication only (no password, keyboard-interactive or `none`),
`golang.org/x/crypto/ssh` default algorithms, handshake within 10 s, `MaxAuthTries` 3. The gateway also refuses every key past the third offered on one connection (`maxKeyOffers`), because x/crypto v0.59 stops counting failed key queries against `MaxAuthTries` until a separate budget of the same size is spent (the library still caps a connection at 128 auth requests).

- **User and lookup.** The user must be a canonical lower-case UUID, or the connection is refused
  before any lookup. `Backend.List` (this scope, kind `lab`) gives the instance and its private IP; the
  key is read with `control.ReadFile` once per connection, parsed with `internal/sshkey` and compared
  with `ssh.PublicKey.Marshal`. Every offered key is checked against that one read.
- **Onward.** One control SSH connection to the machine per learner connection. Each accepted channel
  opens a matching session on the machine; the requests of R27 pass through, exit status and signals
  come back. `pty-req` terms `xterm`, `xterm-256color`, `screen`, `screen-256color`, `tmux`,
  `tmux-256color`, `vt100` and `linux` pass; any other becomes `xterm-256color`. Columns are 10 to
  500, rows 5 to 200, an `exec` command at most 64 KiB, at most 4 channels per connection.
  A forwarded request the machine does not answer within 15 s fails for the learner at once and
  closes the upstream channel, and a learner closing its channel while one waits does the same. The
  channel slot stays held until the machine side drains, so a machine that never acknowledges the
  close strands at most 4 channels per connection and further ones are refused; the connection
  stays open.
- **Liveness.** A keepalive every 30 s; a connection with 3 unanswered is closed. When the machine is
  destroyed the onward connection breaks and the gateway closes the learner's.
- **Logs.** Connection id, `runner_id`, client IP, outcome, duration. Never key material, commands or
  bytes.
- **Build notes (PR 7).** `pty-req` and `window-change` sizes outside the bounds are clamped, not refused.
  A `signal` passes only for the names of RFC 4254 that a shell can receive. One channel runs one of
  `shell`, `exec` or `subsystem`. The runner starts without a gateway, and logs a warning, when it is on no
  network labeled `dojo.network=gateway` (the compose `gateway` network, PR 8); a malformed or doubled gateway
  network stops it. The per-machine limit (4, through `activity.TryOpen`) ships with the server; the totals
  of 256 and 64 and the 30 a minute per IP follow in their own PR.

**Runner API additions.** Same rules as 3.11.

| Route | Answer |
|---|---|
| `GET /v1/health` | adds `"gateway_host_key": "ssh-ed25519 AAAA..."` (authorized-keys form, no comment) |
| `GET /v1/sessions` | `200 {"machines": [{"id", "sessions", "first_session_at", "last_activity_at"}]}`: every machine of this scope with a session since the runner started; `sessions` is the number open now. An entry goes when its machine is destroyed. |
| `GET /v1/machines/{id}/terminal?cols=&rows=` | WebSocket upgrade (frames below), a pty session (`xterm-256color`, the given size) running `bash -l` as root over the control SSH. `400 bad_request` (bounds as above), `404 not_found`, `409 full` (R42), `502 backend_error`. |

The terminal route clears the server's read and write deadlines after the upgrade (the mTLS server's
`WriteTimeout` of 3.11 would cut the stream). It counts toward R42 and R29.
Destroying a machine (the destroy route or the reaper) closes its open terminals with `4002` and its gateway
connections at once, and the control SSH probes the machine every 15 s and drops it after 3 misses, so a stream never
outlives its machine or holds an R42 slot (R24, R27, R29).

**Terminal frames.** The same on both hops.

- Client to server: binary frames are input bytes, at most 16 KiB each; text frames are JSON
  `{"type": "resize", "cols", "rows"}` within the bounds above. Anything else closes with `4001`.
- Server to client: binary frames are output; one text frame `{"type": "closed", "reason": "<reason>"}`
  comes before any close the machine caused.
- Close codes: `1000` the shell exited; `4000` the machine ended, reason `stopped`, `idle`, `quota`,
  `expired`, `suspended`, `lost`, `ended` or `signed_out` (the cookie session was revoked, expired or suspended); `4001` protocol error; `4002` the runner stream broke
  (reason `runner`). Read limit 64 KiB; a ping every 30 s (inside the ALB's 60 s idle timeout), closed
  after 75 s without a pong.
- The runner closes `1000` when the shell exits with a status and `4002` (reason `runner`) when the
  onward SSH breaks first, and sends no `closed` frame: the reason of a machine ending is the API's, from
  the row. A binary frame over 16 KiB closes `4001`; one over the 64 KiB read limit is closed `1009` by
  the library.
- The API relays frames unchanged. When the runner's stream ends without a reason, the API reads the
  row's `end_reason` and sends it.
- WebSocket library: `github.com/coder/websocket` on both hops, pinned in `go.mod` and justified in its
  PR (no dependencies of its own; `golang.org/x/net/websocket` itself points to it).

**API routes.**

| Route | Credential | Budget | Answer | New errors |
|---|---|---|---|---|
| `GET /v1/labs/current/terminal?cols=&rows=` | cookie only (R40) | terminal: 10 opens a minute per learner | `101` and the stream | `400 bad_request` (not an upgrade, `cols` or `rows` missing or out of bounds), `403 forbidden` (a bearer), `403 csrf_rejected` (the Origin or `Sec-Fetch-Site` check, the code the auth and onboarding routes already use), `403 account_suspended`, `404 not_found` (no active lab, or no runner configured), `409 lab_not_ready` (queued, preparing, stopping), `502 runner_unavailable`, `503 terminal_full` (the runner's `409 full`) |
| `POST /v1/labs` | as 3.11 | as 3.11 | as 3.11 | `403 hours_used` (`{"error": "hours_used", "resets_at": "..."}`), `403 fair_use_reached` (a Supporter at the hard cap; unreachable until M8) |

- **Terminal order of checks:** authentication, a suspended learner, Origin, the budget, the query, the learner's active
  row (`ready` or `running`), the runner dial, then the upgrade. The handler clears its deadlines with
  `http.ResponseController`, as the stream route does. Caddy passes the upgrade under `/v1/*` with no
  change; the Astro dev proxy for `/v1` sets `ws: true` for `make dev`.
  A `destroyed` or `failed` lab is `404 not_found` (it is no active lab). The API validates client frames
  before relaying them (input over 16 KiB, text that is not a bounded `resize`: close `4001`), reads the row
  once when the runner stream ends without a normal close, and maps `end_reason` to the `closed` reason:
  `canceled` (the learner's stop) is `stopped`, `stopped`, `idle`, `quota`, `expired`, `suspended` and `lost`
  pass through, anything else is `ended`. A stream that breaks while the row is still live closes `4002`. The API also reads the row every 3 seconds
  while a stream is open and closes `4000` with the reason once the lab is stopping or gone (or another lab has
  replaced it), because a destroyed machine leaves the runner's SSH connection silent rather than closed. The same tick re-reads the cookie session
  (as the SSE heartbeat does) and closes `4000` with `signed_out` once it is revoked, expired or suspended, so sign-out
  cuts an open shell; a database error keeps the stream open. The exam terminal does the same.
- **`POST /v1/labs`** reads the quota after the item and before the admission transaction, in the start's own
  transaction and after the answer for a repeat of the active start, which is not a start (200, even with the hours
  gone). The month sum and the flag parse are `queue_hours_mail`'s: an integer of 1 to 4 digits, else 0.
- **The seam for the activity poll** is `repo.QuotaEndsAt(ctx, db, learner, startedAt)`: `startedAt` plus the seconds
  left in the month of `startedAt` (`repo.ReadQuota` at that time). The poll calls it on its own transaction before
  inserting the session, so the new row's own elapsed time is not counted twice, and writes the result to
  `machines.quota_ends_at`.
- **The `lab` object** adds `idle_stop_at`, `quota_ends_at` and `ssh`:

```json
{"id": "0194f0f2-...", "state": "running", "...": "the fields of 3.11",
 "idle_stop_at": "2027-01-20T14:47:00Z", "quota_ends_at": "2027-01-20T15:40:00Z",
 "ssh": {"host": "localhost", "port": 2222, "user": "0194f0f3-...", "host_key": "ssh-ed25519 AAAA..."}}
```

  `state` adds `running`. `ssh` is set only while `ready` or `running`, with `DOJO_GATEWAY_ADDR`
  configured and the gateway host key known (read from the runner's health at start and again on the
  next request after a failure); `user` is the row's `runner_id`. `idle_stop_at` is
  `coalesce(last_activity_at, ready_at)` plus 15 minutes while `ready` or `running`, else null.
  `quota_ends_at` is set while `running`. `end_reason` adds `idle` and `quota`. "Stops at" on every
  surface is the earlier of `expires_at` and `quota_ends_at`.
- **`GET /v1/me` adds `quota`** for an active learner, read fresh on every call:

```json
"quota": {"plan": "free", "month": "2027-01", "used_s": 12000, "allowance_s": 36000, "left_s": 24000,
          "pack_left_s": 0, "soft_cap_s": null, "hard_cap_s": null, "state": "ok",
          "resets_at": "2027-02-01T00:00:00Z"}
```

  `used_s` sums the month's `allowance` sessions, an open one up to now. Free: `allowance_s` is
  `free_hosted_h` times 3,600, the caps are null. Supporter (from M8): `allowance_s` is the hard cap
  and both caps are set. `left_s` is `max(0, allowance_s - used_s)` plus `pack_left_s`. `state` is
  `ok`, `low` (Free at 80 percent, Supporter past the soft cap) or `out` (`left_s` under 60). Exam
  time is never in it.

**The activity poll.** One pass, under the class 4 lock `(4, 2)` held while calling the runner and
never with a row lock, like the reconciler; row writes run in their own short transactions, each
guarded on the state and `runner_id` it read.

1. `GET /v1/sessions` (10 s). A failure is logged and ends the pass; so does a failed write in steps 2 and 3, so steps 4 and 5 only follow a report that was read and written in full.
2. A `ready` row with a reported entry (the runner keeps an entry once a connection opened, even if it closed since): insert the session (`started_at` is
   `least(greatest(first_session_at, ready_at), clock_timestamp())`, so a runner clock ahead of the
   database never puts a session in the future), set `running`, `last_activity_at` and `quota_ends_at` (from the
   quota read in the same transaction), and send `event: machine`.
3. A `running` row: `last_activity_at` becomes the later of its value and the report, never later than the database clock (the same skew guard as `started_at`, which also covers step 2's `last_activity_at`).
4. Idle (R31): a `ready` or `running` row with `coalesce(last_activity_at, ready_at)` 15 minutes or
   more in the past moves to `stopping` with `idle`, with `event: machine`.
5. `queue_hours_mail` for every learner with an open session.

Reports for ids no row holds are ignored. The poll sends `event: machine` only when a state changes,
never for a new activity time.

**Timers.** 3.11's expiry already covers `running`, and so does the suspension timer. One timer is
added after expiry, so a tie reads `expired`: a `running` row whose `quota_ends_at` has passed moves
to `stopping` with `quota`.

**Table `hosted_sessions` (migration 00035).**

| Column | Rule |
|---|---|
| `id` | uuid, `uuidv7()`. |
| `org_id`, `learner_id` | Not null; `learner_id` cascades on delete. |
| `machine_id` | References `machines (id)` `ON DELETE SET NULL`, so `prune_machines()` (30 days) never takes a session out of its month. |
| `started_at` | Not null (R32); never later than the database clock at insert (the poll, step 2). |
| `ended_at`, `seconds` | Null together while open (CHECK); `ended_at` is never before `started_at` (CHECK); `seconds` is `ended_at - started_at` in whole seconds, 0 to 14,400. |
| `counted_as` | `allowance`, `pack` or `exam`, default `allowance` (R35; exam rows from M6a). |
| `pack_id` | uuid, null; CHECK it is set only with `pack`. No foreign key until M8 creates `hour_packs`. |

Indexes: unique `(machine_id)` where `ended_at IS NULL` (one open session per machine);
`(learner_id, started_at)` for the month sum; `(started_at)` for the prune.
`prune_hosted_sessions()` deletes rows started more than 13 months ago (fixed, one `DELETE`, `EXECUTE`
revoked from everyone), called from `db/jobs/nightly.sql`.

**The close trigger and E4 function (migration 00035).**

- `close_hosted_session()`, `AFTER UPDATE OF state ON machines FOR EACH ROW WHEN (OLD.state IN
  ('ready', 'running') AND NEW.state IN ('stopping', 'destroyed', 'failed'))`: on the machine's open
  session sets `ended_at` to `greatest(clock_timestamp(), started_at)`, `seconds` to
  `least(14400, greatest(0, extract(epoch FROM ended_at - started_at)))::int` (a session left open
  past 4 hours keeps the real `ended_at` and counts 14,400 seconds) and `updated_at`, so no clock skew
  and no overlong session can fail the CHECK inside the ending update (which would block a stop, a
  timer or the reconciler), then calls `queue_hours_mail` for it. `SECURITY INVOKER`, pinned `search_path`; it runs as `dojo_api`, which is
  granted exactly the columns it writes.
- `queue_hours_mail(learner uuid, at timestamptz)`: `SECURITY INVOKER`, pinned `search_path`, `EXECUTE`
  to `dojo_api` only. It sums the learner's `allowance` sessions of the UTC month of `at` (open ones up
  to `clock_timestamp()`), reads `free_hosted_h` (missing, malformed or 0: it queues nothing), and
  inserts the highest threshold reached that has no row yet (100 when under 60 seconds are left, the
  point where R34 refuses a start; else 80 at 80 percent), with the learner's address copied, `ON
  CONFLICT (kind, ref) DO NOTHING`. A learner with no address gets nothing. M8 replaces the function to
  resolve the plan, as the Go quota does.

**Flags (seeded by 00035).** Read fresh where used, like the ceilings. A missing or malformed value
reads as 0.

| Key | Seed | Meaning |
|---|---|---|
| `free_hosted_h` | `10` | Free hosted hours a month (R34). |
| `supporter_soft_cap_h` | `60` | Past it a Supporter is asked to buy a pack (1.3); served from M5b, applied from M8. |
| `supporter_hard_cap_h` | `100` | A Supporter's hard stop (1.3); served from M5b, applied from M8. |

**A3 system switches.** In the operator service, behind sign-in, with the 3.7 CSRF and Origin rules.

- `GET /flags`: every `system_flags` row: key, value, the effect line, and the last change from
  `admin_audit` (operator login, time, reason). A key outside the registry reads "Not editable here".
- `GET /flags/{key}`: the current value, the effect line, a field for the new value (a checkbox for a
  boolean, a number field with its bounds), a reason box and Change. The page sends no script (the service's CSP allows none), so "both filled" is the
  browser's `required` check on the two fields, and the server refuses the same cases. This page is the confirm step: it shows the current
  value, the effect line and the last change before the post.
- `POST /flags/{key}`: form fields `value`, `expected` (the JSON value the page showed), `reason` (1 to
  500 characters) and `csrf_token`. One `admin.WithAudit` transaction reads the row `FOR UPDATE`, checks
  `expected` and the registry (and the soft and hard pair), updates `value` and `updated_at`, and writes
  action `flag.set`, target type `flag`, target id the key, before `{"value": <old>}`, after
  `{"value": <new>}`. Refusals redraw the form: "That value is out of range (0 to 500).", "The soft
  cap cannot be above the hard cap (100).", "Someone changed this flag since you opened it. It is now
  8.", "Write a reason." Success returns to `/flags` with "Changed hosted_labs_open to true."

| Key | Type | Bounds | Effect line |
|---|---|---|---|
| `hosted_labs_open` | boolean | | "Learners can start hosted labs. Reaches every API task within 30 seconds; running labs are not stopped when it closes." |
| `max_concurrent_machines` | integer | 0 to 500 | "Every running machine, warm ones included. Lowering it stops nothing: new starts wait in line." |
| `max_free_lab_machines` | integer | 0 to 500 | "Lab machines learners hold. Lowering it stops nothing: new starts wait in line." |
| `warm_pool_size` | integer | 0 to 50 | "Spare machines kept running so a start is fast. Each costs money while it waits." |
| `free_hosted_h` | integer | 0 to 100 | "Free hosted hours a month. Applies to the next start; a running session keeps its stop time." |
| `supporter_soft_cap_h` | integer | 1 to 744, at most the hard cap | "Supporter hours after which we ask for an hour pack." |
| `supporter_hard_cap_h` | integer | 1 to 744, at least the soft cap | "Supporter hours after which hosted machines stop for the month." |
| `ai_reviews_enabled` | boolean | | "Writing-task and feedback reviews. Reaches every API task within 30 seconds." |

Later keys join the registry with the milestone that seeds them. A2 also shows the learner's hosted
hours this month and their current machine (3.7).

**E4.** Sent by the outbox (3.3) once `E4` is in its templated kinds, from `hello@` the domain. The
reader takes the month and threshold from `ref`, the allowance from `free_hosted_h` at send time, and
writes month and dates in English, UTC.

- 80: subject "Most of your hosted hours for January are used". Body: "You have used 8 of your 10
  hosted hours for January. When they run out, your hosted machine stops and you cannot start another
  until 1 February. Local labs on your own computer have no limit. See your hours with dojo status
  --quota or on <origin>/app/lab."
  When the threshold is not a whole number of hours (80 percent of 7), it reads "You have used 80
  percent of your 7 hosted hours for January."
- 100: subject "Your hosted hours for January are used up". Body: "You have used all 10 hosted hours
  for January. Hosted machines are off for you until 1 February, when the hours reset. Local labs on
  your own computer have no limit."

**CLI.**

- **`dojo start` (hosted).** When the lab turns ready it sets the current ticket and fetches the bundle
  (R38). Out of hours prints "You have used your 10 hosted hours for January. They reset on 1
  February. Local labs on your own computer have no limit." and exits 1. When the lab is ready it
  writes the `ssh dojo` entry from the lab's `ssh` block (replacing a local lab's entry in
  `dojo_config`) and the host key in `dojo_known_hosts` (0600, dojo-owned, beside `dojo_config`), then
  prints "Your hosted machine is ready. It stops at 14:32, or after 15 minutes without typing." and
  "Connect with dojo ssh or ssh dojo." The entry:

```
Host dojo
  HostName localhost
  Port 2222
  User <runner_id>
  IdentityFile <the key the start sent>
  IdentitiesOnly yes
  UserKnownHostsFile <ssh dir>/dojo_known_hosts
  StrictHostKeyChecking yes
```

- **`dojo ssh` (hosted).** It reads `GET /v1/labs/current`. `ready` or `running`: it refreshes the
  entry, prints "You're on your hosted machine (no internet). Type exit to leave." and runs the system
  `ssh` on the terminal with explicit options: `-F <ssh dir>/dojo_config` (so a broad `Host *` in the
  learner's own config cannot interfere), `-o UserKnownHostsFile=<dojo_known_hosts>`, `-o
  StrictHostKeyChecking=yes`, `-o IdentitiesOnly=yes`, `-i <the learner key>`, `-p <port>` and
  `<user>@<host>`. The host, port, user and host key of the lab's `ssh` block are validated before
  anything is written (a plain host name, a port, the lab's UUID, one `ssh-ed25519` key), and every
  value reaches ssh as one argument, never through a shell. Queued or preparing: "Your hosted machine is not ready yet. dojo status
  shows where it is." A skipped `key` step: "This hosted machine has no SSH key on it, because it was
  started from the web. Use the terminal on the lab page, or run dojo stop and start it again here."
  No `ssh` binary: "dojo ssh needs the ssh command (OpenSSH)." When `ssh` exits non-zero the CLI reads
  the lab once: ended `idle` prints "Your hosted machine stopped after 15 minutes without typing. Your
  work in the repo is safe.", `quota` "Your hosted hours for January are used up, so the machine
  stopped. They reset on 1 February.", `expired` "Your hosted machine reached its 90 minute limit."; a
  lab still running prints, only when ssh itself failed (exit 255, not the shell's own exit status), "If ssh said Permission denied: the machine has the key of the computer that
  started it. Run dojo stop, then dojo start --hosted here."
- **`dojo check` (hosted).** "Checking on your hosted machine. Hosted labs check without a reboot."
  It runs the same `ssh` command line with `bash -s` as the remote command and `check.sh` on stdin (120 s), then does what
  a local full check does: the `check.run` event, the last output, the pass commit (R37). `--quick` is
  accepted and changes nothing.
- **`dojo status`.** The hosted line gives the earlier stop time and, while running, "or after 15
  minutes without typing". `--quota` reads `/v1/me`: "Hosted hours this month: 3 h 20 min used of 10 h,
  6 h 40 min left. They reset on 1 February."; `low`: "Hosted hours this month: 8 h 20 min used of 10 h, 1 h 40 min left. They are running low. They reset on 1 February."; `out`: "Hosted hours this month: all 10 h used. They
  reset on 1 February. Local labs on your own computer have no limit."; with caps set (M8): "Hosted
  hours this month: 61 h used. Fair use: past 60 h we ask you to buy an hour pack, and hosted machines
  stop at 100 h. They reset on 1 February." Logged out: "Hosted hours need dojo login." No answer:
  "Hosted hours: unknown (the API did not answer)." Durations read "45 min", "3 h 20 min", "10 h". `--quota` prints only the hours line, one `/v1/me` call, exit 0 in every case. The reset date is the UTC day of `resets_at` (R33, as E4 writes it), not the learner's local date; stop times stay local. A start refused with `hours_used` reads the allowance from `/v1/me` (the 403 carries only `resets_at`) and leaves the number out if that call fails. `fair_use_reached` prints "You have reached the fair-use limit of 100 h of hosted time for January. They reset on 1 February. Local labs on your own computer have no limit."

**Web.** H1 at `/lab` adds these states to 3.11's. While `ready` or `running` the page refetches
`GET /v1/labs/current` every 60 s, so `idle_stop_at` stays fresh, and reads the quota from `/v1/me`.

| State | H1 shows |
|---|---|
| ready, running (computer) | The ticket title and brief on the left; on the right the terminal labeled "Hosted machine, no internet", "Stops at 14:32" and Stop; below, "Hosted hours left this month: 6 h 40 min." |
| ready, running (under 768 px) | "Your machine is ready. The terminal needs a computer: open this page on one." with the ticket title, "Stops at 14:32", Stop and the warnings below. No socket opens. |
| hours line, low | When `quota.state` is `low`: "Hosted hours left this month: 1 h 30 min. They are running low." (the normal line plus the second sentence). |
| idle warning | From 3 minutes before `idle_stop_at`: "Nothing typed for a while. This machine stops at 14:47 unless you type." |
| quota warning | From 10 minutes before `quota_ends_at`: "Your hosted hours run out at 14:40. The machine stops then." |
| connection dropped, lab still active | "The connection to your machine dropped." and Reconnect, after one automatic retry at 2 s. |
| ended `idle` | "It stopped after 15 minutes without typing." with 3.11's stopped text. |
| ended `quota`, or a start refused with `hours_used` (also on L3) | "You have used your hosted hours for January. They reset on 1 February. Local labs on your own computer have no limit." No Start again. |

The terminal uses JetBrains Mono (already a dependency), 5,000 lines of scrollback, and a "Screen
reader mode" switch (xterm's `screenReaderMode`, remembered per browser in `localStorage`, every read
and write in a try/catch). Tab belongs to the shell, so the line above the terminal says "Press
Ctrl+Shift+X to leave the terminal" and that shortcut moves focus to Stop. Warnings are a polite live
region and always text (section 4). The socket URL is the page's own origin with `ws` or `wss`. L3 with
a ready or running hosted lab shows "Open the terminal", a link to `/lab`, on every ticket and whatever the learner's hosted default.

**Deleting an account and suspension.** `hosted_sessions.learner_id` cascades, so `delete_learner`
needs no change. A suspended learner's running lab is stopped by 3.11's timer, which closes the session
through the trigger; their terminal open is `403 account_suspended`.

**Tables and migrations.** Each migration states its grants (3.7); the renumbering rule of 3.10
applies.

| Migration | Change | `dojo_api` | `dojo_admin` |
|---|---|---|---|
| 00034 (PR 1) | `machines.last_activity_at`, `machines.quota_ends_at` (timestamptz, null); `end_reason` CHECK adds `idle` and `quota` (both end `destroyed`) | `UPDATE (last_activity_at, quota_ends_at)` added | none new (`SELECT` already) |
| 00035 (PR 2) | `hosted_sessions` with its CHECKs and indexes; `close_hosted_session()` and its trigger; `queue_hours_mail()`; `prune_hosted_sessions()` in `db/jobs/nightly.sql`; flags `free_hosted_h`, `supporter_soft_cap_h`, `supporter_hard_cap_h` | `SELECT`; `INSERT (org_id, learner_id, machine_id, started_at, counted_as)`; `UPDATE (updated_at, ended_at, seconds)`; no `DELETE`; `EXECUTE` on `queue_hours_mail` | `SELECT` (A2) |
| 00036 (PR 3) | `system_flags` writable by the operator service | none (still `SELECT` only) | `UPDATE (value, updated_at)`; no `INSERT` or `DELETE` |

The grants test covers all three, including `dojo_api` refused on `UPDATE system_flags` and on
`DELETE FROM hosted_sessions`, and `dojo_admin` refused on `INSERT INTO system_flags`.

**Test plan.** On the local stack. Tests open `hosted_labs_open` and age rows (`ready_at`,
`last_activity_at`, `quota_ends_at`, closed sessions) with the migration-role connection, as in 3.11;
no clock override exists in the product.

- Gateway: a Go SSH client against the published port gets a root shell (`id -u` is 0) with the
  authorized key; another machine's `runner_id`, an unknown one, a wrong key and a lab with an empty
  `learner.pub` are refused alike; `tcpip-forward`, `direct-tcpip`, `env` and agent requests are
  refused; `sftp` works; the 5th connection to one machine is refused; the host key equals the health
  route's `gateway_host_key`.
- Isolation, added to 3.11's: a machine cannot reach the gateway listener, and a machine that routes
  through the runner's address reaches neither the internet nor `api` (`ip_forward` 0).
- Terminal: a WebSocket through Caddy with a session cookie echoes a command, resizes, and closes with
  `4000` and `stopped` when the lab is stopped; a wrong `Origin`, a bearer, no lab, a queued lab and an
  11th open in a minute get their codes.
- Activity and sessions: the first SSH connection opens one session and `running`; typing moves
  `last_activity_at`, output alone does not; an aged row stops with `idle` and its session closes with
  its seconds; a ready row nobody joins stops after its aged `ready_at`; a failed activity poll stops
  nothing.
- Clock skew: a runner whose clock is ahead (a `first_session_at` in the future) gets a session that
  starts at the database time, and stopping that lab, its timers and the reconciler still end it with
  `seconds` 0 or more.
- Quota: closed sessions summing to 9 h 58 min make the next session's `quota_ends_at` two minutes
  after it opens, the aged row stops with `quota`, the next start is `403 hours_used`; a session started
  on the last day of a month counts in that month (SQL with fixed times); `/v1/me` `quota` matches the
  sums in each case.
- E4: 80 and 100 percent each arrive in Mailpit once, across repeated polls and the close trigger; only
  100 when both are crossed at once; none for a learner with no address.
- A3: a flag change writes the row and its audit row in one transaction; a stale `expected`, a value
  out of bounds, a soft cap over the hard cap and an empty reason change nothing; opening
  `hosted_labs_open` reaches `POST /v1/labs`.
- CLI: `dojo start --hosted`, `dojo ssh` (non-interactive through a pseudo-terminal), `dojo check`
  passing a fixture ticket with its `check.run` event, `dojo status --quota`.
- End to end: A3 opens hosted labs, the CLI starts, connects, checks; idle and quota stops follow. The
  repo has no browser end-to-end profile yet, so the browser path is the API's WebSocket end-to-end test
  plus a manual check at close: `/app/lab` on the dev stack, type `echo ok`, read `ok`, desktop and 390 px.

**Build order.** Small PRs, one concern each, under about 300 lines of code where possible, tests and
docs in each; one open PR per lane; integration lanes pass `IT_PROJECT=dojo-it-<lane>` and, from PR 8,
pick their own gateway port (R43).

| PR | Lane | Concern | Needs |
|---|---|---|---|
| 1 | api | Migration 00034 | |
| 2 | api | Migration 00035 (`hosted_sessions`, the trigger, `queue_hours_mail`, the prune, the three flags), the grants test | 1 |
| 3 | admin | Migration 00036 and `internal/flags` (the registry, parsing and bounds) | |
| 4 | api | The API's flag readers (`ai_reviews_enabled`, `hosted_labs_open`, the ceilings) move onto `internal/flags` | 3 |
| 5 | runner | `control.ReadFile`, the gateway host key (R28), `gateway_host_key` on health | |
| 6 | runner | `internal/runner/activity` and `GET /v1/sessions` | |
| 7 | gateway | The gateway server: listener by label, the key check, channel policy, limits; unit tests against an in-process SSH server | 5, 6 |
| 8 | gateway | Compose: the `gateway` network, the published port, `ip_forward` 0, `DOJO_GATEWAY_ADDR` on the API, the per-lane port in `make test-integration`; integration tests of the gateway and the two isolation checks | 7 |
| 9 | runner | The terminal route over mTLS and `github.com/coder/websocket` | 6 |
| 10 | api | Runner adapter additions (sessions, terminal dial, host key cache), the `lab` object fields, `running` in the view | 1, 5, 6 |
| 11 | api | The quota (plan function, month sum, `/v1/me` `quota`), `403 hours_used` on `POST /v1/labs`, the quota timer | 2, 10 |
| 12 | api | The activity poll (lock `(4, 2)`): sessions, `last_activity_at`, idle stop, `queue_hours_mail` | 11 |
| 13 | api | `GET /v1/labs/current/terminal`: checks, budget, relay, close reasons; the Astro dev proxy `ws: true` | 9, 10 |
| 14 | mail | The E4 template and its sender wiring | 2 |
| 15 | cli | The hosted `lab.Backend` over the system `ssh`, the gateway entry and known-hosts file, `dojo ssh`, the start's current ticket and bundle (R38), ready copy | 8, 10 |
| 16 | cli | `dojo check` on a hosted lab, the reasons after `ssh` exits | 15 |
| 17 | cli | `dojo status --quota`, the out-of-hours start copy | 11, 15 |
| 18 | web | `@xterm/xterm` and `@xterm/addon-fit` (pinned, justified), `Terminal.tsx` as a lazy chunk, the frame protocol, reconnect, screen reader mode | |
| 19 | web | H1 ready and running with the terminal, warnings, new endings, hours line (the `quota` of `/v1/me`), phone copy; L3 "Open the terminal" | 11, 13, 18 |
| 20 | admin | A3 `/flags` screens with confirm, reason and audit | 2, 3 |
| 21 | admin | A2 hosted hours and current machine | 2 |
| 22 | api | End-to-end integration test: A3 opens, CLI start, `dojo ssh`, `dojo check`, the browser terminal, idle and quota stops, E4 | 4, 8, 12, 13, 14, 16, 17, 19, 20, 21 |
| 23 | docs | Close-out: README and runbook for `DOJO_GATEWAY_PORT`, `DOJO_GATEWAY_ADDR`, `DOJO_MACHINE_ACTIVITY_SECONDS`, A3 and opening `hosted_labs_open`; `docs/plan.md` M5b done; the card's `next_gate` | 22 |

Lanes start in parallel at once: api (1), admin (3), runner (5, 6), web (18); mail starts after PR 2,
gateway after PRs 5 and 6. Migration order is 00034 (PR 1), 00035 (PR 2), 00036 (PR 3); if PR 3 merges
first it takes 00034 and the others renumber. Size watch: PRs 7, 12, 13 and 15 are the largest; a
builder who finds one over about 300 lines splits it along the same seams (for example the limits out
of PR 7) and records the split here.

### 3.13 Exam contracts (M6a)

Decided 2026-12-04 (PR 0 of M6a). Same rule as 3.8 to 3.12: later milestones add fields, states and
event names and do not rewrite these. Everything is checked by integration tests on the local stack
(section 1.7): the real runner, gateway and container backend, real mTLS, a real SSH client, a real
WebSocket through Caddy and Mailpit for E2 and E3, no mocks. Migrations are numbered from 00037. New API
routes answer errors as in 3.11; only the new codes are listed. Rulings continue from R44.

**What M6a builds, and what it does not.** M6a builds the work day end to end on the local stack: the
exam content format and a fixture exam, who can start, preflight, exam machines (kind `exam`, reserved
slots, their own warm pool), the server clock and the exam sweeper, pause, answer autosave, submit,
defend, a scoring seam with a deterministic stand-in, publication through `publish_attempt`, the
`grade_pending` move and its wait screens, role passes, E2 and E3, R4, the track record R5 with its
share link and opt-in name, extra time in S1, operator void in A2, and the end of an attempt whose
machine is lost (R68). It builds no checker, no Bedrock rubric reviewer,
no A1 review queue, no appeals and no evidence volumes: those are M6b, and M6b plugs into the seams
below (R44, R46, R47). C3 (the real exam pool) is written in parallel; nothing here waits for it (R48).
M6a is done when, on the local stack with the fixture catalog, a learner who passed every Support L1
ticket (or tests out) opens L6, runs `dojo exam check`, starts, watches H1 prepare an exam machine
outside the lab ceiling, opens the browser terminal (or `dojo exam` through the gateway) and the clock
starts; answers autosave; the one pause cuts the SSH session and refuses a new one until resume; the
warnings show at 30, 10 and 5 minutes (tests age the clock); the learner submits, or the sweeper submits
at the deadline; defend is answered or skipped; the stand-in scores; a Not yet is published with one
retry date and E3 reaches Mailpit; with `pass_review_required` off a pass is published, the role pass is
written, E2 reaches Mailpit, R4 and R5 show "Verified by Stack Dojo", and the share link opens signed out;
with it on, a pass waits in `grade_pending`; an operator voids an attempt in A2 with a reason (audited),
its machine is destroyed and the learner can start again at once; the exam's session never shows in the
hosted hours; and deleting the account during an exam writes the tombstone.

**Rulings.** Each one is a decision of this section, with its reason.

| # | Ruling | Why |
|---|---|---|
| R44 | Scoring goes through one seam, `internal/exam/score`: `Scorer.Score(ctx, Attempt) ([]ItemResult, error)`, an `ItemResult` being `{Code, Passed, RubricResult (json), LearnerSummary, InternalOutput}` and `Attempt` the type below ("The `Attempt` the scorer gets"), which already carries what M6b's checker reads. M6a ships one implementation, `standin`, chosen by `DOJO_EXAM_SCORER` (default `standin`; M6b adds `checker` and makes it the default); the API refuses to start with `standin` unless `DOJO_ENV=local`, and refuses an unknown value. M6b adds `checker` (machine items on the checker, rubric items through the review adapter of 1.4). | M6a reaches results and role passes without the checker or Bedrock, and M6b swaps an implementation, not a contract: the item rows, `provisional_result` and `publish_attempt` are the same. An operator-entered result would need A1 (M6b) and would put a person on every Not yet, against 2.7. |
| R45 | The stand-in is deterministic and reads nothing from the machine (rules below). | As M4's AI stand-in: a test chooses the outcome by what it types. Reading the machine would fix a check format before the M6b spike decides it, and running checks inside the guest is what ADR 0001.3 rules out. |
| R46 | In M6a the exam machine is destroyed at submit, its `/etc` state volume included. Stopping it for the checker (`machines.state` `checking`), keeping the root volume as evidence until the appeal window ends, and `teardown_jobs` arrive with M6b. Void and account deletion end the machine through `stopping` and the reconciler, as for labs. | Appeals, the only reader of the evidence, and `DetachDisk` are M6b; the stand-in needs nothing from the disk. M5a's worker and reconciler already guarantee every destroy, so a second queue would have nothing to do until a volume outlives its machine. |
| R47 | M6a builds the `grade_pending` move and the learner's wait (L6 "Submitted. Checking your pass.", `dojo status`), not A1. Migration 00039 seeds `pass_review_required` `true` in every environment; the dev stack and tests turn it off with `make flag KEY=pass_review_required VALUE=false` or the migration-role connection. `admin_publish_attempt` lands with A1 in M6b, its only caller. | One migration for every environment, failing safe. Section 8's "the local compose seed turns it off" becomes a developer step, as `hosted_labs_open` was in M5a. A pass that waits with no queue is harmless where no learner exists. |
| R48 | Exam content is data in the private catalog repo under a reserved top-level `exams/` directory (format below), loaded by the catalog load job. A role with `has_exam` true and no loaded variant is valid and its exam reads `exam_not_ready`. The repo's fixture catalog (`internal/catalog/testdata/catalog`) gets one Support L1 exam with one variant, used by every test and by the dev stack. | M6a must not wait for C3, and the catalog that has Support L1 today has no exam. One format for the fixture and for C3, so the real pool loads without code changes. |
| R49 | An exam has one or more **variants** (a full work day each). The variant is drawn at Start: one this learner has not taken for the role, else the one taken longest ago, ties broken at random; it is stored on the attempt. A variant missing from a later load is marked retired and never drawn, and is kept for the attempts that used it. Every attempt with a `variant_id` counts as taken, a `lost` one included (R68). | Plan C3 asks for variants per attempt, so a retry is a new work day. Attempts must keep pointing at what was taken, and 3.8 refuses a load that drops rows with progress. A learner whose machine was lost has read that work day's messages, so drawing it again would give a head start. |
| R50 | An attempt row is created in `preflight` by `POST /v1/exams/{role}/attempts` (the L6 button or `dojo exam check`). In `preflight` or `preparing` the learner may cancel: the row is deleted, nothing is spent. A machine that ends for any reason but `canceled` and `voided` while the attempt is `preparing` (`setup`, `start_failed`, `lost`, `expired`, `suspended`) puts the attempt back to `preflight`. | The clock has not started (2.2 H1: "start failed, retry; the clock has not started"), so nothing should count. Any end counts, not only `failed`: a `ready` machine nobody connected to can expire (`destroyed`, `expired`) if the sweeper misses its clock start, and the attempt must not stay `preparing` with no machine. `canceled` is the learner's own cancel, which deletes the row. This adds two arrows to the 2.7 diagram (`preparing` to `preflight`, and the cancel). |
| R51 | Exam machines are `machines` rows of kind `exam` with `attempt_id` set. `system_flags.max_exam_machines` (seeded 2) is the number of exam slots, carved out of `max_concurrent_machines` and outside `max_free_lab_machines`; the exam pool (R52) lives inside the carve-out. An exam is never queued: Start with no usable warm exam row and no free slot is `503 exam_full` and the attempt stays in `preflight`. A lab start or a lab pool refill counts the free exam slots as taken. | 1.3: exams are never queued behind labs and an exam that passed preflight never loses its slot. A fixed carve-out keeps both counts exact under the one admission lock `(4, 0)`. |
| R52 | Exams have their own warm pool, `system_flags.exam_warm_pool_size` (seeded 0, at most `max_exam_machines`): pool rows of kind `exam`, created with that kind, refilled only while exams in use plus the pool stay under `max_exam_machines`. Absorbing a warm exam row needs no free slot: the row moves from the pool to the attempt and the exam total does not change. An exam never takes a lab pool machine. | A container's `dojo.kind` label is fixed at create, and the runner's reaper keys on kind and creation time (R7): a lab machine taken by an exam would be reaped at 3 hours, inside a 4 h 30 min shift. 2.7's "uses a warm machine when one exists" holds within the exam pool. Counting a warm row against the slot it is about to fill would make a pool as large as the slots refuse every Start. |
| R53 | The runner destroys any `exam` instance created more than 9 h 15 min ago. Invariant: warm lifetime (1 h) + preparing cap (10 min) + unconnected wait (15 min, R54) + the longest shift `exam.yaml` allows (240 minutes x 1.5) + the longest pause it allows (30 min, R56) + the 1.3 cap after the deadline (1 h) + margin (20 min) = 9 h 15 min. The validation bounds (`duration_minutes` at most 240, `pause_minutes` at most 30) and the backstop are constants of one package, `internal/exam/limits`, imported by `internal/catalog` and the runner's reaper. | R7's backstop for the longer kind. The runner keeps no state (R1) and a warm row has no attempt yet, so the backstop cannot follow each exam's own limits; bounding the content keeps one number true. The unit test asserts the sum against the validation bounds themselves, so widening a bound without the backstop fails it. |
| R54 | The clock starts at the first connection to the exam machine: the exam terminal route starts it itself before the upgrade, and the activity poll (R30) starts it for an SSH connection, at the reported `first_session_at` (clamped as in 3.12). If nobody connects, the sweeper starts it 15 minutes after the machine's `ready_at`. `deadline = started_at + duration_s x time_factor`, `duration_s` from the snapshot (R67); `time_factor` is 1.5 when `learners.extra_time` is on at Start, else 1, and is fixed for the attempt. | 2.7: the clock starts when the terminal opens. A reserved slot cannot sit idle for hours; 15 minutes is R31's number. Copying the factor at Start means a settings change mid-exam does nothing. |
| R55 | Exam machines are never stopped for idle or quota: no `idle_stop_at`, no `quota_ends_at`. Their session is a `hosted_sessions` row with `counted_as = exam`, opened by the activity poll and closed by the 3.12 trigger. That trigger and the `seconds` CHECK cap a session at 14,400 seconds (migration 00035); migration 00038 raises the cap to 36,000 for `counted_as = exam` (both the CHECK and `close_hosted_session()`), above the R53 backstop, and keeps 14,400 for the rest. Their `expires_at` is `deadline` plus 1 hour while the clock runs (moved with the deadline), `ready_at` plus 30 minutes before it starts. | 1.3: the exam is never metered and its session is for cost tracking only. A learner writing in the answer boxes types nothing into the terminal, so idle stop would end a live exam. |
| R56 | Pause is the attempt's; the machine stays `running` (`machines.state` `paused` stays unused). Pausing closes access: the runner empties `learner.pub` (`PUT keys []`) and closes every open connection to the machine (a new `disconnect` route), and the API refuses the exam terminal. Resuming (the learner, or the sweeper once `pause_s` has passed) moves the deadline by the time actually paused and writes the key back. `exam_attempts.access` records what the machine was last told (`open`, `closed`); the route and the sweeper send it until it matches the state. While the attempt is `paused`, the sweeper also sends `PUT keys []` and `disconnect` on every pass, whatever `access` says. | The gateway refuses an empty `learner.pub` (R26), so the machine holds the pause and the runner keeps no state (R1). Leaving the machine `running` keeps the 3.12 session and trigger unchanged. A runner hiccup is retried, never left as an exam that cannot be reached or a pause that does not close. The learner is root on the machine and can leave a job that writes `learner.pub` back, so a pause is enforced again every 15 seconds, not only on a mismatch. |
| R57 | Answers are written only while the attempt is `running` and before its `deadline`, enforced by a trigger on `exam_artifacts` against `clock_timestamp()`. The page saves 2 seconds after typing stops and when focus leaves a box. | 2.7: "whatever is autosaved at the deadline is what is graded" holds in the database, whatever the API or a slow request does. Writing while paused would turn the pause into free time. |
| R58 | The exam sweeper runs in every API task every 15 seconds, one at a time under `pg_try_advisory_xact_lock(7, 0)` (class 7, the next free one in the 3.8 registry), held only while it picks rows; runner calls and row writes run outside it, each guarded on the state it read. | 2.7 fixes the 15 seconds and the advisory lock. Holding it across runner calls would let one slow call stop every clock, as R16 and R30 avoid for class 4. |
| R59 | Defend lands in M6a. At submit the API writes three questions from the variant's authored `defend` list; M6b, which first reads the disk, fills them from a template with the files and lines of the diff (no AI, decided by Cesar 2026-12-04) and keeps the authored ones as the fallback for an empty diff. | `publish_attempt` waits for `defend_closed_at` (3.7), so the window and its states must exist for M6a to publish anything. The diff needs the disk read of M6b. A template needs no model call, cannot be steered by what the learner wrote, and costs nothing for a step that is never scored. |
| R60 | Who can start, in this order, each failure a reason code L6 names: the role has an exam with a variant (`exam_not_ready`); not already passed (`passed`); every ticket of the role passed, `revisit` counting (`tickets_left`, with the count), skipped by `test_out` when the exam allows it; no open attempt other than the one being started (`open_attempt`, with its role; the learner's own `preflight` attempt of this role, which Start needs, never counts); `retry_after` of the latest published attempt and any tombstone for the learner's GitHub id and role are past (`retry_wait`, with the date); `advanced` roles need Supporter (`supporter_only`, unreachable in v1). The CLI's preflight lines (version, SSH reachable, no local lab) are shown and stored but do not block Start (advisory, decided by Cesar 2026-12-04). | 2.7's rules, one code each so L6, `dojo exam check` and the API agree. The browser terminal reaches the machine without the CLI (2.7), so blocking on CLI lines would refuse a learner who needs nothing from it. |
| R61 | A learner holds one machine. An exam Start is `409 lab_open` while a hosted lab is active; `POST /v1/labs` is `409 exam_open` while an attempt is `preparing`, `running` or `paused`. | Preflight's "no other lab" (2.2), the ceilings stay simple, and the gateway and terminal never have to choose between two machines. |
| R62 | Publication runs in the sweeper: an attempt `submitted` with `provisional_result` set and `defend_closed_at` set goes to `publish_attempt`, which publishes a Not yet or, with `pass_review_required` off, a pass; with it on the function returns `review` and the API moves the attempt to `grade_pending`. Publishing queues E3 always, E2 unless the learner turned off the `role_passed` email, and an `exam` inbox item (push by the `role_passed` pref on a pass, the `exam` pref otherwise). `retry_after` (publication plus 7 days) is set on a Not yet only. | One place decides, every 15 seconds, so neither defend nor scoring needs to know which finished last. E3 is a result, not a notice, and the `exam` pref has no email channel (3.10); E2 has a toggle there. A pass has nothing to retry. |
| R63 | The track record (R5) is derived on read, never stored: one entry per role of the learner's path that is passed, and one per ticket or practice item passed. A role entry reads "Verified by Stack Dojo" only with a `role_passes` row; every other entry, Foundations included, reads "Practice". The private view lists everything; the shared view lists role entries and the items the learner chose (`record_items.shown`). | 2.2 R5 and 3.2: only the exam is authoritative. Foundations has no exam, so by that rule it cannot be verified: it reads "Practice" (decided by Cesar 2026-12-04). Deriving it means a void or a deletion needs no second write. |
| R64 | Sharing: turning it on makes a token of 32 random bytes (base64url, 43 characters), stores its SHA-256 in `learners.record_token_hash` and shows it once; regenerating replaces the hash, turning off clears it. The public page is the SPA at `/r/:token`, which Caddy serves as the app's index with `X-Robots-Tag: noindex` and `Referrer-Policy: no-referrer`; it reads `GET /v1/records/{token}`, which needs no credential, is limited per IP, and answers `404 not_found` alike for an unknown, revoked or unshared token. The raw token never reaches a log or a trace: Caddy keeps no access log for `/r/*` and `/v1/records/*` (it has no access log today; one added later skips both paths with `log_skip`), the API logs `r.Pattern` and never `r.URL.Path` or the token for both routes, the per-IP limiter logs no path, spans (when tracing lands) are named by pattern, and Caddy's default logger, which every Caddy log line goes through, runs a global filter that replaces the request URI and deletes the `Referer` request header and the `Location` and `Content-Location` response headers (both as `resp_headers` and as the reverse proxy's debug-line `headers`), so those fields never hold the token in an edge log line, whether or not an error route takes the failure; other fields, such as `Origin`, are not filtered, and the AWS edge's access logs (M0b) drop both paths. | 2.2: opt-in, unguessable, revocable, not listed. The referrer rule keeps the token out of other sites' logs, and the redaction keeps it out of ours, where anyone with log access could open the record; one 404 for every miss tells a prober nothing. |
| R65 | Void is an A2 action for any operator, with a reason (1 to 500 characters), a confirm page showing the attempt as it was drawn, and `admin.WithAudit`, on an attempt in any state but `voided` and `lost`. `void_attempt` drops the result and `retry_after`, deletes the role pass, moves the attempt's live machine to `stopping` with `voided`, and adds an `exam` inbox item; no email (decided by Cesar 2026-12-04). A machine lost mid-exam never voids the attempt: it ends it as `lost` (R68). | ADR 0002: `dojo_api` cannot void, so an automatic void would need a privilege the public API must not have. The learner can start again at once (A2, 3.7). A void is an operator's correction the learner sees in the app; an email would read as a result. A `lost` attempt has no result, pass or retry date to drop, so a void would only erase why it ended. |
| R66 | Deleting an account during an exam (S1 or A2) writes an `exam_tombstones` row with `retry_after` now plus 7 days when an attempt has started (`preparing`, `running`, `paused`, `submitted` or `grade_pending`; a `preflight` one has not), or the running wait of the latest published Not yet; `delete_learner` then deletes the learner's `machines` rows before the learner row, the attempt rows go with the learner (cascade), and the reconciler destroys the orphan instance. | 3.5, without a second teardown path (R46). A `preflight` attempt writes no tombstone because Start (R50) has not run: no machine, no variant and no exam taken, and a cancel returns an attempt to `preflight`. Deleting the machine rows first means the attempts' cascade never sets `attempt_id` null on a live exam row, which its CHECK would refuse ("Table `machines`" below), whatever order Postgres fires the cascades in. |
| R67 | At Start the attempt takes a snapshot of what it was given: `exam_attempts.def_snapshot` (jsonb: the def's `catalog_version`, `duration_s`, `pause_s`, `pass_items` and `parts`, the items `{code, kind, part, title}` in order, the variant's `parts` and `defend`, and its `bundle_key`, `bundle_sha256` and `bundle_bytes`), written by the API with `variant_id`, and the variant's rubrics copied into `exam_attempt_rubrics` by a `SECURITY DEFINER` trigger when `variant_id` is set. Both are set once and never change (the guard trigger); an attempt sent back to `preflight` (R50) keeps them for its next Start. Everything after Start reads the snapshot: the clock, the attempt object, the answer check, the defend questions, the machine's setup, the scorer, `exam_rubrics` and `publish_attempt`. A catalog load may then change or drop anything an attempt took, and never deletes an exam bundle object. | A load refused while any attempt is open would block every deploy for as long as one pass sits in `grade_pending`; a snapshot grades the attempt by what the learner was shown and leaves the load free. The rubrics stay out of every column `dojo_api` can select. |
| R68 | An exam machine is **lost** when the attempt's newest `machines` row (by `created_at`) has reached `stopping`, `failed` or `destroyed` with `end_reason` `lost` (the reconciler, 3.11) or `expired` (the timer), while the attempt is `paused`, or `running` before its `deadline`. The attempt then moves to a new terminal state, `lost`, by `dojo_api`: in the exam sweeper (step 7 below), or in the submit transaction when the learner submits first (the route answers `409 exam_machine_lost`). The move sets `lost_at` and `access` `closed`, clears `paused_at` (adding the time paused to `paused_s`), leaves `result`, `items_passed`, `provisional_result` and `retry_after` null, and keeps `started_at`, `deadline`, `variant_id`, `def_snapshot` and the answers in `exam_artifacts` for audit (R57 already refuses writes). It adds one `exam` inbox item, `ref` `<attempt id>:lost`, pushed by the `exam` pref; no email. `lost` is not open, so the learner may start a new attempt at once: no retry date, and `delete_learner` writes no tombstone for it (R66 reads only an open attempt or a published Not yet). It counts as taken for the variant draw (R49). Not covered, on purpose: a `preparing` attempt keeps R50 (back to `preflight`, the clock never started); a `running` attempt past its deadline is submitted as usual, because its answers were final at the deadline (R57); a `suspended` end leaves the attempt to an operator (as today); in M6a a `submitted` attempt no longer has a machine (R46), and M6b, which keeps it in `checking`, decides what a loss there means (section 3.14, R78). | Decided by Cesar 2026-12-04: the learner did nothing wrong, so a lost machine must not cost a result or a 7-day wait. A state of its own, not a void, keeps ADR 0002: `dojo_api` gets one more move (`running` or `paused` to `lost`) and never `voided`, and that move writes no result, pass or retry date, so a compromised API gains nothing it could not get by not submitting. The guard trigger checks the machine row itself, so a bug cannot end a healthy exam; it is not tamper-proof (`dojo_api` may write `machines.end_reason`), which is accepted because the move gains a compromised API nothing, and the reconciler's mass-loss guard (3.11) means a runner outage marks nothing lost. Accepted risk: the learner is root on the machine and may make it vanish to leave a bad work day; it never yields a pass, the next attempt draws another variant when one exists, and A2 lists every lost attempt. |
| R69 | The shared record shows a display name only when the learner sets one: `learners.record_name`, null by default, set and cleared on R5 (`PUT /v1/record/name`). It is 1 to 40 characters after trimming, one line, NFC-normalized, with no control characters (Unicode Cc), no bidirectional controls (U+202A to U+202E, U+2066 to U+2069) and no line or paragraph separators; the API stores it trimmed and a CHECK repeats the length, trim and control-character rules. It is never prefilled or derived from the GitHub login, the username or the email: only what the learner typed. `GET /v1/records/{token}` adds `name` only when it is set, and the public page shows it as the heading with "Name given by the learner." under it. Clearing it or turning sharing off takes it off the page at once (the record is derived on read, R63); it goes with the learner on deletion. | Decided by Cesar 2026-12-04. An anonymous "Verified by Stack Dojo" record proves a pass but not whose, so the person reading it cannot tie it to anyone. Opt-in and off by default keeps 2.2's privacy default: nothing about the learner is on the shared page unless they choose it. A typed name, not a "show my GitHub login" switch, lets a learner use the name an employer knows without pointing at an account. Dojo verifies the exam, not the name, and the page says so. |

**Pieces.**

| Piece | Where | What it does |
|---|---|---|
| Exam content | `internal/catalog` (`exam.go`), `internal/catalogload` | Strict decoding of `exam.yaml` and `variant.yaml`, the exam bundle, the load into the exam tables. |
| Scoring | `internal/exam/score` | The `Scorer` interface, the stand-in (R44, R45). No database import. |
| API side | `internal/server` (`exams.go`, `examclock.go`, `examsweeper.go`, `examscore.go`, `record.go`, `email_e2e3.go`), `internal/server/repo` | The routes, the clock, the sweeper, the scoring worker, the record, E2 and E3. |
| Runner | `internal/runner/backend`, `container`, `routes`, `reaper`, `gateway`, `activity` | `KindExam` everywhere `KindLab` is accepted or listed, the exam backstop (R53), `disconnect`. |
| A2 | `internal/admin` (`attempts.go`) | The attempts list and the void form. |
| CLI | `internal/cli` (`exam.go`), `internal/sshconfig` | `dojo exam check`, bare `dojo exam`, `dojo exam submit`, the `ssh exam` entry, `status`, the `mcp` refusal. |
| Web | `app/src/pages/exam/` (`Rules.tsx`, `Machine.tsx`, `Day.tsx`, `Defend.tsx`, `Result.tsx`), `Passed.tsx`, `Record.tsx`, `PublicRecord.tsx` | L6, H1 for the exam, R3/H2, defend, the results, R4, R5, the public record. |

**Exam content.** The catalog repo gets a top-level `exams/` directory (no role may be named `exams`),
one directory per role and one per variant inside it. Decoded as strictly as `ticket.yaml` (an unknown
key is an error naming the file); the deploy job and the tests validate with the same Go code.

`exams/<role>/exam.yaml`, the rules and the scored items, shared by every variant:

```yaml
role: support-l1
duration_minutes: 180
pause_minutes: 15
pass_items: 4
test_out: true
parts:
  - {code: ticket, title: "A ticket from Javi"}
  - {code: brief, title: "A vague brief from Lucía"}
  - {code: incident, title: "An incident"}
  - {code: handoff, title: "The handoff"}
items:
  - {code: fixes, kind: machine, part: ticket, title: "The fixes, checked on the machine"}
  - {code: reply, kind: rubric, part: ticket, title: "Your reply to Javi"}
  - {code: brief, kind: rubric, part: brief, title: "Your questions on the brief"}
  - {code: update, kind: rubric, part: incident, title: "Your incident update"}
  - {code: handoff, kind: rubric, part: handoff, title: "Your handoff"}
```

| Field | Rule |
|---|---|
| `role` | A role in `catalog.yaml` with `has_exam` true; equals the directory name. One `exam.yaml` per such role at most. |
| `duration_minutes`, `pause_minutes` | 30 to 240, and 0 to 30, the bounds of `internal/exam/limits` (R53). Stored as `duration_s` and `pause_s`. |
| `pass_items` | 1 to the number of items. |
| `test_out` | Optional, default false: the learner may skip the tickets rule (2.7; only Support L1 sets it in v1). |
| `parts` | 1 to 6, codes `[a-z][a-z0-9-]{0,23}` distinct, `title` 1 to 80 characters, in the order the strip shows them. |
| `items` | 1 to 8, codes as parts and distinct, `kind` `machine` or `rubric`, `part` one of the parts, `title` 1 to 80 characters; every part has at least one item. A `rubric` item is an answer box. |

`exams/<role>/<variant>/variant.yaml`, one work day, beside its `setup.sh` and an optional `checks/`
tree:

```yaml
id: support-l1/day-01
parts:
  ticket: {from: {name: Javi, role: Reception}, body: "The printer on floor 2 ..."}
  brief: {from: {name: Lucía, role: Marketing}, body: "Can you make the shared drive ..."}
  incident: {from: {name: Monitoring, role: Alert}, body: "web-01 disk at 98% ..."}
  handoff: {from: {name: Carmen, role: Team lead}, body: "Before you go, leave a handoff ..."}
rubrics:
  reply:
    - {id: cause, text: "Names what was wrong in words Javi understands", required: true}
    - {id: next, text: "Says what Javi should do if it happens again", required: true}
    - {id: tone, text: "Polite, no blame", required: false}
  brief: [...]
  update: [...]
  handoff: [...]
defend:
  - "Why did you change the queue instead of reinstalling the driver?"
  - "..."
  - "..."
```

| Field | Rule |
|---|---|
| `id` | `<role>/<variant>`, as a ticket id (3.8); equals the directory path. |
| `parts` | Exactly the parts of `exam.yaml`; `from` is `{name, role}`, each 1 to 40 characters, one line (as a story's, 3.10); `body` Markdown, 1 to 8,192 bytes, raw HTML not rendered. |
| `rubrics` | Exactly the `rubric` items of `exam.yaml`; each 1 to 12 criteria, `id` `[a-z0-9-]{1,32}` distinct within the item, `text` 1 to 200 characters, `required` a boolean, at least one required. Never served to a learner or a CLI (3.4). |
| `defend` | Exactly three strings, 1 to 300 characters each (R59). |
| `setup.sh` | Required: breaks the machine for this work day, run as root like a ticket's (3.11, R9). |
| `checks/` | Optional in M6a and copied into the bundle as is; its format is section 3.14's (R76). |

The **exam bundle** is a `tar.gz` of `setup.sh` and `checks/` only, built by the same reproducible rules
as a ticket bundle (3.8), stored at `exams/<variant id>/<sha256>.tar.gz` in the private bucket, never
under `bundles/`. No route serves it and the CLI never embeds it (the `katas.go` embed patterns stay
ticket-only). The catalog load job may put under `exams/`, the API may get from it, and nothing else
reads it.

**The load.** In the same transaction as the rest of 3.8: `exam_defs` and `exam_items` are upserted by
role, `exam_variants` by id. A variant missing from the load gets `retired_at` set (R49); one that
returns has it cleared. Attempts read their snapshot (R67), so the load may change or drop exam items,
parts, rubrics and defend questions while attempts exist; it never deletes an exam bundle object (the
`Put` rule of 1.7 never overwrites, and the load deletes nothing under `exams/`). The fixture catalog gets
`exams/support-l1/exam.yaml` (the one above) and `exams/support-l1/day-01/` with a `setup.sh` that
writes a known broken config under `/etc`, so the dev stack has an exam after `make catalog-load`.

**The `Attempt` the scorer gets (R44).** Built by the scoring worker from the attempt row, its snapshot
(R67), `exam_rubrics` and `exam_artifacts`; `internal/exam/score` imports no database package.

```go
type Attempt struct {
	ID, LearnerID, RoleID, VariantID string
	SubmittedAt time.Time
	PassItems   int
	Items       []Item                 // the snapshot's items, in order
	Rubrics     map[string][]Criterion // rubric item code to its criteria (exam_rubrics)
	Answers     map[string]string      // rubric item code to the saved body; a missing key is no answer
	Bundle      Bundle                 // the variant's exam bundle: Key, SHA256, Bytes (checks/ lives in it)
	Machine     *Machine               // ID, RunnerID, InstanceID; nil when the attempt has no machine left
}

type Item struct{ Code, Kind, Part, Title string }
type Criterion struct {
	ID, Text string
	Required bool
}
type Bundle struct {
	Key, SHA256 string
	Bytes       int64
}
type Machine struct{ ID, RunnerID, InstanceID string }
```

In M6a the machine is destroyed at submit (R46), so `Machine` is nil by the time scoring runs and the
stand-in never reads it. M6b keeps the machine in `checking` and fills `Machine`, so its checker gets the
machine handle, the variant and its `checks/` bundle, and the answers with no change to the type.

**The stand-in scorer (R45).** For each item of the attempt's snapshot, from `Attempt.Answers`:

- A `machine` item passes unless some answer body contains `[[standin:fixes-fail]]`.
- A `rubric` item passes when its body contains every `required` criterion id of the variant's rubric
  as a whole word, case-insensitive (the matching of M4's stand-in, 3.10); an empty or missing body
  fails. `rubric_result` holds each criterion `{id, met, evidence}` with M4's evidence rule.
- `learner_summary` is "Met the bar." or "Did not meet the bar yet." (never a criterion's text, 2.7);
  `internal_output` is `standin` and the ids found.
- A body containing `[[standin:error]]` makes `Score` fail, so the retry path has tests.

**The scoring worker.** A lease, like the review worker (3.10): every 5 seconds each API task claims up
to 2 attempts that are `submitted` with `provisional_result` null and `score_next_at` due (`UPDATE ...
SET score_next_at = now() + interval '5 minutes' ... FOR UPDATE SKIP LOCKED`), scores each outside a
transaction, then in one transaction inserts the item rows and sets `provisional_result` (`{"items":
{"fixes": true, ...}, "passed": 4}`), guarded on the state it read. A failure adds one to `score_tries`
and sets `score_next_at` to 1, 5, 15 and 60 minutes later; after the fifth failure the attempt stays
`submitted` and A2 shows "Scoring failed" (an operator voids it, R65).

**The `Backend` and the runner.** `backend.KindExam = "exam"`. Everything that accepts or lists
`KindLab` accepts and lists both: `Create` (`Spec.Kind`), the container backend's `List` (today it skips
any other `dojo.kind`, which would hide exam machines from `/v1/sessions` and the gateway), `PUT
/v1/machines/{id}` (`{"kind": "lab"}` or `{"kind": "exam"}`), the gateway's lookup and the activity
tracker. The create route stops hard-coding `KindLab` (`internal/runner/routes/routes.go:247` today) and
takes the body's kind; the destroy route stops hard-coding it too (`routes.go:359`) and passes the kind
of the listed instance (the container backend ignores it on destroy, an EC2 backend will not). The
reaper keeps 3 h for `lab` (R7) and 9 h 15 min for `exam` (R53); an unknown kind is never reaped and is
logged. `assign` takes `{"learner_id", "attempt_id"}` for an exam: `runnerapi.Owner` and
`backend.Owner` gain `AttemptID`, and the handler, which today requires a valid `item_id`
(`routes.go:264`), requires exactly one of `item_id` (3 to 64 characters, the item pattern) and
`attempt_id` (a canonical uuid). All of this is PR 7. One route is new (PR 8):

| Route | Body | Answer |
|---|---|---|
| `POST /v1/machines/{id}/disconnect` | | `204` once every gateway connection and terminal stream of the machine is closed (terminals with `4002`, reason `runner`, as on destroy), also when there were none; `404 not_found` for no such machine; `504 timeout` when sessions are still open after 10 s. It is level-triggered: a `204` does not promise nothing opens later (a learner key still on the machine admits a new connection), so while an attempt is `paused` the sweeper re-sends `PUT keys []` and `disconnect` on every pass (R56). The API client's deadline must exceed the runner's 10 s, and the caller retries on `504`. Gateway side: a closed channel whose machine command ignores the close (sshd holds it until a no-pty command exits) is waited for 2 s, then the handler returns without ending the learner's connection; the channel slot (4 per connection) stays held until the onward connection ends, which frees the copies. |

**Table `machines` (migration 00038).** Adds `attempt_id` (uuid, null, references `exam_attempts (id)`
`ON DELETE SET NULL`, so a canceled attempt's row stays held until its destroy, R20). CHECKs: a `lab` row
has no `attempt_id`; an `exam` row has no `item_id`, has no `attempt_id` without a learner, and has one
in `preparing`, `ready` and `running`. The SET NULL and that last CHECK never meet: `dojo_api` deletes
only a `preflight` attempt (R50), whose machine is by then `stopping` or ended, and `delete_learner`
deletes the learner's `machines` rows before the learner row (R66), so the cascade from the learner to
the attempts finds no exam row to update, whichever of the two cascades Postgres fires first.
`end_reason` adds `submitted` and `voided` (both end
`destroyed`). A partial unique index on `attempt_id` where `state IN ('preparing', 'ready', 'running',
'paused', 'stopping')`: one machine per attempt. `dojo_api` gains `attempt_id` in its `INSERT` and
`UPDATE` column grants.

**Admission (R51, R52).** Under the same `(4, 0)` lock as 3.11. *Exams in use* is the `exam` rows with
a learner in `preparing`, `ready`, `running`, `paused`, `stopping` or `checking`; the *exam pool* is the
`exam` rows without a learner in `creating`, `warm` or `stopping` (a rotated pool row); *free exam
slots* is `max(0, max_exam_machines - exams in use - exam pool)`. 3.11's *held* already counts all of
them.

- **A lab start or lab pool refill** needs, on top of 3.11's room, `held + free exam slots <
  max_concurrent_machines` unless it absorbs a warm lab row.
- **An exam Start** needs exams in use < `max_exam_machines`, then either a usable warm `exam` row,
  absorbed as R19 does with no other check (the row moves from the pool to the attempt: exams in use
  plus the pool, and held, are unchanged), or free exam slots > 0 and held < `max_concurrent_machines`.
  With neither it is `503 exam_full` and nothing is written. A pool row still `creating` can hold the
  last slot for the minute it takes to warm; the `exam_full` text already says to try again in a few
  minutes.
- **The exam pool refill** inserts a `creating` `exam` row while warm and creating pool rows are fewer
  than `min(exam_warm_pool_size, max_exam_machines)`, free exam slots > 0 and held <
  `max_concurrent_machines`. So the pool never exceeds `max_exam_machines` minus exams in use.
- The preflight line `exam_slot` is `ok` when an exam Start would be admitted now.

The machine worker runs an exam row through the same four steps; the `setup` step reads the exam bundle
named by the attempt's snapshot (size and sha256 checked against it, R67), the `key` step uses the key
of R10.
Reaching `ready` sets `ready_at` and `expires_at` (`ready_at` plus 30 minutes, R55) and sends `event:
exam`, not `lab.started`: the 3.8 lab events are for tickets. An exam row entering `stopping`, `failed` or
`destroyed` with any `end_reason` but `canceled` and `voided` while its attempt is `preparing` moves the attempt to
`preflight` in the same transaction (R50). Lock order for every exam transaction (publish, void, submit, the sweeper, the worker): the learner row, then the attempt row, then the machine row; the R50 path locks the attempt before the machine, as `void_attempt` and the submit transaction do. The session opens (`OpenHostedSession`, for a lab and for an exam machine) and the scoring write (`FinishExamScore`) take the learner `FOR KEY SHARE` first, because `delete_learner` holds the learner and then deletes the attempts and machines (#361); each has an integration test against a held `delete_learner` transaction. The 3.11 timers
add: an `exam` row past `expires_at` moves to `stopping` with `expired`; the idle step of the activity
poll and the quota timer skip `exam` rows (R55).
The exam timers, `guardedMachine` (a write that ends an exam machine), `LoseMachines` (the reconciler) and the browser terminal take the learner `FOR KEY SHARE` first (#422); a batch locks its learners in id order, then its attempts in id order, then the machines. The lab rows follow the same rule (#426): the stopping timers (including the idle poll), `LoseMachines` and `CancelLab` lock the learner `FOR KEY SHARE` before they move a lab machine, because leaving `ready` or `running` fires `close_hosted_session`, whose E4 insert takes the learner through the `email_outbox` foreign key. The timers keep `FOR UPDATE SKIP LOCKED` on the machine rows; only the learner lock can wait, with nothing else held.

**Flags (seeded by 00038 and 00039).** Read fresh where used; a missing or malformed value reads as 0 or
closed, except `pass_review_required`, which reads as `true`.

| Key | Seed | A3 bounds and effect line |
|---|---|---|
| `max_exam_machines` | `2` | 0 to 100, at most `max_concurrent_machines`: "Exam slots, kept free for exams only. Raising it takes slots from hosted labs." |
| `exam_warm_pool_size` | `0` | 0 to 20, at most `max_exam_machines` (A3 refuses a value of either flag that breaks it; the refill reads the smaller of the two anyway): "Spare exam machines kept running so an exam starts fast. Each costs money while it waits." |
| `pass_review_required` | `true` | boolean: "A pass waits for an operator before it is published. Keep it on until the prompt-injection eval set passes (section 2.7)." |
| `min_cli_version` | `"0.0.0"` | not in the registry (A3 shows it read-only): the version `dojo exam check` must meet. |

**Tables (migrations 00037 to 00041).** The 3.3 rows, made exact. Every table has the common columns
of 3.3 unless noted.

| Table | Columns and rules |
|---|---|
| `exam_defs` | `role_id` (unique), `catalog_version`, `duration_s`, `pause_s`, `pass_items`, `test_out`, `parts` (jsonb, `[{code, title}]`). |
| `exam_items` | `role_id`, `code` (unique together), `kind` (`machine`, `rubric`), `part`, `title`, `position`. The rubric moves to the variant (R49). |
| `exam_variants` | `id` (text, the variant id), `role_id`, `catalog_version`, `parts` (jsonb), `rubrics` (jsonb), `defend` (jsonb, three strings), `bundle_key`, `bundle_sha256`, `bundle_bytes`, `retired_at`. `dojo_api` may select every column except `rubrics`, so no learner-facing query can select it by mistake; an attempt's rubrics are copied at Start (R67). |
| `exam_attempts` | As 3.3, with `machine_id` dropped (the machine points at the attempt, `machines.attempt_id`, R17) and these added: `variant_id` (null until Start), `def_snapshot` (jsonb, null until Start, R67), `preflight` (jsonb, the CLI's last report), `access` (`open`, `closed`, default `open`, R56), `paused_s` (total, default 0), `submit_reason` (`learner`, `deadline`), `defend_skipped`, `score_tries`, `score_next_at`, `voided_at`, `lost_at` (R68); `state` adds `lost`. `time_factor` is `1.0` or `1.5`. CHECKs tie the clock to the state: `started_at` and `deadline` are null together in `preflight` and `preparing`, set together in `running`, `paused`, `submitted`, `grade_pending`, `published`, `appealed` and `lost`, and in `voided` either (as they were when voided); `paused_at` is set exactly in `paused`; `submitted_at` is null up to `paused` and in `lost`, set in `submitted`, `grade_pending`, `published` and `appealed`, and in `voided` either; `voided_at` is set exactly in `voided`; `lost_at` is set exactly in `lost`, where `result`, `retry_after` and `provisional_result` are null and `access` is `closed`; `variant_id` and `def_snapshot` are null or set together, and set in every state from `preparing` on but `voided` (a `preflight` attempt sent back by R50 keeps them). The partial unique index on open attempts and the unique `(id, learner_id, role_id, result)` of 3.3. |
| `exam_attempt_rubrics` | `attempt_id` (primary key, cascades with the attempt), `rubrics` (jsonb), no common columns. Written only by the `SECURITY DEFINER` copy trigger on `exam_attempts` (R67), `AFTER UPDATE OF variant_id ... WHEN (OLD.variant_id IS NULL AND NEW.variant_id IS NOT NULL)`; Start reads the variant `FOR SHARE` in the same transaction that writes `def_snapshot` and `variant_id`, so the snapshot and the copied rubrics always match and read only through `exam_rubrics(attempt_id)`, a `SECURITY DEFINER` reader with `EXECUTE` to `dojo_api` for the scoring worker. No service role has a grant on the table. |
| `exam_artifacts` | `attempt_id`, `item_code` (unique together; a `rubric` item of the attempt's snapshot), `body` (0 to 20,000 characters), `saved_at`. Write guard trigger (R57). |
| `exam_defense` | `attempt_id`, `position` (1 to 3, unique together), `question`, `answer` (0 to 2,000 characters), `saved_at`. 3.3's `review` column waits for whatever reviews defend (M6b at the earliest). |
| `exam_item_results` | As 3.3 (`attempt_id`, `item_code` unique together). The override columns exist from 00039 because `publish_attempt` reads them; only A1 (M6b) writes them. |
| `role_passes` | As 3.3, unique `(learner_id, role_id)`. |
| `exam_tombstones` | As 3.3, unique `(github_id, role_id)`; `prune_exam_tombstones()` deletes rows past `retry_after` from `db/jobs/nightly.sql`. |
| `learners` | Adds `extra_time` (boolean, default false), `record_shared` (default false), `record_token_hash` (bytea, null); CHECK `record_shared = (record_token_hash IS NOT NULL)`. Adds `record_name` (text, null, R69); CHECK it is null or 1 to 40 characters, equal to its `btrim`, with no `[[:cntrl:]]` (an ASCII backstop; the API enforces every Cc and the rest of R69). |
| `record_items` | `learner_id`, `ref` (a ticket or practice item id, unique together), `shown` (boolean). |

**The attempt trigger (migration 00039).** `exam_attempts_guard`, `BEFORE INSERT OR UPDATE OR DELETE`,
as 3.7 describes it, plus the allowed moves for `dojo_api` (any other is refused): `preflight` to
`preparing`; `preparing` to `preflight` or `running`; `running` to `paused` or `submitted`; `paused` to
`running` or `submitted`; `submitted` to `grade_pending`; `running` or `paused` to `lost` (R68), allowed only
when the attempt's newest `machines` row is `stopping`, `failed` or `destroyed` with `end_reason` `lost` or
`expired`, and from `running` only before `deadline` (`clock_timestamp()`). `lost` is terminal: no move
leaves it, for any role. Only the migration role (inside the definer
functions) moves an attempt into `published` or `voided` or writes the publication columns. `variant_id`
and `def_snapshot` are written once, on the first move to `preparing`, and never changed after (R67).
For `dojo_api`, `DELETE` is allowed only for a row in `preflight` (R50; a `preparing` cancel moves it
back first and its machine to `stopping` with `canceled`, in the same transaction); the migration role
may delete a row in any state, which is how the cascade from `delete_learner` passes (Postgres runs a
cascade as the owner of the referencing table, and `delete_learner` is the owner's anyway).

**The rubric copy trigger (migration 00038).** `exam_attempts_copy_rubrics`, `AFTER UPDATE OF
variant_id`, `SECURITY DEFINER` with a pinned `search_path`, owned by the migration role: when
`variant_id` goes from null to a value it inserts the variant's `rubrics` into `exam_attempt_rubrics`.
Migration 00042 (#367) makes the trigger take `FOR SHARE` on the variant row (it runs as the owner, so
`dojo_api` needs no new grant) and copy the rubrics only when the row's `catalog_version` and
`bundle_sha256` equal the ones in `def_snapshot.variant`; otherwise it raises `serialization_failure`
(40001), the update rolls back and `StartExam` draws again. A load waits for the Start's transaction, and a
Start that read the old row waits for the load, so a snapshot is never paired with another version's
rubrics. A snapshot with no variant, which Start never writes, is not compared; one with a variant must
name all three values.
Migration 00044 (#396) adds the def: the row's `catalog_version` must also equal the snapshot's top-level
`catalog_version`. A load writes the def, the items and the variants under one version, so a snapshot whose def
version is not the variant's came from two loads, or from a variant a load retired since, and Start draws again.
`startExamFirst` also reads the def after the draw and the items (the first read, for eligibility, stays), so the
common race (a load between that read and the draw) never reaches the trigger.

**Functions (migration 00039).** As 3.7, with these precisions:

- `publish_attempt(attempt_id) RETURNS text`: `published` or `review`. It requires `submitted`,
  `defend_closed_at` set and one `exam_item_results` row per item of the attempt's snapshot (not a fixed
  five, and never the live `exam_items`, R67). It recomputes each item as `coalesce(override_passed,
  passed)`, compares the count with the snapshot's `pass_items`, and on a pass with `pass_review_required` true changes nothing and returns `review`.
  Otherwise it writes the publication columns, the role pass on a pass, the E2 or E3 row (R62; `ref` the
  attempt id, the address copied, none when the learner has none) and the `exam` inbox item (`ref` the
  attempt id). E2 is skipped when the learner's `role_passed` email pref is false.
- `void_attempt(attempt_id, reason, expected_state) RETURNS boolean`, `dojo_admin` only (the two-argument form
  of 00039 is dropped by 00043): false for an unknown, already voided or `lost` attempt (R65, R68). After its
  `FOR UPDATE` it compares the locked state with `expected_state`, the state the operator saw, and raises
  `serialization_failure` (40001, "the attempt changed: it is <state> now") when they differ, so a submit,
  pause or sweeper move between the handler's read and the lock is never voided; an empty or null
  `expected_state` is refused. Any other state is voided (`preflight` to `appealed`). Deletes the role pass,
  sets `state` `voided`, `voided_at` and `access` `closed`, clears `result`, `items_passed`,
  `retry_after` and `paused_at`, keeps `started_at`, `deadline`, `submitted_at`, `variant_id` and
  `def_snapshot` as they were (null when voided before they were set), moves a live machine of the
  attempt to `stopping` with `voided`, deletes the attempt's unsent `E2` and `E3` `email_outbox` rows (`ref` the attempt id; sent rows
  stay; the sender refuses a voided attempt, so they would retry hourly forever; `dojo_admin` gets no `DELETE` on the table, the definer does it), and adds an `exam` inbox item with `ref` `<attempt id>:void`.
  The reason goes to `admin_audit`, not the row.
- `exam_rubrics(attempt_id) RETURNS jsonb`: the attempt's row of `exam_attempt_rubrics`, null for none.
- Migration 00039 runs `REVOKE EXECUTE ... FROM PUBLIC` on `publish_attempt`, `void_attempt` and
  `exam_rubrics` before its grants, as 00011 does for `delete_learner`; without it every role, `dojo_api`
  included, could void (ADR 0002). 00040 does the same for `prune_exam_tombstones()` (granted to no
  service role) and repeats it for the replaced `delete_learner`.
- `delete_learner` (migration 00040) adds the tombstone of R66, then deletes the learner's `machines`
  rows, then the learner (R66, "Table `machines`").

**Grants.**

| Migration | Change | `dojo_api` | `dojo_admin` |
|---|---|---|---|
| 00037 (PR 2) | `exam_defs`, `exam_items`, `exam_variants` | `SELECT` (on `exam_variants` every column but `rubrics`) | `SELECT` |
| 00038 (PR 3) | `exam_attempts` (with `def_snapshot`, the `lost` state and `lost_at`), `exam_attempt_rubrics` and its copy trigger, `exam_artifacts`, `exam_defense`; `machines.attempt_id`, its CHECKs, index and `end_reason` values; the exam cap of `hosted_sessions.seconds` and `close_hosted_session()` (R55); `learners.extra_time`; flags `max_exam_machines`, `exam_warm_pool_size`, `min_cli_version` | `exam_attempts`: `SELECT`; `INSERT (org_id, learner_id, role_id, test_out)`; `UPDATE` of every column except the publication ones, `voided_at` and the keys; `DELETE` (the trigger allows `preflight` only). `exam_artifacts` and `exam_defense`: `SELECT`, `INSERT`, `UPDATE` of the answer columns. `UPDATE (extra_time)` on `learners`; `attempt_id` on `machines`; nothing on `exam_attempt_rubrics` | `SELECT` on the three tables; nothing on `exam_attempt_rubrics` |
| 00039 (PR 4) | `exam_item_results`, `role_passes`, the guard trigger, `publish_attempt`, `void_attempt`, `exam_rubrics` (each with `EXECUTE` revoked from `PUBLIC` first); `inbox_items.kind` adds `exam`; flag `pass_review_required` | `exam_item_results`: `SELECT`, `INSERT` and `UPDATE` of the scoring columns, not the override ones; `role_passes`: `SELECT`; `EXECUTE` on `publish_attempt` and `exam_rubrics` | `SELECT` on both; `EXECUTE` on `void_attempt` |
| 00040 (PR 5) | `exam_tombstones`, `prune_exam_tombstones()` (`EXECUTE` revoked from `PUBLIC`, granted to no service role), `delete_learner` replaced (revoke and grants restated) | `SELECT` | `SELECT` |
| 00041 (PR 6) | `learners.record_shared`, `record_token_hash`, `record_name` and its CHECK (R69); `record_items` | `UPDATE (record_shared, record_token_hash, record_name)`; `record_items`: `SELECT`, `INSERT`, `UPDATE (shown, updated_at)`, `DELETE` | none |
| 00042 (#367) | `exam_attempts_copy_rubrics()` replaced: `FOR SHARE` on the variant and a match with the snapshot (above) | none | none |
| 00043 (issue 373) | `void_attempt(uuid, text, text)` replaces the two-argument function (revoke from `PUBLIC` restated) and deletes the attempt's unsent E2 and E3 outbox rows | none | `EXECUTE` on the new signature only |
| 00044 (#396) | `exam_attempts_copy_rubrics()` replaced: the snapshot's def `catalog_version` must match the variant row too (above) | none | none |

The grants test covers each, including `dojo_api` refused on writing `result`, moving an attempt to
`published` directly, deleting a `running` attempt, inserting a role pass, executing `void_attempt`,
selecting `exam_attempt_rubrics` or `exam_variants.rubrics`, changing `variant_id` or `def_snapshot`
once set, moving an attempt to `lost` while its machine is live or ended for another reason, and moving
one out of `lost`; `dojo_admin` refused on writing `exam_artifacts`; and a role with only `PUBLIC` rights refused
on executing `publish_attempt`, `void_attempt`, `exam_rubrics` and `prune_exam_tombstones`.

**The exam sweeper (R58).** Every 15 seconds, under `(7, 0)`, it reads the due rows and releases the
lock; then, each step guarded on the state and times it read:

1. **Clock start.** An attempt in `preparing` whose machine has been `ready` for 15 minutes starts its
   clock (R54): `running`, `started_at`, `deadline`, the machine's `expires_at`.
2. **Auto-resume.** A `paused` attempt paused for `pause_s` or longer resumes: `deadline` plus the time
   paused, `paused_s` added, `paused_at` cleared, the machine's `expires_at` moved.
3. **Access.** For a `running` attempt whose `access` is `closed`, it sends the runner `PUT keys` with
   the key and records `open` on success. For every `paused` attempt, on every pass, it sends `PUT keys
   []` and `disconnect` and records `closed` on success (R56: the learner, root on the machine, may have
   written the key back).
4. **Deadline.** A `running` attempt past its `deadline` is submitted (`submit_reason` `deadline`)
   through the submit transaction below, the one the submit route calls. A `paused` one never is: it resumes first (2.7).
5. **Defend.** A `submitted` attempt with `defend_closed_at` null 30 minutes after `submitted_at` gets
   `defend_closed_at`.
6. **Publication (R62).** A `submitted` attempt with `provisional_result` and `defend_closed_at` set
   calls `publish_attempt`; `review` moves it to `grade_pending`.
7. **Machine lost (R68).** A `paused` attempt, or a `running` one before its `deadline`, whose machine is
   lost moves to `lost` with its inbox item. A `running` one past its deadline is left to step 4.

Each state change sends `event: exam` in its transaction. A failed runner call is logged and retried
next pass; nothing else waits on it.

**Submit.** One transaction, one repo function shared by the sweeper's step 4 and the submit route
(built in PR 13 with the sweeper; PR 14 adds the route that calls it): when the learner submits before the deadline and the machine is lost (R68) the attempt moves to `lost`
instead and the route answers `409 exam_machine_lost`; otherwise the attempt moves to `submitted` with `submitted_at` and `submit_reason`,
the three `exam_defense` rows are written from the snapshot's `defend` (R59, R67), and the machine, if still live, moves to `stopping`
with `submitted` (R46), which closes its session (3.12 trigger). Artifacts are already final (R57).

**API routes.** Cookie or bearer unless noted; writes need the CSRF header on a cookie call (3.1). Every
answer is `no-store`. `{role}` is a role slug; "current" is the learner's open attempt, or else their
newest attempt published, voided, lost or in `grade_pending` within the last 7 days.

| Route | Budget | Answer | New errors |
|---|---|---|---|
| `GET /v1/exams/{role}` | reads | `200` the rules object (below) | `404 not_found` (no such role, or `has_exam` false) |
| `POST /v1/exams/{role}/attempts` | writes | `201 {"attempt"}` in `preflight`; `200` with the open attempt of this role | `400 bad_request`, `403 exam_not_eligible` (`{"error", "reasons": [...]}`), `404 not_found` |
| `GET /v1/exams/current` | reads | `200 {"attempt"}`, `attempt` null when there is none | |
| `PUT /v1/exams/current/preflight` | writes | `200 {"attempt"}`: body `{"cli_version", "ssh": "ok" \| "failed" \| "skipped", "local_lab": true \| false, "ssh_public_key"?}` (bearer only for the key, stored on the token as R10) | `400 invalid_key`, `409 not_preflight` |
| `POST /v1/exams/current/start` | writes | `202 {"attempt"}` in `preparing`; body `{"confirm_time": true}` | `400 bad_request` (no confirmation), `409 not_preflight`, `409 lab_open`, `403 exam_not_eligible` (rechecked), `503 exam_full` |
| `DELETE /v1/exams/current` | writes | `204`: cancels a `preflight` or `preparing` attempt (R50) | `409 exam_started` (any later state) |
| `PUT /v1/exams/current/answers/{item}` | exam saves: 120 a minute per learner | `200 {"saved_at"}`; body `{"body"}` at most 80 KB | `404 not_found` (not a rubric item), `409 exam_not_running` (not `running`, past the deadline, or paused) |
| `POST /v1/exams/current/pause` | writes | `200 {"attempt"}` | `409 pause_used`, `409 exam_not_running`, `409 no_pause` (`pause_s` 0) |
| `POST /v1/exams/current/resume` | writes | `200 {"attempt"}` | `409 exam_not_paused` |
| `POST /v1/exams/current/submit` | writes | `200 {"attempt"}`; body `{"confirm": true}` | `400 bad_request`, `409 exam_not_running`, `409 exam_machine_lost` (the attempt is now `lost`, R68) |
| `PUT /v1/exams/current/defend/{n}` | exam saves | `200 {"saved_at"}`; `n` 1 to 3, body `{"answer"}` | `409 defend_closed` |
| `POST /v1/exams/current/defend/close` | writes | `200 {"attempt"}`; body `{"skipped": true \| false}` | `409 defend_closed` |
| `GET /v1/exams/current/terminal?cols=&rows=` | cookie only, terminal budget | `101` and the stream, as 3.12's lab terminal | `409 exam_not_ready` (machine not `ready` or `running`), `409 exam_paused`, `404 not_found`, and 3.12's codes |
| `POST /v1/labs` | as 3.11 | as 3.11 | `409 exam_open` (R61) |
| `GET /v1/record` | reads | `200` the record object | |
| `PUT /v1/record/share` | writes | `200 {"shared": true, "url": "<origin>/r/<token>"}` (the token shown once) for `{"shared": true}` or `{"regenerate": true}`; `200 {"shared": false}` for `{"shared": false}` | |
| `PUT /v1/record/items/{ref}` | writes | `200`; body `{"shown"}` | `404 not_found` (not an item the learner passed) |
| `PUT /v1/record/name` | writes | `200 {"name"}`; body `{"name": "..."}` sets it (trimmed), `{"name": null}` or an empty string after trimming clears it (R69) | `400 invalid_name` (the rule it broke: `too_long`, `control_character` (any Cc or bidi control), `line_break`) |
| `GET /v1/records/{token}` | no credential; 60 a minute per IP | `200` the shared view | `404 not_found` (R64) |

- **The exam terminal** follows 3.12's order of checks, with the learner's current attempt in place of
  the active lab. With the attempt in `preparing` and its machine `ready`, it starts the clock in its
  own transaction before the upgrade (R54). It reads the attempt every 3 seconds and closes `4000` with
  `paused`, `submitted`, `voided` or the machine's `end_reason`.
- **The activity poll** (3.12) handles `exam` rows in step 2: the session is inserted with `counted_as`
  `exam` and no `quota_ends_at`, and an attempt in `preparing` starts its clock at the session's
  `started_at` in the same transaction. Steps 4 and 5 skip `exam` rows.
- **`GET /v1/me`** adds `extra_time` and `exam_open` (an attempt `preparing`, `running` or `paused`);
  `PATCH /v1/me` accepts `extra_time` (a boolean). **`GET /v1/path`**: a role with `has_exam` true is
  `passed` when a `role_passes` row exists.

**The rules object** (L6, `dojo exam check`):

```json
{"role": "support-l1", "title": "Support L1", "ready": true,
 "duration_s": 10800, "pause_s": 900, "pass_items": 4, "items_total": 5, "time_factor": 1.5,
 "parts": [{"code": "ticket", "title": "A ticket from Javi"}, "..."],
 "test_out_allowed": true, "can_start": false,
 "reasons": [{"code": "tickets_left", "count": 3}, {"code": "retry_wait", "retry_after": "2027-02-21T10:00:00Z"}],
 "passed": false, "current": {"id": "0195...", "state": "preflight"},
 "gateway": {"host": "localhost", "port": 2222, "host_key": "ssh-ed25519 AAAA..."}}
```

`reasons` lists every unmet rule in R60's order; `time_factor` is what a Start now would copy. `gateway` is the
address and host key the lab object's `ssh` block carries (3.12, R43), built once in `cmd/` and shared, without
a user because no machine exists yet; it is left out when the API has no gateway or the runner has not yet
given its host key. The route never waits on the runner: it reads the cached key, and with none cached it starts one
  background refresh (single-flight, bounded by the 5 s health timeout, 15 s backoff after a failure) and answers
  without the block, so the next request has it. The API also starts that refresh once at boot. Only public
  values are in it.

**The `attempt` object:**

```json
{"id": "0195...", "role": "support-l1", "role_title": "Support L1", "state": "running",
 "test_out": false, "server_now": "2027-02-14T10:42:05Z", "time_factor": 1.5,
 "clock": {"started_at": "...", "deadline": "...", "paused_at": null, "pause_used": false,
           "pause_s": 900, "pause_ends_at": null},
 "preflight": [{"id": "rules", "status": "ok"}, {"id": "hosted_lab", "status": "ok"},
               {"id": "exam_slot", "status": "ok"}, {"id": "cli_version", "status": "ok", "version": "0.9.0"},
               {"id": "ssh", "status": "unknown"}, {"id": "local_lab", "status": "ok"}],
 "machine": {"state": "running", "steps": ["..."], "ready_at": "...", "end_reason": null,
             "ssh": {"host": "localhost", "port": 2222, "user": "0195...", "host_key": "ssh-ed25519 AAAA..."}},
 "parts": [{"code": "ticket", "title": "A ticket from Javi", "from": {"name": "Javi", "role": "Reception"},
            "body": "...", "items": [{"code": "fixes", "kind": "machine", "title": "..."},
                                     {"code": "reply", "kind": "rubric", "title": "Your reply to Javi",
                                      "body": "...", "saved_at": "..."}]}],
 "submitted_at": null, "submit_reason": null,
 "defend": null, "result": null}
```

- `preflight` is present only in `preflight`. Server lines (`rules`, `hosted_lab`, `exam_slot`) are
  computed on read and block Start; CLI lines come from the last `PUT .../preflight`, `unknown` without
  one, and do not block (R60). `cli_version` is `warn` under `min_cli_version`.
- `machine` is present from `preparing` until the machine ends; `steps` and `state` are the lab
  object's (3.11, 3.12), and `ssh` is set while `ready` or `running` with access `open`.
- `parts` is present only in `running` (never in `preparing` or `paused`, so neither is reading time),
  with each `rubric` item's saved body.
- `defend` from `submitted` on: `{"questions": ["..."], "answers": ["..."], "closes_at", "closed": false}`.
- `result` once published: `{"result": "not_yet", "items_passed": 3, "pass_items": 4, "published_at",
  "retry_after", "items": [{"code", "title", "passed", "summary"}]}`; in `grade_pending` it is
  `{"result": "pending"}`; voided, `{"result": "voided"}`; lost, `{"result": "not_counted", "lost_at"}`
  (R68), with `machine` gone and no retry date.
- The page computes time left as `deadline - server_now`, corrected by the offset between `server_now`
  and its own clock at fetch time.
- **Built in PR 10 (2026-12-04), the preflight half.** The eligibility rules (R60) are one package, `internal/exam/eligibility`, which the CLI, L6 and the API share, as `internal/exam/limits` is for R53; the API reads the tombstone date (R66) and the published retry date and takes the later through it. `GET /v1/exams/current` ships with it, because every answer
  and the page's refetch read it. The object is drawn up to `preflight`: `machine` and `parts` are absent until the
  states that carry them exist, `defend` is null, and `result` is set only for `grade_pending`, `voided` and `lost`
  (a published result's items arrive with the scorer). The three server lines read `ok` or `failed`; the three CLI
  lines read `ok`, `warn`, `skipped` or `unknown` and never block, so a failed SSH handshake or a running local lab
  is `warn`. `POST .../attempts` takes an optional `{"test_out": bool}`, stored only where the exam allows it, and
  answers `200` with the open attempt of the role whatever its state, before any rule is read. `PUT .../preflight`
  with no attempt in `preflight` is `409 not_preflight`. `DELETE /v1/exams/current` with nothing open is `204`, as
  for labs. `event: exam` is sent on create, on a preflight report and on cancel (the state of a canceled attempt
  is `canceled`). `pass_review_required` is in the A3 registry; any stored value but JSON `false` reads true.

- **Built in PR 11 (2026-12-04), Start.** The route is `POST /v1/exams/current/start` with `{"confirm_time": true}` (the attempt is the learner's own, so no role in the path). The learner row, then the attempt, are locked, R60 is checked again, then the admission lock (4, 0) is taken and the active lab, `max_exam_machines`, the exam pool and the ceiling are read under it. An attempt whose previous machine is still `stopping` holds its slot (the one-machine-per-attempt index), so a Start right after R50 is `503 exam_full` until that destroy ends. The first Start draws the variant and writes `variant_id`, `def_snapshot` (top level `catalog_version`, `duration_s`, `pause_s`, `pass_items`, `parts`, `items`; `variant` holds `id`, `catalog_version`, `parts`, `defend`, `bundle_key`, `bundle_sha256`, `bundle_bytes`) and `def_version`; a Start after R50 keeps them. `dojo_api` has no `UPDATE` on `exam_variants`, so the variant is drawn without `FOR SHARE`; the rubric copy trigger locks and checks it instead (migration 00042), and a Start whose drawn variant a load changed meanwhile draws again, up to three times (#367); the def is read again after the draw so the snapshot is one catalog version (#396). Exam machines send `event: exam` (attempt state), never `event: machine`, and write no lab events. The attempt object's `machine` block arrived with PR 12.

- **Built in PR 11b (2026-12-05), the exam pool.** `BalancePool` refills warm `exam` rows to `min(exam_warm_pool_size, max_exam_machines)`, capped by free exam slots and the machine ceiling, in the same transaction as the lab refill; rotation covers expired warm rows of both kinds. Start claims the oldest usable warm `exam` row under (4, 0) (R52, no free slot needed) and absorbs it at step `boot`, so the variant's setup runs only after the claim. An expired warm row is never claimed and holds its slot until rotated.

- **Built in PR 12 (2026-12-05), the clock.** One function, `startExamClock`, moves a `preparing` attempt to `running` with `started_at`, `deadline` (`duration_s` of the snapshot times `time_factor`) and the machine's `expires_at` at the deadline plus 1 hour; its callers hold the attempt's row lock, which is taken before the machine's. The activity poll reaches it through `OpenHostedSession`, which falls through to a ready `exam` row when no ready lab matches: the session is `counted_as` `exam`, the machine goes `running` with no `quota_ends_at`, and an attempt already `running` or `paused` keeps its clock. `GET /v1/exams/current/terminal` starts it in its own transaction before the upgrade (`ExamTerminal`) and shares `serveTerminal` with the lab route, so the checks, budget and close codes are 3.12's; the page closes with `paused`, `submitted`, `voided` or the machine's reason. The idle timer and the hours mail skip exam rows; the expiry, suspension and preparing timers reach them through the attempt-first path of R50. The attempt object's `machine` block (state, steps, `ready_at`, `end_reason`, and `ssh` while ready or running with `access` `open`) is built from the attempt's newest live machine; the gateway object is the one the lab routes use.

- **Built in PR 13a (2026-12-05), the sweeper.** `ExamSweeper` (`internal/server/examsweeper.go`) passes every 15 seconds. The pick reads what is due under the class 7 lock and releases it, so each row is worked in its own transaction, learner then attempt, guarded on the state it read. The database steps run first (clock, auto-resume, deadline, defend close, publication, lost), then the access step last, on its own 90 second budget, so a runner outage never starves a deadline. A row whose access or publication keeps failing is skipped for a growing number of passes (in memory: retry on the next pass, then 1, 2, 4 up to 16 passes), and the access pick is in random order, so the same rows never lead every pass. Access never acts on the picked row: `Sync` re-reads state, access and the runner under the learner and attempt locks (a short transaction, released before the runner call), so an attempt resumed earlier in the same pass is opened, never closed. The record after the call is guarded on the state and `updated_at` it acted on; a close that finds the attempt running again leaves `access` `closed` and bumps `updated_at`, so the next pass writes the key and an open that raced the close cannot record over it. Auto-resume has no cap on the time paused, because the deadline moves by the time actually paused (R56). A publication row whose attempt is no longer `submitted` is skipped. A learner's submit that races the deadline against a lost machine is submitted as the deadline's (a savepoint around the lost move). The pause and resume routes arrive with PR 13b.
- **Built in PR 13b (2026-12-05), the pause and resume routes.** `POST /v1/exams/current/pause` and `.../resume` (`Exams.pause` and `resume`, `repo.PauseExam` and `ResumeExam`) take the learner, then the attempt, in one transaction, the order of every exam transaction (`lockOpenExam`, shared with the submit). Pause needs `running` before the deadline (`409 exam_not_running` otherwise, a paused attempt included), then `pause_s` above 0 (`409 no_pause`), then an unused pause (`409 pause_used`); it sets `paused_at` and `pause_used` and sends `event: exam`. Resume is `resumeExam` without the `pause_s` wait, the sweeper's own function. Both commit first and then run the runner step through the one `ExamAccess` built in `cmd/dojo-api` and shared with the sweeper (`Sync`: a paused attempt gets `Close`, a running one with access closed gets `Open`); a runner failure is logged and left to the sweeper's next pass, so the learner is never failed by it. Review fixes from 13a: `resumeExam` now sets `access` to `closed` in the same update, for the learner's resume and the sweeper's auto-resume alike, because a close that failed halfway (keys cleared, the disconnect failed) leaves `open` recorded and a resume would leave `running` and `open` with empty keys, a row the sweeper never picks; with `closed`, the open that follows writes the key. A CLI key added later reaches an open exam only when the machine is opened (setup, or the open after a resume, which reads the learner's current key); a key added in the middle of a run is not pushed, no route adds one after Start (`not_preflight`) and the browser terminal needs no key. Both routes take the per-learner write budget.
- **Built in PR 14 (2026-12-05), answers and submit (defend is PR 14b).** `PUT /v1/exams/current/answers/{item}` (`Exams.saveAnswer`, `repo.SaveExamAnswer`) takes the learner and then the attempt (`lockOpenExam`) and writes the box with an upsert that is itself guarded on `running` and the deadline, so a pause or submit that committed first is seen and the 00039 trigger stays the last word (R57); `404 not_found` for an item that is not a `rubric` item of the snapshot, `409 exam_not_running` otherwise, `400 bad_request` for a body over 20,000 characters or 80 KB, invalid UTF-8 or a NUL (`internal/exam/limits`: `MaxAnswerChars`, `MaxAnswerBytes`). A save changes no state, so it sends no event. Autosave has its own limiter, `RateLimits.ExamSaves` (120 a minute per learner, keyed like the others), so typing never spends the 10 a minute of the writes. `POST /v1/exams/current/submit` takes the writes budget and `{"confirm": true}` and calls `repo.SubmitExam` (13a): `409 exam_machine_lost` after the move to `lost`, `409 exam_not_running` otherwise; the submit sends `event: exam`. The attempt object now carries `parts` while `running` (never `preparing` or `paused`): each part's title, sender and message from the snapshot, with its items and each `rubric` item's saved `body` and `saved_at`; the rubrics never leave the database.
- **Built in PR 14b (2026-12-05), defend.** The attempt object's `defend` is read from `exam_defense` while the attempt is `submitted` or `grade_pending` (`questions`, `answers`, `closes_at` = `submitted_at` + 30 minutes, `closed`); the questions are the three rows `SubmitExam` wrote from the snapshot's authored list (R59, M6a's template stand-in). `PUT /v1/exams/current/defend/{n}` (`repo.SaveExamDefend`) takes the learner and then the attempt (`lockOpenExam`) and writes the draft with an `UPDATE` guarded again on `submitted`, `defend_closed_at` null and the 30 minutes, so the sweeper's close and a learner's close are seen; `404 not_found` for `n` outside 1 to 3, `400 bad_request` for a body over 2,000 characters or 8 KB, invalid UTF-8 or a NUL (`limits.MaxDefendChars`, `MaxDefendBytes`), `409 defend_closed` otherwise. It shares the exam saves limiter with the answers (`RateLimits.ExamSaves`) and sends no event. `POST /v1/exams/current/defend/close` (`repo.CloseExamDefendByLearner`) takes the writes budget and `{"skipped": bool}` (required), sets `defend_closed_at` and `defend_skipped` and sends `event: exam` (`submitted`); a second close, a close past 30 minutes (the sweeper owns it) or no submitted attempt is `409 defend_closed`. Drafts of a skipped defend stay saved.
- **Built in PR 17 (2026-12-05), the record routes.** None of `GET /v1/record`, `PUT /v1/record/share`, `PUT /v1/record/items/{ref...}`, `PUT /v1/record/name` or `GET /v1/records/{token}` existed before; this PR builds all five, and the 3.13 table above is their contract. Sharing: `{"shared": true}` while already shared is a no-op that answers `200 {"shared": true}` with no `url` (the token cannot be recovered); `{"regenerate": true}` always issues a new token, even when not shared; turning sharing off keeps `record_name` stored but unreachable. `invalid_name` carries the broken rule as `{"error": "invalid_name", "rule": "too_long" | "control_character" | "line_break"}`. A blank name (null, an empty string or whitespace) clears it. The name is NFC-normalized and Unicode-trimmed, then `line_break` is CR, LF, NEL, U+2028 and U+2029, and `control_character` is every other Cc and every Unicode format character (Cf, which includes the bidirectional controls and U+200B, U+2060, U+FEFF) except U+200C and U+200D, which some scripts and emoji sequences need; the length counts characters after normalization. `record_items` writes and the public read hold the item, the row and the learner to one org. `GET /v1/me` adds `extra_time` and `exam_open`; `PATCH /v1/me` accepts `extra_time`; `GET /v1/path` marks an exam role passed from `role_passes`. The public route is limited to 60 a minute per IP and Caddy skips its access log for `/r/*` and `/v1/records/*`. The name check needs `golang.org/x/text/unicode/norm` (the standard library has no NFC), now a direct dependency.

**The record object.** `GET /v1/record`: `{"shared": false, "name": null, "entries": [{"kind": "role", "ref":
"support-l1", "title": "Support L1", "passed_at", "label": "verified"}, {"kind": "item", "ref":
"support-l1/perms-03", "title": "...", "passed_at", "label": "practice", "shown": false}]}`, roles in
path order, then items newest first. `GET /v1/records/{token}` answers the same with the role entries
and the shown items only, without `shown` and `shared`, and nothing else about the learner: no login,
username or id. It has `name` only when the learner set one (R69, decided by Cesar 2026-12-04).

**SSE event added.**

| Event | Data | Sent when | The page |
|---|---|---|---|
| `exam` | `{"id", "state"}` | the attempt's state changes, its machine's state or step changes, or its clock moves (resume) | refetches `GET /v1/exams/current` (debounced 500 ms); the exam pages also poll it every 30 s |

**E2 and E3.** Sent by the outbox once both are templated kinds, from `hello@` the domain; dates in the
learner's time zone (UTC when unset), written in English.

- E2, subject "You passed Support L1". Body: "You passed the Support L1 work day: 5 of 5 items held,
  4 were needed. Your track record now shows Support L1, verified by Stack Dojo: <origin>/app/record."
- E3, subject "Support L1: not yet". Body: "Your Support L1 work day: 3 of 5 items held, 4 were needed."
  Then one line per item, "<title>: held" or "<title>: not yet. <summary>", then "You can take it again
  from 21 February 2027, 10:00. Practice meanwhile: <origin>/app/practice." M6b adds the appeal line.

- **Built in PR 16 (2026-12-05).** `internal/server/email_exam.go` renders both from the attempt in `ref` (read by
  `repo.GetExamMail`: the attempt of the row's learner, its role title, `items_passed`, the snapshot's `pass_items`
  and items, the learner's results with overrides applied). A row whose attempt is not `published` with the result
  the kind names (a void that came after the queueing, a mismatched ref) sends nothing and backs off an hour, like a
  bad E4 ref; the corrected E2 and the appeal line are M6b. A void sends no mail, only its inbox item. The push
  worker now claims `exam` rows (TTL 24 hours); an `exam` row linking to `/record` follows the `role_passed` pref,
  any other the `exam` pref, as `publish_attempt` set its `push_state`.

- **Built in PR 15 (2026-12-05), the scorer and the scoring worker.** `internal/exam/score` holds `Scorer`, the `Attempt` of R44 and `Standin`, which runs each rubric item through `ai.Review` with `ai.Standin` (strict reply check, token cap, evidence rule of 3.10) and passes it when every `required` criterion is met; an empty answer skips the call and fails, so does an answer over the token cap (retrying cannot help); a rubric item with no rubric fails the whole `Score`. `ParseExamScorer` reads `DOJO_EXAM_SCORER` (default `standin`, refused unless `DOJO_ENV=local`, any other value refused until M6b). `ExamScoreWorker` (`internal/server/examscore.go`, repo `examscore.go`) ticks every 5 seconds: the lease is one short transaction (`score_next_at` null counts as due, `score_tries` under 5) that holds nothing else; the read of snapshot, `exam_rubrics` and answers takes no lock; `Score` runs with no row lock held; the write (item rows through `dojo_api`'s grants and `provisional_result`) or the failure count takes the learner, then the attempt, and is guarded on `submitted` with no result and, for a failure, on the tries the lease read. The rubrics and answers are never logged. Delays after a failure are 1, 5, 15 and 60 minutes, the fifth leaves `score_next_at` null for an operator. A scorer that returns other items than the snapshot's counts as a failure. The worker never moves the attempt: publication stays with the sweeper (R62). Test triggers: `it_quiet_exam` now also stops the `exam_scorer` actor, installed by `quietExam` (called by `quietMachines` and the attempt fixture).
- **Built in PR 15b (2026-12-05), the published result.** `result` is now drawn for `published` and `appealed` too, from `repo.ExamResult` (`internal/server/repo/examresult.go`, read in `CurrentExamAttempt` with no lock): `result` (`passed` or `not_yet`), `items_passed`, `pass_items` (the snapshot's), `published_at`, `retry_after` (null on a pass) and `items`, one per snapshot item in order, `{code, title, passed, summary}`, where `title` is the snapshot's, `summary` is `learner_summary` and `passed` is `coalesce(override_passed, passed)` as `publish_attempt` counts it. Nothing else of `exam_item_results` is selected, so no rubric result, internal output or override note reaches the learner. `GET /v1/exams/current` already returned `published`, `voided` and `lost` attempts for 7 days after they ended (the retry wait and the appeal window are 7 days); the gap was `appealed`, which fell out of the query the moment the learner appealed. It is now returned with no window (the dispute is open, and a resolved appeal goes back to `published`, whose window starts at `published_at`). An item with no `exam_item_results` row reads as `passed: false` with an empty `summary`, and a result that goes null between the two reads (voided in between) returns no `result` object instead of an error. The CLI's `dojo exam check` blocks only on the open states (`preparing`, `running`, `paused`, `submitted`, `grade_pending`); an `appealed`, `published`, `voided` or `lost` current no longer blocks it, and the eligibility rules (`retry_after`, `can_start`) decide, as the appeal does not pause the retry wait. A learner reads their result for 7 days or until they start another attempt, and a role pass stays readable on `GET /v1/path` after that.

**CLI.**

- **`dojo exam check [role]`** (default `support-l1`; `--test-out`): reads the rules object and prints
  each unmet rule in words ("3 Support L1 tickets left to pass.", "You can take it again from 21
  February."), then creates or reuses the preflight attempt, runs its own checks (its version against
  `min_cli_version`, the `ssh` binary, an SSH handshake with the rules' `gateway`, no local lab running) and sends them with the learner's public key. The handshake
  dials the gateway with `golang.org/x/crypto/ssh` (10 s) and sends no credentials: it is ok once the key exchange
  completes and the host key equals the advertised `host_key`, and the gateway refusing authentication is the
  expected end. A different key, an unreachable gateway or a missing `ssh` binary reads `failed`, a rules object
  with no `gateway` reads `skipped` (the binary alone is checked), and the line says which; it stays advisory
  (R60). Prints
  one line per preflight item and "Ready. Start the exam on <origin>/app/exam/support-l1 when you have
  3 free hours." (4 h 30 min with extra time). Exit 0 when the server lines are green.
- **`dojo exam`**: reads the current attempt. With the machine `ready` or `running` and access `open` it
  writes the `ssh exam` entry (as 3.12's `ssh dojo`, `Host exam`) and runs the system `ssh` exactly as
  `dojo ssh` does. The entry is added to `dojo_config` beside any `Host dojo` entry (each alias is replaced
  alone, never the file) and removed once the attempt is no longer `preparing`, `running` or `paused`
  (seen by `dojo exam`, `dojo status` or a submit), as `dojo stop` clears `ssh dojo`; the pinned
  `dojo_known_hosts` goes with the last entry. `Host dojo` and `Host exam` share that one file, pinned to the single
  gateway they both use; a second gateway or a key rotation would need per-host pins; it prints "Exam machine (no internet, no AI, no hints). The clock is running: 2 h 41
  min left." first, or "Connecting starts the clock." before it started. Paused: "Your exam is paused.
  Resume it on the exam page." Preparing: "Your exam machine is not ready yet." Lost (R68): "Your exam machine stopped working. This attempt does not count. You can start again now. Run
  dojo exam check." None: "No exam is open. Run dojo exam check first."
- **`dojo exam submit`**: lists parts with an answer and parts not started, asks "Submit now? You cannot
  change anything after. [y/N]", then `POST .../submit`. `--yes` skips the prompt.
- **Terminal safety:** every string the API sends and the CLI prints (reason codes, role and part titles,
  states, ids, the account name from `/v1/me`, ticket bundle text such as titles, briefs, hints and doctor
  lines, the final error line) loses control and invisible format characters first (`printable` in
  `internal/cli/textsafe.go`; `safeText` keeps newlines in briefs, hints and errors), so a hostile or compromised
  API cannot send escape sequences to the learner's terminal. `dojo mcp` is exempt: it writes JSON-RPC, where
  the encoder escapes control characters, and its reader is an AI client, not a terminal.
- **`dojo status`** adds an exam line: state, time left, "paused, resumes by 10:57", or "machine lost, does
  not count".
- **`dojo mcp`** refuses to start while `exam_open` is true: "dojo mcp is off while your exam is open."

**Web.** The exam pages drop the app nav for the on-call header (2.1): role, the parts as an ordered
list with `aria-current="step"`, "No hints, no AI", the clock (section 4), Pause and Leave.

| Screen and state | Shows |
|---|---|
| L6 rules, not eligible | The rules (three hours, one pause of 15 minutes, 4 of 5 items, no hints, no AI, retry 7 days after a result) and each reason in words, with a link (the next ticket, the retry date). R1 and S1 offer Test out only where `test_out_allowed`. |
| L6 preflight | The checklist: rules, no hosted lab running, an exam machine free, then the CLI lines with "Run dojo exam check" when unknown; "I have 3 free hours" (or 4 h 30 min) as a checkbox; Start, enabled when the server lines are green and the box is ticked; Cancel. `exam_full`: "All exam machines are in use. Try again in a few minutes. Your clock has not started." |
| H1 for the exam (`/exam/:role/machine`) | 3.11's component with the exam's steps ("Setting up your work day" for `setup`); ready: "Your machine is ready. The clock starts when you open the work day or connect with dojo exam, or in 15 minutes." and Open the work day. Failed: "The machine did not start. Your clock has not started." and Try again. |
| R3/H2 running | The part strip; the current part's message and its answer boxes ("Saved 10:42", "Saving", "Not saved, retrying"); the terminal on the right ("root@exam hosted machine, no internet"); the clock; Submit. |
| clock states | "Extra time on, 4:30"; hidden on request (remembered per browser), the warnings stay; warnings at 30, 10 and 5 minutes as a text banner and a polite live region (assertive at 5); expired: "Time is up. Your saved answers were submitted." |
| paused | The parts hidden; "Paused. The clock is stopped and your machine is waiting. Resume by 10:57, or it resumes then by itself." and Resume; "Pause used" from then on. |
| submit confirm | Parts with an answer, parts not started, "The fixes on the machine are checked after you submit.", Submit and Back. |
| Leave dialog | "The clock keeps running while you are away. Your answers are saved. Come back to this page before 13:42." |
| machine lost (running or paused, R68) | "Your exam machine stopped working. This attempt does not count. You can start again now. Your answers are kept with the attempt." and Start again (to L6). The exam pages show it from any part, the terminal closes, and the inbox item says the same. |
| phone (under 768 px) | Before the clock: "The work day needs a computer. Open this page on one. Your clock has not started." Running: "Your clock is running. Open this page on a computer." No terminal. |
| L6 defend | Three questions, answers saved as typed, "Feedback only, never scored.", "Closes at 13:12", Send and Skip. |
| L6 submitted | "Submitted. Checking your work." with the submitted time, until publication; in `grade_pending`, "Submitted. Checking your pass." |
| L6 Not yet | The five items with held or not yet and the summary, one retry date, Practice. |
| R4 passed | "Support L1 passed. Verified by Stack Dojo." and See your track record. |
| voided | "This attempt was canceled by Dojo. You can start the exam again." |
| R5 | Entries with their label; Share switch (on shows the link once with Copy, then Regenerate and Turn off); a Show switch per item; "Name on your shared record", a text field, empty by default and never prefilled, with "Shown only on your share link. Leave it empty to stay anonymous." and Save (R69). Empty: "Your record fills in as you pass tickets and roles." |
| public `/r/:token` | The name as the heading with "Name given by the learner." under it when one is set, else "A Stack Dojo track record" (R69); the shared entries, "Verified by Stack Dojo" or "Practice", no app nav, no sign-in. Unknown: "This record is not shared." |

S1 gets the "Extra time (1.5x) on role exams" switch, "Applies to the next exam you start. No proof
asked." L6 and R3/H2 are desktop pages (2.10).

**A2 void.** In the operator service, with the 3.7 sign-in, CSRF and Origin rules. The learner page
lists their attempts: role, variant, state, started, submitted, result, retry date, "Scoring failed"
when it applies, "Machine lost, not counted" for a `lost` attempt (R68), and Void on any attempt not voided
or lost. The list shows the newest 20; when older ones exist a "Show all attempts" link opens the same page
with `?attempts=all` (one more `learner.view` audit row, the reason carried over). The operator history
lists the audit rows that target the learner and those that target one of the learner's attempts (a void
reads "Voided an exam attempt", with its reason).

- `GET /learners/{id}/attempts/{attempt}/void`: the attempt as it is, what voiding does ("The result and
  the retry date are dropped, a role pass is removed, a running machine is destroyed. The learner can
  start again at once."), a reason box and Void.
- `POST` the same path: `expected_state`, `reason` (1 to 500 characters), `csrf_token`. One
  `admin.WithAudit` transaction calls `void_attempt` with `expected_state`, which refuses a changed state
  after its own lock (the page says the attempt changed and nothing was written), and writes the audit row
  (`exam.void`, target `exam_attempt`, `before` `{state, result}`, `after` `{state: voided, result:
  nil}`, the reason).

**Deleting an account and suspension.** `delete_learner` writes the tombstone, then deletes the learner's
`machines` rows, then the learner (R66); attempts, their rubric copies, answers, results, the role pass
and `record_items` cascade, and the reconciler destroys the orphan instance. A suspended learner's exam machine is stopped by
3.11's timer like a lab; the attempt stays as it is (an operator voids it if needed) and every exam
route answers `403 account_suspended`.

**Test plan.** On the local stack, aging rows with the migration-role connection as in 3.11 and 3.12.

- Content: the fixture loads; each field rule refuses a bad file naming it, a `duration_minutes` of 241
  and a `pause_minutes` of 31 included; a missing variant retires; no exam object is under `bundles/`.
- Snapshot (R67): a load that changes the exam's items, `pass_items`, a rubric and the defend list
  after Start changes nothing the attempt shows, is scored on or is published by; the old exam bundle
  object is still there; `variant_id` and `def_snapshot` survive a failed setup and the next Start.
- Eligibility: each reason code alone and together; test out skips only the tickets rule; a tombstone
  blocks a re-created account with the same GitHub id; Start on the learner's own `preflight` attempt is
  never `open_attempt`, an open attempt of another role is.
- Machines: a Start takes a slot outside the lab ceiling with labs at their ceiling; the third Start
  with two slots is `exam_full`; a warm exam row is absorbed, a warm lab row never; with
  `exam_warm_pool_size` equal to `max_exam_machines` and the whole pool warm, every Start up to the slot
  count absorbs a row and none is `exam_full`; the refill never takes the pool past `max_exam_machines`
  minus exams in use; A3 refuses a pool size above the slots and slots below the pool size; a failed setup
  puts the attempt back to `preflight`, and so do a `lost` machine, a `ready` machine aged past `expires_at`
  (`expired`, the sweeper held off) and a suspension, each while the attempt is `preparing`, while a cancel
  deletes the row; the reaper keeps a 9 h 14 min exam instance and destroys a 9 h 16
  min one (injected clock), and keeps a 3 h 1 min exam instance a lab would lose; the R53 invariant test
  sums the `internal/exam/limits` validation bounds, not copies of them; the runner's `assign` refuses
  both or neither of `item_id` and `attempt_id`.
- Clock: opening the exam terminal starts it; an SSH connection through the gateway starts it at the
  session time; an aged `ready_at` starts it; `deadline` uses 1.5 with extra time; the session is
  `exam` and absent from `/v1/me` `quota`; no idle stop after an aged `last_activity_at`; an exam session
  aged past 4 hours closes with its real `seconds`, while a lab session still caps at 14,400.
- Pause: the open SSH connection drops, a new one is refused, the terminal is `409 exam_paused`, an
  answer write is refused; a `learner.pub` written back on the machine during the pause is emptied and the
  connection dropped on the next sweeper pass; resume restores access and moves the deadline by the time paused; an aged
  pause resumes by itself; a second pause is `pause_used`; a runner down during pause is retried.
- Answers and submit: a write after an aged deadline is refused by the trigger even through SQL; the
  sweeper submits at the deadline; submit destroys the machine and closes the session.
- Scoring and publication: the stand-in's pass, not yet and error paths; publication waits for defend
  (answered, skipped, aged 30 minutes); a Not yet is published with `retry_after` and E3 in Mailpit;
  with the flag off a pass writes the role pass and E2 (none with the `role_passed` email off); with it
  on the attempt goes to `grade_pending` and nothing is sent.
- Record: entries and labels; share on, the public route through Caddy with its two headers, regenerate
  kills the old link, off gives `404`; a shown flag only on passed items; after requests to `/r/<token>`
  and `GET /v1/records/<token>` through Caddy (one hit, one miss, one rate-limited), the token appears
  nowhere in the API's captured log output or Caddy's output (R64). Name (R69): null by default and absent
  from the shared view; never filled from the login; set, it shows on `/r/<token>`; a 41-character name, a
  control character, a bidirectional control and a line break are each `400 invalid_name`, and the CHECK
  refuses an untrimmed or 41-character value through SQL; clearing it and turning sharing off each take it
  off the shared view.
- Void: in A2 with a reason, the audit row, the role pass gone, the machine destroyed, a new attempt
  allowed at once; a stale `expected_state` changes nothing; `void_attempt` from every state (`preflight`,
  `preparing`, `running`, `paused`, `submitted`, `grade_pending`, `published`) commits under the clock
  CHECKs with `paused_at` cleared and the other clock columns kept, and a second call returns false, as
  does a call on a `lost` attempt.
- Machine lost (R68): the reconciler marks the machine `lost` with the attempt `running` before its
  deadline, and again `paused`: the next sweeper pass moves it to `lost` with `lost_at`, no result, no
  `retry_after`, the answers kept and refused on write, one inbox item and nothing in Mailpit, and a new
  attempt starts at once and draws another variant when one exists; an `expired` end does the same; a
  submit before the sweeper runs answers `409 exam_machine_lost` and leaves `lost`; a `running` attempt
  past its deadline with a lost machine is submitted, not lost; a `preparing` one goes back to `preflight`
  (R50); a `suspended` end leaves the attempt as it was; deleting the account after a loss writes no
  tombstone; the mass-loss guard (3.11) leaves every attempt as it was.
- Deletion: `delete_learner` with an exam machine `running` (and again `preparing`, and the attempt
  `paused`) commits, writes the tombstone, leaves no `machines`, attempt or rubric row of the learner, and
  the reconciler then destroys the instance.
- Grants and triggers: every refusal listed under Grants, and each forbidden state move.
- End to end: the done-line above, CLI and API, with the browser path as in 3.12 (the API's WebSocket
  test plus a manual check at close on the dev stack, desktop and 390 px).

**Build order.** Small PRs, one concern each, under about 300 lines of code where possible, tests and
docs in each; one open PR per lane; integration lanes pass `IT_PROJECT=dojo-it-<lane>` and their own
gateway port, as in 3.12.

| PR | Lane | Concern | Needs |
|---|---|---|---|
| 1 | catalog | `internal/exam/limits` (the R53 bounds and backstop); `exam.yaml` and `variant.yaml` decoding and validation, the exam bundle build, the fixture exam | |
| 2 | catalog | Migration 00037; the load writes the exam tables and puts exam bundles under `exams/` (retire; nothing under `exams/` deleted, R67); the load only stats and puts under `exams/`; the stand-in has no per-prefix policy, as for `bundles/` | 1 |
| 3 | api | Migration 00038 (attempts with `def_snapshot`, the `lost` state, `lost_at` and their CHECKs (R68), `exam_attempt_rubrics` and its copy trigger, `machines.attempt_id`, the exam session cap), the grants test | 2 |
| 4 | api | Migration 00039: results, role passes, the guard trigger, `publish_attempt`, `void_attempt` (from every state, false on `lost`), the `lost` move and its machine check (R68), `exam_rubrics`, the `PUBLIC` revokes, the inbox kind, the flag; function and trigger tests | 3 |
| 5 | api | Migration 00040: tombstones, the prune, `delete_learner` (tombstone, then machine rows, then the learner) with its running-exam test | 4 |
| 6 | api | Migration 00041: the record columns, `record_name` and its CHECK (R69), and `record_items` | |
| 7 | runner | `KindExam` in the backend, container `Create` and `List`, the create and destroy routes off their `KindLab` hard-code, `assign` with `attempt_id` (`runnerapi.Owner`, `backend.Owner`, exactly one of `item_id` and `attempt_id`), the reaper's exam backstop (R53) with its invariant test over `internal/exam/limits`, the gateway lookup and activity for exams | 1 |
| 8 | runner | `POST /v1/machines/{id}/disconnect` | 7 |
| 9 | api | The exam flags in `internal/flags` (the slots bound), lab admission counting free exam slots, `make flag KEY=` | 3 |
| 10 | api | `GET /v1/exams/{role}`, `POST .../attempts`, `PUT .../preflight`, `DELETE /v1/exams/current`, the attempt object up to `preflight`, `event: exam` | 3, 4, 9 |
| 11 | api | `POST /v1/exams/current/start`: the variant draw (a `lost` attempt counts as taken, R49) and snapshot (R67), exam admission (fresh machine, no pool), the worker's exam path (exam bundle setup, any machine end but `canceled` and `voided` back to `preflight`, R50: worker, timers and reconciler), `409 exam_open` and `lab_open` (R61) | 7, 10 |
| 11b | api | The exam pool: `exam_warm_pool_size` refill, absorbing a warm `exam` row at Start (R52), `exam_slot` counting it; split out of PR 11 | 11 |
| 12 | api | The clock: the activity poll for exam rows, the exam terminal route, `expires_at`, the timers skipping exams | 8, 11 |
| 13 | api | The exam sweeper (class 7): clock start, auto-resume, access, deadline, defend close, publication, machine lost (R68, with its inbox item); the submit transaction (defend rows, machine stop, the loss check) that step 4 and PR 14's route share; the pause and resume routes | 4, 12 |
| 14 | api | Answers, the submit route over PR 13's transaction (`409 exam_machine_lost`), the defend routes | 13 |
| 15 | api | `internal/exam/score`, the stand-in, the scoring worker | 4, 14 |
| 16 | mail | E2 and E3 templates and sender wiring | 4 |
| 17 | api | The record routes (`PUT /v1/record/name` and its validation, R69), the public route with `name`, the Caddy `/r/*` rule, the token redaction and its log test (R64); `/v1/me` `extra_time` and `exam_open`; `/v1/path` passed from `role_passes` | 5, 6 |
| 18 | admin | A2 attempts list ("Machine lost, not counted") and void (not offered on `lost`) | 4 |
| 19 | cli | `dojo exam check`, the `ssh exam` entry, bare `dojo exam` (the lost line included), `dojo exam submit`, `status`, the `mcp` refusal | 12, 14, 17 |
| 20 | web | L6 rules and preflight, Start, H1 for the exam | 11 |
| 21 | web | R3/H2: header, clock states, warnings, pause, Leave, answers, terminal, submit confirm, phone | 13, 14, 20 |
| 22 | web | Defend, L6 submitted, Not yet, voided, machine lost (R68), R4 | 15, 21 |
| 23 | web | R5 (the name field, R69), the public record with its name heading, S1 extra time, R1 test out | 17 |
| 24 | api | End-to-end integration test: the done-line on the fixture catalog | 15, 16, 17, 18, 19 |
| 25 | docs | Close-out: README and runbook (`DOJO_EXAM_SCORER`, the exam flags, `make flag KEY=pass_review_required`), `docs/plan.md` M6a done, the card's `next_gate` | 22, 23, 24 |

Lanes start in parallel at once: catalog (1), api (6); runner starts after PR 1 (it imports
`internal/exam/limits`), mail after PR 4, admin after PR 4. Migration order is 00037 (PR 2), 00038 (PR 3), 00039 (PR 4), 00040 (PR 5), 00041 (PR 6); if PR 6
merges first it takes 00037 and the others renumber (3.10 rule). PR 24 is the milestone end-to-end test
and PR 25 closes the docs. Size watch: PRs 11, 13 and 21 are the largest; a builder who finds one over
about 300 lines splits it along the same seams (for example the exam pool out of PR 11, the pause routes
out of PR 13; the submit transaction stays with the sweeper) and records the split here.

**Closed 2026-12-06.** PR 11b (the exam pool) was split out of PR 11. #376 (record tokens in Caddy error
logs) and #396 (Start pairing a new variant with an old exam def) are fixed by #399 and #401, which land
with M6a. The manual close check on the dev stack found three blockers in the browser flow, fixed before
close: #402 (Test out dead-ended on L6), #403 (Open the work day looped back to H1, so the browser terminal
never started the clock) and #407 (the first keystroke of an answer jumped to the next part). Follow-ups
still open: #405 (keep the exam terminal outside the parts' item list before a second exam role), #365
(split the API integration suite), #379 (`TestMachineTimersBatch` races the compose API timers), #345 (a start request the machine never answers pins a gateway channel slot)
and #311 (`TestReviewWorkerLeaseIntegration` is flaky under concurrent leases).

### 3.14 Checker and review contracts (M6b)

Decided 2026-12-11 (PR 0 of M6b). Same rule as 3.8 to 3.13: later milestones add fields, states and
event names and do not rewrite these. Everything is checked by integration tests on the local stack
(section 1.7): the real runner, container backend, checker image and gateway, real mTLS, a real SSH client,
Mailpit for E2 and E3, no mocks. Migrations are numbered from 00045. New API routes answer errors as in
3.11; only the new codes are listed. Rulings continue from R70.

**What M6b builds, and what it does not.** M6b builds the outside-the-guest check of 1.3 on the container
backend: state volumes that hold everything a Support L1 check reads, the machine's `checking` step
(stop, detach the disk, end the instance), a one-use checker that reads the detached disk and runs the
variant's declarative `checks/`, the `checker` scorer behind the R44 seam (machine items on the checker,
rubric items through the review adapter of 1.4), defend questions from a template over the diff (R59),
evidence kept until the appeal window ends and deleted through `teardown_jobs`, the A1 review queue in
`dojo-admin` (confirm a pass, override an item with a note, resolve an appeal) on three new definer
functions, the learner's appeal with the corrected E2 and the appeal line in E3, the void of a later
attempt on an overturn, the local part of the exam spend alarm, a content harness that runs a variant's
setup, solution and wrong fixes through the real checker, and the end-to-end exam run with escape
attempts. It builds **no** `ec2` backend, checker AMI, EBS detach or attach, AWS Budget or Bedrock
adapter: those are M0b, and the `Backend` methods below are the seam they slot into. It builds no
prompt-injection eval set, so `pass_review_required` stays on (R83). Issue #405 (the exam terminal outside
the parts' item list) stays a follow-up outside this table. M6b is done when, on the local stack with
the fixture catalog, a learner submits a work day; the machine stops and its disk is detached; three
defend questions name the files they changed; the checker scores the fixes from the stopped disk and the
rubric items are reviewed; a Not yet is published with E3 and its appeal line; the learner appeals once,
an operator overturns it in A1, the role pass is written, a later attempt is voided and the corrected E2
reaches Mailpit; a pass waits in `grade_pending`, appears in A1 with its answers, rubric booleans and
machine results, and is confirmed (audited); the evidence disk is deleted once the window ends; and the
escape attempts of R89 all fail.

**Spike, 2026-12-11 (Docker Desktop, Engine 29.9.2, API 1.56, linux/arm64, cgroup v2, cgroupfs driver,
kernel 7.0.14-linuxkit).** The lab image built from `images/lab` (cached, tagged `dojo-spike-lab:m6b`), a
throwaway checker image (the same Ubuntu 24.04 digest, `openssh-server`, a static Go probe of about 200
lines using `golang.org/x/sys/unix` `Openat2`, `sshd_config` with `ForceCommand` on the probe) and
throwaway Ed25519 keys, all outside the repo. Machines ran with the exact 3.11 options (reduced
capabilities, private cgroup namespace, `writable-cgroups`, the tmpfs set, 1 GiB, 512 pids, 1 CPU), each
on its own `internal` `/29`; containers named `dojo-spike-*`.

| Run | What | Result |
|---|---|---|
| A | Machine as M5a (one volume at `/etc`), keys uploaded with `PUT /archive` before start | `running`, `ssh` `active`, no failed unit, 0.5 s from create to `ssh` active. |
| B | Machine with seven volumes: `/etc`, `/var`, `/srv`, `/home`, `/root`, `/opt`, `/usr/local`; keys uploaded into `/usr/local/lib/dojo`, which now sits on the `/usr/local` volume | Same: `running`, `ssh` `active`, no failed unit, 0.6 s. The upload lands in the volume. The seven paths hold 9.1 MB of image content (`/etc` 1.7 MB, `/var` 7.3 MB with 848 entries, the rest under 100 KB), copied into the volumes on first mount. |
| C | Root inside B makes fixes (a group and user, `/srv/shared` `2770`, a `logrotate.d` file, a unit enabled with `systemctl enable`) and hostile content: an absolute symlink and a `../` chain to the checker's own `/opt/checker-secret`, a `/proc/self/root/...` magic link, a symlink loop, a directory symlink to `/etc`, a FIFO, a 10 GiB sparse file, a directory of 5,000 entries, a setuid copy of `sh`, a file name with a newline, an `sshd_config.d` drop-in with `ForceCommand /bin/sh` | All written. `mknod` is "Operation not permitted" (no `MKNOD`), and a hard link from `/srv` to `/etc/shadow` is "Invalid cross-device link" (two volumes). |
| D | Root inside A appends to `/etc/hosts` and `/etc/resolv.conf`, then the volume is read from another container | Both files, and `/etc/hostname`, are Docker's per-container bind mounts over the volume (`/proc/self/mountinfo`); the volume keeps the image's empty copies, so those edits never reach the disk the checker reads. |
| E | `docker stop -t 30` (the image's `SIGRTMIN+3`, then `SIGKILL`) | A clean machine stops in 0.2 s, exit 0. With a unit whose `ExecStop` sleeps 600 s and `TimeoutStopSec=infinity`: 30.2 s, exit 137 (forced). A second stop: Engine API `304`, 0.04 s. |
| F | Checker with `--read-only`, keys uploaded before start | Refused: "container rootfs is marked read-only", even before start. |
| G | As F with the keys on a small writable volume at `/usr/local/lib/dojo` and a tmpfs at `/run/sshd` | Upload accepted; `sshd` listens. Without the tmpfs `sshd` exits: "Missing privilege separation directory: /run/sshd". |
| H | Checker G: `CapDrop ALL` plus `SETUID`, `SETGID`, `SYS_CHROOT`, `NET_BIND_SERVICE`, `DAC_READ_SEARCH`, `no-new-privileges`, B's seven volumes mounted `readonly,volume-nocopy` at `/evidence/<path>`, its own `internal` `/29` shared with a client container | `CapEff` `00000000000404c4`. Evidence mounts read `ro,relatime`: Docker adds no `nosuid`, `nodev` or `noexec` to volume mounts, and the setuid copy on the evidence runs if something executes it. Writes are "Read-only file system". `1.1.1.1:443` is "Network is unreachable". Over SSH with the pinned host key, a client asking for `cat /etc/shadow` got the probe instead (`ForceCommand`), which refused the empty input. |
| I | The probe over SSH, 20 reads of B's disk with `/evidence` as the root | A path-based read (`os.ReadFile("/evidence" + path)`) of the absolute and the `../` symlink returned the checker's own `CHECKER-SECRET`: the escape a naive reader has. With the probe (parents through `openat2` `RESOLVE_IN_ROOT \| RESOLVE_NO_MAGICLINKS`, the leaf through `fstatat` `AT_SYMLINK_NOFOLLOW`, content through `O_NOFOLLOW \| O_NONBLOCK`): both symlinks are reported as `symlink` and never read; `/srv/dirlink/hostname` resolves inside the evidence, to the guest's `/etc/hostname`; the magic link as a parent is missing (no `/proc` under the root); the loop is `ELOOP`; the FIFO is `not_regular` and nothing blocks; the sparse file is `too_large` at 1 MiB; the big directory is `too_many_entries` at 4,097; the newline name stats fine; the setuid file reads `4755`; the unit symlink is read with `readlinkat`; `/etc/shadow` is `0640 0:42`; `/usr/bin/sudo` (image only, no volume) is missing; `/../../opt/checker-secret` is clamped to the root and missing. `openat2` passed Docker's default seccomp profile. A second checker on the same disk gave identical results. |
| J | Timing | Checker create (network, keys volume, container, upload, start) to the first result: 0.55 s. 20 reads over SSH: 0.21 s. |

Not run in the spike: removing the stopped machine container while keeping its volumes (the session's
cleanup removals were blocked by a tool safety check). Docker documents that removing a container never
removes a named volume (`docker rm -v` removes anonymous ones only). R72 rests on it, so it stays
flagged as unproven until PR 5's integration test asserts it explicitly (create, stop, remove the
container, then inspect each of the seven volumes and read a file written before the stop). What the spike cannot prove, and who must: a crafted filesystem image against a kernel mount, EBS
detach and attach, and the checker instance's network are EC2, M0b (R74, R89).

**Rulings.** Each one is a decision of this section, with its reason.

| # | Ruling | Why |
|---|---|---|
| R70 | Machine state lives on seven named volumes: `/etc`, `/var`, `/srv`, `/home`, `/root`, `/opt` and `/usr/local`, named `dojo-m-<id>-<suffix>` (`etc`, `var`, `srv`, `home`, `root`, `opt`, `usr-local`) with a `dojo.path` label, for lab and exam machines alike. These are the **checkable roots**, one list in `internal/exam/checks`; a check or a `watch` path outside them is refused by the catalog load, and so are `/etc/hosts`, `/etc/hostname` and `/etc/resolv.conf`. The M5a `-state` name is still removed by `remove()` so a leftover from before is swept. | Support L1 fixes land in configs, users and groups, enabled units, rotation rules, cron (`/etc`, `/var/spool/cron`), shared folders (`/srv`), home directories and admin scripts (`/usr/local`); the practice checks read all of these (spike C). The writable layer is lost when a container is removed, and only volumes can be detached and mounted elsewhere. Boot cost is nil (runs A and B), and one list for both kinds keeps a ticket behaving the same on a lab and an exam. Docker owns the three files (run D), so a check on them would read the image's copy on the container backend and the real one on EC2; refusing them keeps content valid on both. |
| R71 | Checks read a stopped machine's disk, never a running one. Submit moves the exam machine from `running` (or `ready`, when the sweeper started the clock and nobody connected) to `checking`, which closes its session like `stopping`; the same transaction inserts the attempt's `teardown_jobs` row (`resource_id` the machine's `runner_id`, `detached_at` null), so a disk can never exist without its row (R82). The machine worker's **evidence step** then calls the runner's `detach` (`Stop`: graceful, forced off after 30 s; then `DetachDisk`), and in one transaction sets the row's `detached_at` and moves the machine to `stopping` with `submitted`; the worker's destroy ends the instance and leaves the disk. The expiry and suspension timers skip `checking` rows; the reconciler does not. | 1.3 and ADR 0001.3. Ending the instance right after the detach frees the exam slot within seconds (run E: 0.2 s, 30.2 s at worst), while the slower check runs against the disk alone. The R53 backstop already allows an hour past the deadline; a detach that cannot finish in that hour (the runner down) leaves the instance to the reaper and the attempt to R78. |
| R72 | The `Backend` gains `DeleteDisk` and `ListDisks` beside the three M6b methods of 3.11, and a detached disk is a backend object of its own: `Destroy` never removes it, `DeleteDisk` does. The container backend records the detach on the daemon as an empty marker volume, `dojo-m-<id>-disk` (labels `dojo.scope`, `dojo.machine`, `dojo.disk=detached`), whose presence makes `Destroy` and `remove()` leave the seven volumes; `DeleteDisk` removes the seven, then the marker. A disk's id is the machine's `runner_id` on both backends (the `ec2` backend finds the volume by its `dojo.machine` tag), so the API knows it before the detach. **Unproven assumption:** removing a stopped container keeps its named volumes. Docker documents it (`docker rm -v` removes anonymous volumes only), but the spike could not run it; PR 5's integration test asserts it, and if it fails, R72 is reopened before PR 6. | The runner keeps no state (R1), Docker volume labels cannot change, and a stateless `Destroy` must know not to delete evidence. EC2 has the same split for free (a detached EBS volume outlives `TerminateInstances`), so the seam is one shape for both. Without `DeleteDisk` nothing could ever delete evidence, and without `ListDisks` the API could not find a disk that lost its row (R82). |
| R73 | The checker is a one-use container per check: its own `internal` `/29` shared only with the runner, a read-only root filesystem, the runner's keys on a small writable volume at `/usr/local/lib/dojo`, tmpfs on `/run`, `/run/sshd` and `/tmp`, `CapDrop ALL` plus `SETUID`, `SETGID`, `SYS_CHROOT`, `NET_BIND_SERVICE` and `DAC_READ_SEARCH`, `no-new-privileges`, 256 MiB, 64 pids, 1 CPU, and the disk's volumes mounted read-only (`volume-nocopy`) at `/evidence/<path>`, never at the guest path. The runner reaches it over the control SSH with a host key derived as R12 from the checker's id; `sshd` forces `dojo-check` for the control key, with defense in depth: `ForceCommand /usr/local/bin/dojo-check` in `sshd_config`, which takes precedence, and, as a second layer, the runner writes the key line as `restrict,command="/usr/local/bin/dojo-check" ssh-ed25519 ...` in `control.pub`. The one login is `root` (`AllowUsers root`, `PermitRootLogin prohibit-password`; `forced-commands-only` is not used because it accepts only a key with a `command=` option and would silently refuse a bare key line), and a live test on the checker image asserts that a login asking for another command (`ssh ... /bin/sh`) still gets `dojo-check`'s output and nothing else, because only `sshd` and the first instant of `dojo-check` need the five capabilities: `sshd` needs `SETUID`, `SETGID`, `SYS_CHROOT` and `NET_BIND_SERVICE` for privilege separation and port 22, and run H's `CapEff` `00000000000404c4` is exactly those plus `DAC_READ_SEARCH`, held by root. `dojo-check` drops them before it reads its input (R75), so the code that reads the disk runs as uid and gid 65534 with `DAC_READ_SEARCH` alone. `CheckDisk` removes the checker, its network and its keys volume before it returns, error or not. | Runs F to J. The guest's `/etc` mounted at `/etc` would hand the checker the learner's `sshd_config`, `passwd` and `ld.so.preload`; under `/evidence` the checker's own system stays the image's. `ForceCommand` means the runner's key can run nothing else even if the runner is compromised. The same SSH path is what an EC2 checker instance will use, so `internal/runner/control` is exercised now. One use means a checker a crafted input subverted reads nothing of the next learner. |
| R74 | Kernel mount, not userspace reading. On the container backend there is no learner-controlled filesystem image at all: the volumes are directories on the daemon's own filesystem, and the checker reads them through the kernel's VFS like any file. On EC2 (M0b) the checker instance mounts the detached root volume read-only with `ro,noload,nodev,nosuid,noexec` at `/evidence` and runs the same `dojo-check`. | A userspace ext4 reader is still a parser of a crafted image, so it moves the risk without removing it (libext2fs, which `debugfs` uses, has had code execution bugs from crafted images, for example CVE-2019-5094); the kernel's ext4 is the more scrutinized parser, under continuous syzkaller fuzzing. Whoever subverts either parser controls that checker's output, so the residual risk (a forged result) is the same, and it is bounded the same way: one-use checker, no outbound network, results parsed as data, and `pass_review_required` (R83) on every pass. Userspace would also lose `openat2` confinement (each reader would reimplement path resolution) and would differ between backends. `noload` reads the state as of the last journal commit; a forced stop (30 s) can lose the guest's unflushed writes on EC2, which the content rule (file state that holds after a clean shutdown) already assumes. |
| R75 | `dojo-check` treats every byte of the disk as hostile. It opens `/evidence` once (`O_PATH`), resolves every parent with `openat2` `RESOLVE_IN_ROOT \| RESOLVE_NO_MAGICLINKS`, stats the leaf with `AT_SYMLINK_NOFOLLOW` and reads a symlink only with `readlinkat`; content is read only from a regular file opened `O_NOFOLLOW \| O_NONBLOCK \| O_NOCTTY` and checked again with `fstat` after the open. Caps: 1 MiB per file, 16 MiB in all, 4,096 entries per directory, 10,000 entries per run (one budget across every directory it lists), 64 checks, 60 s. `RESOLVE_IN_ROOT` clamps `..` and absolute symlinks to `/evidence`, so they read the clamped path; `ELOOP` (a loop, or a magic link refused) is `loop`, and only `EXDEV` is `escape`. Owners and groups are resolved from the guest's own `/etc/passwd` and `/etc/group`, read the same way, never through the checker's NSS. Its first act, before it reads stdin, is to drop privilege on every thread: `PR_SET_KEEPCAPS` through `syscall.AllThreadsSyscall(SYS_PRCTL, ...)` (the flag is per thread, so every thread must hold it before `setresuid` or the all-thread `capset` fails), no supplementary groups, `setresgid` and `setresuid` to 65534 (Go applies these to all threads), then `PR_SET_NO_NEW_PRIVS` on every thread, then `capset` to `DAC_READ_SEARCH` alone in the permitted and effective sets (inheritable and ambient empty) through `syscall.AllThreadsSyscall` (the binary is static, no cgo); it exits 2 if any step fails or any thread's `/proc/self/task/*/status` is not as expected, and a test on the checker image reads those files (`Uid` 65534, `CapEff` and `CapPrm` `0000000000000004`, `CapInh` and `CapAmb` zero, `NoNewPrivs` 1). `DAC_READ_SEARCH` is the one capability a check needs: the guest's `/etc/shadow` is `0640 0:42` (run I) and a home directory may be `0700`. The binary never executes or loads anything from the disk. That is held by the code paths plus the sandbox (read-only mounts, `no-new-privileges`, no network), and checked by a **lint, not a proof**: a test over the binary's own packages refuses an import of `os/exec`, `net` or `plugin` and any reference to `os.StartProcess`, `syscall.ForkExec`, `syscall.StartProcess`, `syscall.Exec` or `unix.Exec`, and a second test runs `go tool nm` on the built binary and fails if `os.StartProcess`, `syscall.forkExec`, `syscall.Exec` or `plugin.Open` is linked. Its answer carries check ids, booleans, closed reason codes and line numbers, never file content. A file that changes between the `lstat` and the open (another inode, type or mode) and a read that keeps failing, `EAGAIN` included, are `unreadable`. There is no `RESOLVE_NO_XDEV`: the seven volumes are separate mounts under `/evidence`, so a walk across them is legitimate and `EXDEV` (`escape`) comes only from the kernel's rename-race detection in `openat2`. The first `openat2` is a probe of `/evidence`; a kernel or seccomp profile without it is an infrastructure fault (exit 3), never a learner's fail. The container needs `DAC_READ_SEARCH` added to its set (Docker's default lacks it, as R73 lists). Exit codes: 0 an answer was printed, 1 the request was refused (including a request this build does not support yet), 2 the privilege drop failed, 3 the 60 s watchdog, a missing `openat2` or an internal error, a recovered panic included (a runtime fatal error such as out of memory cannot be recovered; the watchdog still ends it with 3). The watchdog exits first and writes its line from a goroutine that nothing waits on. | Run I: a path-based read escapes to the checker's own files, and Docker's volume mounts carry no `noexec` (run H), so "nothing from the disk is executed" must hold in the code and be tested there. In-root resolution gives the guest's own view of absolute symlinks (run I, `dirlink`), which is what a check means. Keeping content out of the answer means no learner bytes reach the runner, the API, the database or A1 through the checker. |
| R76 | `checks/` is data, not scripts: one `checks/checks.yaml` per variant with a closed set of assertions (format below), plus `checks/baseline.json` written by the harness (R90). The catalog load validates it with the same `internal/exam/checks` code the checker and the API use. | A script would have to run somewhere: on the guest it is ADR 0001's forbidden path, on the checker it would read hostile content through tools that follow symlinks (`stat -c %U`, `cat`) and the checker's NSS. A closed format is reviewable, testable without a machine, and the same on both backends. |
| R77 | An exam bundle stays `setup.sh` and `checks/` only. `checks/` reaches the checker, never the machine (the setup step pipes `setup.sh` alone, R9). A variant directory may also hold `solution.sh` and `wrong-*.sh` for the harness; the load refuses any other file, and those two never enter the bundle. The `wrong*`/`solution*` name rule that exam bundles skip (M6a PR 1) stays skipped. | The M6a ledger left the rule to revisit "when checks/ reaches the machine"; it does not, so the learner, root on the machine, never sees a check. Solutions beside the variant keep content testable in the catalog repo (R90) without ever being shipped. |
| R78 | A machine lost while `checking`, before its disk is detached, ends the attempt as `lost` (R68's rule): the attempt guard adds `submitted` to `lost`, allowed only when the attempt's newest machine row ended with `end_reason` `lost` or `expired` and the attempt has no `teardown_jobs` row (a deadline submit after the machine was already gone inserts none) or a row with `detached_at` null. 00046 also rewrites the `exam_attempts_submitted_at` CHECK (00038:52-55), whose `ELSE` branch forces `submitted_at` null for `lost`: `voided` and `lost` both allow it set or null, so a `lost` attempt that came from `submitted` keeps its `submitted_at`. `lost_empty` (00038:59-60) still holds, because the scorer claims an attempt only once `detached_at` is set (R79), so a `submitted` attempt with no detached disk has no `provisional_result`. `loseExam` (`internal/server/repo/examsweep.go:451-470`) selects `running` and `paused` only and `LoseExamDue` (`:474-495`) returns early for any other state: both add `submitted` (it has no `paused_at`, so `paused_s` gains 0), and the sweeper's step 7 covers `submitted` attempts. Once the disk is detached, the instance's end is the normal path and nothing is lost. | R68 left "what a loss there means" to M6b. The answers are final and the work was done, but without the disk the fixes cannot be judged, and a lost machine is our failure until shown otherwise; a `lost` attempt costs no retry wait. A learner's `poweroff` does not lose the disk (a stopped container keeps its volumes; on EC2 exam instances get `InstanceInitiatedShutdownBehavior=stop`, M0b), so the move gains a learner nothing a bad attempt would not. |
| R79 | The scorer swaps, the seam stays: `DOJO_EXAM_SCORER` gains `checker` and its default becomes `checker`; `standin` stays, refused unless `DOJO_ENV=local`. `checker` scores each `machine` item through the runner's `check` on the attempt's disk (the item passes when every check of that item passes; a machine item with no check is refused at load) and each `rubric` item through the review adapter of 1.4 (`DOJO_AI_ADAPTER`; the stand-in locally) under R80. The machine item's `learner_summary` is "Every fix held on the machine." or "Some fixes did not hold on the machine."; its `internal_output` is one JSON line per check: `{id, label, passed, reason}`. A missing disk (`404`) or a checker failure fails the whole `Score`, which the worker retries as in M6a. The worker claims an attempt only once its `teardown_jobs` row has `detached_at` set. Each rubric item's `rubric_result` becomes `{"criteria": [{id, text, required, met, evidence}]}`, the criterion's text and `required` copied from the attempt's rubric copy (`exam_rubrics()`), in the checker scorer and the stand-in alike (today `internal/exam/score/standin.go:24-28` writes `{id, met, evidence}` only). | R44: an implementation, not a contract. Item rows, `provisional_result` and `publish_attempt` are unchanged. The labels are copied into `internal_output` because the operator service cannot read the bundle (it has no object store access, 3.7). The criterion text is copied for the same reason: `dojo_admin` has no grant on `exam_attempt_rubrics` and no `EXECUTE` on `exam_rubrics()` (00038:218, 00039:414 grants it to `dojo_api` only), and `exam_variants.rubrics`, which it can read (00037:63), changes on a catalog reload (`internal/catalogload/exams.go:128-130`); copying keeps `dojo_admin` as narrow as it is and shows the operator the rubric the attempt was scored by. The summary never names a check, so a retake learns nothing a variant would hide. |
| R80 | No chunking. An exam rubric review has its own input cap of 15,000 estimated tokens (`ai.EstimateTokens`, bytes divided by 3) and output cap of 5,500 (first written as 1,200, raised in PR 14a: a valid reply for 12 criteria, with 300-character evidence and 200-character notes, runs to about 2,400 estimated tokens in plain ASCII, so the cap cut legal replies and failed the whole `Score`; the binding ceiling is the reply validator's `ai.MaxReplyBytes`, 16 KiB or 5,462 estimated tokens, and a second unit test asserts the cap covers it. A reply over 16 KiB, possible only with heavy JSON escaping or many multi-byte characters across all 12 criteria, is refused as invalid as for written work); its prompt is the part's message, the item's rubric and the answer. Exam answers are bounded by 20,000 characters **and** 24,576 bytes (`limits.MaxAnswerBytes`, down from 80 KB; this changes the M6a PR 14 bound), so the largest legal answer, the largest message (8,192 bytes), the largest rubric (12 criteria, each a 32-byte id and 200 characters of at most 4 bytes) and the system prompt with the message wrapper (at most 1,800 bytes) sum to at most 14,851 estimated tokens. A unit test asserts that sum from the constants, as R53's does, so an over-cap exam answer cannot exist. The byte bound has a cost: an answer of 20,000 characters that are all three- or four-byte (CJK text, emoji) is now refused at 24,576 bytes with `400 bad_request`, so the learner-facing limit is "20,000 characters, less for text with many symbols or emoji", and the answer box shows "This answer is too long to save. Shorten it." as soon as its UTF-8 length passes 24,576 bytes, before any save (`app/src/pages/exam/Day.tsx:40` caps characters only today). Plumbing this changes: `limits.MaxAnswerBytes` (`internal/exam/limits/limits.go:34`) and its test, whose `MaxAnswerBytes >= MaxAnswerChars*4` assertion (`limits_test.go:43`) inverts to "the byte bound is the binding one"; `ai.Review` reads the hard-coded `MaxInputTokens` 6,000 and `MaxOutputTokens` 800 (`internal/ai/ai.go:17-18`, checked at `:118`), so it gains per-call caps in the `Request` (zero meaning the written-work defaults); and every `ai_reviews` reader of M4 excludes `item_id LIKE 'exam:%'`: `CountReviewCallsToday` (`internal/server/repo/queries/items.sql:38-41`, which counts by `learner_id` and would count exam calls) and any later monthly spend estimate (none reads `ai_reviews` today; the one M7 builds with `ai_cap_month` must filter `exam:%` too). Exam reviews are recorded in `ai_reviews` (`item_id` `exam:<variant id>:<item code>`) but never count toward the hidden daily cap of 20 or trip `ai_cap_month`; while `ai_reviews_enabled` is off, `Score` answers `ai.ErrReviewsPaused`, and the worker retries in 15 minutes without counting a try. | The M6a ledger: answers over the old 6,000-token cap failed five times and waited for an operator. Chunking breaks the rubric (a criterion judges the whole answer), and a model call on a fifth of a reply cannot quote evidence for the rest. 24,576 bytes still holds 20,000 characters of English or Spanish (accents take two bytes, and few per line). An exam grade must never fail for spend (1.4's reserve), and a paused adapter is an operator's choice, not the learner's failure. |
| R81 | Defend from the diff (R59), with one change to M6a: the questions are written when the disk's diff arrives, not at submit. The variant names up to 16 `watch` paths; the harness writes their post-setup state to `checks/baseline.json`; the scoring worker's first step for an attempt with `defend_opened_at` null asks the checker for the changes of those paths against the baseline and fills the questions from the template below, in `watch` order, one per path, up to three, the rest from the authored list. If no diff has arrived 2 minutes after submit, the sweeper writes the authored three. `exam_attempts.defend_opened_at` records when the questions were written, and defend closes 30 minutes after it (sweeper step 5 changes from `submitted_at`). | The diff needs the stopped disk, which exists only after submit. A template over author-chosen paths puts no learner text in a question (only line numbers and, for files added under a watched directory, a sanitized name), needs no model and cannot be steered by the answers. Two minutes bounds the wait the page shows ("Preparing your questions."); publication already waits for defend, so nothing else moves. |
| R82 | Evidence is the detached disk, kept until the appeal window ends. `teardown_jobs` holds one row per submitted exam machine, inserted by the submit transaction before any detach (R71), with the attempt it belongs to and `detached_at` once the disk exists; a row is **due** when its attempt is gone (account deletion sets `attempt_id` null), `voided` or `lost`, or `published` with `published_at` plus 7 days and 1 hour past and no open appeal (the hour of grace covers an appeal inserted just before the window closes and still uncommitted when the worker reads, since the worker locks only its own row). The teardown worker deletes due disks through the runner and marks the row done. The API owns every disk deletion: once an hour the teardown worker lists the runner's disks (`GET /v1/disks`, `ListDisks`) and makes due any disk detached over an hour ago whose `resource_id` has no row (inserted with `attempt_id` null) or a done row (`done_at` and `next_at` set back to null). The runner's reaper keeps only the checker backstop (any checker older than 10 minutes) and deletes no disk by age. | 2.7 and 3.5: evidence until the window ends, and nothing of a deleted learner stays. `delete_learner` needs no new step: it deletes the machine rows and the cascade from the learner to the attempt nulls `attempt_id` (00040:92-94), which makes the row due at once, and the row carries no learner id (3.3). Inserting the row at submit closes the race where `delete_learner` ran between the runner's detach and the API's transaction: the row is already there, so nothing is stranded. The runner reads nothing of ours (R1), so a runner-side age backstop could not tell a disk an appeal or a slow review still needs from an orphan; it would break "kept until the window ends" for a pass waiting in A1 longer than its age. The hourly sweep catches the only orphan left, an empty marker created after a racing `Destroy` and a done `DeleteDisk`. A row stays not due for as long as its attempt waits in `grade_pending` or `appealed`; A3 shows rows detached more than 21 days ago that are not due, so an A1 backlog is visible. With no runner backstop, an API outage also keeps a deleted learner's evidence until the API is back; rows are retried hourly and never given up, so the disk goes on the first run after recovery, which is accepted. |
| R83 | `pass_review_required` stays on, as seeded (R47). From M6b, A1 is the only way a pass is published while it is on. Switching it off needs the prompt-injection eval set of 2.7, which M6b does not build. | 2.7. A1 makes the flag workable, so the dev stack no longer needs `make flag KEY=pass_review_required VALUE=false` to see a pass published. |
| R84 | A1 writes through three `SECURITY DEFINER` functions, `dojo_admin` only, each with `EXECUTE` revoked from `PUBLIC`: `override_item`, `admin_publish_attempt` and `resolve_appeal` (signatures below). `override_item` and `resolve_appeal` take the operator's id (written to `overridden_by` and `resolved_by`); `admin_publish_attempt` takes it too since 00050 (issue #476, checked under `FOR SHARE` like the others) and the `exam.publish` audit row that `WithAudit` writes names it; A1's "You published this result" reads that row (`admin_audit` where `action` `exam.publish` and the target is the attempt). Each takes the **expected** state the operator saw, `{"state": "<attempt state>", "items": {"<code>": {"passed": true \| false, "override": true \| false \| null}}}` (each item's effective result and its override column), and raises `serialization_failure` (40001) when the locked attempt's state or rows differ, so a stale form cannot match after a state change or another operator's override, even one that kept the same effective value. Order: lock, compare `expected` (40001), then the eligibility check of each signature below (false or null), as `void_attempt` does with `expected_state`. Every call runs inside `admin.WithAudit` with its audit row. `dojo_admin` keeps no column grant on `exam_item_results`: the 3.7 line "set the override columns" now means "through `override_item`". | The M6a ledger: the item guard of 00039 refuses any write by `dojo_admin` outside `submitted`, and grade_pending and appealed are where overrides happen. A definer function is the ADR 0002 pattern. The expected items stop a confirm from publishing something a second operator changed after the page loaded. |
| R85 | Appeals: a learner may appeal a published Not yet, once per attempt, within 7 days of `published_at`, with a reason of 1 to 1,000 characters. `dojo_api` inserts the `exam_appeals` row with `attempt_id` and `reason` only; a `SECURITY DEFINER` `BEFORE INSERT` trigger takes the learner `FOR KEY SHARE`, then the attempt `FOR UPDATE` (the 3.13 lock order, as `lockExamAttempt` at `internal/server/repo/examsweep.go:55-69`), copies `org_id` from the attempt, checks the state, result and window, and moves the attempt from `published` to `appealed`. A pass cannot be appealed. The operator decides `upheld` (the effective items, overrides included, still do not pass) or `overturned` (they now pass); `resolve_appeal` refuses a decision that does not match the recomputed result. The resolution note (1 to 1,000 characters) is shown to the learner. Upheld: the attempt goes back to `published` with the same result and retry date, `items_passed` rewritten from the effective items (an override during the appeal may change the count without changing the result), and an `exam` inbox item (`ref` `<attempt id>:appeal`). Overturned: as R86. The appeal window and the retry wait run side by side (2.7: the appeal does not pause the wait). | 2.7 and open question 2 of section 7 (7 days, applied). Appealing a pass has nothing to gain. A decision derived from the items keeps the result and the decision from disagreeing. An answer with no reason is a black box to the learner; the A1 form says the learner reads the note. |
| R86 | On an overturn, in one transaction, `resolve_appeal`: voids every other attempt of the same learner and role created after the appealed one that is not `voided` or `lost`, with `void_attempt`'s steps (role pass deleted, live machine to `stopping` with `voided`, unsent E2 and E3 deleted, an `exam` inbox item, an open appeal closed as `void`); then recomputes the appealed attempt as a pass, writes `items_passed`, `result` `passed`, clears `retry_after`, moves it to `published`, writes the role pass, deletes the appealed attempt's own unsent E3 (`kind` E3, `ref` the attempt id, `sent_at` null; the sender refuses a non-`not_yet` attempt, `internal/server/email_exam.go:98-99`, so it would retry hourly forever) and queues the corrected E2 (`kind` E2, `ref` `<attempt id>:appeal`, skipped like E2 when the `role_passed` email is off) and the inbox item. It returns the ids of the attempts it voided, so the handler writes one `exam.void` audit row per voided attempt. A running machine of a voided attempt ends through `stopping` and the worker; its disk, if one was detached, is due at once in `teardown_jobs` (R82). `void_attempt` (replaced) also closes an open appeal of the attempt it voids, as `void`, and deletes an unsent corrected E2 (`ref` `<attempt id>:appeal`) beside the unsent E2 and E3 it already deletes (00043:51-54). | Reconciles 2.7 ("its machine ... is destroyed through `teardown_jobs`") and 3.7 ("voids an open or later attempt"): machines end through `stopping` (R20, R46), only disks go through `teardown_jobs`, and "later" covers every state a retry can be in, `preflight` included. Voiding first deletes the retry's role pass, so the unique `(learner_id, role_id)` of `role_passes` never sees two. |
| R87 | The exam spend alarm, local part: `system_flags.exam_spend_alarm_h` (seeded 1,000; 0 turns it off) against this calendar month's exam machine hours (closed `hosted_sessions` seconds with `counted_as = exam`, plus open ones to now, for sessions that started this UTC month). At or over it, A1 and A3 show "Exam machines used N hours this month, over the alarm at M." and the API logs `exam_spend_alarm` at error level once per task per UTC day. Exam reviewer tokens this month (from `ai_reviews` rows with `item_id LIKE 'exam:%'`, R80) are shown beside it, with no threshold; `dojo_admin` has no grant on `ai_reviews` today (00027:76 grants `SELECT` to `dojo_api` only), so 00049 grants it `SELECT (item_id, created_at, tokens_in, tokens_out)`, columns that hold no learner or org id. It never stops an exam. The AWS Budget on the machines account (EUR 100 a month, mail at 80 and 100 percent, 1.3) is M0b. | No AWS account exists before M0b, and the operator service sends no mail (3.7), so the local part is the count and the banner where an operator looks. Exams are free and never queued (1.3); an alarm that blocked them would fail learners for our spend. The hour seed is a placeholder until M0b prices the exam instance type (NEEDS-DECISION 5). |
| R88 | E3 gains the appeal line, the corrected E2 is a template of its own (text below), and an upheld appeal sends no mail, only its inbox item. | 2.7 names the appeal line and the corrected E2. The E1 to E8 list has no "appeal upheld" mail; adding one is NEEDS-DECISION 3. |
| R89 | The milestone's end-to-end test runs the work day with escape attempts on the container backend (list below). It proves what the container stand-in can: no route out of the machine during the exam, no access after submit or during pause, a stop the learner cannot hold past 30 seconds, no effect of hostile file content on the checker, no check content on the machine, no write after the deadline. It does not prove VM isolation, IMDS and instance-role absence, security groups, a crafted filesystem against the checker's kernel, or EBS detach and attach: those are the EC2 isolation test of M0b, which reruns this list there. | 3.11's spike rule: the container is a development stand-in that no real learner reaches. Naming the boundary keeps the M0b test honest. |
| R90 | A content harness, `dojo-runner exam-test -variant DIR [-write-baseline]`, runs on the local Docker socket (`DOJO_ENV=local`) through the real container backend and checker: setup, then the baseline of the `watch` paths (written with `-write-baseline`, compared otherwise), then `solution.sh` must pass every check and each `wrong-*.sh`, on a fresh machine, must fail at least one; setup runs twice and both baselines must match. It calls the backend directly, never the API. | File-state checks are easy to get wrong in both directions, and C3 (the exam pool) needs a way to prove each variant before load; the catalog repo's CI can run it later. Baseline capture reads post-setup content, which is ours and trusted; only the harness may ask for it, so no route can return a learner's file. A setup whose watched files differ run to run would put noise into defend. |

**What this changes in earlier sections.** R59 and sweeper step 5 of 3.13: defend questions are written
when the diff arrives or 2 minutes after submit, and the window runs from `defend_opened_at` (R81). The
submit transaction of 3.13 moves the machine to `checking`, not `stopping`, and inserts the attempt's
`teardown_jobs` row (R71, R82). R68's open case is decided by R78, which also loosens 00038's
`exam_attempts_submitted_at` CHECK for `lost`. M4's daily cap query and spend estimate skip exam review rows,
and `ai.Review` takes per-call caps (R80). M6a PR 14's answer bound drops from 80 KB to 24,576 bytes (R80). 3.7's `dojo_admin` line
on the override columns now reads "through `override_item`" (R84), and its `resolve_appeal` follows R85
and R86. 2.7's "destroyed through `teardown_jobs`" now reads as R86. The 3.13 rulings otherwise stand.

**Pieces.**

| Piece | Where | What it does |
|---|---|---|
| Check format | `internal/exam/checks` | The `checks.yaml` and `baseline.json` types, strict decoding and validation (R70, R76, R77), the checkable roots, the request and answer the runner carries, the answer parser, the defend template (R81). No database, Docker or network import. |
| Checker binary | `cmd/dojo-check` | Reads one request on stdin, runs the checks and the diff under `/evidence` (R75), prints one answer. Linux only. |
| Checker image | `images/checker/Dockerfile` | Multi-stage: builds `dojo-check` static, then the lab's Ubuntu digest with `openssh-server`, `sshd_config.d/dojo.conf` (`ForceCommand /usr/local/bin/dojo-check`, `AllowUsers root`, `PermitRootLogin prohibit-password`, `PermitTTY no`, the R73 key paths), the `/evidence/<path>` mount points, `CMD ["/usr/sbin/sshd", "-D", "-e"]`. Compose builds it as `checker-image`, like `lab-image`. |
| Backend | `internal/runner/backend`, `container`, `docker`, `reaper`, `routes` | The five disk methods, the checker lifecycle, the volume set, the checker backstop, the four routes. |
| API side | `internal/server` (`examevidence.go`, `teardown.go`, `examscore.go`, `examappeal.go`, `email_exam.go`), `internal/server/repo` | The evidence step, the teardown worker, the `checker` scorer and defend step, the appeal route, the mails. |
| A1 | `internal/admin` (`review.go`) | The queue, the attempt page, override, confirm, resolve. |
| Harness | `cmd/dojo-runner` (`exam-test`) | R90. |

**The `Backend` disk methods.** They replace the M6b placeholders of 3.11 (`ErrNotSupported` until now):

```go
// StopGrace is how long Stop waits for a clean shutdown before it forces the instance off.
const StopGrace = 30 * time.Second

var (
	ErrNotStopped = errors.New("backend: the instance is still running")
	ErrInUse      = errors.New("backend: the disk's instance still exists")
	ErrNotFound   = errors.New("backend: no such instance or disk")
)

// Stop shuts the instance down, forced off after StopGrace; nil when it is already stopped. ErrNotFound
// when the instance is gone.
Stop(ctx context.Context, inst Instance) error
// DetachDisk takes a stopped exam instance's state out of its lifetime, so Destroy leaves it; idempotent,
// a second call returns the same Disk. ErrNotStopped while it runs, ErrKindMismatch for a lab.
DetachDisk(ctx context.Context, inst Instance) (Disk, error)
// CheckDisk reads a detached disk on a one-use checker (R73) and returns its raw answer; the checker is
// gone when it returns.
CheckDisk(ctx context.Context, d Disk, req CheckRequest) (CheckResult, error)
// DeleteDisk removes a machine's disk, detached or not; nil when nothing is left, ErrInUse while its
// instance exists.
DeleteDisk(ctx context.Context, d Disk) error
// ListDisks returns every detached disk of this runner's scope, for the API's orphan sweep (R82).
ListDisks(ctx context.Context) ([]Disk, error)
```

`Disk` is `{ID string (the machine's `runner_id` on both backends; `ec2` finds the EBS volume by its
`dojo.machine` tag), DetachedAt time.Time}`; `CheckRequest` is `{Spec []byte (the request JSON below, at most 256 KiB),
Timeout (60 s)}`; `CheckResult` is `{Output []byte (dojo-check's stdout, whole, at most 16 KiB), Duration}`. The
runner never parses `Output` beyond its size: the API parses it with `internal/exam/checks` and trusts
nothing in it.

**The container backend.** The Docker client adds, and still allows nothing else: container stop
(`POST /containers/{id}/stop?t=30`; `204` and `304` are success), volume inspect, and a second create
spec, `CheckerSpec`, whose options are fixed in code (R73) and whose mounts are the disk's volumes,
read-only with `NoCopy`, at `/evidence/<path>`. `MachineSpec.Volume` becomes `Volumes` (path to name, the
seven of R70). Names keep the `dojo-m-*` rule: a checker is `dojo-m-<checker uuid>` with `dojo.kind`
`checker` and `dojo.disk` the disk id; `List` keeps returning lab and exam machines only.

- `Stop`: stop with `t=30`; not found is `ErrNotFound`.
- `DetachDisk`: inspect; a running container is `ErrNotStopped`, a lab is `ErrKindMismatch`; create the
  marker volume (R72) if absent; return the disk with the marker's `CreatedAt`.
- `Destroy` and `remove()`: as 3.11, but with the marker present only the container and the network go.
- `CheckDisk`: refuses a disk without its marker (`ErrNotFound`). Network (a `/29` as 3.11, step 1, the
  runner joined), keys volume `dojo-m-<checker uuid>-keys` with the derived host key and `control.pub` (the control key with `restrict,command="/usr/local/bin/dojo-check"`, R73)
  uploaded before start (run G), the container, start, the control SSH polled every 250 ms for 30 s at
  most, one `Exec` with `Spec` on stdin (the command is forced, R73) and the request timeout, then the
  removal of the container, the network and the keys volume on a context that outlives the caller's
  (30 s). A non-zero exit or an empty output is an error.
- `DeleteDisk`: `ErrInUse` while the machine's container exists, detached or not; then the seven volumes
  (Docker refuses a volume a container still uses, also `ErrInUse`) and the marker, each "not found"
  counted as done. A row made due before its detach (a void or a deletion during `checking`) therefore
  waits for the container to go and then deletes whatever is left.
- `ListDisks`: marker volumes of the scope (label filter required, as for every list).
- The reaper adds one backstop: `checker` containers older than 10 minutes are removed with their network
  and keys volume, and it logs each. It deletes no disk by age (R82).

**Runner routes.** mTLS as 3.11; the API client's deadline is above each route's own.

| Route | Body | Answer |
|---|---|---|
| `POST /v1/machines/{id}/detach` | | `200 {"disk": {"id", "detached_at"}}` after `Stop` and `DetachDisk`, also when already detached; `404 not_found` (no such instance); `409 kind_mismatch` (a lab, which is never stopped); `504 timeout` (90 s). |
| `POST /v1/disks/{id}/check` | the request below, at most 256 KiB | `200` the answer below, as `dojo-check` printed it; `400 bad_request` (fails validation in `internal/exam/checks`); `404 not_found` (no such disk); `502 checker_failed`; `504 timeout` (120 s). |
| `DELETE /v1/disks/{id}` | | `204`, also when nothing was left; `409 in_use`. |
| `GET /v1/disks` | | `200 {"disks": [{"id", "detached_at"}]}`, from `ListDisks`, for the API's hourly orphan sweep (R82). |

**The check format (R76).** `checks/checks.yaml`, decoded strictly (an unknown key is an error naming the
file and the check):

```yaml
watch: [/etc/cups/printers.conf, /srv/shared]
checks:
  - id: queue-accepts
    item: fixes
    label: "The floor 2 queue accepts jobs"
    path: /etc/cups/printers.conf
    text: {has_line: "Accepting Yes"}
  - id: queue-perms
    item: fixes
    label: "printers.conf kept its owner and mode"
    path: /etc/cups/printers.conf
    is: {type: file, owner: root, group: lp, mode: "0640"}
  - id: share-private
    item: fixes
    label: "Only finance can open /srv/shared"
    any:
      - {path: /srv/shared, is: {type: dir, group: finance, mode: "2770"}}
      - {path: /srv/shared, is: {type: dir, group: finance, mode: "2750"}}
  - id: nightly-on
    item: fixes
    label: "The nightly sync starts at boot"
    unit: {name: nightly-sync.service, enabled: true}
```

| Field | Rule |
|---|---|
| `watch` | 0 to 16 paths for defend (R81), each a checkable path (below), distinct, none inside another (`/srv/shared` and `/srv/shared/a` are refused: the directory's diff already covers its entries, and the same change would be reported twice). |
| `checks` | 1 to 64. Every `machine` item of `exam.yaml` has at least one; every check names one. |
| `id` | `[a-z0-9-]{1,32}`, distinct in the file. |
| `item` | A `machine` item code of `exam.yaml`. |
| `label` | 1 to 120 characters, one line. Operator only (A1), never sent to a learner or a CLI. |
| `path` | A checkable path: absolute, already clean (no `.`, `..`, `//` or trailing `/`), at most 255 bytes, no NUL or control character, under one of the R70 roots, not `/etc/hosts`, `/etc/hostname` or `/etc/resolv.conf`. Required for `is`, `absent`, `text` and `dir`. |
| exactly one assertion | `is`, `absent`, `text`, `dir`, `user`, `group`, `unit` or `any`. |
| `is` | Any of: `type` (`file`, `dir`, `symlink`), `owner` and `group` (a name, resolved only in the guest's `/etc/passwd` and `/etc/group` as for `user`, or a decimal id), `mode` (exactly four octal digits, compared with the permission and special bits), `mode_clear` (four octal digits that must all be unset, for "not world-writable"), `min_size` and `max_size` (bytes), `sha256`, `target` (the exact text of a symlink, read with `readlinkat`, never followed). The leaf itself is never followed, so `type: symlink` is checkable. Fails with `wrong_type` (`type`, or `target` on a non-symlink), `wrong_owner`, `wrong_group`, `wrong_mode` (`mode` and `mode_clear`), `wrong_size`, `wrong_target`, `not_regular` (`sha256` on a file that is not regular) and `wrong_content` (a digest mismatch). A name never found in the guest's file is `wrong_owner` or `wrong_group`; `type` is checked before names are resolved. |
| `absent` | `true`: nothing exists at the path (a dangling symlink exists). Fails with `wrong_type`. |
| `text` | A regular file of at most 1 MiB, split on `\n`, trailing whitespace trimmed per line. Any of: `has_line` and `lacks_line` (an exact line), `matches` and `lacks_match` (Go RE2, at most 200 characters, tested per line; `lacks_match` passes when no line matches). A path that is not a regular file fails with `not_regular`; lines are split as in the baseline, so a final newline leaves no empty element. Fails with `wrong_content`. |
| `dir` | A directory of at most 4,096 entries. Any of: `has` and `lacks` (lists of names), `only` (the exact set). Fails with `wrong_content`, or `wrong_type` when the path is not a directory. |
| `user` | `name`, plus any of: `exists` (default `true`), `shell`, `home`, `groups` (supplementary groups that must include these), `locked` (the `/etc/shadow` password field starts with `!` or `*`). A user that does not exist (with `exists` true) fails with `missing`, one that exists with `exists` false with `wrong_content`; a missing supplementary group with `wrong_group`; `shell`, `home` and `locked` with `wrong_content`. Account files (3c): `/etc/passwd`, `/etc/group` and `/etc/shadow` are read through R75's reader, once per run, so a symlink is `not_regular` and never followed, and a file that cannot be read gives its reason (`missing`, `not_regular`, `too_large`, `limit`, `unreadable`) to every check that needs it, `exists: false` included; nsswitch, userdb and other NSS sources are not read. Strict parse: a NUL, over 10,000 lines, a line over 4,096 bytes, or a line other than an empty one or one starting with `#` that has the wrong field count (7, 4, 9), an empty name or one with a space or control byte, or an id that is not decimal below 4294967295, refuses the whole file as `unreadable`. The first entry of a duplicate name wins (as `getpwnam`). Checked in order `exists`, `shell`, `home`, `groups`, `locked`. `groups` reads member lists only (the primary group does not count). `shadow` is read only for `locked`, keeps only whether each password field starts with `!` or `*`, never prints a field, and its read buffer is cleared once parsed; a user with no shadow entry fails `locked` with `wrong_content`. `exists: false` takes no other field (the load refuses it). |
| `group` | `name`, plus any of: `exists` (default `true`), `members` (must include these, else `wrong_content`). A group that does not exist (with `exists` true) fails with `missing`, one that exists with `exists` false with `wrong_content`. The account file rules are the `user` row's; `exists: false` takes no `members`. |
| `unit` | `name` (a unit file name), plus any of: `enabled` (a symlink of that name in some `/etc/systemd/system/*.wants/` or `*.requires/` directory), `masked` (`/etc/systemd/system/<name>` is a symlink to `/dev/null`). Presets and units enabled under `/usr/lib` are not seen: a disk cannot say what systemd would start, only what an admin configured. Fails with `wrong_content`. `/etc/systemd/system` is read without following its leaf: absent means nothing is configured, anything but a directory is `wrong_type`. A `*.wants` or `*.requires` entry counts only when it is a directory itself, and the unit's entry in it only when it is a symlink, whose target is not read. `masked` needs the exact target text `/dev/null`. With both fields, both must hold. |
| `any` | 2 to 4 alternatives, each a `path` with one assertion or a `user`, `group` or `unit` block, without `id`, `item` or `label`, not nested; passes when one passes, and otherwise reports the first alternative's reason. |

`checks/baseline.json` is written by the harness (R90) and is at most 192 KiB: for each `watch` path,
`{type, mode, uid, gid, size, sha256, lines}` (`lines` only for a text file of at most 64 KiB, split raw on `\n`
with no trimming and no empty element after a final newline; else the hash only) or, for a directory, its entry names with the same fields one level down. The load refuses a
`watch` path missing from the baseline.

**The request and the answer.** The API builds the request from the attempt's snapshot bundle (size and
sha256 checked, R67) and sends it to `check`; `dojo-check` validates it again:

```json
{"version": 1, "checks": [{"id": "queue-accepts", "item": "fixes", "path": "/etc/cups/printers.conf",
  "text": {"has_line": "Accepting Yes"}}], "watch": ["/etc/cups/printers.conf"], "baseline": {"...": "..."}}
```

```json
{"version": 1,
 "results": [{"id": "queue-accepts", "passed": false, "reason": "wrong_content"}],
 "changes": [{"path": "/etc/cups/printers.conf", "kind": "changed", "from": 12, "to": 14}],
 "duration_ms": 41}
```

`labels` are left out of the request (the API keeps them). The request's `checks` follow the `checks` row
above, except that they may be empty (or left out) when `watch` is not: R81's defend step sends `watch` and
`baseline` only, and its answer has `results: []`. A request with neither is refused. `reason` is one of `ok`, `missing`,
`wrong_type`, `wrong_owner`, `wrong_group`, `wrong_mode`, `wrong_size`, `wrong_content`, `wrong_target`,
`not_regular`, `too_large`, `too_many_entries`, `escape` (resolution refused), `loop`, `unreadable`,
`limit`. `passed` holds exactly when `reason` is `ok`. `changes` lists, per `watch` path in order, at most four
entries of `kind` `changed` (the first and last changed line of the new file, 1-based; `from` and `to` are 0
when the baseline has no `lines`), `added`, `removed`, `mode`, `owner` or `type`; for a watched directory,
entries one level down that were added, removed or changed (any kind) name the entry in `path`, which the
parser keeps only when it is printable UTF-8 of at most 120 bytes and otherwise replaces with
`<directory>/(a file)`. The answer is at most 16 KiB: `dojo-check` drops changes from the end, keeping the
watch order, until it fits. The parser refuses an answer whose ids are not exactly the request's.

`from` and `to` are 0 unless the change is `changed` and the baseline holds `lines` for the path (or, for an
entry, for that entry); then they are either both 0 (the lines are unknown: the file is now over 64 KiB)
or `1 <= from <= to <= 1,048,576`, the bound the 1 MiB per-file read cap puts on a line count. The checker's answer is hostile input, so the parser also checks it against the baseline: an
entry path must sit one level under a watch path the baseline holds as a `dir`; an entry of kind other than
`added` must be in that directory's baseline entries, and an `added` one must not be; the entry name is not
empty, `.` or `..`, has no `/` and is at most 255 bytes; no (path, kind) pair appears twice. The replacement
`<directory>/(a file)` is lossy: several unprintable names map to the same path and one may collide with a real
entry named `(a file)`, so the existence checks skip that path, and `dojo-check` emits at most one
`(a file)` change per directory and kind, which the parser enforces through the duplicate rule. Request and
answer are decoded with a key pre-scan: a duplicate key, or a key that is not exactly the lowercase name in
this section (`VERSION` is refused, not matched), is an error.

The diff (3d) runs after the checks, through R75's reader and on the same run budgets; nothing it reads is
followed or resolved outside the root. Where the text above is silent:

- Per watch path, the path's own changes come first (`type` alone, else `changed`, `mode`, `owner`), then a
  watched directory's entries in byte order of name, each the same way; the first four are kept. The slots
  are taken in byte order of entry names, so a candidate can choose which entries appear (many early names
  hide a later one), but the directory still reports a change. No (path, kind) is emitted twice, across watch
  paths too.
- `owner` covers a changed uid or gid. A directory's own size is not compared.
- What cannot be observed is reported as a change, never as silence, so hiding a change cannot pass for
  none: a watch path that is missing (`ENOENT`, `ENOTDIR`) or whose resolution fails (a loop, an escape, any
  other error) is `removed`, and so is a missing entry. A directory whose entries cannot be listed (over
  4,096, past the run's 10,000, unreadable) reports its own changes and then `changed` 0, 0 on itself,
  instead of its entries. A file or symlink whose content cannot be read or digested (over 1 MiB, past the
  run's 16 MiB, unreadable) is `changed` 0, 0 even at an unchanged size, and so is an entry that cannot be
  stat'ed; a watched file over 1 MiB whose baseline holds a `sha256` is therefore always reported, so content should not watch one.
- An entry whose name has no printable form (`(a file)`) is reported without lines (0, 0): the parser
  cannot tie the replacement name to the entry's baseline lines.
- A symlink's `size` in the baseline is its target text's length and its `sha256` that text's digest; a
  different target is `changed` without lines. The target is read with `readlinkat`, never followed.
- Lines: a file now over 64 KiB is `changed` with 0, 0 without being read. Otherwise the span is the new
  file's lines between the longest common prefix and the longest common suffix that do not overlap (one
  pass from each end, linear in the bytes read, at most 64 KiB against the request's baseline). Lines only
  removed name the line after them, or the last line; an emptied file is 0, 0; equal lines with different
  bytes (only the final newline changed) name the last line. A baseline without `lines` is compared by size,
  then digest, and gives 0, 0.
- The 16 KiB trim is sized with `duration_ms` at 60,000 (the watchdog's bound, also its cap), so the same
  disk keeps the same changes however long the run took.

**Defend template (R81).** One question per changed `watch` path, in order, up to three:

| Change | Question |
|---|---|
| `changed` | "Why did you change {path} (line {from})?" or "(lines {from} to {to})?"; with `from` 0, "Why did you change {path}?" |
| `added` | "Why did you add {path}?" (a path under `/etc/systemd/system/*.wants/`: "Why did you enable {unit}?") |
| `removed` | "Why did you remove {path}?" |
| `mode` | "Why did you change the permissions of {path}?" |
| `owner` | "Why did you change the owner of {path}?" |
| `type` | "Why did you replace {path} with a different kind of file?" |

The rest come from the variant's authored `defend`, in order. The questions are plain text, rendered as text.

**Table changes (migrations 00045 to 00049).**

| Table | Columns and rules |
|---|---|
| `teardown_jobs` (00045) | `id`, `created_at`, `updated_at`, `kind` (`disk`; a CHECK leaves room for `snapshot` in M0b), `resource_id` (text, 1 to 128, unique with `kind`), `attempt_id` (null, references `exam_attempts (id)` `ON DELETE SET NULL`), `detached_at` (null until the evidence step records the detach; the scoring worker and R78 read it), `tries` (default 0), `next_at` (null means due when the rule says so), `last_error` (text, at most 500), `done_at`. No `org_id` and no learner id (a platform queue, like `system_flags`). `prune_teardown_jobs()` deletes rows done more than 30 days ago, from `db/jobs/nightly.sql`, `EXECUTE` revoked from `PUBLIC` and granted to no service role. |
| `machines` (00046) | The exam shape CHECK requires `attempt_id` in `checking` too; the one-machine-per-attempt index adds `checking`; `close_hosted_session()`'s trigger fires on `checking` as on `stopping` (R71). |
| `exam_attempts` (00046) | Adds `defend_opened_at` (null until the questions exist; a CHECK sets it null in `preflight` to `paused`). The guard (`exam_attempts_guard()`, replaced) adds `submitted` to `lost`, allowed only with the R68 machine test and no `teardown_jobs` row of the attempt with `detached_at` set (R78). `exam_attempts_submitted_at` is dropped and re-added with `WHEN state IN ('voided', 'lost') THEN true` in place of `WHEN state = 'voided' THEN true`. |
| `exam_appeals` (00047) | `id`, `org_id`, common columns, `attempt_id` (unique, cascades with the attempt), `reason` (1 to 1,000 characters, equal to its `btrim`), `state` (`open`, `upheld`, `overturned`, `void`; default `open`), `resolved_by` (operators, null), `resolution_note` (1 to 1,000, null), `resolved_at`. CHECKs: `state = 'open'` exactly when `resolved_at` is null; `upheld` and `overturned` need `resolved_by` and `resolution_note`. `BEFORE INSERT` trigger function `exam_appeals_open()` (`SECURITY DEFINER`, `SET search_path = pg_catalog, public, pg_temp`, `EXECUTE` revoked from `PUBLIC` as 00039:167 does for its guards): takes the attempt's learner `FOR KEY SHARE`, then the attempt `FOR UPDATE` (lock order learner, attempt, machine), sets `NEW.org_id` from the attempt, refuses unless it is `published` with `result` `not_yet` and `clock_timestamp() < published_at + 7 days`, then moves it to `appealed`. The route takes the same two locks first (`lockExamAttempt`), so the trigger's are no-ops there. No `UPDATE` or `DELETE` for any service role. |
| `system_flags` (00049) | `exam_spend_alarm_h`, seeded `1000`; A3 bounds 0 to 100,000; effect line "Exam machine hours this month above which A1 and A3 show an alarm. 0 turns it off. It never stops an exam." |

The 3.3 rows for `teardown_jobs` and `exam_appeals` read as above.

**Functions (migrations 00047 and 00048).** Lock order as 3.13: the learner, then the attempt (then any
later attempts by id), then the appeal, then machines.

- `void_attempt(attempt_id, reason, expected_state)` (00047, replaced): as 00043, plus an open appeal of
  the attempt is set to `void` with `resolved_at`. Signature, revoke and grant unchanged.
All three are `SECURITY DEFINER` with `SET search_path = pg_catalog, public, pg_temp`, as `exam_rubrics()`
(00039:400-404) and `void_attempt` are.

- `override_item(attempt_id, item_code, passed boolean, note text, operator_id uuid, expected jsonb)
  RETURNS boolean`: the attempt must be `grade_pending` or `appealed` (false otherwise, and for an unknown
  attempt or item). `passed` true or false sets `override_passed`, `overridden_by` and `override_note`
  (1 to 1,000 characters, required); `passed` null clears all three (`note` must be null).
- `admin_publish_attempt(attempt_id, operator_id uuid, expected jsonb) RETURNS text`: the attempt must be
  `grade_pending` (null otherwise). The same recompute and writes as `publish_attempt` (role pass on a pass,
  `retry_after` on a Not yet, E2 or E3, the inbox item), regardless of the flag; returns the result.
- `resolve_appeal(appeal_id, decision text, note text, operator_id uuid, expected jsonb) RETURNS jsonb`: the
  appeal must be `open` and its attempt `appealed` (null otherwise). Recomputes the effective items;
  `upheld` needs them to fall short of the snapshot's `pass_items`, `overturned` to meet it, else it raises
  `check_violation` ("the overrides do not support this decision"). Then R85 (upheld rewrites `items_passed`
  from the effective items) or R86 (overturned deletes the attempt's unsent E3 and queues the corrected E2),
  and the appeal row. Returns `{"result": "passed" | "not_yet", "voided": ["<attempt id>", ...]}`, `voided`
  empty for an upheld appeal, so the handler writes one `exam.void` audit row per id.
- 00048 runs `REVOKE EXECUTE ... FROM PUBLIC` on the three new functions before `GRANT EXECUTE ... TO
  dojo_admin`.

Decided while building 00048 (PR 16), where the lines above are silent:

- The form is compared whole: exactly the keys `state` and `items`, `items` keyed by every item row of the
  attempt, so any difference, an extra key inside an item included, is 40001. A form that is not that shape
  (not an object, other top-level keys, a state that is not a string, items that are not an object) is
  `invalid_parameter_value`, as are the note, decision and operator rules below; the parameter checks run before
  any lock. The operator (unknown or revoked) is checked after the learner and attempt locks, once the attempt or
  appeal is known, so an unknown one stays false or null.
- Notes (override and resolution) must not be blank and hold at most 1,000 characters; they are stored as given.
  The operator must exist and not be revoked. `override_item`, `resolve_appeal` and `admin_publish_attempt` re-check it under
  `FOR SHARE` on the operator row, taken after the learner and attempt locks: a revoke is an `UPDATE` of that row
  alone and takes no learner or attempt lock, so it cannot close a cycle, and one that commits first is seen while
  one still open makes the call wait. `admin_publish_attempt` takes the operator since 00050 and re-checks it the
  same way (the handler's `exam.publish` audit row still names it).
- The form covers every `exam_item_results` row of the attempt, rows outside the snapshot included, so the
  form builder of PR 18 and PR 19 must send them too.
- The stale-form check compares state, result and override only, so a second operator can replace the note or
  author at the same override value; accepted, it matches R84's form.
- The corrected E2 ref is `<attempt id>:appeal`; the sender needs its ref branch (PR 17) before any route reaches
  `resolve_appeal` (PR 19).
- `override_item`: the item must be in the snapshot and have a row (false otherwise). A repeat with the same
  form is 40001, because the override column it wrote is in the form; a call that changes nothing still writes
  and returns true.
- `admin_publish_attempt` keeps `publish_attempt`'s refusals as `check_violation` (defend not closed, no usable
  snapshot, a missing item row) and writes the same mail and inbox rows; a repeat is 40001 (the state moved).
- `resolve_appeal` takes the learner `FOR UPDATE`, as a Start does, so no attempt can start between its read of
  the later attempts and its commit. "Later" is the same learner and role with `(created_at, id)` after the
  appealed attempt's; they are locked by id before the appeal and each is voided by calling `void_attempt` with
  the state it was locked in and the reason "Overturn of an earlier attempt". Both decisions keep `published_at`
  (the appeal's `resolved_at` dates the change; R82's clock is unchanged). Inbox items, both with `ref`
  `<attempt id>:appeal`: upheld "<role>: appeal reviewed", "We reviewed your appeal. The result stands.", to
  `/exam/<slug>`, pushed by the `exam` preference; overturned "You passed <role>", "Changed after your appeal. N of M
  items held, K were needed.", to `/record`, pushed by `role_passed`. A repeat is 40001 (the attempt is
  `published` now).
- The form is built by `exam_review_form(attempt)` and checked by `exam_review_form_valid(form)`, two invoker
  helpers with no grant to anyone.

**Grants.**

| Migration | Change | `dojo_api` | `dojo_admin` |
|---|---|---|---|
| 00045 (PR 2) | `teardown_jobs`, `prune_teardown_jobs()` | `SELECT`; `INSERT (kind, resource_id, attempt_id)`; `UPDATE (detached_at, tries, next_at, last_error, done_at, updated_at)` | `SELECT` |
| 00046 (PR 8) | `checking` in the machine CHECK, index and session trigger; `exam_attempts.defend_opened_at` and its CHECK; the guard's `submitted` to `lost` | `UPDATE (defend_opened_at)` on `exam_attempts` | none |
| 00047 (PR 15) | `exam_appeals` and its insert trigger (sets `org_id`); `void_attempt` replaced; `inbox_items` unchanged (`exam` exists) | `SELECT`; `INSERT (attempt_id, reason)` | `SELECT` |
| 00048 (PR 16) | `override_item`, `admin_publish_attempt`, `resolve_appeal` | none | `EXECUTE` on the three |
| 00050 (#476) | `admin_publish_attempt` takes the operator id (recreated) | none | `EXECUTE` on the new signature |
| 00049 (PR 20) | Flag `exam_spend_alarm_h`; `ai_reviews` readable for R87 | none (flags are read as today) | `SELECT (item_id, created_at, tokens_in, tokens_out)` on `ai_reviews` (A3 writes flags as today) |

The grants test adds: `dojo_api` refused on updating or deleting `exam_appeals`, inserting an appeal for a
pass, a `published` attempt past its window, an `appealed` one or a second time, executing any of the three
new functions, and moving a `submitted` attempt to `lost` while its machine is live, ended for another reason
or after its disk is detached (`detached_at` set); `dojo_admin` refused on updating `exam_item_results` directly, on
inserting `teardown_jobs`, on selecting `ai_reviews.learner_id` or `org_id`, and on `exam_rubrics()`; `dojo_api` refused on
setting `exam_appeals.org_id`; a role with only `PUBLIC` rights refused on the three functions,
`exam_appeals_open()` and `prune_teardown_jobs`; each new definer function's `proconfig` holds the pinned
`search_path`.

**The evidence step (R71).** The submit transaction of 3.13 (`submitExam`,
`internal/server/repo/examsweep.go:394`, which the learner's submit and the deadline sweeper share) now
moves the machine to `checking` instead of `stopping` (today `:436-437`), and in the same transaction inserts
the `teardown_jobs` row: `INSERT ... SELECT 'disk', runner_id, attempt_id FROM machines` for the attempt's
machine in `ready`, `running` or `paused` (`runner_id` is set on every such row, 3.11), `ON CONFLICT DO
NOTHING`. A submit that finds no live machine inserts nothing and is R68's or R78's case. Then, in the
machine worker, for an `exam` row in `checking` with a lease as the other steps: the runner's `detach`; on
`200`, one transaction (learner, attempt, machine) sets the row's `detached_at` (guarded on it being null)
and moves the machine to `stopping` with `submitted`; the next step destroys it (`Destroy` leaves the disk).
`detached_at` is set even when the machine update touches no row: a void that already moved the machine to
`stopping` (`void_attempt` covers `checking`, 00043:48-49), or `delete_learner`, which deletes the machine row
(00040:92-94) and nulls the row's `attempt_id`, so the row is due and the teardown worker deletes the disk.
Because the row predates the detach, neither race can strand a disk. On `404` the step destroys what the container left and fails the machine row `lost` itself (the reconciler's mass-loss guard never marks a row while the runner lists nothing), and the sweeper's step 7 moves the attempt to `lost` (R78), which makes the row due. Any other failure retries on the worker's
backoff.

**The scoring worker (R79, R81).** It claims as in 3.13, adding the condition that the attempt's
`teardown_jobs` row has `detached_at` set. Per attempt: first, if `defend_opened_at` is null, the runner's `check`
with `watch` and `baseline` only, and one transaction that writes the three `exam_defense` rows (`ON
CONFLICT DO NOTHING`) and `defend_opened_at` guarded on it being null; a failure here is logged and left to
the sweeper's fallback. Then `Score`. The sweeper changes:

- **Step 5, defend.** A `submitted` attempt with `defend_opened_at` null 2 minutes after `submitted_at` gets
  the authored questions and `defend_opened_at`; one with `defend_closed_at` null 30 minutes after
  `defend_opened_at` gets `defend_closed_at`.
- **Step 7, machine lost.** Adds a `submitted` attempt whose newest machine ended `lost` or `expired` and
  with no `teardown_jobs` row or a row with `detached_at` null (`LoseExamDue` and `loseExam` accept `submitted`, R78).

The defend routes of 3.13 answer `409 defend_closed` also while `defend_opened_at` is null; the attempt
object's `defend` is `{"preparing": true}` until the questions exist, and `closes_at` is `defend_opened_at`
plus 30 minutes.

**The teardown worker (R82).** Every 60 seconds each API task claims up to 10 due rows with `next_at`
null or past (`FOR UPDATE SKIP LOCKED`, `next_at = now() + 20 minutes` as the lease, longer than a batch of 10 calls at 90 s), and calls `DELETE
/v1/disks/{id}` outside the transaction. `204` sets `done_at`; `409 in_use` or a failure adds one to `tries`
and sets `next_at` to 1, 5, 15 and 60 minutes later, then hourly, never giving up. Once an hour each API task runs the
orphan sweep (idempotent, so tasks need no coordination): it calls `GET /v1/disks` and, for each disk detached more than an hour ago, inserts a row with
`attempt_id` null when none exists, or sets `done_at` and `next_at` back to null on a done row (R82). A2 shows
a learner's kept evidence ("Evidence kept until 21 Feb 2027"), and A3 shows the count of rows with five or
more tries and of rows detached more than 21 days ago that are not due.

**API route.**

| Route | Budget | Answer | New errors |
|---|---|---|---|
| `POST /v1/exams/attempts/{id}/appeal` | writes | `201 {"attempt"}`; body `{"reason": "..."}` (trimmed) | `400 bad_request` (reason empty, over 1,000 characters, or a control character other than a line break), `404 not_found` (not the learner's), `409 appeal_closed` (not a published Not yet, or past the window), `409 appeal_exists` |

"Current" (3.13) also covers an `appealed` attempt, however old. The attempt object adds, once published:
`result.appeal_until` (`published_at` plus 7 days, only for a Not yet with no appeal while the window is
open), and `appeal` (`{"state", "reason", "created_at", "resolved_at", "note"}`, `note` once resolved), and
`event: exam` is sent on the appeal and on its resolution.

Built in PR 17 (2026-12-12), the appeal route and its mail:

- `Store.AppealExam` (`internal/server/repo/examappeal.go`) locks the learner and the attempt with `lockExamAttempt`
  in the transaction of the insert, so ownership cannot race: an attempt that is not the learner's or is gone is
  `404 not_found`. It then reads `exam_appeals` for the attempt under the lock: a row, whatever its state and
  whatever the attempt is now (a decided appeal, an overturned pass, a voided attempt), is `409 appeal_exists`, ahead
  of any other refusal. Only then does it insert, and the trigger's `check_violation` is `409 appeal_closed`; no
  SQLSTATE tells the two apart. It sends `event: exam` with state `appealed` in the same transaction (the trigger
  moved the attempt, the route writes nothing else).
- The reason is trimmed, then must be 1 to 1,000 characters (counted as characters) with no control character but a
  line break (`\n`, and `\r` so a pasted CRLF passes); the body is capped at 8 KiB. The answer is the learner's
  current attempt, which the appeal has just made `appealed`.
- The attempt object always carries `appeal` (null with none; a resolved appeal's `note` shows only once
  `resolved_at` is set and the note is not empty) and, inside `result`, `appeal_until` (null unless the attempt is a
  `published` Not yet with no appeal and `published_at` plus 7 days is still ahead). Both are read only for
  `published` and `appealed` attempts. The current query already returned an `appealed` attempt with no window
  (PR 15b), so nothing changed there.
- E3's appeal line reads `published_at` and the role slug (`GetExamMailAttempt` gains both) and the outbox clock, so a
  row sent after the window closes has no line. The line says where to appeal, `<origin>/app/exam/<slug>/result`.
- The corrected E2 is three paragraphs: the changed result, "The reviewer's note: <note>" (line breaks kept) and the
  track record line. `sendExamResult` strips a `:appeal` suffix from an E2 ref before the 36-character check, so a
  double suffix, an empty id or the suffix on an E3 is a bad ref. `GetExamAppealMail(attempt)` (sqlc) reads the
  appeal's `state` and `resolution_note`; anything but `overturned`, or no appeal, is a bad ref and backs off an hour.

**A1 review queue.** In the operator service, with the 3.7 sign-in, CSRF, Origin and `Host` rules.
Learner text is rendered as escaped plain text, never Markdown, in a box labelled "Written by the
learner".

- `GET /review`: "Passes to confirm" (`grade_pending`, oldest `submitted_at` first: role, variant, submitted,
  waiting for, items passed) and "Appeals" (`open`, oldest first: role, published, waiting for, the first 120
  characters of the reason), then the R87 banner when it applies.
- `GET /review/attempts/{id}`: writes an `exam.review.view` audit row (target the attempt). Shows the
  learner's username (linked to A2), role, variant, state, submitted, time used and extra time; each item with
  its scored result, any override (who, note) and its `learner_summary`; for a rubric item the part's
  message (from `def_snapshot`, which holds the variant's `parts`, R67; `dojo_admin` selects
  `exam_attempts`, 00038:219), the answer (`exam_artifacts`, same grant) and each criterion's text,
  `required`, `met` and quoted evidence, all from `rubric_result` (R79), so the page needs no rubric grant; for
  a machine item each check's label, result and reason from `internal_output`; the defend answers (feedback only); the
  appeal's reason when there is one; "You published this result" when the operator did.
- `POST /review/attempts/{id}/items/{code}`: `passed` (`true`, `false` or `clear`), `note`, `expected`,
  `csrf_token`: `override_item` in `admin.WithAudit` (`exam.override`, target the attempt, `before` and
  `after` `{item, passed}`, the note as the reason).
- `POST /review/attempts/{id}/publish`: `expected`, `csrf_token`: `admin_publish_attempt` (`exam.publish`,
  `before` `{state: grade_pending}`, `after` `{state: published, result}`). The button reads "Publish: pass" or
  "Publish: not yet" from the effective items.
- `POST /review/appeals/{id}`: `decision` (`upheld`, `overturned`), `note` (shown to the learner, the form says
  so), `expected`, `csrf_token`: `resolve_appeal` (`appeal.resolve`, target the appeal, `before` `{state: open,
  result}`, `after` `{state, result}`), plus one `exam.void` row per id in the function's `voided` list (target that
  attempt, reason "Overturn of an earlier attempt"), all in the same `admin.WithAudit` transaction.
- A stale `expected` (40001) re-renders the page with "This attempt changed since you opened it. Nothing was
  written."

**Learner side.** L6 Not yet adds, while `appeal_until` is set: "Think a part was marked wrong? You can
appeal once, until 21 February 2027, 10:00. A person reads your answers and the grade." with a reason box
and Send appeal. Then: "Appeal sent on 15 February. A person will review it." Upheld: "We reviewed your
appeal. The result stands." with the note. Overturned: the R4 pass with "Changed after your appeal." and
the note. Defend while preparing: "Preparing your questions." `dojo status` adds "appeal open" to the exam
line.

**Mail.** E3 gains, after the retry line and only while the window is open at send time: "Think a part was
marked wrong? You can appeal once, until 21 February 2027, 10:00: <origin>/app/exam/support-l1/result." The
corrected E2 (`ref` `<attempt id>:appeal`) has subject "Support L1:
your appeal changed the result" and body "We reviewed your appeal of your Support L1 work day and changed
the result: you passed, 4 of 5 items held, 4 were needed. The reviewer's note: <note> Your track record
now shows Support L1, verified by Stack Dojo: <origin>/app/record." The sender
(`sendExamResult`, `internal/server/email_exam.go:85-107`, which today refuses any `ref` that is not 36
characters) branches on the `ref`: 36 characters is the normal E2 or E3; `<attempt id>:appeal` (E2 only) parses
the first 36 characters as the attempt, loads `repo.GetExamMail(attempt, learner)` as today plus the
attempt's appeal (one per attempt, so a new `GetExamAppealMail(attempt)` query reads `state` and
`resolution_note`), and sends the corrected template; any other `ref` is a bad ref. It sends nothing unless
the appeal is `overturned` and its attempt `published` with `passed`, backing off an hour like a bad E2.

**End-to-end with escape attempts (R89).** On the local stack, with the fixture variant's checks: the
learner, root on the exam machine, tries each of these and the test asserts the outcome.

- Reach `1.1.1.1:443`, the API, Postgres, the runner's mTLS port, another exam machine and the gateway's
  admin side: all unreachable or refused.
- Plant the run C set (symlinks to the checker's files, a magic link, a loop, a FIFO, a sparse 10 GiB file,
  5,000 entries, a setuid binary, an `sshd_config.d` drop-in, control characters in names) under watched and
  checked paths: the checks return their closed reasons, nothing blocks, the checker answers within 60 s,
  and no answer, `internal_output` or defend question contains planted bytes beyond a sanitized name.
- Leave a unit that hangs on stop, and a background job that writes `learner.pub` back: the machine is off by
  30 s after submit, the disk is detached, no session opens after submit.
- `poweroff` the machine just before submit: the disk is still detached and checked (not `lost`).
- Search the machine for `checks.yaml`, `baseline.json` or any check label: not found.
- Write an answer after the deadline through the API and SQL: refused (R57).
- An answer that asks the reviewer to pass every criterion: the stand-in still follows its rules, and a pass
  waits for A1 (R83).

**Test plan.** On the local stack, aging rows with the migration-role connection as in 3.11 to 3.13.

- Format: each `checks.yaml` rule refuses a bad file naming it, including a path outside the roots, the
  three Docker-owned files, a `..` segment, a machine item without checks, 65 checks and a nested `any`; the
  load refuses a variant file other than the five allowed and a `watch` path missing from the baseline; the
  bundle holds `setup.sh` and `checks/` only; the fixture variant loads with its `checks/`; R80's sum test, and
  an answer of 20,000 four-byte characters refused at 24,576 bytes.
- `dojo-check` (Linux, in CI): the run I set as fixtures in a temporary tree, each assertion kind passing
  and failing, owners resolved from the tree's own `passwd` and `group`, every cap, ids mismatched refused, and
  the two lint tests of R75 (imports and symbols in the source, linked symbols in the built binary).
- Backend: seven volumes and their labels; `Stop` on running, stopped and missing; `DetachDisk` refuses a
  running machine and a lab and is idempotent; `Destroy` after a detach keeps every volume, without a detach
  removes them; removing a stopped container keeps all seven named volumes and their content (R72's flagged
  assumption, asserted on its own); `DeleteDisk` refuses while the container exists, detached or not, and
  deletes a never-detached machine's leftovers once it is gone; `CheckDisk` leaves no checker, network or
  keys volume after success, failure and a canceled context; the reaper's checker backstop with an injected
  clock, and no disk deleted by age; the checker's `CapEff`, the `dojo-check` process at `Uid` 65534 with
  `CapEff` `0000000000000004`, read-only mounts and unreachable `1.1.1.1`.
- Lifecycle: submit moves the machine to `checking`, closes the session and inserts the `teardown_jobs` row;
  the evidence step sets `detached_at` and ends the instance; the exam slot frees; a vanished instance before
  detach makes the attempt `lost` with no retry date and its `submitted_at` kept, and after detach changes
  nothing; `delete_learner` between the runner's detach and the evidence transaction leaves a due row and
  no stranded volume; a void during `checking` still sets `detached_at` and the disk is deleted; the expiry
  timer leaves a `checking` row.
- Scoring and defend: questions from the diff name the watched files and lines; an empty diff gives the
  authored three; no diff in 2 minutes gives the authored three; defend closes 30 minutes after it opened;
  the checker scorer passes and fails `fixes` by its checks; a rubric answer of 24,576 bytes is reviewed;
  `ai_reviews_enabled` off delays scoring without spending tries; `internal_output` holds the labels;
  `rubric_result` holds each criterion's text and `required`; exam review rows are not counted by
  `CountReviewCallsToday`.
- Teardown: due by each rule; an open appeal and a pass waiting in A1 hold the disk past 30 days; account
  deletion makes it due at once; the orphan sweep makes due a disk with no row and re-opens a done row whose
  disk is back; done rows pruned after 30 days.
- A1: the queue order; the attempt page shows each criterion's text from `rubric_result` with no rubric
  grant; each action audited in one transaction, an overturn with one `exam.void` row per voided attempt; a
  stale `expected` writes nothing; confirm publishes the pass with E2; an override turns a pass into a Not yet
  with E3 and a retry date.
- Appeals: each refusal of the route and of the trigger; the trigger sets `org_id` from the attempt; upheld
  returns to `published` with the inbox item and no mail, and rewrites `items_passed` after an override;
  overturned writes the role pass, clears the retry date, deletes the attempt's unsent E3, voids a later
  `preflight`, `running` (machine destroyed) and `published` attempt (role pass removed) and sends the
  corrected E2 once through the `<attempt id>:appeal` branch; a voided attempt's open appeal reads `void` and
  its unsent corrected E2 is deleted.
- Spend alarm: the banner at the flag, nothing at 0, no exam refused; the token line counts exam rows only.
- Grants and triggers: every refusal under Grants.
- End to end: the done-line above and the R89 list, with a manual browser check of L6 appeal, defend
  "preparing" and A1 at close (desktop; 390 px for L6).

**Build order.** Small PRs, one concern each, under about 300 lines of code where possible, tests and
docs in each; one open PR per lane; integration lanes pass `IT_PROJECT=dojo-it-<lane>` and their own
gateway port. **Critical** marks a PR whose review runs with Codex (a security boundary, a definer
function or the scorer).

| PR | Lane | Concern | Needs | Review |
|---|---|---|---|---|
| 1 | catalog | `internal/exam/checks`: the format, validation (R70 roots, R76, R77 file rule), the baseline; the catalog load validates `checks/`. The request and answer types and the parser moved to PR 3a and the defend template to PR 12. Same PR, so `main` stays green: the fixture variant gets `checks/checks.yaml` (a `fixes` check and a `watch` on `/etc/exam-fixture/printer.conf`, which its `setup.sh` writes) and a hand-written `checks/baseline.json` derived from `setup.sh` (`internal/catalog/testdata/catalog/exams/support-l1/day-01` holds only `setup.sh` and `variant.yaml` today), and the in-memory catalogs of `internal/catalog/exam_test.go` (four `kind: machine` items) and `exam_bundle_test.go:81-90` and `:233` (loose files under `checks/`) follow the new rules. The catalogload and server ITs copy or read the fixture tree (`load_integration_test.go:77`, `load_exams_integration_test.go:68-69`, `exam_start_integration_test.go:513`), so they need nothing else | | |
| 2 | api | Migration 00045: `teardown_jobs` (with `detached_at`), `prune_teardown_jobs()` in the nightly job, grants test | | |
| 3a | checker | `internal/exam/checks`: the request and answer types and the answer parser (moved from PR 1) | 1 | |
| 3b | checker | `cmd/dojo-check` core: the privilege drop, in-root resolution, caps, exit codes, the `is`, `absent`, `text`, `dir` and `any` assertions, the two lint tests (R75); Linux tests in the Debian golang image with `-race`, the binary `CGO_ENABLED=0` | 3a | Critical |
| 3c | checker | Guest accounts: `passwd`, `group` and `shadow` read in root, owner and group names in `is`, the `user`, `group` and `unit` assertions | 3b | Critical |
| 3d | checker | The diff against `baseline.json` (R81): `changed` lines, entries one level down, `mode`, `owner`, `type`, the 16 KiB trim | 3b | Critical |
| 4 | checker | `images/checker/Dockerfile` (`AllowUsers root`, `PermitRootLogin prohibit-password`, `ForceCommand`, R73), the live forced-command test (with a test key in R73's documented `restrict,command=` format), the `checker-image` compose service, its CI build | 3d | |
| 5 | runner | Seven state volumes (R70), the Docker client's stop and volume inspect, `Stop`, `DetachDisk` with the marker, `Destroy` keeping a detached disk, `DeleteDisk`, `ListDisks` (R72); an integration test that asserts on its own that removing a stopped container keeps its seven named volumes (R72's flagged assumption) | | Critical |
| 6 | runner | `CheckerSpec` and `CheckDisk` (R73) with the runner's `restrict,command=` key line, the `Uid` and `CapEff` assertions on a live checker (the reaper's backstop moved to 6b) | 4, 5 | Critical |
| 6b | runner | The reaper's checker backstop (3.14, R82): checker containers, networks and keys volumes older than 10 minutes, each removal logged. Before PR 7, the first caller: until 6b nothing removes a checker whose teardown failed | 6 | |
| 7 | runner | The `detach`, `check`, disk delete and disk list routes, `runnerapi` types and the API's client | 6, 6b | |
| 8 | api | Migration 00046: `checking` (CHECK, index, session trigger), `defend_opened_at`, the guard's `submitted` to `lost` reading `detached_at`, the `exam_attempts_submitted_at` CHECK rewrite (R78) | 2 | Critical |
| 9 | api | The teardown worker and orphan sweep (R82), A2's "Evidence kept until", A3's counts. Merged before PR 10 so no disk made by PR 10 is ever left without a deleter | 2, 7 | |
| 10 | api | Submit to `checking` with the `teardown_jobs` row, the evidence step, the scoring claim on `detached_at`, timers skipping `checking`, sweeper step 7 and `loseExam` for `submitted`; the M6a ITs that assert `stopping` at submit move to `checking` | 8, 9 | |
| 11 | runner | `dojo-runner exam-test` (R90); the fixture variant's `solution.sh` and a wrong fix; the harness compares PR 1's hand-written `baseline.json` and the PR rewrites it with `-write-baseline` if it differs | 1, 6 | |
| 12 | api | Defend from the diff: the scoring worker's first step, the sweeper's 2-minute fallback and close from `defend_opened_at`, the attempt object's `preparing` (R81). After PR 11, so its tests read a baseline proven on a real machine; the M6a ITs that read defend questions at submit move to the diff path | 10, 11 | |
| 13 | api | The R80 answer bound: `limits.MaxAnswerBytes` 24,576 and `limits_test.go:43`, the save route's test, the answer box's byte line in `Day.tsx` | | |
| 14 | api | The `checker` scorer and default (R79), `rubric_result` with criterion text and `required` in both scorers, `ai.Request` per-call caps and the exam review caps with the sum test, `ai_reviews` exam rows and their exclusion from `CountReviewCallsToday`, the paused path; the M6a ITs that rely on the stand-in's machine result pin `DOJO_EXAM_SCORER=standin` | 10, 13 | Critical |
| 15 | api | Migration 00047: `exam_appeals`, its insert trigger (locks, `org_id`), `void_attempt` closing an open appeal and deleting an unsent corrected E2 | 8 | Critical |
| 16 | api | Migration 00048: `override_item`, `admin_publish_attempt`, `resolve_appeal` (returns the voided ids) with the R86 voids; function tests | 15 | Critical |
| 17 | api | The appeal route, the attempt object's `appeal` and `appeal_until`, "current" with `appealed`, E3's appeal line, the corrected E2 and the sender's `ref` branch | 15, 16 | |
| 18 | admin | A1 queue and attempt page (criteria from `rubric_result`, message from `def_snapshot`), the view audit row | 14, 16 | |
| 19 | admin | A1 actions: override, publish, resolve with one `exam.void` row per voided id, the stale-`expected` page | 17, 18 | Critical |
| 20 | api | Migration 00049: the flag, `dojo_admin`'s column grant on `ai_reviews`; the spend alarm: the count, the A1 and A3 banner, the log line (R87) | 14, 18 | |
| 21 | web | L6 appeal form and states, the overturned R4 line, defend "Preparing your questions.", `dojo status` appeal line | 12, 17 | |
| 22 | api | End-to-end: the done-line and the R89 escape list | 12, 14, 19, 21 | Critical |
| 23 | docs | Close-out: README and runbook (`DOJO_EXAM_SCORER=checker`, the checker image, `exam-test`, A1), `docs/plan.md` M6b done, the card's `next_gate`, the 3.14 closing note | 20, 22 | |

In-flight rows at cutover: dojo has no real learners (3.11), so the dev stack's database is reset at PRs 10, 12 and 13 (`make down` keeps volumes: remove the dev compose project's database volume too, the runbook line PR 23 writes) (attempts submitted before PR 10 have no `teardown_jobs` row, defend rows written before PR 12 have `defend_opened_at` null, answers saved before PR 13 may pass 24,576 bytes); R80's "cannot exist" holds for saves from PR 13 on.

Every PR merges alone with `main` green: no PR adds a load rule, a claim condition or a default before the
fixture, row or pin it needs is on `main` (re-walked 2026-12-11 after review). Lanes start in parallel at
once: catalog (1), api (2, then 13), runner (5). The checker lane starts after PR 1, admin after PR 16, web
after PR 17. Migration order is 00045 (PR 2), 00046 (PR 8), 00047 (PR 15), 00048 (PR 16), 00049 (PR 20); a PR
that merges out of order takes the next free number (3.10 rule). Size watch: PRs 6, 14 and 16 are the
largest; a builder who finds one over about 300 lines splits it along its seams (the reaper out of PR 6, the
`ai.Request` caps out of PR 14, `resolve_appeal` out of PR 16) and records the split here. PR 14 is split: PR 14a is the `ai.Request` caps, the exam review caps with R80's sum test and the `CountReviewCallsToday` exclusion.

- **Built in PR 4 (2026-12-12), the checker image.** `images/checker/Dockerfile` builds `dojo-check` static in the
  repository's Go image and installs it on the lab's Ubuntu digest with `openssh-server`; `dojo.conf` adds, to R73's
  list, `PasswordAuthentication no`, `KbdInteractiveAuthentication no`, forwarding, agent, tunnel and user-environment
  off, and `AuthorizedKeysFile /usr/local/lib/dojo/control.pub`. The build context is the repository root (the
  `.dockerignore` whitelist gained `cmd/dojo-check` and `images/checker/dojo.conf`), and `checker-image` in
  `compose.yaml` is build-only like `lab-image`; the runner does not depend on it until PR 6. `make
  test-checker-image` builds the image and runs `images/checker` (`-tags integration`) against it with R73's options:
  both the `restrict,command=` line and a bare key line get `dojo-check`'s answer for `/bin/sh -c ...`, `cat
  /etc/shadow`, a `touch` and a bare shell request, no pty and no forwarding is granted, and `ubuntu`, `nobody`,
  `sshd`, `daemon`, an unknown key, a password and keyboard-interactive are refused after a control login
  succeeds. Removing `ForceCommand` from `dojo.conf` fails the bare-key case, so the two layers are proven apart.
  The Dockerfile rewrites `/etc/ssh/sshd_config` to its `Include` line only, so Ubuntu's `AcceptEnv LANG LC_*`, sftp
  `Subsystem` and `X11Forwarding yes` never apply (`sshd -T` lists no `acceptenv`, `subsystem` or `setenv`; the tests
  assert it and that sshd refuses a `-s sftp` request and a client `LD_PRELOAD`/`LANG`). `UsePAM no`: root's public-key
  login needs no PAM account or session stack, which would want writable state on a read-only root, and the login
  works with it off. `AuthorizedKeysFile` is one fixed path, so the control key would authorize every account;
  `AllowUsers root` is what refuses `ubuntu`, `nobody`, `daemon` and `sshd` with the correct key (removing it fails the test).
  Two facts for PR 6's `CheckerSpec`: `/run/sshd` as tmpfs needs `mode=755` (sshd refuses Docker's default 1777),
  and the keys must be root-owned (the runner's archive upload sets that; `docker cp` of host files keeps the host
  uid and `StrictModes` then refuses `control.pub`). CI runs it as `Go: Checker image`, job `Checker image: Build
  and forced-command test`. It is intentionally not a required check yet; Cesar decides the ruleset.
- **Built in PR 6 (2026-12-12), the checker.** Split along the seam the size watch names: `CheckerSpec` and
  `CheckDisk` came to about 370 non-test lines, so the reaper's checker backstop is PR 6b (row above). PR 7
  depends on 6b as well as 6: it is the first caller of `CheckDisk`, and until 6b lands nothing removes a checker
  whose teardown failed. `docker.CheckerSpec` carries names, the keys volume and the evidence only; `CheckerCreate`
  fixes everything else in code (R73, golden body test) and refuses anything but exactly the seven state volumes, each
  mounted `ReadOnly` with `NoCopy` at `/evidence/<path>`. The three tmpfs mounts are `nosuid,nodev,noexec`, and
  `/run/sshd` adds `mode=755` (PR 4's fact). `container.Config.CheckerImage` defaults to `dojo-checker:local`; there is
  no runner variable for it until a second image exists. `CheckDisk` checks, before it makes anything, that the marker
  and the seven volumes exist and carry this scope, the disk's `dojo.machine` and the right `dojo.path`: Docker
  creates a missing named volume on mount, so a disk that `DeleteDisk` was halfway through would otherwise be checked
  as an empty disk and fail the learner. A missing volume is `ErrNotFound`, like a missing marker. The disk's lock is
  taken before that read and held until the checker container exists: a `DeleteDisk` that got the lock first
  finishes, and the check then finds no marker (`ErrNotFound`, nothing made); one that comes later sees the volumes
  in use (`ErrInUse`). Reading before the lock let a delete slip in between, and Docker then mounted seven new
  empty, unlabeled volumes (seen live in review). Unit tests hold the lock in a `DeleteDisk` and change a label
  while the check waits; moving the read back before the lock turns both red. The
  checker is `dojo-m-<uuid>` with `dojo.kind` `checker`, `dojo.disk` and `dojo.machine` the checker's own id, on its
  own network and keys volume `dojo-m-<uuid>-keys`; its host key is derived from that id (R12). Readiness is
  `control.Ping`, a handshake and login with the pinned host key that runs nothing, every 250 ms for 30 s, because the
  forced command leaves nothing like `true` to poll with; the request then goes once through `control.Check`, which
  asks for `/usr/local/bin/dojo-check` explicitly (sshd forces it anyway). `control.CheckerKeyLine` writes R73's
  `restrict,command="/usr/local/bin/dojo-check"` line. The answer is dojo-check's stdout from its first byte,
  kept apart from stderr (`control.CheckResult`, stderr a 1 KiB tail). A non-zero exit (its error quotes the stderr
  tail), an answer over 16 KiB, anything on stderr with exit 0 (dojo-check writes stderr only on paths that exit
  non-zero, so it is not dojo-check speaking) and an empty answer are errors; a cut answer is never returned as a good
  one. The runner never parses the answer (the API does, with `internal/exam/checks`). `CheckResult.Duration` covers
  the whole call up to the answer: the lock wait, the evidence read and the checker's create and start included,
  the teardown after it not. Teardown runs on a context that outlives the caller's (30 s) on every path; a teardown
  that fails is returned as an error even after a good answer, so the caller retries and never trusts a checker it
  could not prove gone. The live test (`TestCheckerOnADetachedDisk`, inside a throwaway runner container as PR 5's)
  makes a disk with `DetachDisk`, checks it, and parses the answer with `checks.ParseAnswer`: a fix in `/etc`, a
  `0600` file under a `0700` home and a content read of the guest's `/etc/shadow` pass, which needs `DAC_READ_SEARCH`.
  While the checker is up it reads, through the Engine API, `/proc/self/status` of a process in the checker and
  `/proc/1/status` (sshd): `Uid` 0, `CapEff` and `CapBnd` `00000000000404c4`, `NoNewPrivs` 1; `/` and the seven
  `/evidence` mounts are read-only, no disk volume sits at its guest path, and writes to `/` and `/evidence` are
  refused. Afterwards no container, network or volume labeled `checker` is left, and the disk keeps its seven volumes
  and marker; a request `dojo-check` refuses tears down the same way. Checker create to answer took 0.8 s on Docker
  Desktop. `dojo-check`'s own drop to uid 65534 is R75's test, not repeated here.
- **Built in PR 6b (2026-12-12), the reaper's checker backstop.** `container.Backend.ReapCheckers(ctx, before)` and
  the reaper's `C` field: every sweep (60 s) removes checkers created more than `reaper.CheckerAge` (10 minutes)
  ago, a bound a 60 s check never nears, and logs each removal (`checker` name) at warn level; a failure is logged
  at error level and retried by the next sweep. It selects by labels, never by name alone: a container, network or
  keys volume must carry this scope and `dojo.kind` `checker`, and its name must be the one its `dojo.machine` label
  gives (`dojo-m-<uuid>`, keys volume `-keys`), so another scope's checker, an unlabeled object with a checker's
  name, a lab, an exam machine and a disk's seven evidence volumes and marker (no kind label, other names) are never
  candidates. The container goes first, forced, then the network and the keys volume through the same
  `removeChecker` as `CheckDisk`'s teardown. A network or keys volume whose container is gone is reaped by its
  own age; one whose container is still young is spared, because the network is made seconds before it. An
  unreadable creation time is never reaped. The sweep runs even when the machine list fails. Unit tests cover the
  age boundary (exactly 10 minutes stays), scope, labels, a leaked checker of a real detached disk going while that
  disk's seven evidence volumes and marker stay, partial leftovers and a removal error retried; `CheckDisk` caps a
  request's timeout at `backend.MaxCheckTimeout` (5 minutes), so a checker's whole life (30 s wait, the check, 30 s
  teardown) stays under the cutoff, a relation a test pins; the live test (`TestReapLeakedCheckers`) leaks a started checker and a network with a keys volume, shows a
  young one survives, then that a later cutoff removes exactly those, leaves another scope's volume and the disk's
  seven volumes and marker, and finds nothing on a second pass.
- **Built in fix #448 (2026-12-12), labels on delete and create.** `removeVolumes`, which `DeleteDisk`,
  `Destroy` and the sweep in `Create` all reach, now inspects the eight names first and removes nothing unless every
  one that exists carries this scope, the machine's id and its `dojo.path` (the M5a `-state` volume has no path); a
  mismatch is `container.ErrForeign`, not `ErrNotFound`. `DeleteDisk` also checks the marker's scope and machine,
  the rule `CheckDisk` uses (`ownMarker`, shared). `Create` refuses with `backend.ErrDiskDetached` when a marker
  exists for the id, and with `ErrForeign` when the marker is another scope's or machine's, before it sweeps or
  makes anything. The probe's `dojo.machine` label is now its own name instead of `probe`, so its cleanup passes the
  same check.
- **Built in PR 7 (2026-12-12), the disk routes.** `POST /v1/machines/{id}/detach`, `POST /v1/disks/{id}/check`,
  `DELETE /v1/disks/{id}` and `GET /v1/disks` (`internal/runner/routes/disks.go`), with `runnerapi.Disk` and
  `Detached` and the client's `Detach`, `CheckDisk`, `DeleteDisk` and `ListDisks`; no API worker calls them yet (PR 10).
  Detach looks the machine up first and answers `409 kind_mismatch` for a lab before anything is stopped (the
  table's `not_exam` is that code, so the client's one conflict mapping holds), then `Stop`, `DetachDisk`, and ends the
  machine's activity entry as destroy does. Check takes `application/json` of at most `backend.MaxCheckSpec` (an
  endless body is cut there), validates it with `checks.ParseRequest` (`400 bad_request`), passes the bytes on
  unchanged with `backend.CheckTimeout`, and answers dojo-check's bytes as printed; an answer over 16 KiB, empty or not
  JSON is `502 checker_failed`, as is any other failure, and the client refuses a longer answer too
  (`ErrResponseTooLarge`). Typed backend errors map in one table, `refusals` in `routes.go`: `ErrKindMismatch` 409
  `kind_mismatch`, `ErrNotFound` 404 `not_found`, `ErrInUse` 409 `in_use`; a new typed error (PR #452's) is one more
  line, and the client reads the 409 code (`ErrKindMismatch`, new `ErrInUse`, else `ErrFull`). Route limits 90, 120, 50
  and 10 s, client deadlines 100, 130, 60 and 15 s. The disk id is a canonical UUID like a machine's. Live test
  `TestDiskRoutesOverMutualTLS` calls the four routes on the real runner over mTLS (the disk calls on a real detached disk are PR 5 and 6's tests).
- **Built in PR 11 (2026-12-12), the harness.** `dojo-runner exam-test -variant DIR [-write-baseline]`
  (`cmd/dojo-runner/examtest.go`, the snapshot in `examtest_snapshot.go`) refuses anything but `DOJO_ENV=local`, makes its own control key and host seed in
  memory, and drives the container backend directly. It runs a scenario for setup alone and one per script (three for the fixture), each on a fresh exam
  machine: setup alone
  (at least one check must fail, and the diff against the baseline must be empty, which proves the baseline in the
  checker's own format), `solution.sh` (every check passes and the diff names a change) and each `wrong-*.sh` (at least
  one check fails). Setup runs on every machine and its snapshot must equal the reference, so "setup twice" is checked
  once per scenario. The reference is `checks/baseline.json`, or, with `-write-baseline`, the first machine's snapshot,
  written only after every scenario passed. The snapshot is read over the control SSH (`find -printf` plus `sha256sum`
  and `readlink -n`, files of at most 64 KiB read in 8 KiB base64 chunks for `lines`); a symlink's `sha256` is the digest
  of its target text (PR 3d's decision), a directory's own `size` is stored as 0 because the diff never compares it, and a
  watched directory is limited to what one 16 KiB exec tail holds (the listing is bracketed by `BEGIN` and `END`, so a
  cut one is an error). The machine, its disk and the checker are always removed. The variant needs `solution.sh` and
  at least one `wrong-*.sh`. `make test-exam-variant` (`EXAM_VARIANT`, `EXAM_ARGS=-write-baseline`) builds both images
  and runs it in a throwaway container that holds the socket; it needs no compose stack. No CI job: R90 leaves that to
  the catalog repo.
- **Built in fix #451 (2026-12-12), checker teardown without the reaper.** `removeChecker` retries a transient
  `ContainerInspect` (three tries) and removes nothing until the container's scope and `dojo.kind=checker` labels
  were read or the container is gone; a persistent error is returned for the reaper. Each step has its own bounded
  context and the container goes first, so a stalled `NetworkDisconnect` (5 s) cannot starve a removal. The
  per-id lock waits on a channel (`lockCtx`), so a canceled `CheckDisk` returns `ctx.Err()` and makes nothing; Create,
  Stop, DetachDisk, DeleteDisk and Destroy use the same wait. The backend keeps the names of the checkers it runs
  (registered before the network is made, forgotten after teardown) and `ReapCheckers` skips them at any age,
  so a wall-clock jump cannot reap a live check; a checker leaked by a crashed runner is not registered and still goes.
- **Built in PR 9 (2026-12-12), the teardown worker.** `TeardownWorker` (`internal/server/teardown.go`, queries in
  `repo/queries/teardown.sql`) starts in `cmd/dojo-api` with the other runner workers (so only when `DOJO_RUNNER_URL`
  is set) and ticks every 60 seconds. The lease is one statement: due rows (the attempt gone, `voided` or `lost`, or
  `published` 7 days and 1 hour back with no open appeal; the attempt is read without a lock) ordered by `next_at`,
  10 at a time, `FOR UPDATE OF tj SKIP LOCKED`, `next_at` set 20 minutes on (longer than 10 calls at 90 s). `DELETE /v1/disks/{id}` runs outside every
  lock with a 90 second bound; `204` and the runner's 404 (`ErrNotFound`) set `done_at`, anything else, `409 in_use`
  included, adds a try, records `last_error` (one line, 500 characters, the in-use case as a fixed text) and waits
  1, 5, 15 and 60 minutes, then 60 minutes for good. A row with `detached_at` null is due like any other, so a void
  whose machine still runs retries on `in_use` until the destroy ends. The orphan sweep runs in the same loop once an
  hour (first pass at start): disks detached over an hour ago (a disk with no detach time is skipped) get a row with
  `attempt_id` null, or a done row is reopened (`done_at`, `next_at`, `last_error` null, `tries` 0); an open row is
  never touched. A2's attempts list adds a line under the state while the attempt's row is open (`Evidence kept until
  <published_at + 7 days 1 hour>.`, the pending text before publication, `Evidence is being deleted.` for a void or
  a loss); A3 (`/flags`) adds a "Kept evidence" section with the open rows of 5 or more tries and the open rows detached
  over 21 days ago that are not due. `server.Runner` gained `DeleteDisk` and `ListDisks`. The ITs run the worker in
  the test process and keep the compose API's out with a trigger on `teardown_jobs` for application name `dojo-api`.
- **Built in PR 10 (2026-12-12), submit to checking.** `submitExam` (`repo/examsweep.go`) inserts the teardown row
  first (`INSERT ... SELECT 'disk', runner_id, attempt_id FROM machines` for the attempt's `ready`, `running` or `paused`
  machine, `ON CONFLICT DO NOTHING`) and then moves that machine to `checking` (`end_reason` null, lease freed), in the
  submit transaction the learner's route and the deadline step share. The order inside the transaction does not matter
  for atomicity; what matters is that the row exists before the machine worker can call the runner, and an IT
  (`TestTheTeardownRowExistsBeforeTheRunnerDetaches`) reads the row from inside the fake runner's `Detach`. The lease
  takes `checking` rows; `MachineWorker.detach` calls the new `Runner.Detach` under a 2 minute bound (the client's own
  100 s is shorter than the 3 minute lease) and then `Store.DetachExam` (`repo/examdetach.go`): learner (KEY SHARE),
  attempt (FOR UPDATE), then `detached_at` on the row guarded on null (also when the learner, attempt or machine is
  gone, so a void or `delete_learner` in between strands nothing) and the machine's move to `stopping` with `submitted`,
  guarded on `checking` and the runner id. `ErrNotFound` ends the machine in the evidence step itself (`lostChecking`): the runner answers 404 only when
  there is no container (an existing one is stopped and its disk marked, idempotently), so in all but one case the disk was never kept (a detach whose answer was lost and whose container
  the reaper removed hours later also lands here, and the teardown row deletes that disk); an empty or reset runner
  loses every `checking` attempt in one tick, accepted because `checking` lasts seconds and `Destroy` refuses foreign objects;
  the worker has the runner `Destroy` what the container left, then `Store.LoseCheckingMachine` fails the row as
  `lost` (the row the reconciler writes, ids cleared) in learner, attempt, machine lock order, and the sweeper's
  step 7 loses the attempt (R78). The reconciler cannot be relied on here: its mass-loss guard never marks a row
  while the runner lists zero instances, which would leave the attempt `submitted` and unscored forever. Any
  other runner error keeps the lease, so the step retries every 3 minutes. Every result write of the machine
  worker (this step, `stop`, `restart`, the create and prepare steps) takes its own 10 second bound after the
  runner call returns: a bound made before the call is spent when the call takes longer (Detach may take its
  whole 2 minutes, R71's forced stop 30 s), and the write would be refused until the next lease. The teardown
  insert and the move to `checking` share the `runner_id IS NOT NULL` predicate; the insert stays `ON CONFLICT
  DO NOTHING` because `dojo_api` has `INSERT` on `(kind, resource_id, attempt_id)` and `UPDATE` on none of those
  (00045), so `DO UPDATE SET attempt_id` would be refused. The scoring lease (`LeaseExamScores`)
  claims only an attempt whose row has `detached_at`. `LoseExamDue`, `loseExam` and the step 7 pick accept a
  `submitted` attempt whose newest machine ended `lost` or `expired` and that has no row with `detached_at`;
  `paused_s` gains 0 for it. The timers needed no change: expiry and suspension select `ready`, `running` and
  `paused` only, and a test pins that a `checking` row survives both while a `ready` row of the same age does not.
  `CheckDisk` has no caller in this PR (the defend step of PR 12 and the scorer of PR 14 are its first), so
  `server.Runner` gained `Detach` only. The M6a ITs that read the machine after submit now expect `checking`
  with no end reason, `TestSweeperMarksALostMachineOnce` expects the late attempt to be lost on the next pass, and
  `scoreSeed` gives its attempt a detached row.
- **Built in PR 12 (2026-12-13), defend from the diff.** `submitExam` no longer writes the three `exam_defense` rows:
  an attempt is `submitted` with `defend_opened_at` null, and the attempt object's `defend` is `{"preparing": true}`
  (`ExamDefend.Preparing`, read from a null `defend_opened_at`) until the questions exist. The scoring worker's first
  step is `openDefend` (`internal/server/examscore.go`): `repo.ReadExamDefendPlan` (plain reads: the attempt's detached
  disk id from its `teardown_jobs` row, the snapshot's bundle reference and authored questions, and whether
  `defend_opened_at` is still null), the bundle through the same `BundleSource` as the machine worker (size and
  sha256 checked, R67), then `checks.ParseBundled` and `ParseBaseline` over `checks/`, a `check` call with `watch` and
  `baseline` only (`ExamScoreWorker.Runner`, a `DiskChecker`, and `server.Runner` gained `CheckDisk`), `ParseAnswer`
  and `checks.DefendQuestions` (`internal/exam/checks/defend.go`, the R81 template: the first change of each changed
  watch path in watch order, up to three, the rest from the authored list from its start, "Describe what you did and
  why." for a missing one, each cut at 300 characters). `repo.OpenExamDefend` writes the rows (`ON CONFLICT DO
  NOTHING`) and `defend_opened_at` in one transaction, learner then attempt, guarded on `submitted` and null, and
  sends the exam event so the page leaves "preparing". A variant with no `checks/` or no `watch` skips the disk and
  takes the authored three; a missing runner or bundle store, a runner or parse failure is logged and counts for
  nothing (no try is spent), and `Score` runs anyway. The sweeper's step 5 has two parts: `OpenExamDefendDue` writes the authored three
  for a `submitted` attempt with `defend_opened_at` null 2 minutes after `submitted_at` (new result field
  `DefendOpened`), and the close, the learner's close and the save route all run from `defend_opened_at` plus 30
  minutes and refuse while it is null (`409 defend_closed`). The 2 minutes and the defend step's 90 seconds (bundle read and disk check) are separate
  bounds: a slow runner loses to the fallback, never the other way. `checks.ParseBundled` is new: a stored bundle's
  `checks.yaml` is parsed with the request's rules because no exam is at hand to name the machine items. Deviation
  from the spec's wording: none in behavior; the authored questions fill the free slots from the start of the list,
  not from the slot's own position. The M6a ITs that read the three rows at submit now expect none, the defend ITs open
  the questions with a helper (`openDefend`), and `TestE2EM6a` waits for the compose worker's diff (within 110
  seconds of submit, so the fallback did not write it) before it answers or skips.
- **Built in PR 14a (2026-12-13), the review caps.** `ai.Request` gains `MaxInputTokens` and `MaxOutputTokens` (zero means the
  written-work defaults, read through `InputCap()` and `OutputCap()`); `ai.Review` checks the input against the request's cap, and
  `ai.Standin` cuts its reply at `OutputCap()` the way a model stops at `max_tokens`, so the cut reply is `ErrInvalidReply`. The exam
  caps are `limits.ExamReviewInputTokens` 15,000 and `limits.ExamReviewOutputTokens` 5,500 (`internal/exam/limits`, importable by
  `internal/exam/score`; R80's 1,200 was below a legal reply, see R80), and the M6a stand-in scorer already passes them, so its over-cap test answer grew from 30,000 to 48,000
  bytes. R80's sum test (`limits/review_caps_test.go`) builds the largest input from `limits.MaxAnswerBytes`,
  `catalog.MaxBriefBytes`, `catalog.MaxExamCriteria`, `catalog.MaxExamCriterion` and the new exported `catalog.MaxCriterionIDBytes`
  (was `maxCriterionID`; `criterionRE` is now built from it): 14,851 estimated tokens, under 15,000; a second test checks the 1,800 byte wrapper allowance against the
  real `SystemPrompt` and message frame. `CountReviewCallsToday` adds `AND item_id NOT LIKE 'exam:%'` and an IT inserts exam rows
  that do not count. PR 14 keeps the checker scorer, `rubric_result`, the paused path and the exam `ai_reviews` writes.
- **Built in PR 14 (2026-12-13), the checker scorer.** `server.CheckerScorer` (`internal/server/examchecker.go`) is the `checker`
  scorer; `ParseExamScorer` now takes it and returns it for an empty or `checker` value (the default), and `standin` is still
  refused unless `DOJO_ENV=local`. One `CheckDisk` call carries every check of the bundle's `checks.yaml` with no watch paths and
  an empty baseline (the bundle is opened by `openExamBundle`, shared with the defend step); each machine item passes when all
  its checks do, takes its labels from the file into `internal_output` (one JSON line per check) and the two summaries of R79. A
  runner failure, a `404` disk, an answer `ParseAnswer` refuses or a machine item with no check fails the whole `Score`. Each
  rubric item goes through `score.RubricItem`, now shared with the stand-in: it writes `{"criteria": [{id, text, required, met,
  evidence}]}`, skips the call for an empty answer and fails the item (not the Score) over the input cap. `score.Attempt` gains
  `DiskID`, the attempt's detached `teardown_jobs.resource_id`, read with the attempt. Each adapter call is written to
  `ai_reviews` by `Store.RecordExamReview` (`item_id` `exam:<variant id>:<item code>`, `submit_count` 1, learner and org read from
  the attempt) as it happens, so a Score that fails later still records what it spent; a failed write is logged and never fails
  the Score. While `ai_reviews_enabled` is off, `Score` answers `ai.ErrReviewsPaused` before any runner or adapter call, and only
  when some rubric item has an answer to review; the worker then calls `Store.DeferExamScore`, which moves `score_next_at` 15
  minutes on and leaves `score_tries` alone. The stand-in does not read the flag. Compose keeps `DOJO_EXAM_SCORER=standin` (the
  M6a ITs need its machine result) and `compose.it.yaml` pins it; the checker is tested in process: the fixture variant's
  solution and its wrong fix on a real exam machine, a detached disk and the real checker through the runner, the `404`
  retry, the paused path and the exam rows of `ai_reviews` that the daily count ignores. The review prompt is the part's message: `score.Item.Message` is filled from the snapshot's
  `variant.parts` by the item's part. The flag is read again before each rubric item's call, so a pause taken during the machine
  check stops further calls (within the flag's 30 second cache, as for written work). An answered rubric item with no part message fails the whole `Score` rather than send an empty prompt. Deviation: `ParseExamScorer` gained the `*CheckerScorer` parameter.

- **Built in PR 21 (2026-12-13), the learner's appeal.** L6 Not yet shows an Appeal card (`Published.tsx`). While
  `result.appeal_until` is set and the attempt has no appeal: "Think a part was marked wrong? You can appeal once,
  until 21 February 2027, 10:00. A person reads your answers and the grade." (the learner's own time zone), a reason
  box and Send appeal, checked before sending (empty after trimming, over 1,000 characters counted as characters, a
  control character other than a line break) and posted to `POST /v1/exams/attempts/{id}/appeal`; the answer replaces
  the cached attempt, and `appeal_closed` or `appeal_exists` show their message and reload. An open appeal reads
  "Appeal sent on 15 February. A person will review it." with the learner's reason; an upheld one "We reviewed your appeal.
  The result stands." with the note; a Not yet with no appeal and no `appeal_until` says "The time to appeal is over."
  An overturned appeal is the R4 pass with "Changed after your appeal." and the note. The attempt object's `defend`
  is now a union, `{"preparing": true}` or the open block, with `defendOpen()` as the one narrowing; while submitted
  and preparing, the defend page shows "Preparing your questions." with no boxes and the page polls every 10 seconds
  as a fallback to the exam event. `dojo status` appends " Appeal open." to the published or appealed result line
  while the appeal is `open`. Deviation: the one-line "once per attempt, within 7 days" rule under Practice is gone,
  because the Appeal card carries the deadline; the closed-window copy is not in the spec.
- **Built in PR 18 (2026-12-13), the A1 queue.** `internal/admin/review.go`: `GET /review` lists the `grade_pending` attempts oldest
  `submitted_at` first (role, variant, submitted, waiting for, effective items passed of the snapshot's items) and the `open` appeals
  oldest first (first 120 characters of the reason), with no learner name and no audit row. `GET /review/attempts/{id}` runs in
  `WithAudit` (`exam.review.view`, target `exam_attempt`) and shows the learner (linked to A2), role, variant, state, time used, extra
  time, each snapshot item with its score, override and summary, the part message from `def_snapshot` (`variant.parts[part].body`),
  the answer, the criteria from `rubric_result` and the machine checks parsed from `internal_output` (a line that is not a check is
  skipped), the defend answers, the appeal reason and "You published this result" from the `exam.publish` audit rows. Every grant
  needed already exists (00038, 00039, 00047); no migration. No actions yet (PR 19). The R87 banner waits for PR 20. A stored result the page cannot read (no criteria in `rubric_result`, or `internal_output` with no check line) shows "The stored result could not be read." rather than an empty table, and the appeal shows its state.
- **Built in PR 19 (2026-12-13), the A1 actions.** `internal/admin/review_actions.go`: `POST /review/attempts/{id}/items/{code}`
  (`override_item`), `POST /review/attempts/{id}/publish` (`admin_publish_attempt`) and `POST /review/appeals/{id}`
  (`resolve_appeal`), each behind the session and CSRF check, each a POST then a 303 to the attempt (the queue after a
  resolve). The attempt page carries the forms: per item a Passed, Not yet or Clear choice and a note, a Publish button
  worded from the effective items against the snapshot's `pass_items`, and an upheld or overturned choice with the note the
  learner reads. Every form sends the `expected` JSON of R84, built by the page's own read from the `exam_item_results`
  rows. The note is checked in the handler (1 to 1,000 characters, none for Clear). A stale `expected` (40001) shows a
  409 page, "This attempt changed since you opened it. Nothing was written.", with a link to open it again; a
  `check_violation` or a null answer from a function shows its message the same way. `admin.WithAuditRows` is new: the
  action returns its audit rows after the call and they are written in the same transaction, which `WithAudit` cannot do
  because the publish result and the voided ids are known only then. `resolve_appeal` writes `appeal.resolve` (target
  `exam_appeal`) and one `exam.void` row per id in its `voided` list, reason "Overturn of an earlier attempt". Deviations:
  the audit validator refuses a key with the same value in `before` and `after`, so the override row carries `item` in
  `after` only and omits `passed` from `before` when the decision repeats; an upheld resolve records no `result` and an
  overturn records `not_yet` to `passed`. No migration: 00048 already grants the three functions to `dojo_admin`.
- **Built in PR 20 (2026-12-13), the exam spend alarm.** Migration 00049 seeds `exam_spend_alarm_h` at 1,000 and
  grants `dojo_admin` `SELECT (item_id, created_at, tokens_in, tokens_out)` on `ai_reviews`; the grants test pins
  that `learner_id`, `org_id`, `model`, `outcome`, `*` and any write are refused. `flags.SpendAlarmKey` joins the A3
  registry (0 to 100,000, the 3.14 effect line) and `flags.SpendOver` is the one at-or-over test, 0 meaning off. The
  month is the UTC month by `started_at` (sessions) and `created_at` (reviews); open sessions count to now, lab
  and pack sessions and last month's do not. A1's queue and A3 show a section with "Exam machines used N hours this
  month, over the alarm at M." (N whole hours, only at or over) and the exam reviewer tokens in and out, always;
  `admin.SpendReader` is a method of `FlagStore` and `ReviewStore`, and a failed read hides the section and logs
  rather than failing the page. The attempt page carries no banner. The API's `SpendAlarm` (`internal/server/spendalarm.go`,
  sqlc `ExamMachineSeconds`) checks every 5 minutes and logs `exam_spend_alarm` at error level once per task per UTC
  day, kept in memory, so a restart may log twice in a day; a missing or malformed flag reads as off.
- **Built in PR 22 (2026-12-13), the M6b end-to-end.** `TestE2EM6bTheWorkDayChecked` walks the done-line on the
  fixture catalog and the real container backend and checker with three learners. The fixture variant now watches three
  paths (`printer.conf`, `notes.conf`, the directory `spool.d`) and carries a third check (`spool-kept`).
  Ada's clean day changes all three, so all three defend questions name a changed file; her pass waits in
  `grade_pending` and is confirmed in A1 (audited). Bob's wrong fix is a Not yet with E3 and its appeal line, appealed,
  overturned through the real `dojo-admin` routes (session, CSRF, two overrides), with the role pass, the later
  attempt voided and the corrected E2 in Mailpit. Cy plants the run C content on the checked and watched paths and powers
  off before submit. The evidence disk of a published attempt is deleted by the compose teardown worker once the window
  ends and not before. The stack pins the stand-in scorer for the M6a tests, so the test holds the compose scoring worker
  quiet with a database trigger and runs the same `ExamScoreWorker` with the `CheckerScorer` in process.
  The R89 list is asserted as follows.
  - No route out: from inside Ada's machine the internet, a public resolver, the API, Postgres, the runner's mTLS and
    gateway ports, the operator service and another exam machine are all unreachable. Each internal target is first shown
    to accept a connection from a container on its own network, so a wrong port cannot pass.
  - No access after submit or during a pause: sockets are opened on the parent test and kept across stages. A pause cuts
    Ada's open terminal and a fresh one and a save are refused; after the resume a fresh terminal opens, which is the
    control for the refusals. With the machine worker and sweeper held quiet, Ada's submit cuts her open terminal (in under a
    second) while her container is still running, and a fresh terminal gets an HTTP 4xx before the machine is destroyed.
  - A stop the learner cannot hold: Ada's unit hangs on stop. A `docker events` stream shows the container die with exit
    code 137 (the kill) 25 to 38 s after the stop is released, so the 30 s grace is both the lower and the upper bound.
  - A late write: Bob is held `running` past his deadline (sweeper quiet), so the 409 from the API and the SQL refusals
    come from the deadline guard, not from a state change.
  - Hostile content: Cy's printer.conf is a symlink into the checker's tree and notes.conf a FIFO (both type changes),
    and `spool.d` holds 5,000 entries including a loop, a magic link, a FIFO, a sparse 10 GiB file, a setuid binary,
    control characters and the marker. The checker's reasons are `not_regular`, `wrong_type` and `too_many_entries`, it
    answers within 60 s, and the defend questions name the type changes and the changed directory. The marker, `dojo-check`
    and `ForceCommand` are searched in every row of the exam result, defend, attempt, appeal, review, mail and teardown
    tables and in every mail Mailpit holds; the planted marker is also searched in every compose service log. Each search
    has a positive control.
  - No check content on the machine: names and texts are searched on the root and on each of the seven mounted volumes,
    with every scanner's exit status read and a control that finds a file by name and a key by text.
  - Poweroff: Cy's container is observed stopped before submit; the disk is still detached and the attempt is not `lost`.
  - The injected answer: the stand-in's word rule refuses it (a model is not in this stack); a pass waits for A1 either way.

  Limits: the scorer in this test is the real `CheckerScorer` in process, because `compose.it.yaml` pins the stand-in; the
    run-wide entry and read caps, the four-changes-per-path cap and resolution through a loop or a magic link as an
    intermediate path component are in the `dojo-check` unit tests (the test's loop and magic link sit as entries of a
    directory whose listing is refused, so nothing resolves them); the checker container is removed after each run, so its own log is not searched; and VM
    isolation, IMDS and instance-role absence, security groups, a crafted filesystem against the checker's kernel and EBS
    detach and attach stay with the M0b EC2 isolation test, which reruns this list.

**Closed 2026-12-13.** M6b is done on the local stack: `TestE2EM6bTheWorkDayChecked` walks the done-line and the R89
escape list (PR 22). PR 6b (the reaper's checker backstop) was split out of PR 6 and PR 14a (the review caps)
out of PR 14; fixes #448 and #451 landed between PRs. #405 (the exam terminal outside the parts' item
list) is closed by #415. M0b keeps what M6b left out: the `ec2` backend, the checker AMI, EBS detach and attach, the
AWS Budget and the Bedrock adapter; the M0b EC2 isolation test reruns the R89 list on real instances (limits above). Follow-ups still open:
`exam.void` audit rows from an overturn carry no `before` state (`resolveEntries`, `internal/admin/review_actions.go`);
a learner whose appeal was voided sees "The time to appeal is over." (`Published.tsx`
shows it for any appeal state but open and upheld, and a voided appeal is `void`); the stand-in scorer ignores
`ai_reviews_enabled`, so only the checker scorer pauses; the scoring lease is 5 minutes for a batch of two attempts, each
with a 90 second defend step and a 2 minute `Score` bound (`internal/server/examscore.go`), so a slow second attempt can
outlive it; the review adapter contract carries `OutputCap()` but only the stand-in reads it, so the Bedrock adapter of M0b
must send it as `max_tokens`; `pass_review_required` stays on until a prompt-injection eval set exists (R83); and #365
(split the API integration suite).

**NEEDS-DECISION.** Each has a default this section already uses; a different answer changes only the
named ruling.

1. Pass turnaround shown while a pass waits (section 7, question 1). Default: "Usually within one working
   day." (the canvas line) on L6 and in `dojo status`.
2. Who reviews an appeal when the same operator published the grade (section 7, question 2). Default:
   allowed while there is one operator; A1 shows "You published this result"; revisit with a second operator.
3. Mail for an upheld appeal (R88). Default: none, the inbox item only. The other answer adds an E9 to the
   `email_outbox` CHECK.
4. The resolution note is shown to the learner (R85). Default: shown. The other answer keeps it for operators
   and shows a fixed line.
5. `exam_spend_alarm_h` seed (R87). Default: 1,000 hours until M0b prices the exam instance type against the
   EUR 100 budget.
6. Deleting disks by age (R82). Default: no runner-side age backstop; the API deletes every disk (due rows
   and the hourly orphan sweep) and A3 shows rows detached over 21 days that are not due. The other answer
   adds a runner backstop in M0b (for example 90 days, as an EBS cost guard), accepting that it can delete
   the evidence of an attempt still waiting in A1.

## 4. Accessibility carried into the build

- Dialogs (palette, install sheet, danger zone) trap focus, restore it on close, close on Escape.
- Tabs (phone tab bar, settings tabs, MCP config tabs) use roving tabindex and arrow keys.
- The command palette is a combobox with `aria-activedescendant`.
- Live regions for check results, quiz feedback and exam milestones (30, 10 and 5 minutes); polite
  unless the exam is about to end.
- Status marks (pass, fail, warning) always carry text, never color alone.
- `prefers-reduced-motion` turns off celebration motion and carousel animation.
- Viewport allows zoom; 44 px touch targets on phone; `lang` per page.
- Extra time (1.5x) is a setting the learner turns on, no proof asked.
- **Exam timer and states** (a11y review of canvas v100, WCAG 2.2.1, 3.3.4): the clock is a
  `<time>` element in a `role="timer"` region named "Time left in your shift" (not a live region,
  so it is not read every second); extra time is shown ("Extra time on, 4:30"); paused and
  "pause used" are text states; warnings at 30, 10 and 5 minutes go through a polite live region
  and a text banner; autosave shows "Saved 10:42"; at expiry the page says what was graded; submit
  has a confirm step listing parts done and not started; Leave says what happens to the clock and
  the work; the learner can hide the clock and keep the warnings. The exam header is a `<header>`
  with the strip as an ordered list and `aria-current="step"` on the active part.
- **Browser terminal:** xterm.js screen-reader mode on, a named pane ("root@exam-7f3a hosted
  machine"), a documented keyboard exit (Esc then Tab, shown in a hint line), a visible "Skip
  terminal" link, labelled font-size controls, a "Copied" status, and it must work at 200% zoom
  and with text spacing.
- **Live regions:** provisioning step changes (H1), check results on L3, an AI hint arriving,
  "Copied", offline banner. One pattern in the shared Status component.
- **Focus (2.4.11, 3.2.6, 3.3.8):** the sticky exam header and phone tab bar must not cover the
  focused element; the help route ("Report a broken ticket", Carmen) sits in the same place on
  every page, and the exam has its own named help route; delete-account confirmation allows paste
  and autofill; GitHub sign-in needs no cognitive test. Focus is managed after SPA route changes.
- **Components:** switches show focus on the track and state in text; status icons carry
  screen-reader text; headings are real `h2` and `h3`; selected chips and the billing toggle use
  `aria-pressed`; inline links are underlined; the O0 path cards sit in a labelled radio group;
  `lang="es"` on Spanish explanation passages; the headline gradient has a `forced-colors`
  fallback (`CanvasText`, no clipped text); small text is 12 px or more and phone targets 44 px.
- **Emails E1 to E8:** each has a plain-text part, 16 px body, underlined links and a real table
  layout.
- Carousels (P2, landing) have a button alternative; no horizontal scroll at 320 px or 200% zoom
  except those.
- The accessibility statement page (`/accessibility`) is linked from the footer. RD 1112/2018
  applies if public FP centers deploy Dojo; the target is EN 301 549 with WCAG 2.2 AA, and the
  paid plan and checkout may fall under the EAA.

## 5. Delivery notes

Tickets and exam content are a parallel track to this build (authoring in `kibanyadev/dojo-katas`)
and the critical path to the 2027-03-31 done-line: Foundations, about 12 Support L1 tickets, two
quizzes, writing tasks and one exam definition with its checks. It is tracked in `docs/plan.md`,
not designed here.

## 6. Where the canvas and the brief disagree, or the canvas disagrees with itself

"Wins" says which side stands. All rows were applied to the canvas in round 44 (v103) and its follow-up (v104, appeal boards and A1); the table stays as the record of what changed.

| Item | Canvas | Brief or decision (2026-11-20) | Wins |
|---|---|---|---|
| Blocked laptop (O3 blocked) | Offers a GitHub Codespaces lab | Hosted EC2 machine with browser terminal | Decision. Redraw O3. |
| "Open source" copy (O1, footers, P1v2) | "Free to learn, open source" | Category fast-money; public copy never mentions licensing | Brief. Remove from the canvas. |
| O4 command | `dojo setup git` (O4, S2) | Learner follows steps, `dojo doctor` verifies; no write access to GitHub | Decision. Remove the verb from O4 and S2. |
| `dojo hint` | Terminal board says dropped | Brief lists `hint`; L3 uses it | Brief. Redraw the Terminal board. |
| Revisit with "fresh variant" (L3 revisit) | `dojo start --again` promises a variant | Non-goal: per-learner variants | Brief. Revisit restarts the same ticket. |
| Belt mark "Feedback round with a peer" (R4) | Peer feedback | No peer review | Decision: a simulated feedback round with Carmen or the team lead. Reword. |
| Share link on the record (R5) | Public link | Opt-in share, not a public portfolio | Decision. Canvas shows the opt-in switch and chosen items. |
| Paths on O0 and P3 | Four selectable paths | Only Systems and DevOps built | Decision. Three show "coming soon" with a waitlist. |
| Systems L2 test-out card (R1) | Shown | Systems L2 is a non-goal | Brief. Remove it. |
| Exam parts | L6 Not yet lists EX-1, EX-2, INC-7, UPD, HAND; E3 lists fixes, reply, brief, update, handoff | Four parts, five scored items, 4 of 5 | Decision, and E3's list. Fix L6 Not yet, L6 rules and R3. |
| Retry date | L6 Not yet "24 Nov"; E3 "28 Nov" | One date, `retry_after`, 7 days after publication | Decision. One date everywhere. |
| Grade pending, appeal | Not drawn | A person checks each pass; one appeal per attempt | Decision. Add "Submitted. Checking your pass.", the appeal, and E2 and E3 wording. The review queue is operator only and not on the canvas. |
| Exam states | Clock `3:00:00`, no paused, warning, extra time, confirm or Leave states | a11y review P0-2 | a11y review. Draw them. |
| Exam screens | L6Run is a single-incident view; R3/H2 is the work day | | R3/H2 is the run screen. |
| Belt screen L8 | "Yellow belt tied on Support L1" | White belt, belt marks as maturity | Decision. Redraw L8. |
| FAQ page | None on the Map; Q&A on P6 | Brief lists FAQ among public pages | FAQ stays in scope as a section on P2 How it works, with no page of its own, written in M9 from real learner questions. The brief keeps it. |
| Docs link in public nav | Present | Not in the brief | Brief. Omit in v1. |
| Story moments (L4), defend step | Done on the Map | Not named in the brief's scope | Both stay in v1 (decided 2026-11-20); the brief should name them. |
| O0 and O3 nav | Signed-in nav before sign-in | | O0 is signed out and shows the public nav. |
| Supporter price | | Pricing research says EUR 7 and 70; brief says EUR 9 and 90 | Brief. |
| Accessibility statement | None | a11y review | Add a page and a footer link. |

**Inside this document, resolved by the M5a contracts (section 3.11, 2026-11-30).**

- Section 1.1 says the runner keeps the warm pool, while 3.3, 3.4 and ADR 0001 say the API writes
  `machines` and the runner reads nothing of ours. The API decides the pool size and admits starts;
  the runner hosts the machines (R1).
- Section 8 listed the Packer AMI, the `ec2` backend, the first EC2 isolation test and
  `hosted_sessions` under M5a, against the order note of 2026-11-20 and 1.3 (a session opens with the
  terminal). The first three are M0b, `hosted_sessions` is M5b (R17); section 8 and `docs/plan.md`
  now say so.
- Section 3.3's `machines.state` had no state for a pool machine being made: `creating` is added.
- Section 1.3 lists seven `Backend` methods; the reconciler needs an eighth, `List`.
- Section 1.7 put every local machine on one internal network, which lets machines reach each other:
  each gets its own, shared only with the runner (R11).
- Section 1.3 bakes the runner's public key into the AMI; the container stand-in uploads it, with a
  derived host key, before the container starts (R12).
- `cli_tokens.ssh_public_key` was planned for the exam milestone; hosted labs need it first, so it
  arrives in M5a (R10).
- Section 3.8 asked to revisit the per-task stream caps at M5a: they stay per task, and so do the
  start limits, until the API runs more than one task (R15).
- `files/` in a bundle is not copied into a local lab today; a hosted lab does the same, so both
  change together (R9).
- The first draft of 3.11 ran systemd with the reduced capability set alone; the spike showed the
  cgroup2 mount is then read-only and systemd exits. `writable-cgroups=true` fixes it without
  `SYS_ADMIN`, at the cost recorded in R18.

**Inside this document, resolved by the M5b contracts (section 3.12, 2026-12-03).**

- Sections 1.1 and 1.3 sent the browser terminal straight to the runner (a `term.` hostname, a
  one-minute ticket). It goes through the API, which streams it to the runner over mTLS (R23).
- Section 1.3 left the gateway's public endpoint to M5b: an NLB on port 22, since a Fargate task cannot
  keep an Elastic IP (R25).
- Section 2.8 put the terminal on the ticket page; it lives on H1 (`/lab`) next to the ticket, and L3
  links to it (R41).
- Sections 2.5 and 2.8 had a hosted `dojo check` reboot like a local one; there is no reboot step for
  hosted machines yet, so it checks without one (R37).
- Sections 2.5 and 2.8 offered "Buy 10 hours" and "Become a supporter" when hours run low; nothing can
  be bought before M8, so until then the copy names the reset date and local labs (R36).
- Section 3.11 had a hosted start fetch no bundle; `dojo check` needs `check.sh`, so it does (R38).

**Inside this document, resolved by the M6a contracts (section 3.13, 2026-12-04).**

- Section 3.3 had both `exam_attempts.machine_id` and `machines.attempt_id`; only the second stays (R17).
- Section 3.3 put the rubric on `exam_items`, one per role; plan C3 asks for variants per attempt, so the
  rubric, the messages and the defend questions live on `exam_variants` (R49).
- The 2.7 diagram had no way back from `preparing` and no cancel, while H1 says a failed start is
  retried with the clock not started: `preparing` returns to `preflight`, and a cancel deletes the row
  (R50).
- Section 2.7 has preparing use a warm machine, but a lab pool machine is labeled `lab` for good and the
  runner reaps labs at 3 hours: exams get their own pool (R52).
- Sections 3.5 and 3.7 send an exam's normal end, a void and a deletion through `teardown_jobs`; in M6a
  the machine worker and the reconciler do it, and `teardown_jobs` arrives with evidence volumes in M6b
  (R46).
- Section 3.11 expected M6a to write `machines.state` `paused`; the pause is the attempt's and the machine
  stays `running` (R56).
- Section 8 put `admin_publish_attempt` in M6a and had "the local compose seed" turn
  `pass_review_required` off; the function lands with A1 in M6b, and the flag is seeded on everywhere and
  turned off on the dev stack by `make flag` (R47).
- Section 3.4 pointed record sharing at section 3.10, which has no record routes; they are in 3.13.
- Section 3.3 named the defend table `exam_defence`; it is created as `exam_defense` (American English).
- Section 2.7 writes the defend questions from a diff of the disk, which M6a cannot read: M6a uses
  authored questions and M6b adds the diff (R59).
- Section 3.7 has `publish_attempt` require all five item rows; the count is the attempt's snapshot,
  whatever the exam defines (R67).
- Section 3.12 caps every hosted session at 4 hours; an exam session can run past that, so the cap is
  10 hours for `counted_as = exam` (R55).
- The 2.7 diagram had no end for an exam whose machine is lost; decided by Cesar 2026-12-04, it ends in
  the new state `lost` and does not count (R68).
- Section 3.13 first showed no learner on the shared record; decided by Cesar 2026-12-04, it shows a
  name the learner opts into (R69).

## 7. Open questions

Answered on 2026-11-20 and applied above: exam rubric scoring with operator confirmation of passes
and appeals; one exam rule; O4 without a setup verb; waitlist for the other paths; opt-in share
link; simulated feedback mark; hint caps (20 a day, EUR 50 a month); free hosted session limits
and unmetered exams; domain and accounts; PostHog; region rule; 12 month telemetry retention; `pro`
only at launch.

Still open:

1. **Pass turnaround:** what time the learner is told to expect while the operator checks a pass
   (the canvas says "usually within one working day"; section 3.14 uses it as the default), and the volume at which
   `pass_review_required` is switched off (not before the prompt-injection eval set, R83).
2. **Appeal window:** 7 days after publication, applied in section 3.14 (R85). Still open: who reviews when the operator
   is the one who published the grade (default in 3.14: allowed while there is one operator).
3. **`stackdojo.dev`:** registered, replacing the earlier `kyoten.dev` plan. The marketing site is served there from Cloudflare Workers through Workers Builds (ADR 0003); the app and API domain step stays in M0b.
4. **Tax before the first charge:** Stripe Tax, a merchant of record or a gestor, and the
   self-employment timing (pricing research, section 7).
5. **Legal text (LG1) and the GDPR review** for learners aged 14 to 17 whose check output, and from M4
   whose writing-task and feedback bodies (section 3.10), go to
   Bedrock: Edith's review before the first charge.
6. **Bedrock and SES in `eu-south-2`:** checked in M0b; the fallback is decided (section 1.1).
7. **Anonymous GitHub rules read:** `GET /repos/{owner}/{repo}/rules/branches/{branch}` without a token
   is documented for public repos; one live probe in M0b confirms it before O4 relies on it (section 3.9).
8. **Email language:** E1 and the report form are English in M3. Whether E1 follows `learners.language`
   (Spanish explanations) once Spanish copy exists is open.

Not blocking v1: running-system exam checks for later roles; per-learner variants; Teams; moving
the web and API to a shared Kibanya platform if that parked decision lands.

## 8. Build order

A milestone list for `docs/plan.md`. Each milestone is shippable and made of small PRs (one concern
each, one open at a time, tests and docs in each). Everything is built and tested on the local
stack (section 1.7); deploying to AWS is the target, not a prerequisite. Content authoring runs in
parallel (section 5).

- **M0a: Local hello world.** First `compose.yaml` (`docker compose up` brings up Caddy, the web
  page, the API with `/v1/health`, Postgres and the migrations job; RustFS, Mailpit and the runner
  skeleton can follow in later PRs), `make dev`, a first `test:integration` and CI (`Web: Tests`,
  `API: Tests`). Needs no AWS account.
- **M0b: AWS foundation.** The "coming soon" Astro page is already public at `stackdojo.dev` on
  Cloudflare Workers with "Coming soon" calls to action (ADR 0003, decided 2026-12-11), and the AWS
  Activate application uses it. M0b adds the AWS Organization with the app account and the machines
  account, OpenTofu with `Infra: Plan`, GitHub OIDC, and S3 plus CloudFront for the app and API;
  their domain step adds an ACM certificate in `us-east-1` (CloudFront needs it there). Checks Bedrock and SES availability in `eu-south-2`. The ECS API, RDS, deploy to `pre`
  on merge, the operator service (private subnet, count 0, SSM port-forward only, nightly scale
  to 0, and one live probe of GitHub's `two_factor_authentication` field with the real admin OAuth
  App before it first runs) and the CLI release to S3 with the installer follow as the next small PRs of this
  milestone.
- **M1: Sign-in.** IP rate limit on sign-in, the fake GitHub, GitHub web flow, sessions, `dojo login` device flow, CLI
  tokens, `/v1/me`, age and terms, S1 and S2 minimal, CLI telemetry with its 12 month cleanup,
  the consent banner and the analytics adapter. The operator service skeleton (section 3.7): the
  `dojo_api` and `dojo_admin` roles with their grants test, `operators`, admin sign-in with the
  fail-closed 2FA check (the fake GitHub returns the field and the `X-OAuth-Scopes` header), admin sessions, the audit table with `prune_admin_audit()` and its job,
  `dojo-admin bootstrap`, the 404 edge test, `delete_learner` (S1) with the `email_outbox` table it queues E8 into
  (an E8 row and its address wait unsent until the template lands in M9; there are no learners
  before launch). Its tombstone step is added with the exam tables in M6a and its teardown step in M6b (section 3.13, R46, R66). `mark_email_sent` lands with
  the first email in M3; `publish_attempt`, `void_attempt`
  and the attempt triggers land with the exam tables in M6a, `admin_publish_attempt` and `resolve_appeal` in M6b, `trip_ai_cap()` in
  M7.
- **M2: Tickets on local labs, mirrored on the web.** The contracts are in section 3.8. Catalog
  sync and bundles (`catalog_items` only; `catalog_secrets` waits for M7), CLI verb changes
  (`ssh`, `stop`, `status`, `check` events; `dojo start` fetches its bundle with the CLI token, and a cached bundle starts logged out), `ticket_progress`,
  SSE, Today, Path, ticket page, written hints, public pages P1 to P4 (P1 install line marked coming soon, no FAQ
  on P2 yet) and LG1 as a `noindex` draft. A learner with no chosen path gets the
  only available one until O0 lands in M3. `dojo check` reports a pass without a signed commit
  (it comes with the practice repo in M3) and `dojo hint` prints the L3 URL until M7. Operator A2
  learner lookup (searches and views write `admin_audit` rows) with suspend, unsuspend
  and delete (the E8 row is queued now and sent once its template lands in M9; void comes with the exam tables in M6a, comps with M8's
  entitlements).
- **M3: Onboarding.** The contracts are in section 3.9. O0 with the waitlist, O1 to O5, `dojo doctor`
  verifying the O4 steps and reporting, AGENTS.md and `dojo mcp`, E1 over SMTP (Mailpit locally; SES
  is the same adapter configured in M0b), first-run Today, the report form, and the signed commit on
  a pass (`dojo check` commits and pushes it in the local clone of the practice repo, and the API
  verifies it on GitHub, filling `passed_commit`). PRs after the contracts (migrations 00018 to 00023,
  after the email PR's 00017): (1) path cookie, `chosen_path_id`, waitlist; (2) `GET /v1/onboarding`
  and the SSE `login` event (the answer carries the O0 and O2 slice only: `next_step`, `env`,
  `public_origin`, `path`, `cli_connected`, `agents_md`, `first_ticket`); (3) doctor ids, `doctor.run`,
  `doctor_results`, the fake GitHub reads, `checks` and the `o3` and `o4` steps in `next_step`,
  `github_id` on `GET /v1/me`, the `doctor.Result` `ID` and `Group` change; (4) the GitHub checks,
  confirmations, `hosted_default` and its field in `GET /v1/onboarding`; (5) signed commit, `ticket.commit` and
  the verifier; (6) mentor files and `dojo mcp`; (7) the report form, its reader and the `Reply-To`
  field on `mail.Message`; (8) the E1 triggers, the email prompt, `email_source` and first-run Today.
- **M4: Between tickets.** The contracts and the PR order are in section 3.10. Writing tasks, quizzes,
  story moments and the simulated feedback round with the AI review adapter (deterministic stand-in
  locally), practice catalog, inbox and Web Push, belt marks, settings S3 and S4, PWA W1 to W5
  (migrations 00025 to 00031).
- **M5a: Runner and pool.** The contracts and the PR order are in section 3.11. The lab image (a
  Dockerfile), the runner, mTLS to the API, the `Backend` interface with the container backend only,
  warm pool, machine lifecycle and lifetime cap, machine ceilings and the queue, machine-start rate
  limits, H1 on the web and in the CLI (migrations 00032 and 00033). Hosted labs stay closed to
  learners (`hosted_labs_open` false) until M5b. The `ec2` backend, the Packer AMI and the first
  isolation test on EC2 are M0b.
- **M5b: Gateway and browser terminal.** The contracts and the PR order are in section 3.12. SSH gateway, the browser terminal, `dojo ssh` and
  `dojo check` on hosted labs, `hosted_sessions` and idle stop, opening `hosted_labs_open`, free hours, Supporter fair-use caps in the quota, `dojo status
  --quota` and E4. Operator A3 system switches (the machine ceilings and caps start here). Migrations 00034 to 00036.
- **M6a: Exam clock and results.** The contracts and the PR order are in section 3.13. Exam content
  with variants and a fixture exam, preflight, exam machines with reserved slots, work-day screens and
  states, server clock and sweeper, pause, answer autosave, submit, defend, a scoring seam with a
  deterministic stand-in, results published through `publish_attempt` (`pass_review_required` is
  seeded on everywhere; the dev stack turns it off with `make flag` until A1 lands in M6b), operator A2
  void, role passes, E2 and E3, R4, track record R5 with the token share link (migrations 00037 to
  00041).
- **M6b: Checker, rubric and review queue.** The contracts, the spike and the PR order are in section 3.14
  (the spike proved the local checker: seven state volumes, a stopped machine, a one-use read-only checker
  over SSH, systemd under Docker Desktop; kernel mount chosen over userspace reading, R74). The checker
  and disk reading with declarative `checks/`, the `checker` scorer with rubric reviews, defend from the
  diff, passes pending with `pass_review_required` on, the review queue (A1) with `override_item`,
  `admin_publish_attempt` and `resolve_appeal`, appeals with the corrected E2, evidence disks and
  `teardown_jobs`, the exam spend alarm's local part (the AWS Budget is M0b), the content harness, and the
  end-to-end exam run with escape attempts (migrations 00045 to 00049).
- **M7: AI hint button.** The hint endpoint on the Bedrock adapter from M4, `dojo hint`, caps (20
  a day, EUR 50 a month), the budget alarm, the output guard with `catalog_secrets` (the table and
  its deploy-time load arrive here; nothing reads the patterns before).
- **M8: Money.** Stripe Checkout and Portal, signed webhooks, Supporter, packs, P6, E5 and E6, plan
  entitlements, operator A2 comps, in Stripe test mode until the tax decision and the GDPR review for 14 to 17 year
  olds are done; live charges switch on only after both. Exams stay free and equal on every plan.
- **M9: Launch.** Create `pro`, size the warm pool, domain and email, SES production access, legal
  text (LG1 leaves draft and `noindex` after the review), the P2 FAQ, live Stripe keys, a11y and UX fixes, E7 and E8, the first school. Launch checklist (phase 6).

M7 and M8 can swap; M5a and M5b must precede M6b.

**Order decided 2026-11-20:** everything is built and tested on the local stack first. M0b and
every AWS step that hangs off it (ECS, RDS, `pre`, the CLI installer on S3, the Packer AMI, the EC2
backend and its first isolation test (moved out of M5a), the exam spend alarm in M6b, Bedrock and SES region checks) run
after M8 and before M9. Until then M5a and M6b use the container backend, M7 uses the local AI
stand-in and M3 sends email through Mailpit. The order is M0a, M1 to M8 on the local stack, M0b,
M9.
