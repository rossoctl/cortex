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

# hook <file>: run the hook on a message file. When CFG is set to key=value, the
# hook's git commands see that setting, as if it were in the contributor's config.
CFG=
hook() {
	if [ -n "${CFG}" ]; then
		GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="${CFG%%=*}" GIT_CONFIG_VALUE_0="${CFG#*=}" \
			bash "${HOOK}" "$1"
	else
		bash "${HOOK}" "$1"
	fi
}

# message <text>: write a whole message (printf %b escapes), run the hook on it, and
# leave its path in MSG and its trailers in TRAILERS.
message() {
	N=$((N + 1))
	MSG="${TMP}/msg${N}"
	printf '%b' "$1" >"${MSG}"
	hook "${MSG}"
	TRAILERS=$(git interpret-trailers --parse --no-divider <"${MSG}")
}

# run <trailer lines...>: the same, for a message that ends with these trailer lines.
run() {
	text='fix: Change a thing\n\nWhy the thing changed.\n\n'
	for line in "$@"; do text="${text}${line}\n"; done
	message "${text}"
}

# hasnt <case> <line>: the trailers do not include this line.
hasnt() {
	if printf '%s\n' "${TRAILERS}" | grep -Fxq -- "$2"; then bad "$1" "the trailer '$2' is still there"; else ok "$1"; fi
}

# keeps <case> <line>: the message has exactly this line, as a trailer or not.
keeps() {
	if grep -Fxq -- "$2" "${MSG}"; then ok "$1"; else bad "$1" "no line '$2' in the message"; fi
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
message 'fix: Change a thing\n\nIntro.\n\n---\n\nMore body.\n\nCo-authored-by: Cursor <cursoragent@cursor.com>\nSigned-off-by: Dev <dev@example.com>\n'
has "--- in the body: Cursor's line in the last block" 'Assisted-By: Cursor <cursoragent@cursor.com>'
has "--- in the body: sign-off still a trailer" 'Signed-off-by: Dev <dev@example.com>'
message 'docs: Explain the hook\n\nThe hook turns a line like this one:\nCo-authored-by: Codex <noreply@openai.com>\ninto an Assisted-By line.\n\nSigned-off-by: Dev <dev@example.com>\n'
keeps "quoted in the body: the line stays" 'Co-authored-by: Codex <noreply@openai.com>'
lacks "quoted in the body: no Assisted-By added" '^assisted-by:'
message 'docs: Explain the hook\n\nThe hook rewrites:\n\nCo-authored-by: Cursor <cursoragent@cursor.com>\n\nlike so.\n\nCo-authored-by: Cursor <cursoragent@cursor.com>\nSigned-off-by: Dev <dev@example.com>\n'
count "quoted and also a trailer: the body copy stays" 'Co-authored-by: Cursor <cursoragent@cursor.com>' 1
hasnt "quoted and also a trailer: the trailer is rewritten" 'Co-authored-by: Cursor <cursoragent@cursor.com>'
has "quoted and also a trailer: Cursor's line" 'Assisted-By: Cursor <cursoragent@cursor.com>'
run 'Made-with:' 'Co-Authored-By: Claude <noreply@anthropic.com>'
# git writes an empty trailer back as "Made-with: ", with a space after the colon.
if grep -Eq '^Made-with: ?$' "${MSG}"; then ok "empty Made-with: the line stays"; else
	bad "empty Made-with: the line stays" "no Made-with line in the message"
fi

echo "The contributor's trailer config"
CFG=trailer.ifMissing=doNothing
run 'Co-Authored-By: Claude <noreply@anthropic.com>'
has "trailer.ifMissing=doNothing: the line is still added" "${CLAUDE_LINE}"
CFG='trailer.separators=='
run 'Co-Authored-By: Claude <noreply@anthropic.com>'
keeps "trailer.separators=\"=\": the line still has a colon" "${CLAUDE_LINE}"
CFG=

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

echo "A real commit with -v, whose diff has the same line"
# `git commit -v` adds the diff below the message, and git indents each line of
# it. A diff line that holds the trailer's text must not count as a copy of it.
printf 'a\nCo-authored-by: Cursor <cursoragent@cursor.com>\nb\n' >"${REPO}/g"
g add g
g commit -q -m 'docs: Add g'
printf 'a\nCo-authored-by: Cursor <cursoragent@cursor.com>\nc\n' >"${REPO}/g"
g add g
printf 'fix: Change g\n\nBody.\n\nCo-authored-by: Cursor <cursoragent@cursor.com>\n' >"${TMP}/commit2.txt"
# GIT_EDITOR=true leaves the message as -F wrote it, so no editor opens.
(GIT_EDITOR=true && export GIT_EDITOR && g commit -q -s -v -e -F "${TMP}/commit2.txt")
TRAILERS=$(g log -1 --format='%(trailers)')
has "commit -v: Cursor's line" 'Assisted-By: Cursor <cursoragent@cursor.com>'
hasnt "commit -v: no co-author trailer" 'Co-authored-by: Cursor <cursoragent@cursor.com>'
has "commit -v: signed off" 'Signed-off-by: Dev <dev@example.com>'

printf '\n%d passed, %d failed\n' "${PASS}" "${FAIL}"
[ "${FAIL}" -eq 0 ]
