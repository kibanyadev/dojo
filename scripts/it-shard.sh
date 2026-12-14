#!/usr/bin/env bash
# Splits one package's integration tests across CI shards.
#   it-shard.sh list PKG            every top-level test name of PKG (integration tag), once each
#   it-shard.sh regex PKG I N       the -run regexp for shard I of N
#   it-shard.sh check PKG N         go test -list per shard: disjoint, union is the full list, timings match
#   it-shard.sh packages PKG...     PKG... are exactly the packages that hold integration tests
#   it-shard.sh workflow FILE N     the workflow's server lanes are exactly shards 1..N of N, plus "other"
#   it-shard.sh timings             stdin: a `go test -v` log; stdout: the it-timings.txt format
# Tests are balanced greedily, slowest first, by scripts/it-timings.txt ("<pkg> <test> <seconds>", pkg without
# ./ or trailing /); a test missing from it counts DEFAULT_SECONDS, so a new test lands in a shard without any edit.
set -euo pipefail
# One locale everywhere: a comma decimal (es_ES) changes the timing sums and so the partition.
export LC_ALL=C

DEFAULT_SECONDS=0.5
here=$(cd "$(dirname "$0")" && pwd)
timings_file=${IT_TIMINGS:-$here/it-timings.txt}

key_of() { # PKG: ./internal/server/ -> internal/server
	local k=${1#./}
	printf '%s\n' "${k%/}"
}

go_pkg() { printf './%s\n' "$(key_of "$1")"; }

list_tests() { # PKG [REGEX]: sorted unique names
	local out
	out=$(go test -tags integration -count=1 -list "${2:-.}" "$(go_pkg "$1")")
	printf '%s\n' "$out" | grep -Ev '^(ok|\?|FAIL|---)[[:space:]]|^$' | LC_ALL=C sort -u
}

assign() { # PKG N: prints "<shard> <test>" for every test
	local key n=$2
	key=$(key_of "$1")
	list_tests "$1" | awk -v pkg="$key" -v def="$DEFAULT_SECONDS" -v tf="$timings_file" '
		BEGIN { while ((getline line < tf) > 0) { split(line, f, " "); if (f[1] == pkg) t[f[2]] = f[3] } }
		{ d = ($1 in t) ? t[$1] : def; printf "%012.3f %s\n", d, $1 }' |
		LC_ALL=C sort -k1,1r -k2,2 |
		awk -v n="$n" '
			BEGIN { for (i = 1; i <= n; i++) load[i] = 0 }
			{ best = 1; for (i = 2; i <= n; i++) if (load[i] < load[best]) best = i
			  load[best] += $1; print best, $2 }'
}

cmd=${1:-}
case $cmd in
list)
	list_tests "$2"
	;;
regex)
	pkg=$2 i=$3 n=$4
	names=$(assign "$pkg" "$n" | awk -v i="$i" '$1 == i { printf "%s%s", sep, $2; sep = "|" }')
	[ -n "$names" ] || { echo "it-shard: shard $i/$n of $pkg has no tests" >&2; exit 1; }
	printf '^(%s)$\n' "$names"
	;;
