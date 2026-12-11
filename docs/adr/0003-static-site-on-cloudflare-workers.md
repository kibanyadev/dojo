# ADR 0003: Static marketing site on Cloudflare Workers, deployed by Workers Builds; AWS stays for the API and machines

Status: accepted, 2026-12-11; deploy mechanism revised 2026-12-12. Decided by Cesar. Replaces the
plan to serve the "coming soon" site from S3 and CloudFront in M0b.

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
   The custom domain stays in `wrangler.jsonc` (`routes` with `custom_domain: true`): Cloudflare's
   Workers Builds documentation names the repository's Wrangler file as the source of truth for
   routes and custom domains, so the binding is reviewed in a PR and not clicked in a dashboard.
2. **How it deploys: Workers Builds.** Cloudflare's Git integration builds and deploys on every
   push to `main`. No Cloudflare token or secret exists in GitHub, and no GitHub Actions workflow
   deploys the site. It is the same pattern as the other Kibanya and personal sites. The build
   and deploy settings live in the Cloudflare dashboard (they are not stored in the repo, per the
   Workers Builds docs) and are:
   - Root directory: `web`.
   - Build command: `pnpm install --frozen-lockfile && pnpm run build:pro`.
   - Deploy command: `pnpm exec wrangler deploy`, so the pinned Wrangler `4.171.0` runs, not a
     fresh `npx` download.
   - Production branch: `main`. Non-production branch builds are off.
3. **The production build is in the repo.** `pnpm run build:pro` (`web/scripts/build-pro.sh`)
   builds with `PUBLIC_APP_OPEN=false` and `PUBLIC_ORIGIN=https://stackdojo.dev`, fails if `dist`
   still has `href="/app` (`grep` exit 0 fails, 1 passes, 2 or more is a tool error and fails),
   and writes `dist/version.txt` from `WORKERS_CI_COMMIT_SHA`, falling back to `git rev-parse HEAD`
   when run locally. No build variables need to be set in the dashboard.
4. **Public calls to action say "Coming soon".** No date, no waitlist, no email capture. The flag
   `PUBLIC_APP_OPEN` itself lands in a separate PR that merges first; until it does, `build:pro`
   fails by design, which is the guard.
5. **Toolchain.** `web/.nvmrc` pins the Node major (`24`), as the other Cloudflare sites do, and
   `engines` accepts any 24.x; Workers Builds reads `.nvmrc` and uses its preinstalled 24 release.
   pnpm comes from the exact `packageManager` field (`pnpm@12.14.0`, through Corepack).
   `.npmrc` keeps `engine-strict=true`, so an install on another major fails. The production
   container image keeps its own exact Node pin in the `Dockerfile`.
6. **`www`.** `www.stackdojo.dev` redirects to the apex with a Cloudflare zone Single Redirect rule
   (301, `https://stackdojo.dev` plus path and query), set in the dashboard. It needs a proxied DNS
   record for `www` (a placeholder `AAAA 100::`, proxied). This is state outside the repo,
   accepted for one rule; revisit with Terraform when there are more Cloudflare resources.
7. **Wrangler is an exact-pinned devDependency** (`4.171.0`, published 2026-12-03, which satisfies
   the 7-day cooldown). It is in the lockfile and covered by `--frozen-lockfile`, `pnpm audit` and
   OSV. The cost is about 100 more packages, including the `workerd` binary (about 40 MB). The
   install scripts of `esbuild` and `workerd` stay disabled in `allowBuilds`.
8. **Security headers** come from `web/public/_headers`.
9. **Unchanged.** The API, database, runner, machines, installer and binaries stay on AWS as
   `docs/technical-design.md` describes. The AWS Activate application uses the public site at
   `stackdojo.dev`.

## Why Workers Builds and not a GitHub Actions deploy

- No deploy credential in GitHub. The first design held `CLOUDFLARE_API_TOKEN` in a GitHub
  environment and needed a preflight against hostname takeover, a minimal-permission token
  analysis and a smoke test. Workers Builds uses a token Cloudflare creates and keeps inside its
  own account, so none of that surface exists in this repo.
- Same pattern as the other Kibanya and personal sites, so one way to operate them.
- Less workflow code to maintain: one script in the repo instead of a 140-line workflow and a
  preflight script.

## What is lost

- Harden Runner (egress control) and the SHA-pinned action review for the deploy step. The build
  runs in Cloudflare's build image, outside our audit tooling (`CI: zizmor`, actionlint).
- The in-pipeline smoke test. After the first deploy and after any deploy that matters, check by
  hand:
  - `curl -s https://stackdojo.dev/version.txt` returns the SHA of the merged commit.
  - `curl -sI https://www.stackdojo.dev/some/path?x=1` answers `301` with
    `location: https://stackdojo.dev/some/path?x=1`.
  - `curl -s https://stackdojo.dev/ | grep -c 'href="/app'` prints `0`.
- A required status check for the deploy: Workers Builds posts its own check on commits, but a
  failed deploy does not block merges. Watch the Workers Builds history after a merge to `main`.
- Deploys run on every push to `main`, including ones that do not touch `web/`, unless a path
  filter is set in the trigger (Cloudflare's build watch paths). Redeploying identical assets is
  harmless.

## Consequences

- **Merge order.** The PR that adds the `PUBLIC_APP_OPEN` flag must land before this one, and the
  Workers Builds connection is made only after both are on `main`. Connecting earlier makes the
  build fail on the `/app` guard.
- **Hostname takeover.** Wrangler, run non-interactively, can take over a custom-domain hostname
  that another Worker or a DNS record already holds. Before the first deploy, check in the
  dashboard that `stackdojo.dev` has no DNS record and is not bound to another Worker. There is
  no automated guard any more.
- The site is public before any AWS account exists. M0b no longer has the S3 bucket, the
  CloudFront site origin or the `us-east-1` certificate for the site.
- Cost: Workers Free covers static assets. The `www` redirect is a zone rule and costs nothing.
- Not built: a Content-Security-Policy header, an uptime check, `404.astro` (visitors get the
  plain Cloudflare 404 for now) and PR previews.
- Rollback is a Workers deployment rollback in the dashboard (Worker `dojo-web`, Deployments), or
  a revert and a push to `main`.
- **Open question.** The technical design served the site and `/v1/*` from one CloudFront origin
  (no CORS, `SameSite` cookies). With the site on Cloudflare, the API at `/v1/*` is no longer on
  the same origin as the apex. Until the app and the API are deployed (M0b, after the site), this
  does not bite, because the site calls nothing. The origin layout for the app and API (a separate
  API host, or Cloudflare routing `/v1/*` to CloudFront) is decided when they ship and is not
  decided here.
- Reversing this (site back on S3 and CloudFront) is easy: it is a static build and one DNS
  change.
