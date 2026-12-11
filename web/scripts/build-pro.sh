#!/bin/sh
# Production build for Workers Builds (and local rehearsal): closed build, no /app links, version.txt.
set -eu

PUBLIC_APP_OPEN=false
PUBLIC_ORIGIN=https://stackdojo.dev
export PUBLIC_APP_OPEN PUBLIC_ORIGIN

cd "$(dirname "$0")/.."

pnpm exec astro build

# grep: 0 = a match (fail), 1 = none (pass), 2 or more = tool error (fail).
rc=0
grep -rq 'href="/app' dist || rc=$?
case "$rc" in
  0) echo "build:pro: dist still links to /app; is PUBLIC_APP_OPEN read by web/?" >&2; exit 1 ;;
  1) ;;
  *) echo "build:pro: grep failed (exit $rc)" >&2; exit 1 ;;
esac

sha="${WORKERS_CI_COMMIT_SHA:-}"
[ -n "$sha" ] || sha="$(git rev-parse HEAD 2>/dev/null || echo unknown)"
printf '%s\n' "$sha" > dist/version.txt
echo "build:pro: ok, version $sha"
