# Export model calls with their content

`cortex export-content` writes a session's model calls **with their content**. One line per
model call: the request as Cortex forwarded it, the response as the upstream sent it, and a
`cortex` object with Cortex's own fields. The content is redacted by default.

It is the companion to [`cortex export`](session-export.md), not a flag on it:

| You want | Use |
|---|---|
| Tokens, latency, errors and tool time over many sessions, **without content** | [`cortex export`](session-export.md) |
| The prompts and answers of a session, to replay, benchmark or debug, **redacted** | `cortex export-content` |
| Whole sessions kept as files, from a cluster | [`session-dump.md`](session-dump.md) |

The line format is the input of Inference-Perf's wire trace converter, so an export can drive a
replay or a benchmark. Inference-Perf ignores the `cortex` object.

**Treat an export as sensitive.** Redaction removes secrets and the identities listed below,
but the export still holds what was asked and what was answered.

**What is default.** Every requested session and every model call in it is exported, and
redaction is the only change made to the content. Nothing is left out to suit a later use:
the export [labels](#labels) what someone building a dataset may want to filter (a
confidentiality marking, a client's name, an imported call, a long session), and records the
host each call went to; that filtering happens later, outside Cortex. Which sessions to export is your own choice.

- [Export a session](#export-a-session)
- [What a line contains](#what-a-line-contains)
- [The `cortex` object](#the-cortex-object)
- [Privacy](#privacy)
- [Join it with the content-free export](#join-it-with-the-content-free-export)
- [What it leaves out, and its limits](#what-it-leaves-out-and-its-limits)
- [Over HTTP](#over-http)

## Export a session

Find the session id with `GET /v1/sessions?archived=true`, as in
[Step 1 of the content-free export](session-export.md#step-1-list-the-sessions). Then:

```sh
cortex export-content --session 0a7c2f4e-1b3d-4e5f-8a9b-0c1d2e3f4a5b --out calls.jsonl
```

```
  12 lines, 1.4MB → calls.jsonl
```

The summary goes to stderr. The lines go to the file, or to stdout without `--out`.

| Flag | Meaning |
|---|---|
| `--session ID` | The sessions to export, repeatable and comma-separated, or pick them with `--choose`, `--list` or `--project`. An id the archive does not hold is refused. The refusal names it, and as many of the ids the archive holds as fit |
| `--choose` | Choose the sessions on a screen, then export them. Needs `--out` and a terminal. See [Choose the sessions](#choose-the-sessions) |
| `--list` | Print the sessions you can export, one per line, and exit. See [Choose the sessions](#choose-the-sessions) |
| `--project NAME` | Export every session of one project, its subagents' sessions included. NAME is what `--list`'s PROJECT column prints (the home folder as `~`, or `-` for the sessions with no project); the full path as recorded matches too. Like `--choose` on that project's row, without the screen |
| `--since DUR` | Only calls newer than this far back: `168h` or `7d` |
| `--timeout DUR` | Give the export request this budget instead of the built-in 20 minutes, for an export known to be bigger: `45m` or `2h`. The session list and labels check that `--project` and `--choose` run first keep their own budget |
| `--out FILE` | Write to a file. The file is created with mode `0600`, readable by you only on Linux and macOS. Windows does not apply the mode. An existing file is refused without `--force` |
| `--gzip` | Write the file gzip-compressed. Needs `--out`, and the name must end in `.gz` |
| `--raw` | Export the content as recorded, **without redaction**. For a file that never leaves this machine |
| `--request-body WHICH` | Which request body to write: `forwarded` (the default), `original` or `both`. See [The request as the client sent it](#the-request-as-the-client-sent-it) |
| `--endpoint URL` | Ask a specific proxy rather than the local one |

Lines come in order of time, then `seq`, oldest first, one session after another in the order
you named them.

The command exits 0 when the export is complete, 1 when the request failed or stopped part way,
and 2 for a usage error. When the export stops part way, because its budget ran out or the
connection broke, the file holds the whole lines that arrived before that point, and drops the
part of a line that was still arriving. The command says how many lines that is. A `--gzip`
file is then left without its gzip trailer, so every tool reports it as incomplete, and
`gzip -dc` recovers the lines it holds. On a Mac, `/usr/bin/gzip` can drop the last 64kB of a
stream without its trailer; a full inflate loses nothing (see
[Truncation, not corruption](session-export.md#truncation-not-corruption)). A failed write to
the disk is different: that file may end anywhere, and the command says so.

### Choose the sessions

```sh
cortex export-content --choose --out calls.jsonl
```

The screen lists every session the archive holds, grouped by the folder it ran in, newest
first. Each row has the session's start, its length, its model calls, its tokens and its first
prompt. A labelled session is marked `!`, with its labels (see [Labels](#labels)), so you see
them before you choose. The screen shows the content labels (a marking, a client name, an
imported or truncated session). It does not check gateways: that is left to whoever consumes
the export.

- **Nothing is chosen at first.** `space` chooses the session under the cursor, or every
  session of a project on its row; again un-chooses. `enter` shows what will be exported, `y`
  exports it, `n` goes back, and `q` leaves without exporting.
- **A subagent's session goes with the session that started it.** It is folded under that row
  and exported with it.
- **A session with no model calls is shown greyed, and cannot be chosen.**
- **`--since` and `--raw` apply as without `--choose`.** With `--since`, the calls and labels
  shown are those of the window, and the review says so. With `--raw`, the review says the file
  will be unredacted.
- **With no client names set, the screen says where to add yours**, under its header: the
  `~/.cortex` folder of the account Cortex runs as (see [Labels](#labels)). `--list` says it on
  stderr.
- **`--out` is checked before the screen opens**, so an existing file, a wrong suffix or a path
  that cannot be looked at is refused before you choose.
- **The review fits the screen and names every project.** It lists the chosen sessions, or one
  line per project when they do not fit. When even those do not fit, it shows a page of
  projects: `↑`/`↓`, `PgUp`/`PgDn`, `Home` and `End` scroll them, and a line says which are
  shown. `y` exports only once every project has been on the screen. The warnings, the totals
  and the question always show.
- **The sessions are exported from the proxy they were listed from**, even if its
  configuration changes while the screen is open.

The labels are read from the content of every session first, which can take a while on a large
archive. `--list` prints the same rows as tab-separated text, with a header, for choosing the
ids by hand:

```
SESSION  PROJECT  START  DURATION  CALLS  TOKENS  LABELS  SUBAGENTS  TITLE
```

### The request as the client sent it

A plugin can rewrite a request before Cortex forwards it, such as context-guru compacting the
messages. Cortex keeps both bodies, and `request` holds the forwarded one by default.
`--request-body` picks the other:

```sh
cortex export-content --session 0a7c2f4e-1b3d-4e5f-8a9b-0c1d2e3f4a5b --request-body both --out calls.jsonl
```

| Value | `request` holds | Also written |
|---|---|---|
| `forwarded` | The body Cortex forwarded, after every plugin. The export as without the flag | Nothing |
| `original` | The body the client sent, before any plugin | `cortex.requestRewritten` and `cortex.requestRewrittenBy` |
| `both` | The forwarded body, `null` when a plugin rewrote it to nothing | The same, and `cortex.originalRequest`, the client's body, for a call a plugin rewrote |

- **The bodies are kept whole, not per plugin.** With several plugins rewriting one request,
  the export has the body before the first and after the last, not the steps between.
- **Every body written is redacted**, the client's as the forwarded one, with the same rules
  and the same stand-ins, so one home folder reads the same in both. The labels are read from
  the bodies written: under `original` and `both`, a marking only in the client's body labels
  its call.
- **A call no plugin rewrote** is written once: with `both`, it has no `originalRequest`. A
  plugin that empties an HTTP request rewrote it, and with `both` its `request` is then
  `null`, whatever the client's body was encoded in. On a WebSocket, `SetBody(nil)` leaves
  the client's message as it was, so the call is not rewritten. `SetBody([]byte{})` sends an
  empty message and is a rewrite to nothing.
- **A call recorded without the client's body**, by a producer that sends only the forwarded
  one, is not called rewritten. With `original` it is marked `capture: "missing-original"`,
  and its `request` and `response` are `null`. With `both` it holds the forwarded body and the
  response, and says `originalRequestCapture: "missing"`.
- **A client's body Cortex cannot read** (an encoding it does not decode, or one cut short)
  is not lost with the rest. With `both` the forwarded body and the response are written, and
  the line says `originalRequestCapture: "undecodable"`. With `original` the line is withheld
  as `capture: "undecodable"`, since its `request` is that body.
- **With `both`, a line can say both:** `capture` for the forwarded body and the response,
  `originalRequestCapture` for the client's body.
- **A response is the upstream's answer to the forwarded request.** A plugin that rewrites the
  response or calls the model again does so after the capture, and the export does not show it.
- **`--choose`, `--list` and `--raw` apply as with the default.** The screen and the list label
  the bodies the export would write.
- **A Cortex older than the flag** ignores it. The command checks that the proxy wrote the body
  it asked for, and stops with an error when it did not.

## What a line contains

```json
{"path":"/v1/messages","request":{"model":"claude-x","messages":[…]},
 "response":"event: message_start\ndata: {…}\n\n…","status":200,
 "start_unix":1795597200.25,"total_ms":2000,"model":"claude-x",
 "headers":{"session_id":"0a7c2f4e-1b3d-4e5f-8a9b-0c1d2e3f4a5b"},"wire":"anthropic",
 "cortex":{"seq":41,"responseSeq":42,"inputTokens":12,"outputTokens":80,
           "cacheReadTokens":51200,"toolCalls":[…],"redactions":{"api_key":1}}}
```

| Key | Meaning |
|---|---|
| `path` | The request's URL path. Redacted like the content |
| `request` | The request body Cortex forwarded, as JSON, or the client's with `--request-body original`. A body that is not JSON is a string |
| `response` | A JSON response as JSON. A streamed response is the SSE text exactly as the upstream sent it, as one string, so a stream stays a stream |
| `status` | The HTTP status the client got |
| `start_unix` | When the request started, in seconds since 1970, with a fraction |
| `total_ms` | How long the whole call took, to the end of the response |
| `model` | The model the call named. Redacted like the content |
| `headers` | Only `session_id`. No other request header is exported |
| `wire` | `anthropic` for a call to `/messages`. Absent otherwise |
| `cortex` | Cortex's own fields. See below |

`request` and `response` are `null` when there is no content to show. `cortex.capture` says why
when the content was not captured. A call with no response record has no `responseSeq`, and its
`response` is usually `null` with no `capture`. A response with an empty body is `null` too,
with no `capture`.

## The `cortex` object

The keys are named as the [content-free records](session-export.md#what-a-record-carries)
name them. A number is absent when it is zero and when it was not recorded. This export does
not tell the two apart.

| Key | Meaning |
|---|---|
| `seq` | The `seq` of the call's **request** record. Always present |
| `responseSeq` | The `seq` of the call's **response** record. Absent when the call has no response record: it was aborted, or failed before one was recorded |
| `promptIndex` | The number of the human instruction the call serves, as the session API's timeline numbers its prompts (a turn's `prompt`, from 1): a prompt's tool loop, subagents and retries share it. Counted over the calls the export read, so with `since` it counts from the first prompt after it, and in a session cut at the export's limit (its newest 200,000 events) from the first prompt it kept, with the calls before that one numbered none. The session API's timeline reads at most the newest 50,000 events, so in a session longer than that the two number from different starts. Absent for a call before the first prompt, a suggestion-mode or side call, and a client whose prompts are not derived (only Claude Code's are) |
| `ttfbMs` | Time from the request to the response's headers |
| `agentRole` | `main` or `subagent`, as the content-free export says |
| `client` | The coding agent and its version, as the content-free export says |
| `inputTokens` | Prompt tokens read fresh |
| `cacheReadTokens` | Prompt tokens served from the cache |
| `cacheWriteTokens` | Prompt tokens written to the cache |
| `outputTokens` | Tokens the model generated |
| `reasoningTokens` | Reasoning tokens, where the provider reports them |
| `toolCalls` | The tool calls this call's response asked for. See below |
| `redactions` | How many values each rule replaced in this line, by category, the path, model id and tool names included. Never the values. Absent for a raw export |
| `redactedThinking` | The thinking blocks a redaction changed. See [Privacy](#privacy) |
| `originalRequest` | With `--request-body both`: the request body the client sent, when a plugin rewrote it. Redacted as `request` is |
| `originalRequestCapture` | With `--request-body both`: why `originalRequest` is absent though the client's body should be there: `missing` (not recorded) or `undecodable` (an encoding Cortex does not read) |
| `requestRewritten` | With `--request-body original` or `both`: `true` when a plugin rewrote the request, to other bytes or to nothing. Absent when the client's body was not recorded |
| `requestRewrittenBy` | With it: the plugins that rewrote the request, in order, when Cortex recorded them. Redacted as the path is, then cut at 96 bytes, with control characters dropped. At most 16 names; a name over 1 KB is left out |
| `capture` | Set when the content is not all here: `missing` (no capture), `missing-response` (the request only), `missing-original` (with `--request-body original`, the client's body was not recorded, see [above](#the-request-as-the-client-sent-it)), `undecodable` (an encoding Cortex does not read) |
| `responseTruncated` | `true` when the response was captured cut short |
| `raw` | `true` when the line was exported without redaction |
| `labels` | The label checks the call failed: `confidential-marker`, `client-name`, `imported`, `truncated`. Never what matched. Absent when none did. See [Labels](#labels) |
| `host` | The host the call was sent to, as recorded, with control characters replaced, as the content-free export gives it. **Not redacted**, in a redacted export too. Absent when none was recorded, and for an imported call. See [Labels](#labels) |

The three prompt token counts are a split, not a total. Add them for the whole prompt.

Each entry of `toolCalls`:

| Key | Meaning |
|---|---|
| `callIndex` | The call's position among the calls this response asked for, from 0 |
| `tool` | The tool's name, redacted as the body's copy of it is |
| `startedAt` | When the call began: the end of the response that asked for it. UTC |
| `durationMs` | How long until its result arrived. Absent when the call has no end, and when it took less than 1 ms. The content-free export gives `0` for the second |
| `endReason` | `result`, `background`, `ended_run`, `abandoned` or `stopped`, as in [How a call ended](session-export.md#how-a-call-ended). Empty for a call still open when the export was taken |
| `isError` | `true` when the result said it was an error. Absent otherwise, and when there was no result |

## Privacy

Redaction is the default. It is best effort: it finds secrets by their format and by the name
they stand under, not every secret written in free text.

**Secrets become markers**, such as `[REDACTED:api_key]`. The categories are `api_key`,
`private_key`, `jwt`, `password`, `credential`, `secret_value` and `encoded_secret`. A secret
split across the events of a stream is found whole, and the stream keeps its events.

**Identities get stand-ins drawn for this export.** A new key is drawn for each export, so a
stand-in is the same everywhere in one export and different in the next one. Two exports
cannot be joined on a stand-in.

- The ids a client puts in its requests to name the person or the machine: the device id in
  Claude Code's `metadata.user_id`, and OpenAI's `user`, `safety_identifier` and
  `prompt_cache_key`. A stand-in keeps the original's shape: a UUID stays a UUID, and a hex id
  keeps its length. The account, organization and email in `metadata.user_id` are emptied. A
  session id in it is kept when it is the line's own session id, and gets a stand-in otherwise.
- The user name in home paths, for any user, the local user name, and your display name where
  it is written as a name. Each becomes `user-` and 8 hex digits, so paths keep their shape. Of
  your display name, the words of four letters or more that start with a capital letter, in any
  alphabet, are matched; in a script without capitals, such as Chinese, Japanese, Korean or
  Hebrew, the words of two letters or more. A word that is also a common word, such as Will or
  Stone, is replaced only beside the rest of your name, or in a path. A shorter word, such as
  Amy or Li, is replaced only beside the rest of your name ("Amy Lee"). `redact-names.txt` takes
  names of three letters or more, so Amy can be listed there to be matched on its own, but Li
  cannot: an entry under three letters is left out.
- The local host name, and host names under the internal domains Cortex knows and the ones you
  list. Each becomes `host-` and 8 hex digits.

**Other identities become markers:**

- Email addresses become `[REDACTED:email]`, except an agent vendor's own and no-reply ones.
- Names and terms from your lists (below) become `[REDACTED:name]` and `[REDACTED:term]`.
- Cloud project and account ids in the path and the model id become `[REDACTED:project]` and
  `[REDACTED:account]`.
- Owners and repositories on code forges become `[REDACTED:owner]` and `[REDACTED:repo]`, in
  URLs, git remotes and `gh` commands. GitHub's own pages and an agent vendor's repositories
  are kept.

The local user, host and display name are those of the account Cortex runs as. If Cortex runs
under another account, such as in a container or under `sudo`, add your own to the lists
below, in that account's `~/.cortex`.

**Lists you can add to.** The Cortex proxy reads them at each export, not the command you run. They are
four files in the `~/.cortex` of the account Cortex runs as, one entry per line:

| File | Adds |
|---|---|
| `redact-names.txt` | People's names, such as `Dana Levi` or `Levi, Dana`, and logins such as `jdoe` |
| `redact-hosts.txt` | Internal domains, such as `corp.example.com` |
| `redact-terms.txt` | Any term: a login, a codename, a customer. A line starting with `#` is a comment |
| `redact-forges.txt` | More code forge hosts, such as `ghe.corp.example` |

Only the files count: no environment variable adds to them, in the shell where you run
`cortex export-content` or in Cortex's. A list that cannot be read stops the export, so it
never runs with less redaction than you asked for.

**Personal instruction files are replaced.** The `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md`
and `MEMORY.md` files and memory files that Claude Code sent along keep their header lines, but
their content becomes filler of the same length. Cortex recognizes them in the shapes Claude
Code attaches to a request itself, in its system reminders. A replay sees the same structure
and about the same number of tokens. A file the agent reads or writes with a tool is part of
the work and is kept.

**What is kept as sent:**

- The session id, in `headers.session_id`. It is the key that joins this export with the
  content-free one. It is the value the client chose, and it can hold any text.
- Images, audio and documents. They are not read, so they are not redacted. Each one is counted
  as `skipped_binary` in `cortex.redactions`.
- Tool names, including MCP tool names, unless a rule above matches them. Each part of an MCP
  name (`mcp__server__tool`) is read on its own, so a token or an email in it is found, and the
  rest of the name is kept. The content-free export hashes an MCP name. This one does not.

**A changed thinking block no longer matches its signature.** `cortex.redactedThinking` lists
them: in the request by position, such as `messages.3.content.0`, and in the response by count.
With `--request-body both`, `originalRequest` lists those of `cortex.originalRequest`.
A replay to the same provider must drop those blocks before it resends the call.

**`--raw` turns all of this off.** Each line then says `"raw": true`, and the command warns on
stderr. Use it only for a file that stays on this machine.

## Labels

The export labels a call whose content holds a confidentiality marking or a client's name. A
label never leaves a call out. It is there for whoever builds a dataset from the export to
decide on. A session is labelled when any of its calls is, and `cortex export-content` lists the
labelled sessions when it ends.

The checks come from two lists, beside the redact lists in the `~/.cortex` of the account
Cortex runs as, one entry per line, with `#` starting a comment:

| File | Holds | Label |
|---|---|---|
| `export-markers.txt` | Confidentiality markings, as phrases, such as `Example Confidential` | `confidential-marker` |
| `export-clients.txt` | Client and customer names | `client-name` |

As with the redact lists, only the files count. Neither has a default. With no entry in a list its check is off, and `cortex export-content` says
so. A list that cannot be read stops the export.

Two labels need no list:

- `imported`: an import wrote the call (`cortex import`, from a transcript on disk), so Cortex
  never saw its traffic and records no host for it.
- `truncated`: the call's session is longer than the export reads (see
  [its limits](#what-it-leaves-out-and-its-limits)), so the session's oldest calls are not in
  the export. Every exported line of that session carries it.

**Your client names stay on your machine.** Add the clients and customers you work with to
`export-clients.txt` in the `.cortex` folder of your home folder (on Windows,
`%USERPROFILE%\.cortex\export-clients.txt`), or of the account Cortex runs as if that is another
one. One name per line, such as `Globex Holdings`, in any case. A line starting with `#` is a
comment. The file is UTF-8, or UTF-16 with a byte-order mark. Only the Cortex on this machine
reads it, at each export:

- the file and its names never leave this machine;
- the export carries only the label `client-name`, never the name that matched;
- warnings about the list do not name an entry.

A listed client's name is labelled, not replaced: to also replace it in the export, add it to
`redact-terms.txt` too.

- **The checks read the content as recorded**, before redaction. So a client's name that the
  terms list also replaces still labels its call, and a raw export is labelled as a redacted one
  is.
- **A phrase matches in any case, as whole words.** Between its words may stand any white space
  or Unicode space, a line break included, a hyphen, and light markup (`**`, `_`, `&nbsp;`, a
  short HTML tag). The text is compatibility-folded first, so a ligature or a full-width letter
  matches, and a zero-width space or soft hyphen inside a word is ignored. A phrase of two
  characters, such as a client named `HP`, matches only as written. One of one character is
  ignored.
- **JSON is also read decoded**, so a marking or a name written with escapes (`\u0026` for `&`,
  an escaped accented capital, an escaped zero-width space) still matches.
- **A streamed response is also read as its deltas joined**, so a phrase that the model sent
  across events still matches. Each choice, content block and tool call is joined on its own.
- **Not read:** images, audio and documents (a marking inside a PDF or an image), text encoded
  some other way (base64), the request's path and query, and look-alike letters from another
  script. A call whose content was not captured is not labelled for its content.

**Where a call went is recorded, not judged.** `cortex.host` is the host the call was sent to,
so whoever reads the export can check it against the gateways they accept. It is not redacted:
a host under an internal domain shows there as recorded, in a redacted export too. Within one
export, the stand-in a body gives that same host (`host-` and 8 hex digits) can therefore be
read as it. An imported call has no `cortex.host`, since Cortex never saw its traffic.

- **The host is read too**, since it ships as recorded: a host that holds a listed marking or
  client's name (`acme-prod.openai.azure.com`, with `Acme` listed) labels its call, whether or
  not the body names it, and a call whose content was not captured too.

Over HTTP, the export ends on a `Cortex-Export-Labels` trailer: JSON with `markerCheck`, `clientCheck`, `labelled` (how many sessions are labelled), `truncatedSessions`
(how many sessions are longer than the export reads; absent when none), and `sessions`, the
labels of as many of them as fit in about 3 KB, with `truncated` set when some are left out.
Every line's labels are in the export itself.

## Join it with the content-free export

The two exports describe the same calls, and they share keys:

- **A call.** `headers.session_id` and `cortex.seq` are the `sessionId` and `seq` of the call's
  request record in the content-free export. `cortex.responseSeq` is the `seq` of its response
  record.
- **A tool call.** `sessionId`, `callSeq` and `callIndex` on a content-free `toolCall` record
  are `headers.session_id`, `cortex.responseSeq` and `toolCalls[].callIndex` here. Do not join
  on the tool name: the content-free export hashes MCP names.
- **Ties.** Calls of one response share a `startedAt`. `callIndex` orders them. Never use file
  order: the content-free export writes the newest session and the newest event first, and this
  one writes the oldest first.
- **`seq` counts from 1 in each session.** Join on the session id and a `seq` together, never
  on a `seq` alone. A session created again under the same id counts from 1 again, as
  [Trap 2 of the content-free export](session-export.md#trap-2-sort-by-at-then-by-seq) says.
- **A request with no request id** (older rows, some imports) has no `responseSeq` and no
  tool calls here, though the content-free export may pair its tool calls.

`startedAt` is the same in both: the end of the response that asked for the call, not its first
byte.

Not every call here has a record there. The content-free export leaves out a call still open
when it was taken, and a session's calls past its limits. See
[How a call ended](session-export.md#how-a-call-ended) and
[A capped session says so](session-export.md#a-capped-session-says-so).

## What it leaves out, and its limits

- **Only model calls.** One line per model call. Tunnels and requests that are not model calls
  are not exported. Use `cortex export` for those.
- **Only the archive.** The export reads what Cortex wrote to disk. A call still only in memory
  is not there yet.
- **A session that asked not to be recorded** exports nothing after its opt-out. What was
  archived before it exports as usual.
- **A call recorded without its content** is a line marked in `cortex.capture`, never left out.
- **A long session.** Cortex reads at most the newest 200,000 events of one session, so the
  oldest calls of a longer session are not exported. Its lines are labelled `truncated`, and
  `cortex export-content` says how many sessions were.
- **Many listed clients or markings.** A listed phrase whose match runs into a longer word is
  tried again with each listed phrase from its start, one pass over the match per phrase. With
  hundreds of phrases and a long run of space inside a match, labelling that line is slower.
- **Redaction is best effort**, as above. Read an export before you share it. These forms are
  known to keep an owner or a repository:
  - A repository name written again without its owner, such as a checkout's folder name, is
    kept unless it is in `redact-terms.txt`.
  - In `gh api` given as an array of arguments, a path element with a blank in it keeps its
    owner and repository.
  - In raw text that is not JSON, a Windows path after an odd number of double quotes keeps
    its owner and repository.
- **An instruction file that ends like Claude Code's own sections.** Claude Code may add a date
  section (`# currentDate` and `Today's date is …`) and a relevance note (`IMPORTANT: this
  context may or may not be relevant …`) after the last file, and these are kept. A file's own
  last lines written in exactly one of those forms cannot be told apart from them, and are kept
  too: a date section when the block has no real one, and a relevance note that ends the block
  when it has no real one.
- **Only this machine can ask.** The proxy serves the content export to a caller on this
  machine only, and not through another proxy.

## Over HTTP

`GET /v1/content-export` on the [session API](session-api.md). It answers only a caller on this
machine: a loopback connection, no forwarding headers, a loopback `Host`, and no browser
`Origin`. Anything else is a 403.

| Parameter | Meaning |
|---|---|
| `session=<id>` | Required. Repeatable |
| `since=<duration>` | At most once: `168h` or `7d` |
| `format=wire` | The only format |
| `redact=none` | At most once: the content without redaction. `redact=default` is the default |
| `request_body=<which>` | At most once: `forwarded` (the default), `original` or `both`, as `--request-body` |

The answer names the request body its lines hold in a `Cortex-Request-Body` header. A Cortex
from before `request_body` sends no such header, and writes the forwarded body.

Cortex parses every parameter before it writes the first line, so a bad value is a 400, not a
cut stream. A walk that fails past its first line resets the connection, as `GET /v1/export`
does, so a cut export reaches a client as an error.

`GET /v1/content-labels` gives the labels without the content, for choosing what to export. It
answers only a caller on this machine, as the export does. `session=<id>` is repeatable, and
with none it reads every session the archive holds. `since=<duration>` counts only the calls an
export with the same `since` would hold, and `request_body=<which>` labels the bodies an export
with the same choice would write. The answer is JSON: `markerCheck` and `clientCheck`,
`requestBody` (the choice), and `sessions`, each session's `calls` (its model calls) and
`labels`. An id the archive does
not hold is a 400. It checks the content only, not the gateway a call went to: that is left to
whoever consumes the export.

## See also

- [`session-export.md`](session-export.md): the content-free export, and the tool-call records
- [`session-api.md`](session-api.md): every endpoint
- [`session-dump.md`](session-dump.md): whole sessions as files
