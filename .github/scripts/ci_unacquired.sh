#!/bin/sh
# ci_unacquired.sh classifies one attempt of a failed CI run by why its jobs
# failed, for ci-rerun-unacquired.yaml and main-failure-report.yaml. Both read
# it, so the report stays quiet when the rerun workflow will try again.
#
# It prints one word:
#   rerun      every failed job got no runner, and an automatic rerun is left
#   exhausted  every failed job got no runner, and no automatic rerun is left
#   failed     a job failed for a different reason, which needs a fix
#   none       no job failed or was cancelled
#
# When GitHub has no free hosted runner (macos-latest arm64 is the usual case),
# it fails the job after about 15 minutes in the queue with the annotation "The
# job was not acquired by Runner of type hosted even after multiple attempts".
#
# Usage: sh .github/scripts/ci_unacquired.sh <owner/repo> <run-id> <attempt>
# GH names the gh command (default gh), so the tests can stand one in.
set -eu

# The last attempt that gets an automatic rerun is MAX_ATTEMPT - 1: 3 automatic
# reruns are sufficient for a short capacity gap, and GitHub allows only 50
# attempts for each run.
MAX_ATTEMPT=4

[ $# -eq 3 ] || { echo "usage: ci_unacquired.sh <owner/repo> <run-id> <attempt>" >&2; exit 2; }
repo=$1 run=$2 attempt=$3
gh=${GH:-gh}

failed=$("${gh}" api --paginate "repos/${repo}/actions/runs/${run}/attempts/${attempt}/jobs?per_page=100" \
	--jq '.jobs[] | select(.conclusion == "failure" or .conclusion == "cancelled") | .id')
[ -n "${failed}" ] || { echo none; exit 0; }

for job in ${failed}; do
	# Read in full before grep, so an API error fails the script, not the match.
	# One page is enough: a miss reads as failed, which reports rather than hides.
	notes=$("${gh}" api "repos/${repo}/check-runs/${job}/annotations" --jq '.[].message')
	if ! printf '%s\n' "${notes}" | grep -q 'not acquired by Runner'; then
		echo failed
		exit 0
	fi
done

if [ "${attempt}" -lt "${MAX_ATTEMPT}" ]; then
	echo rerun
else
	echo exhausted
fi
