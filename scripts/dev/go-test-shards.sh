#!/bin/bash
# go-test-shards.sh runs the tests of one Go package as N processes at the same time.
#
# go test runs the tests of one package one at a time, in one process. Tests that
# change package variables or use t.Setenv cannot use t.Parallel. Separate
# processes do not share those, so this script builds the test binary once, gives
# the top-level tests to N shards in turn, and runs the shards together.
#
# Usage: scripts/dev/go-test-shards.sh [-n N] [-short] [-race] [-coverprofile FILE] <package dir>
#   -n N                the number of shards (default: the number of CPUs, 8 at most)
#   -short              run each shard with -test.short
#   -race               build the test binary with the race detector
#   -coverprofile FILE  write the package's merged coverage profile (mode: atomic,
#                       the go tool cover format) to FILE. FILE is relative to the
#                       caller's directory, not to <package dir>
#
# The exit status is 0 only when every shard passes. The output of a failed shard
# is printed in full, then the name of each failed test. With -coverprofile, the
# script merges the coverage of all shards that ran, also when a shard failed.
# Tests run in <package dir>, as with go test.
set -euo pipefail

n=$(getconf _NPROCESSORS_ONLN)
[ "$n" -gt 8 ] && n=8
short=""
race=""
cover=""
while [ $# -gt 0 ]; do
	case "$1" in
	-n) n="$2"; shift 2 ;;
	-short) short=1; shift ;;
	-race) race=1; shift ;;
	-coverprofile)
		[ $# -ge 2 ] || { echo "go-test-shards: -coverprofile needs a file" >&2; exit 2; }
		cover="$2"; shift 2
		case "$cover" in /*) ;; *) cover="$PWD/$cover" ;; esac
		;;
	-*) echo "go-test-shards: unknown flag $1" >&2; exit 2 ;;
	*) break ;;
	esac
done
if [ $# -ne 1 ] || [ ! -d "$1" ]; then
	echo "usage: $0 [-n N] [-short] [-race] [-coverprofile FILE] <package dir>" >&2
	exit 2
fi
dir=$1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

(cd "$dir" && GOWORK=off go test -c ${race:+-race} ${cover:+-cover -covermode=atomic} -o "$tmp/pkg.test" .)
if [ ! -x "$tmp/pkg.test" ]; then
	echo "go-test-shards: $dir has no test files" >&2
	exit 0
fi
# A -cover binary warns when it has no coverage dir. -test.list ignores
# -test.gocoverdir, and a test that runs the test binary again as a child
# passes it no -test.gocoverdir, so every run gets GOCOVERDIR. Without it, the
# warning gets into the child's output that a test compares. Nothing reads
# this dir: with -coverprofile, each shard sets GOCOVERDIR to its own dir, so
# the counters of a child process are merged too.
mkdir -p "$tmp/covlist"
export GOCOVERDIR="$tmp/covlist"
if ! (cd "$dir" && "$tmp/pkg.test" -test.list '.*') >"$tmp/listed"; then
	echo "go-test-shards: listing the tests of $dir failed" >&2
	exit 1
fi
grep -E '^(Test|Example|Fuzz)' "$tmp/listed" >"$tmp/all" || true
if [ ! -s "$tmp/all" ]; then
	echo "go-test-shards: $dir has no tests" >&2
	exit 0
fi
awk -v n="$n" -v out="$tmp/list." '{ print > (out ((NR - 1) % n)) }' "$tmp/all"

# Job control. Without it, a background job starts with SIGINT ignored, and its
# children inherit that: a test that sends SIGINT to a child it started then sees
# the signal ignored. set -m cannot restore SIGINT when the caller of this script
# already ignores it. With it, each shard has its own process group, so a Ctrl-C
# at the terminal does not reach the shards: the EXIT trap stops them.
set -m
pids=""
cleanup() {
	# SIGKILL, because a shard can be in a test that catches SIGTERM itself.
	for p in $pids; do
		kill -KILL -- -"$p" 2>/dev/null || true
	done
	rm -rf "$tmp"
}
trap cleanup EXIT

start=$SECONDS
i=0
while [ "$i" -lt "$n" ]; do
	if [ -s "$tmp/list.$i" ]; then
		run="^($(paste -sd'|' "$tmp/list.$i"))\$"
		(
			rc=0
			covflag=""
			if [ -n "$cover" ]; then
				# The flag is for this process. A child process reads only GOCOVERDIR.
				mkdir -p "$tmp/cov.$i"
				covflag="-test.gocoverdir=$tmp/cov.$i"
				export GOCOVERDIR="$tmp/cov.$i"
			fi
			cd "$dir" && "$tmp/pkg.test" -test.paniconexit0 -test.timeout=10m ${short:+-test.short} ${covflag:+"$covflag"} -test.run "$run" >"$tmp/out.$i" 2>&1 || rc=$?
			echo "$rc" >"$tmp/rc.$i"
		) &
		pids="$pids $!"
	fi
	i=$((i + 1))
done
wait
pids=""

covfail=0
if [ -n "$cover" ]; then
	covdirs=$(ls -d "$tmp"/cov.* | paste -sd, -)
	if ! (cd "$dir" && GOWORK=off go tool covdata textfmt -i="$covdirs" -o "$cover"); then
		echo "go-test-shards: merging the coverage of $dir failed" >&2
		covfail=1
	fi
fi

failed=0
i=0
while [ "$i" -lt "$n" ]; do
	if [ -s "$tmp/list.$i" ]; then
		rc=$(cat "$tmp/rc.$i" 2>/dev/null || echo "none")
		if [ "$rc" != 0 ]; then
			failed=1
			echo "--- shard $i failed (exit $rc):"
			cat "$tmp/out.$i" 2>/dev/null || true
		fi
	fi
	i=$((i + 1))
done
tests=$(wc -l <"$tmp/all" | tr -d ' ')
if [ "$failed" -ne 0 ]; then
	echo "FAIL	$dir	$tests tests in $n shards, $((SECONDS - start))s"
	grep -h -E '^\s*--- FAIL: ' "$tmp"/out.* || true
	exit 1
fi
[ "$covfail" -eq 0 ] || exit 1
echo "ok	$dir	$tests tests in $n shards, $((SECONDS - start))s"
