#!/bin/sh
# Tests for scripts/hooks/commit-msg.
#
# Each case writes a commit message, runs the hook on it, and checks the result.
# The last case makes a real commit in a scratch repository, with the hook
# installed through core.hooksPath, and reads the trailers back from git.
#
# Run: sh scripts/hooks/commit-msg_test.sh
set -eu

# shellcheck disable=SC1007 # `CDPATH= cd` empties CDPATH for this one command.
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
HOOK="${SCRIPT_DIR}/commit-msg"
[ -f "${HOOK}" ] || { printf 'cannot find %s\n' "${HOOK}" >&2; exit 1; }

TMP=$(mktemp -d)
trap 'rm -rf "${TMP}"' EXIT

PASS=0
FAIL=0
N=0

ok() { PASS=$((PASS + 1)); printf '  ok   %s\n' "$1"; }
bad() { FAIL=$((FAIL + 1)); printf '  FAIL %s: %s\n' "$1" "$2"; }

CLAUDE_LINE='Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>'

# run <trailer lines...>: write a message that ends with the given trailer lines,
# run the hook on it, and leave its path in MSG and its trailers in TRAILERS.
run() {
	N=$((N + 1))
	MSG="${TMP}/msg${N}"
	{
		printf 'fix: Change a thing\n\nWhy the thing changed.\n\n'
		for line in "$@"; do printf '%s\n' "$line"; done
	} >"${MSG}"
	bash "${HOOK}" "${MSG}"
	TRAILERS=$(git interpret-trailers --parse <"${MSG}")
}

# has <case> <line>: the trailers include exactly this line.
has() {
	if printf '%s\n' "${TRAILERS}" | grep -Fxq -- "$2"; then ok "$1"; else
		bad "$1" "no trailer '$2' in: $(printf '%s' "${TRAILERS}" | tr '\n' '|')"
	fi
}

# lacks <case> <regex>: no line of the message matches the regex (case-insensitive).
lacks() {
	if grep -Eiq -- "$2" "${MSG}"; then
		bad "$1" "a line matches '$2': $(grep -Ei -- "$2" "${MSG}" | tr '\n' '|')"
	else ok "$1"; fi
}

# count <case> <line> <n>: the message has the line exactly n times.
count() {
	got=$(grep -Fxc -- "$2" "${MSG}" || true)
	if [ "${got}" = "$3" ]; then ok "$1"; else bad "$1" "'$2' appears ${got} times, want $3"; fi
}

echo "Claude Code"
run 'Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>'
has "Claude: the project's line" "${CLAUDE_LINE}"
lacks "Claude: no co-author left" '^co-authored-by:'

echo "Other tools keep their own name"
run 'Co-authored-by: Cursor <cursoragent@cursor.com>'
has "Cursor: Cursor's line" 'Assisted-By: Cursor <cursoragent@cursor.com>'
lacks "Cursor: not credited to Claude" 'claude'
run 'Co-authored-by: Codex <noreply@openai.com>'
has "Codex: Codex's line" 'Assisted-By: Codex <noreply@openai.com>'
lacks "Codex: not credited to Claude" 'claude'
run 'Co-authored-by: Copilot <223556219+Copilot@users.noreply.github.com>'
has "Copilot: Copilot's line" 'Assisted-By: Copilot <223556219+Copilot@users.noreply.github.com>'
run 'Co-authored-by: gemini-code-assist[bot] <176961590+gemini-code-assist[bot]@users.noreply.github.com>'
has "Gemini: Gemini's line" 'Assisted-By: gemini-code-assist[bot] <176961590+gemini-code-assist[bot]@users.noreply.github.com>'
run 'Co-authored-by: aider (claude-3-5-sonnet) <noreply@aider.chat>'
has "aider: aider's line, though its name says claude" 'Assisted-By: aider (claude-3-5-sonnet) <noreply@aider.chat>'
lacks "aider: not credited to Claude" 'anthropic'
run 'Made-with: Cursor'
has "Made-with: kept as Assisted-By" 'Assisted-By: Cursor'
lacks "Made-with: line removed" '^made-with:'

echo "People are left alone"
run 'Co-authored-by: Claude Dupont <claude.dupont@example.com>'
has "person named Claude: line kept" 'Co-authored-by: Claude Dupont <claude.dupont@example.com>'
lacks "person named Claude: no Assisted-By added" '^assisted-by:'
run 'Co-authored-by: Claude Dupont <claude.dupont@example.com>' \
	'Co-authored-by: Codex <noreply@openai.com>'
has "person and Codex: person kept" 'Co-authored-by: Claude Dupont <claude.dupont@example.com>'
has "person and Codex: Codex's line" 'Assisted-By: Codex <noreply@openai.com>'
lacks "person and Codex: not credited to Anthropic" 'anthropic'

echo "Trailer block"
run 'Co-Authored-By: Claude <noreply@anthropic.com>' 'Signed-off-by: Dev <dev@example.com>'
has "sign-off: still a trailer" 'Signed-off-by: Dev <dev@example.com>'
has "sign-off: Assisted-By beside it" "${CLAUDE_LINE}"
run "${CLAUDE_LINE}" 'Co-Authored-By: Claude <noreply@anthropic.com>'
count "existing line: not added twice" "${CLAUDE_LINE}" 1

echo "Nothing to rewrite"
N=$((N + 1))
MSG="${TMP}/msg${N}"
printf 'fix: Change a thing\n\nBody.\n\nSigned-off-by: Dev <dev@example.com>\n\n' >"${MSG}"
cp "${MSG}" "${MSG}.orig"
bash "${HOOK}" "${MSG}"
if cmp -s "${MSG}" "${MSG}.orig"; then ok "unchanged byte for byte"; else bad "unchanged byte for byte" "the hook changed the message"; fi

echo "A real commit"
REPO="${TMP}/repo"
HOOKS="${TMP}/hooks"
mkdir -p "${REPO}" "${HOOKS}"
cp "${HOOK}" "${HOOKS}/commit-msg"
chmod +x "${HOOKS}/commit-msg"
g() { git -C "${REPO}" -c core.hooksPath="${HOOKS}" -c user.name=Dev -c user.email=dev@example.com -c commit.gpgsign=false "$@"; }
g init -q
printf 'x\n' >"${REPO}/f"
g add f
printf 'fix: Change a thing\n\nBody.\n\nCo-authored-by: Cursor <cursoragent@cursor.com>\n# A comment that git strips.\n' >"${TMP}/commit.txt"
g commit -q -s --cleanup=strip -F "${TMP}/commit.txt"
TRAILERS=$(g log -1 --format='%(trailers)')
MSG="${TMP}/committed"
g log -1 --format='%B' >"${MSG}"
has "commit: signed off" 'Signed-off-by: Dev <dev@example.com>'
has "commit: Cursor's line" 'Assisted-By: Cursor <cursoragent@cursor.com>'
lacks "commit: no co-author" '^co-authored-by:'
lacks "commit: comment stripped" '^#'

printf '\n%d passed, %d failed\n' "${PASS}" "${FAIL}"
[ "${FAIL}" -eq 0 ]
