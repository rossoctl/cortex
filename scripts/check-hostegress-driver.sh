#!/bin/sh
# Check that a cortex binary carries the moca driver (the hostegress build).
#
# Starts the binary with moca's three variables only (`env -i`, as moca's unit
# runs it), waits for the control socket to accept a connection, then stops
# the binary with SIGTERM and requires exit 0. A build without the driver
# never makes the socket.
#
# Usage: sh scripts/check-hostegress-driver.sh <path-to-cortex>
# Exit 0 on success, 1 on a failed check, 2 on a usage error.
# HOSTEGRESS_CHECK_TRIES sets the poll budget, 0.1 s a try (default 100).
set -eu

bin=${1:-}
if [ -z "${bin}" ] || [ ! -f "${bin}" ] || [ ! -x "${bin}" ]; then
	printf 'usage: %s <path-to-executable-cortex>\n' "$0" >&2
	exit 2
fi
tries=${HOSTEGRESS_CHECK_TRIES:-100}

# /tmp, not $TMPDIR: macOS caps a Unix socket path at 104 bytes.
dir=$(mktemp -d /tmp/hostegress-check.XXXXXX)
sock="${dir}/control.sock"
pid=

cleanup() {
	if [ -n "${pid}" ] && kill -KILL "${pid}" 2>/dev/null; then
		wait "${pid}" 2>/dev/null || true
	fi
	rm -rf "${dir}"
}
trap cleanup EXIT

fail() {
	printf 'FAIL: %s\n--- %s log ---\n' "$1" "${bin}" >&2
	cat "${dir}/log" >&2 || true
	exit 1
}

env -i MOCA_EGRESS_CONTROL_SOCK="${sock}" MOCA_EGRESS_CONTROL_UIDS="$(id -u)" \
	MOCA_EGRESS_ALLOW=example.com:443 "${bin}" >"${dir}/log" 2>&1 &
pid=$!

i=0
while :; do
	if ! kill -0 "${pid}" 2>/dev/null; then
		pid=
		fail "${bin} exited before the control socket accepted"
	fi
	if python3 -I -c 'import socket,sys; s=socket.socket(socket.AF_UNIX); s.connect(sys.argv[1])' \
		"${sock}" 2>/dev/null; then
		break
	fi
	i=$((i + 1))
	[ "${i}" -lt "${tries}" ] || fail "control socket ${sock} did not accept after ${tries} tries"
	sleep 0.1
done

kill -TERM "${pid}"
i=0
while kill -0 "${pid}" 2>/dev/null; do
	i=$((i + 1))
	[ "${i}" -lt "${tries}" ] || fail "${bin} did not exit after SIGTERM"
	sleep 0.1
done
rc=0
wait "${pid}" || rc=$?
pid=
[ "${rc}" = 0 ] || fail "SIGTERM gave exit ${rc}"

printf 'ok: %s carries the moca driver\n' "${bin}"
