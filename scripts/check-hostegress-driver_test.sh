#!/bin/sh
# Tests for check-hostegress-driver.sh.
#
# Black-box: each case writes a stub binary that acts as one kind of build
# (good, dies at start, never makes the socket, bad exit on SIGTERM). The
# script runs the stub under `env -i`, so each stub calls python3 by its
# absolute path. No build.
#
# Run: sh scripts/check-hostegress-driver_test.sh
set -eu

# shellcheck disable=SC1007 # `CDPATH= cd` empties CDPATH for this one command.
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
CHECK_SH="${SCRIPT_DIR}/check-hostegress-driver.sh"

PY=$(command -v python3) || { printf 'python3 not found\n' >&2; exit 1; }
UID_WANT=$(id -u)

TMP=$(mktemp -d)
trap 'rm -rf "${TMP}"' EXIT

PASS=0
FAIL=0

ok() { PASS=$((PASS + 1)); printf '  ok   %s\n' "$1"; }
bad() { FAIL=$((FAIL + 1)); printf '  FAIL %s: %s\n' "$1" "$2"; }

# stub <name> <python>: an executable that runs <python> with python3 -I.
# <python> must not hold a single quote.
stub() {
	printf '#!/bin/sh\nexec "%s" -I -c '\''%s'\''\n' "${PY}" "$2" >"${TMP}/$1"
	chmod +x "${TMP}/$1"
}

# server <term-exit>: python that checks the moca env, listens on the control
# socket, and exits <term-exit> on SIGTERM.
server() {
	cat <<EOF
import os, signal, socket, sys
if os.environ.get("MOCA_EGRESS_CONTROL_UIDS") != "${UID_WANT}" or os.environ.get("MOCA_EGRESS_ALLOW") != "example.com:443":
    sys.exit(3)
signal.signal(signal.SIGTERM, lambda *a: os._exit($1))
s = socket.socket(socket.AF_UNIX)
s.bind(os.environ["MOCA_EGRESS_CONTROL_SOCK"])
s.listen(8)
while True:
    s.accept()[0].close()
EOF
}

# run_check [args...]: run the check. Exit status in $STATUS, stderr in $ERR.
run_check() {
	STATUS=0
	HOSTEGRESS_CHECK_TRIES=20 sh "${CHECK_SH}" "$@" >/dev/null 2>"${TMP}/err" || STATUS=$?
	ERR=$(cat "${TMP}/err")
}

expect() { # label want-status [stderr-substring...]
	label=$1
	want=$2
	shift 2
	if [ "${STATUS}" != "${want}" ]; then
		bad "${label}" "exit ${STATUS}, want ${want} (stderr: ${ERR})"
		return
	fi
	for sub in "$@"; do
		if ! printf '%s' "${ERR}" | grep -qF -- "${sub}"; then
			bad "${label}" "stderr lacks '${sub}' (stderr: ${ERR})"
			return
		fi
	done
	ok "${label}"
}

test_good_passes() {
	stub good "$(server 0)"
	run_check "${TMP}/good"
	expect test_good_passes 0
}

test_dies_fails_at_once() {
	stub dies 'print("boom"); raise SystemExit(1)'
	run_check "${TMP}/dies"
	expect test_dies_fails_at_once 1 boom "exited before"
}

test_nosock_fails_and_stops_binary() {
	stub nosock "import os, time
open(\"${TMP}/nosock.pid\", \"w\").write(str(os.getpid()))
time.sleep(60)"
	run_check "${TMP}/nosock"
	expect test_nosock_fails_and_stops_binary 1 "did not accept"
	pid=$(cat "${TMP}/nosock.pid" 2>/dev/null || true)
	if [ -z "${pid}" ]; then
		bad test_nosock_pid_gone "stub wrote no pid"
	elif kill -0 "${pid}" 2>/dev/null; then
		kill -KILL "${pid}" 2>/dev/null || true
		bad test_nosock_pid_gone "pid ${pid} still runs after the script returned"
	else
		ok test_nosock_pid_gone
	fi
}

test_badterm_fails() {
	stub badterm "$(server 2)"
	run_check "${TMP}/badterm"
	expect test_badterm_fails 1 "SIGTERM gave exit 2"
}

test_no_arg_is_usage() {
	run_check
	expect test_no_arg_is_usage 2
}

test_missing_path_is_usage() {
	run_check "${TMP}/does-not-exist"
	expect test_missing_path_is_usage 2
}

test_good_passes
test_dies_fails_at_once
test_nosock_fails_and_stops_binary
test_badterm_fails
test_no_arg_is_usage
test_missing_path_is_usage

printf '%s passed, %s failed\n' "${PASS}" "${FAIL}"
[ "${FAIL}" = 0 ]
