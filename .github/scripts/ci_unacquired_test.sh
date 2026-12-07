#!/bin/sh
# Tests for ci_unacquired.sh, against a stand-in gh. No network.
#
# Run: sh .github/scripts/ci_unacquired_test.sh
set -eu

# shellcheck disable=SC1007 # `CDPATH= cd` empties CDPATH for this one command.
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
SCRIPT="${SCRIPT_DIR}/ci_unacquired.sh"
[ -f "${SCRIPT}" ] || { printf 'cannot find %s\n' "${SCRIPT}" >&2; exit 1; }

TMP=$(mktemp -d)
trap 'rm -rf "${TMP}"' EXIT

# The stand-in answers the jobs list from $TMP/jobs and a job's annotations
# from $TMP/notes.<job id>, and fails on a job with no notes file, as an API
# error would. It ignores --jq, so the jobs file holds the filtered ids.
cat >"${TMP}/gh" <<'EOF'
#!/bin/sh
args="$*"
case "${args}" in
*/jobs\?*) cat "${FAKE}/jobs" ;;
*/check-runs/*/annotations*)
	job=${args#*check-runs/}
	cat "${FAKE}/notes.${job%%/*}"
	;;
*) exit 9 ;;
esac
EOF
chmod +x "${TMP}/gh"

PASS=0
FAIL=0

# check <label> <attempt> <want output>
check() {
	got=$(FAKE="${TMP}" GH="${TMP}/gh" sh "${SCRIPT}" owner/repo 1 "$2" 2>/dev/null) || got="exit $?"
	if [ "${got}" = "$3" ]; then
		PASS=$((PASS + 1))
		printf '  ok   %s\n' "$1"
	else
		FAIL=$((FAIL + 1))
		printf '  FAIL %s: got %s, want %s\n' "$1" "${got}" "$3"
	fi
}

unacquired='The job was not acquired by Runner of type hosted even after multiple attempts'

printf '11\n12\n' >"${TMP}/jobs"
# A real one carries a notice line beside the message.
printf '%s\nmacOS arm64 runners are at capacity\n' "${unacquired}" >"${TMP}/notes.11"
printf '%s\n' "${unacquired}" >"${TMP}/notes.12"
check unacquired_with_reruns_left 3 rerun
check unacquired_at_the_last_attempt 4 exhausted

printf 'Process completed with exit code 1.\n' >"${TMP}/notes.12"
check one_real_failure 1 failed

: >"${TMP}/notes.12"
check no_annotation_is_a_real_failure 1 failed

: >"${TMP}/jobs"
check nothing_failed 1 none

printf '13\n' >"${TMP}/jobs"
check api_error_fails 1 "exit 1"

printf '%s passed, %s failed\n' "${PASS}" "${FAIL}"
[ "${FAIL}" = 0 ]
