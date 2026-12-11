#!/usr/bin/env bash
# Fails if a hostname is bound to a Worker other than the expected one, or has a DNS record while unbound.
# Pinned wrangler overwrites both in non-interactive mode, so this is the only guard.
# Needs CLOUDFLARE_API_TOKEN (Workers Scripts read, Zone Read, DNS Read) and CLOUDFLARE_ACCOUNT_ID in the environment.
# Usage: cf-domain-preflight.sh <zone-name> <hostname>=<expected-worker> [...]
set -euo pipefail

api="${CF_API_BASE:-https://api.cloudflare.com/client/v4}"
zone_name="$1"
shift

cf() {
  curl --silent --show-error --fail-with-body --connect-timeout 10 --max-time 30 \
    --header "Authorization: Bearer ${CLOUDFLARE_API_TOKEN}" "$@"
}

zone_id=$(cf --get --data-urlencode "name=${zone_name}" "${api}/zones" | jq -er '.result[0].id')

status=0
for pair in "$@"; do
  host="${pair%%=*}"
  expected="${pair#*=}"

  services=$(cf --get --data-urlencode "hostname=${host}" "${api}/accounts/${CLOUDFLARE_ACCOUNT_ID}/workers/domains" \
    | jq -er --arg h "$host" '[.result[] | select(.hostname == $h) | .service] | join(",")')
  records=$(cf --get --data-urlencode "name=${host}" "${api}/zones/${zone_id}/dns_records" \
    | jq -er '[.result[] | "\(.type) \(.name)"] | join(",")')

  if [ -n "$services" ]; then
    if [ "$services" = "$expected" ]; then
      echo "ok: ${host} is already bound to ${expected}"
    else
      echo "FAIL: ${host} is bound to '${services}', expected '${expected}'" >&2
      status=1
    fi
  elif [ -n "$records" ]; then
    echo "FAIL: ${host} is not bound to a Worker but has DNS records (${records}); wrangler would overwrite them" >&2
    status=1
  else
    echo "ok: ${host} is free (first deploy)"
  fi
done
exit "$status"
