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
| `--session ID` | Required. Repeatable and comma-separated. An id the archive does not hold is refused. The refusal names it, and as many of the ids the archive holds as fit |
| `--since DUR` | Only calls newer than this far back: `168h` or `7d` |
| `--out FILE` | Write to a file. The file is created with mode `0600`, readable by you only on Linux and macOS. Windows does not apply the mode. An existing file is refused without `--force` |
| `--gzip` | Write the file gzip-compressed. Needs `--out`, and the name must end in `.gz` |
| `--raw` | Export the content as recorded, **without redaction**. For a file that never leaves this machine |
| `--endpoint URL` | Ask a specific proxy rather than the local one |

Lines come in order of time, then `seq`, oldest first, one session after another in the order
you named them.

The command exits 0 when the export is complete, 1 when the request failed or stopped part way,
and 2 for a usage error. A failure part way leaves every complete line valid, and the command
says so.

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
| `request` | The request body Cortex forwarded, as JSON. A body that is not JSON is a string |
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
| `capture` | Set when the content is not all here: `missing` (no capture), `missing-response` (the request only), `undecodable` (an encoding Cortex does not read) |
| `responseTruncated` | `true` when the response was captured cut short |
| `raw` | `true` when the line was exported without redaction |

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
A replay to the same provider must drop those blocks before it resends the call.

**`--raw` turns all of this off.** Each line then says `"raw": true`, and the command warns on
stderr. Use it only for a file that stays on this machine.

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
  oldest calls of a longer session are not exported. Nothing in the output says so yet.
- **Redaction is best effort**, as above. Read an export before you share it. These forms are
  known to keep an owner or a repository:
  - A repository name written again without its owner, such as a checkout's folder name, is
    kept unless it is in `redact-terms.txt`.
  - In `gh api` given as an array of arguments, a path element with a blank in it keeps its
    owner and repository.
  - In raw text that is not JSON, a Windows path after an odd number of double quotes keeps
    its owner and repository.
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

Cortex parses every parameter before it writes the first line, so a bad value is a 400, not a
cut stream. A walk that fails past its first line resets the connection, as `GET /v1/export`
does, so a cut export reaches a client as an error.

## See also

- [`session-export.md`](session-export.md): the content-free export, and the tool-call records
- [`session-api.md`](session-api.md): every endpoint
- [`session-dump.md`](session-dump.md): whole sessions as files
