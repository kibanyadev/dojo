# ADR 0003: Static marketing site on Cloudflare Workers; AWS stays for the API and machines

Status: accepted, 2026-12-11. Decided by Cesar on 2026-12-11. Replaces the plan to serve the
"coming soon" site from S3 and CloudFront in M0b.

## Context

The site in `web/` is static Astro and has to be public before the AWS Activate Founders
application, which the plan puts at the start of M0b. Waiting for S3 and CloudFront means waiting
for the AWS Organization, the accounts and OpenTofu, which are deliberately late in the plan
(`docs/plan.md`). `stackdojo.dev` is already registered at Cloudflare.

Nothing about the API, the database, the runner or the machines changes. ADR 0001 and ADR 0002
stand as written.

## Decision

1. **Where the site lives.** The static build of `web/` is served by Cloudflare Workers static
   assets: Worker `dojo-web`, configured in `web/wrangler.jsonc`, custom domain `stackdojo.dev`.
   `workers_dev` and `preview_urls` are off, so the only public address is the custom domain.
2. **Public calls to action say "Coming soon".** No date, no waitlist, no email capture. The
   deploy workflow sets the build-time flag `PUBLIC_APP_OPEN=false`. The flag itself lands in a
   separate PR.
3. **`www`.** `www.stackdojo.dev` is a custom domain of a second, tiny Worker that answers a 301
   to the apex and keeps path and query (`web/wrangler.www.jsonc`, `web/worker/www-redirect.js`).
   Rejected:
   - One Worker with `run_worker_first`: routes cannot match hostnames, and the code would run
     for every apex request.
   - A dashboard Redirect or Bulk Redirect rule: state that lives outside the repo.
   - Terraform for this one record: revisit when there are more Cloudflare resources to manage.
4. **Wrangler is an exact-pinned devDependency** (`4.171.0`, published 2026-12-03, 8 days old when chosen,
   which satisfies the 7-day cooldown), not `cloudflare/wrangler-action`. The action runs `npx` at run
   time inside a step that holds the API token. As a devDependency the whole tree is in the
   lockfile and is covered by `--frozen-lockfile`, `pnpm audit` and OSV. The cost is about 100 more
   packages (326 to 424 lockfile packages), including the `workerd` binary (about 40 MB). The install scripts of `esbuild` and
   `workerd` stay disabled in `allowBuilds`.
5. **Workflow.** `.github/workflows/web-deploy.yml`, named `Web: Deploy`. It runs on a push to
   `main` that touches `web/**`, and on `workflow_dispatch` (main only). The job is attached to the
   GitHub environment `pro`, limited by a deployment branch policy to `main`. `CLOUDFLARE_API_TOKEN`
   and `CLOUDFLARE_ACCOUNT_ID` are secrets of that environment, not repository secrets: a repository
   secret is readable by a workflow on any branch, an environment secret only by a job that passes the
   branch policy. Concurrency is set without `cancel-in-progress`, so a running deploy is never cut
   off. Steps, in order:
   - Build, then fail if the closed build still links to `/app` (`grep` exit codes 0, 1 and 2 are
     told apart, so a tool error is not read as "clean").
   - Write the commit SHA to `dist/version.txt`.
   - Preflight (`web/scripts/cf-domain-preflight.sh`, `curl` and `jq` against the Cloudflare API, no
     third-party action): fail if `stackdojo.dev` or `www.stackdojo.dev` is bound to a Worker other
     than `dojo-web` / `dojo-web-www-redirect`, or has a DNS record while bound to none.
   - Deploy both Workers.
   - Smoke test, with connect and total timeouts: `/version.txt` must return this commit's SHA, so
     stale content cannot pass, and `www` must answer `301` to the apex with path and query.
6. **Security headers** come from `web/public/_headers`.
7. **API token, minimal permissions.**
   - Account: Workers Scripts: Edit (also lists the account's Workers custom domains).
   - Zone (`stackdojo.dev` only): Workers Routes: Edit.
   - Zone (`stackdojo.dev` only): Zone: Read. Inferred; the documentation does not state it.
   - Zone (`stackdojo.dev` only): DNS: Read, for the preflight only. Read-only; no DNS Edit: a Worker
     custom domain creates its own record.

   If the first run fails creating `dojo-web`, widen only the permission the error names.
8. **Hostname takeover guard.** Wrangler, run non-interactively, sets `override_existing_origin` and
   `override_existing_dns_record` to true when attaching a custom domain, so it does not refuse a
   hostname that another Worker or a DNS record already holds: it takes it over. The preflight in
   item 5 is the only guard. It reads `GET /accounts/{account_id}/workers/domains?hostname=...`
   (fields `hostname`, `service`) and `GET /zones/{zone_id}/dns_records?name=...`. A hostname already
   bound to the expected Worker passes (redeploys); a free hostname with no DNS record passes (first
   deploy). It does not see wildcard records or records on other names.
9. **Unchanged.** The API, database, runner, machines, installer and binaries stay on AWS as
   `docs/technical-design.md` describes. The AWS Activate application uses the public site at
   `stackdojo.dev`.

## Consequences

- **Merge order.** The PR that adds the `PUBLIC_APP_OPEN` flag must land before this one: the
  `PUBLIC_APP_OPEN=false` set by the workflow only has an effect once `web/` reads it.
- The site is public before any AWS account exists, and `stackdojo.dev` is wired at the DNS
  provider that already holds it. M0b no longer has the S3 bucket, the CloudFront site origin or
  the `us-east-1` certificate for the site.
- Cost: Workers Free covers static assets. Only the `www` Worker counts as requests.
- Not built: a Content-Security-Policy header, an uptime check, `404.astro` (visitors get the
  plain Cloudflare 404 for now) and PR previews.
- Rollback is `wrangler rollback`, or a revert and a push to `main`.
- **Open question.** The technical design served the site and `/v1/*` from one CloudFront origin
  (no CORS, `SameSite` cookies). With the site on Cloudflare, the API at `/v1/*` is no longer on
  the same origin as the apex. Until the app and the API are deployed (M0b, after the site), this
  does not bite, because the site calls nothing. The origin layout for the app and API (a separate
  API host, or Cloudflare routing `/v1/*` to CloudFront) is decided when they ship and is not
  decided here.
- Reversing this (site back on S3 and CloudFront) is easy: it is a static build and one DNS
  change.