check)
	pkg=$2 n=$3
	key=$(key_of "$pkg")
	all=$(list_tests "$pkg")
	[ -n "$all" ] || { echo "it-shard: no tests listed for $pkg" >&2; exit 1; }
	matched=$(printf '%s\n' "$all" | awk -v pkg="$key" -v tf="$timings_file" '
		BEGIN { while ((getline line < tf) > 0) { split(line, f, " "); if (f[1] == pkg) t[f[2]] = 1 } }
		($1 in t) { c++ } END { print c + 0 }')
	if [ "$matched" -eq 0 ]; then
		echo "it-shard: no entry of $timings_file matches a test of $key (wrong package key, or stale timings)" >&2
		exit 1
	fi
	assigned=$(assign "$pkg" "$n")
	union=""
	for i in $(seq 1 "$n"); do
		re=$("$0" regex "$pkg" "$i" "$n")
		got=$(list_tests "$pkg" "$re")
		union=$(printf '%s\n%s' "$union" "$got")
		secs=$(printf '%s\n' "$assigned" | awk -v i="$i" -v pkg="$key" -v def="$DEFAULT_SECONDS" -v tf="$timings_file" '
			BEGIN { while ((getline line < tf) > 0) { split(line, f, " "); if (f[1] == pkg) t[f[2]] = f[3] } }
			$1 == i { s += ($2 in t) ? t[$2] : def } END { printf "%.0f", s }')
		echo "shard $i/$n: $(printf '%s\n' "$got" | grep -c .) tests, ~${secs}s"
	done
	union=$(printf '%s\n' "$union" | grep . | LC_ALL=C sort)
	dups=$(printf '%s\n' "$union" | uniq -d)
	if [ -n "$dups" ]; then
		echo "it-shard: tests run by more than one shard of $pkg:" >&2
		printf '%s\n' "$dups" >&2
		exit 1
	fi
	if [ "$union" != "$all" ]; then
		echo "it-shard: the shards of $pkg miss tests:" >&2
		diff <(printf '%s\n' "$all") <(printf '%s\n' "$union") >&2 || true
		exit 1
	fi
	echo "ok: $(printf '%s\n' "$all" | wc -l | tr -d ' ') tests, each in exactly one of $n shards"
	;;
packages)
	shift
	# A package holds integration tests when the tag changes the set of test files it compiles.
	fmt='{{.ImportPath}} {{.TestGoFiles}} {{.XTestGoFiles}}'
	with=$(go list -tags integration -f "$fmt" ./... | LC_ALL=C sort)
	without=$(go list -f "$fmt" ./... | LC_ALL=C sort)
	found=$({ diff <(printf '%s\n' "$without") <(printf '%s\n' "$with") || true; } | sed -n 's/^> \([^ ]*\) .*/\1/p' | LC_ALL=C sort)
	given=$(go list -tags integration "$@" | LC_ALL=C sort)
	if [ "$found" != "$given" ]; then
		echo "it-shard: the Makefile integration packages differ from the packages with integration tests:" >&2
		diff <(printf '%s\n' "$given") <(printf '%s\n' "$found") >&2 || true
		exit 1
	fi
	echo "ok: $(printf '%s\n' "$found" | wc -l | tr -d ' ') integration packages, all accounted for in the Makefile"
	;;
workflow)
	file=$2 n=$3
	want=$(seq 1 "$n" | awk -v n="$n" '{ print $1 "/" n }')
	got=$(sed -n "s/^ *shard: \([0-9][0-9]*\/[0-9][0-9]*\)\$/\1/p" "$file" | LC_ALL=C sort)
	if [ "$got" != "$(printf '%s\n' "$want" | LC_ALL=C sort)" ]; then
		echo "it-shard: $file lanes are not exactly shards 1..$n of $n:" >&2
		diff <(printf '%s\n' "$want" | LC_ALL=C sort) <(printf '%s\n' "$got") >&2 || true
		exit 1
	fi
	others=$(grep -c "^ *set: other\$" "$file" || true)
	if [ "$others" -ne 1 ]; then
		echo "it-shard: $file must have exactly one 'set: other' lane, has $others" >&2
		exit 1
	fi
	echo "ok: $file has the lanes 1/$n..$n/$n and other"
	;;
timings)
	mod=$(go list -m)
	awk -v mod="$mod" '
		/^--- PASS: / { s = $4; gsub(/[()s]/, "", s); pend[++np] = $3 " " s; next }
		/^(ok|FAIL)[ \t]/ {
			p = $2; sub("^" mod "/", "", p)
			if ($1 == "ok") for (i = 1; i <= np; i++) print p " " pend[i]
			np = 0
		}' | LC_ALL=C sort -k1,1 -k2,2
	;;
*)
	sed -n '2,8p' "$0" >&2
	exit 2
	;;
esac
