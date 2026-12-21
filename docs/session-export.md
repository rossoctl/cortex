# Export sessions for analysis

`GET /v1/export` writes the session archive as NDJSON. One line per archived event. It is
on the [Session Events API](session-api.md). `cortex export` is the same endpoint as a
command.

A month of traffic is a file a laptop can process. 30 days measured about 12 MB on the
install used for development. The same events as full snapshots are multiple gigabytes.

Use it to post-process outside the tool. It answers questions that need a month of
records: latency percentiles, token spend per model, agent-version adoption, cache-hit
rates, tool failure rates. A live TUI cannot answer these.
[`cortex cost`](pricing.md) answers a few of them inside the tool. This endpoint is the
layer behind anything else.

Every command on this page was run against a served archive. The record counts in the
walkthrough are from a small fixture archive, so treat the figures as illustrative: they
show the shape of each answer, not a real traffic profile.

**Terms used on this page.** A **record** is one line of the export. An **event** is one
request or response that Cortex captured. One event becomes one record. The **store** is
what Cortex holds in memory. The **archive** is what Cortex has written to disk.

- [What an export contains](#what-an-export-contains)
- [Step 1: list the sessions](#step-1-list-the-sessions)
- [Step 2: export](#step-2-export)
- [Step 3: select less than everything](#step-3-select-less-than-everything)
- [Step 4: answer a question with the export](#step-4-answer-a-question-with-the-export)
- [Three traps](#three-traps)
- [When the proxy has no archive](#when-the-proxy-has-no-archive)
- [Use the export in a script](#use-the-export-in-a-script)
- [Read the refusals](#read-the-refusals)
- [What a record is](#what-a-record-is)
- [Reading rules](#reading-rules)
- [Selection](#selection)
- [`cortex export`](#cortex-export)
- [What it does not carry, and why](#what-it-does-not-carry-and-why)
- [Truncation, not corruption](#truncation-not-corruption)
- [See also](#see-also)

## What an export contains

An export carries the **shape** of your traffic. It omits the content. An export tells you
how much, how fast, how often, and to where. It cannot tell you what was said.

Cortex does record content. It holds it in the store and in the archive, and
[`session-dump.md`](session-dump.md) is how you get it. The export is the path that leaves
the content behind.

Read this section before you export. It decides whether this is the right tool.

### What a record carries

One record is one event. A record holds 37 fields. Cortex caps each label at 96 bytes, so
nearly every field is a number or a short label. `sessionId` and `requestId` are the
exceptions: see [Two fields are not short](#two-fields-are-not-short).

| Group | Fields |
|---|---|
| Identity | `sessionId`, `seq`, `requestId`, `at` |
| Destination | `host`, `requestedHost`, `httpMethod` |
| Outcome | `statusCode`, `errorKind`, `errorCode`, `finishReason` |
| Timing | `durationMs`, `ttfbMs` |
| Volume | `bytesUp`, `bytesDown` |
| Tokens | `inputTokens`, `cacheReadTokens`, `cacheWriteTokens`, `outputTokens`, `reasoningTokens`, `presentKinds` |
| Model | `model`, `requestedModel`, `servedModel`, `stream`, `streamedResponse` |
| Counts | `messageCount`, `toolCount`, `toolCallCount` |
| Caller | `client`, `agentRole` |
| Transport | `direction`, `phase`, `tunnel`, `tunnelReason`, `schema` |
| Record type | `kind` |

`client` is the coding agent Cortex recognised from the User-Agent, such as
`claude-code/2.1.270`. For proxied traffic Cortex does not copy the header's text: the
name comes from a closed list, and the version is kept only when it has the expected
shape. An event pushed to `POST /v1/ingest` is the exception — it keeps the name its
producer sent, and the export carries that name as sent.

`client` is not an authenticated client id, and `agentRole` comes from the inference
metadata. Neither one names an authenticated principal.

### Two fields are not short

`sessionId` is the value a client asserted. Cortex copies it through unchanged, up to 256
bytes. The 96-byte label cap does not apply to it. A client is therefore free to use a
sentence as its session id, and the export then carries that sentence.

`requestId` is uncapped too. Cortex mints it on live traffic, such as `a0-9e37cd`, so it
holds no client text. On an imported session it comes from the transcript, and one importer
builds it as `<session id>/<entry id>` — which repeats whatever the session id holds.

Other fields carry client text as well, but capped at 96 bytes. `model`, `requestedModel`
and `servedModel` are whatever the request body and the response named. `host` is whatever
the client connected to.

**Read these values before you share an export.** `sessionId` and `requestId` are the two
that can be long.

### What a record never carries

A record never contains the content below. Cortex does not remove it. Cortex never copies
it in. A record is an allowlist: a field must be added deliberately to appear.

- Prompts and user queries
- Model completions and reasoning text
- Tool arguments, such as a `Bash` command line
- Tool results, and tool names
- MCP parameters and results, and A2A message parts and artifacts
- Request and response bodies, and request headers
- Authenticated identity: subject, client id, agent id, scopes, SPIFFE id
- URL paths

A test holds this contract. `TestRecord_CarriesNoContent` puts 24 distinct secrets in the
content-bearing fields of an event. It then encodes the record. The test fails if any
secret reaches the encoded bytes, which fails CI.

The count above is pinned. `TestDocSecretCountMatchesAllSecrets` fails if this page
and the test disagree.

### A session that asked not to be recorded

The archive is the export's only source, so a session that sent `X-Cortex-Record: off`
exports none of its events from then on. What the archive held from before the opt-out
stays, and exports as usual. A session that asked from its first request exports no
records at all. See
[Keeping a session out of the archive](session-api.md#keeping-a-session-out-of-the-archive).

### Questions an export answers

- Token spend per model
- Latency percentiles, including time to first byte
- Cache hit rates
- Which hosts an agent reached
- Error rates and refusal rates
- Agent-version adoption
- How traffic changed across a release
- Which tools ran, how long each took, and how model time compares with tool time —
  with `--with-tool-calls`. See [Tool calls](#tool-calls).

### Questions an export cannot answer

- What a user asked
- What the model replied
- Which file a tool touched
- Why a request was made
- Who the user was
- Which command a `Bash` call ran. The name is `Bash`; the command is an argument, and
  arguments stay out permanently.

Without `--with-tool-calls` a record counts tool calls in `toolCallCount` and never names
them. That flag adds a second kind of line, one per call, carrying the name and the paired
duration. Tool names were never refused on privacy grounds — a name is low risk, unlike an
argument — but two problems had to be solved first, and both now are:

- A record is a flat list of scalars, so a name *list* would have been the first array. A
  record per call keeps every line flat.
- A name list on a response record could not carry per-tool latency, because a result
  arrives in a later request and the key that pairs the two is the tool-use id — which an
  export must not carry, since it would join a record back to a conversation. The pairing
  happens inside Cortex instead, and the records carry its answer rather than its key.

`GET /v1/sessions/{id}/timeline` still answers the same question for one session, with the
tool-use id included, for a caller inside the machine.

Two rules before you total the timeline's spans, both of which cost real accuracy:

- **A batch of parallel calls can share one window.** Calls the model issues together always
  share a *start*, because that start is the end of the response that asked for them. They
  share an *end* only when their results come back in one later request — which is the case
  that leaves them with no duration each. Measured at 14% of spans (50 of 348) on one 30-day
  archive. Charging every member of such a batch the whole window's time overcounts; read a
  shared window once per batch.
- **Exclude `lost` spans.** A span that never got an answer but provably stopped sets `end`
  equal to `start`, so it passes an `end != null` filter as a 0 ms call and drags a p50
  toward zero. A span with no `end` is still running. Filter `lost`, and drop a span with no
  `end`.

  A third kind needs no filter: a call whose agent finished the tool and then could not reach
  the model to report back — a lid closed, a VPN dropped — gets its `end` from the first failed
  dial and is **not** marked `lost`. **Keep it.** Its duration is usually the tool's rather than
  the outage's: Cortex cuts the span at that dial precisely so the outage is excluded, and
  against Claude Code's own transcripts the dial landed within a fraction of a second of the
  tool's real end. Without the cut, one 9-minute `Bash` drew as 8 hours. "Usually" because the
  cut is matched by host and not by agent, so another agent's failure can end a call that was
  still running — a subagent's long `Bash` cut where the main agent retried.

  Two things to know about that kind before you join on it. **Its result may be missing, or may
  have arrived much later** — an `end` and no `lost` does not mean a result came back, so an
  error rate or a result-size join over these spans is counting something else. And **only a
  failed dial is caught this way**: an upstream 502, or a client that hung up mid-handshake,
  leaves its outage inside the span. So a long tail can still be an outage of another kind
  rather than a slow tool.

An export is **content-free**. It is **not anonymous**. It keeps hosts, models, session
ids and timestamps. Together these show who called what, and when. Read an export before
you send it somewhere.

If you need any of the content above, use [`session-dump.md`](session-dump.md) instead.

## Step 1: list the sessions

Ask the proxy which sessions the archive holds:

```sh
curl -s 'http://127.0.0.1:47601/v1/sessions?archived=true' \
  | jq -r '.sessions[]
           | [.id, .eventCount, (.resident != false), (.title // "(untitled)")[0:50]]
           | @tsv' \
  | column -t -s $'\t'
```

```
849102c5-e59f-404c-8b2e-3dde35e052bb  412  true   please address the review comments
59046505-b6f3-43f5-a2ef-9071c9a847a2  188  false  https://github.com/rossoctl/cortex/pull/1854
0e2f9a41-7c3d-4b18-9f52-6a1e4d7b2c90  24   false  (untitled)
```

`column -t` aligns the columns. Without it `@tsv` separates the fields with tabs, and a
short event count moves the later columns out of line.

`-s $'\t'` is not optional. `column` splits on any whitespace by default, so a title with
spaces becomes several columns.

Each row is one session: its id, its event count, whether the store still holds it, and
its title.

The third column is `resident`. Test it with `!= false`, not with `// true`. In `jq` the
`//` operator treats `false` as absent, so `// true` reports every session as resident.

The values mean:

- **`true`**, or the field is absent: the store still holds this session. You can read it
  in the viewer.
- **`false`**: the store has dropped this session, and the archive supplied this row. The
  viewer no longer shows it. The export still carries it.

A `resident` session is not always in the archive yet. Cortex writes to the archive a tick
behind the store, so a session that started seconds ago can be listed here and still be
absent from the export. Give it a moment and export again.

Cortex drops a session from the store when the store reaches its session limit, or when
the session expires. The archive keeps the session after that. This is the reason to
export: the archive holds history that memory has lost.

A proxy with no archive still answers this command. It ignores `archived=true` and returns
the store's sessions, each one `resident`. Check the `archive` key to tell the two apart:

```sh
curl -s 'http://127.0.0.1:47601/v1/sessions?archived=true' | jq '.archive'
```

A reply of `null` means this proxy has no archive. The rows above then come from memory
only, and the export cannot read them. See
[When the proxy has no archive](#when-the-proxy-has-no-archive).

### Copy the id you need

`--session` takes a **session id**. It matches that id exactly. It does not match a title.
It does not match a prefix.

One exception: the flag splits its value at commas, because it accepts a comma-separated
list. So `--session task,one` asks for two sessions, `task` and `one`. To export an id that
contains a comma, call the endpoint directly. `?session=` reads the whole value as one id:

```sh
curl -s 'http://127.0.0.1:47601/v1/export?session=task%2Cone' > one.ndjson
```

A session id is the value a client asserted. It is often a UUID. It can also be a plain
word, such as `default`.

A session has no title until its events carry one: a `/rename`, a user query, or ordinary
prose. Tunnel-only traffic and utility clients therefore stay untitled. Keep those rows.
They are the ones you most need an id for.

> **A title is user content. An export is not.**
>
> Cortex derives a title from the session's own events: a `/rename`, else a user query,
> else ordinary conversation. A title therefore contains prompt text.
>
> The export excludes prompt text. The command above does not. Run it in your own
> terminal. Do not paste its output where you would paste an export.

The export carries no title. A record identifies its session by `sessionId` only. To label
a report, join the ids back to the titles yourself.

## Step 2: export

```sh
cortex export --out usage.ndjson
```

```
  7 records, 1.6kB → usage.ndjson
```

The summary goes to stderr. The records go to stdout. The two never mix, because stdout
can be the export itself:

```sh
cortex export | jq -r '.model // empty' | sort | uniq -c
```

Each record is one event, reduced to numbers and short labels:

```json
{
  "schema": 1,
  "sessionId": "today-session",
  "seq": 5,
  "requestId": "a0-9e37cd",
  "at": "2026-11-16T23:08:45.84114Z",
  "direction": "outbound",
  "phase": "response",
  "host": "api.anthropic.com",
  "httpMethod": "POST",
  "statusCode": 200,
  "durationMs": 1311,
  "ttfbMs": 402,
  "model": "claude-opus-5",
  "inputTokens": 1230,
  "outputTokens": 51,
  "messageCount": 1
}
```

This is a **response**-phase record. The model reports usage when it answers, so the token
counts and the duration arrive on the response. A request-phase record carries neither.

Its request is a separate, earlier record with the same `requestId`. Pair the two on
`requestId`, not on `seq`: `seq` counts every event in the session, so other events can
take the numbers in between.

Look at what the record does not have. The source event held this message content:
`"SECRET-PROMPT-DO-NOT-EXPORT"`. The record has `"messageCount": 1` in its place.

The command refuses to overwrite a file:

```sh
$ cortex export --out usage.ndjson
cortex export: usage.ndjson already exists; --force overwrites it
```

Add `--force` to overwrite it.

### Write it gzip-compressed

```sh
cortex export --gzip --out usage.ndjson.gz
```

```
  7 records, 1.6kB → usage.ndjson.gz (412B gzip)
```

The file holds the same records, compressed. `gzip -dc usage.ndjson.gz` writes them as
NDJSON. The summary reports both sizes: the records as written, and the file as shared.

`--gzip` needs `--out`, and the file name must end in `.gz`. The two refusals say why: a
binary stream on a terminal helps nobody, and a file name is the only thing that tells a
later reader what the bytes are. `--out x.gz` without `--gzip` is refused rather than
written as plain NDJSON under a name that says gzip. `--out x.ndjson` with `--gzip` is
refused rather than written as gzip under a name that says NDJSON.

A truncated gzip export is incomplete in a way every tool reports. Read
[Truncation, not corruption](#truncation-not-corruption) before you share one.

## Step 3: select less than everything

Select by time:

```sh
cortex export --since 7d
```

Select by session id. Get the id from
[Step 1](#copy-the-id-you-need):

```sh
cortex export --session 849102c5-e59f-404c-8b2e-3dde35e052bb
```

Select more than one session. Repeat the flag, or separate the ids with commas and no
spaces:

```sh
cortex export --session 849102c5-… --session 59046505-…
cortex export --session 849102c5-…,59046505-…
```

A space after a comma needs quotes. Without them the shell splits the list, and the second
id becomes a stray argument that the command refuses with exit 2:

```sh
cortex export --session 'a, b'     # two sessions
cortex export --session a, b       # exit 2: unexpected argument "b"
```

An id that the archive does not hold is a refusal, not an empty result. See
[Read the refusals](#read-the-refusals).

`--since` accepts a day count (`7d`, `30d`) or a Go duration (`168h`, `90m`). It measures
back from now.

`--since` selects events, not sessions:

```sh
$ cortex export --since 7d
  4 records, 1.1kB → (stdout)
```

The archive holds 7 records. One session is 8 days old, so `--since 7d` excludes it.

A session can appear in an export with fewer events than it has. Example: a session
started a month ago, and it ran again this morning. `--since 24h` carries this morning's
events from it. `--since 24h` excludes its older events.

## Tool calls

Add one record per tool call, paired with its result:

```sh
cortex export --with-tool-calls
```

Over HTTP, this is `?include=toolCalls`:

```sh
curl -s 'http://localhost:9094/v1/export?include=toolCalls'
```

The export then carries two kinds of line, and every line says which it is:

```json
{"schema":1,"kind":"event","sessionId":"45fa31b2-…","seq":2077,"at":"2026-11-05T15:52:21Z"}
{"schema":1,"kind":"toolCall","sessionId":"45fa31b2-…","startedAt":"2026-11-05T15:52:25.629885Z",
 "callSeq":2077,"resultSeq":2081,"callIndex":0,"tool":"Bash","toolSource":"builtin",
 "durationMs":473,"endReason":"result","modelMs":4279,"gapMs":812,"gapKind":"tool",
 "inputBytes":64,"resultBytes":1432,"agentRole":"main","client":"claude-code/2.1.270"}
```

Select one kind with `jq`:

```sh
cortex export --with-tool-calls | jq 'select(.kind == "toolCall")'
```

Without the flag, the output is byte-for-byte what it was before tool-call records
existed, and no line carries `kind`. An existing script keeps working unchanged. A script
that must handle both forms treats a missing `kind` as `event`.

### What a tool-call record carries

| Group | Fields |
|---|---|
| Identity | `kind`, `sessionId`, `startedAt` |
| Placement | `callSeq`, `callIndex`, `resultSeq` |
| Tool | `tool`, `toolSource` |
| Timing | `durationMs`, `endReason`, `modelMs`, `gapMs`, `gapKind` |
| Effort | `inputBytes`, `resultBytes`, `isError` |
| Batching | `parallelN`, `durationShared` |
| Context | `agentRole`, `client`, `backgrounded` |

`startedAt` is when the call began: the end of the response that asked for it. It is always
present, so every call can be placed on a timeline. The end, where there is one, is
`startedAt` plus `durationMs`.

`callSeq` is the `seq` of the response that asked, and `resultSeq` the `seq` of the request
that carried the result. Join on `sessionId` **and** one of those to reach the event records
either side — `seq` counts from 1 within each session, so it is not unique across them.
`resultSeq`
is absent when no result ever arrived.

`callIndex` is the call's position among the calls one response asked for, counting from 0.
A batch has no other order.

`durationMs` is present only when the call has an end. See
[`endReason`](#how-a-call-ended).

`modelMs` is how long the asking response took. `gapMs` is the idle interval before that
response, and `gapKind` says what the interval was. See
[Model time, tool time and idle time](#model-time-tool-time-and-idle-time).

`inputBytes` is the size of the call's arguments and `resultBytes` the size of its result.
Both are byte counts, and a size is not content: Cortex measures each string on the wire and
keeps only the number. The arguments themselves never enter the export, so `inputBytes` tells
you how much a call was asked with and never what it was asked.

Both are written even at zero. A call with no arguments reports `"inputBytes":0`, and an empty
result reports `"resultBytes":0`. An absent field means "not measured", never zero.

### A tool name is bounded, and an MCP name is hashed

`toolSource` says what kind of tool it is:

| `toolSource` | `tool` | Meaning |
|---|---|---|
| `builtin` | the name itself | A tool from the agent's own set: `Bash`, `Read`, `Edit`. |
| `mcp` | `hmac-sha256:` and a hash | An MCP tool. The name is operator-defined. |
| `unknown` | `hmac-sha256:` and a hash | Cortex cannot place the name. Treated as operator-defined. |

An MCP tool name is namespaced and chosen by whoever configured the server, so it can carry
a vendor relationship, an internal system name or a project codename —
`mcp__acme-billing-prod__refund` names a customer. Cortex hashes it under a key this
install generates once and keeps.

Two consequences:

- **The same tool carries the same label in every export from this install.** Totals per
  tool work.
- **Labels do not match across installs.** Two machines hash the same MCP name to different
  labels, so counts cannot be pooled by tool name. This is deliberate.

To make new labels, delete the key — but **restart Cortex around the deletion**, in this
order:

```sh
cortex service stop
rm ~/.cortex/sessions/export-toolname-key
cortex service start
```

[Without a service](no-service.md#restart-cortex-without-a-service), stop and start
Cortex yourself around the `rm` instead.

A running proxy holds the key in memory after its first opted-in export, so deleting the
file alone changes nothing: the next export still labels MCP tools under the old key until
the process restarts.

Old exports then no longer compare, and the old labels cannot be recovered. That is the
same property that made a keyed hash safe to ship.

`toolSource` says nothing about **where** a tool ran. A `Bash` call may run on a laptop or
in a remote sandbox; an MCP tool may be served over stdio locally or over HTTP remotely.
Cortex sees the model ask and the result arrive, so a record measures the call as the agent
saw it, transport included.

### How a call ended

`endReason` is a closed set. `durationMs` is present only for the reasons that have an end:

| `endReason` | `durationMs` | Meaning |
|---|---|---|
| `result` | yes | The result arrived. The ordinary case. |
| `background` | yes, to the acknowledgement only | The result only acknowledged a job that keeps running. The command's real duration is longer and is not here. |
| `ended_run` | no | The call ends the run by design and never gets a result. |
| `abandoned` | no | The agent moved on without the result. |
| `stopped` | no | The run was stopped while the call was open. |

A call still running when the export is taken is **not** exported at all. It has no
duration to report, and a record that appeared with one in a later export would make the
export irreproducible.

`durationMs` is absent, never zero, for a call with no end. A zero would pass a
`durationMs > 0` filter as a 0 ms call and drag a median toward zero.

`backgrounded` is `true` when the call started a background job. Count missing job time on
that field rather than on `endReason`. The job's own run is not in this export, so summed
tool time undercounts by however long such commands ran.

### Model time, tool time and idle time

Three quantities, and only one of them is inferred:

- `modelMs` is **measured**. It is the asking response's own duration.
- `durationMs` is **measured**. It is the call's paired duration.
- `gapMs` is the leftover interval before the asking response — from the end of that agent's
  previous response to the start of the request that produced this one. It contains no model
  time and no tool time of this call.

`gapKind` classifies that interval by the agent's previous response:

| `gapKind` | Meaning |
|---|---|
| `user` | The previous response asked for no tool and did not fail, or the person stopped it (such as with Esc) before its tools ran. The model waited for a person. |
| `tool` | The previous response asked for tools and did not fail, or failed after its tools ran. A tool Claude Code stops still reports a result, so that wait reads as `tool`. |
| `rateLimited` | The previous response was a 429. The agent waited out a rate limit or usage cap before its next request. |
| `failed` | The previous response failed otherwise: an error status, a denial, a cut stream, a stream that ended with no finish reason, or a Responses reply that ended `failed`. The agent waited on the failure before its next request. |
| `first` | The agent's first turn. `gapMs` is absent. |

**`gapKind` itself is absent when the export starts mid-session.** `first` means the agent's
first turn in the whole session, so Cortex writes it only when the export reaches the start of
that session. Three things stop it reaching the start: `--since`, the 50,000-event pairing
limit, and a session whose oldest segments have aged out of the archive. In those exports the
first call Cortex can see for each agent carries neither `gapMs` nor `gapKind`, because the
turn before it was never read. Absent means "not measured", not "no gap".

So a count of `first` records is a count of agents **only** in an export that starts at the
session's start.

**Do not add a `tool` gap to tool time.** The interval covers what the previous turn's calls
were doing, so it overlaps their own `durationMs`. Adding both counts the same wall clock
twice.

**`rateLimited` and `failed` gaps are not a person's time.** Leave them out of a duty cycle
built on `user` gaps. The failed response's own event record carries its status and error.
Imported transcripts record no status or error, so after an import a failure reads as `user`.
`rateLimited` covers an HTTP 429 and a WebSocket error event that maps to one; a rate limit
reported inside a 200 stream reads as `failed`. The Envoy listener cannot tell a person
stopping a stream from a cut one, so there a stopped stream reads as `failed`.

**A `user` gap needs a stated ceiling.** On one 30-day archive the same data totals 24.8 h
of user wait at a 300 s cap, 44.8 h at 1800 s, 56.8 h at 3600 s, and 539 h uncapped — a 20x
spread. The export carries the raw figure. Publish your ceiling beside any duty cycle you
derive from it.

**A `user` gap is that agent's own idleness, not the machine's.** While one agent waits for
a person, a background job or a subagent can be working. Summed `user` gaps are an upper
bound on idleness, not the figure itself.

**An approval wait reads as execution.** When a person sits on a permission prompt, that
time lands inside a `tool` gap and cannot be told from the command running. This is the
largest single error in any density figure built from this export.

**The durations use two clocks, and a sleep can count in one and not the other.** The
proxy times each event while it runs, so it reads Go's monotonic clock: `durationMs` is the
time since the request's start, and `ttfbMs` is the span from that start to the response
headers (both in `core/listener/internal/sessionevent/sessionevent.go`). A tool call's
`modelMs` is its asking response's `durationMs`, so it uses the same clock.

A tool call's `durationMs` and `gapMs` are worked out at export time. `durationMs` runs from
the asking response's end to a later timestamp read back from the archive, such as that of
the request carrying the call's result. `gapMs` runs from the end of the agent's previous
response to the asking request's archived timestamp. The archive's timestamps carry no
monotonic reading, so they are wall-clock times. A response's end is derived: its request's
archived timestamp plus its measured `durationMs` (`ResponseEnd` in
`core/session/toolpair/toolpair.go`). So on macOS and Linux, a sleep while the model was
responding moves out of `modelMs`, where the measured duration leaves it out. It lands in the
next `gapMs`, and also in the tool call's `durationMs` when that response asked for a tool.
Nothing is lost from the total, but the sleep is counted in the wrong field: a 10 s command
after a one-hour sleep mid-response reads as about 1 h 0 m 10 s of tool time. The next
`tool` gap carries the same hour, which is one more reason not to add it to tool time.

On an imported session nothing is measured. Event `durationMs` and `modelMs` are absent, and
a tool call's spans start at the response's own archived timestamp. So a sleep during an
imported response appears in no field, and the table below is about live traffic only.

When the machine sleeps or hibernates:

| Field | macOS and Linux | Windows |
|---|---|---|
| event `durationMs`, `ttfbMs`; tool-call `modelMs` | Sleep left out | Sleep counted |
| tool-call `durationMs`, `gapMs` | Sleep counted, including a sleep during the response before it | Sleep counted |

On macOS and Linux, Go's monotonic clock stops while the machine sleeps. On Windows, Go reads
the system interrupt time (`runtime/time_windows_amd64.s` in the Go source), which Windows
keeps counting through sleep and hibernation. Windows' "unbiased" interrupt time is the
variant that leaves sleep out
([Interrupt Time](https://learn.microsoft.com/en-us/windows/win32/sysinfo/interrupt-time)).
So on Windows the two clocks agree, every duration includes the sleep, and a sleep during a
response stays in that response's `modelMs`.

A sleep can land in a tool call's `durationMs` or a `gapMs` in three ways:

- **During the command.** A command that is running when the lid closes is frozen along with
  everything else, and it finishes after wake. Its `durationMs` includes the whole sleep.
- **During a wait for a person.** The sleep inflates that `user` gap.
- **During the model's response, on macOS and Linux.** The sleep moves into the next `gapMs`,
  and into the next tool call's `durationMs` when the response asked for a tool, as described
  above. So a long tool call does not always mean a long command.

Nothing in the export says that a sleep happened, so a consumer cannot subtract it. Treat a
tool call that ran for hours, and a long `user` gap, as possibly including a sleep. Check
such a call against the operating system's power log while that log still covers the period.
On macOS that log is `pmset -g log`; on Windows it is the System event log, or
`powercfg /sleepstudy` on machines that support Modern Standby. Recording sleeps is tracked
in [#2545](https://github.com/rossoctl/cortex/issues/2545).

### Two rules before you total these records

Both cost real accuracy, and neither is guessable from the field list.

**Take `modelMs` and `gapMs` once per `callSeq`.** Both belong to the asking response, not
to the call, so every record of a batch repeats them. Summing `modelMs` over records counts
one turn's inference once per call in the batch:

```sh
# Model time per session, counted once per asking response.
cortex export --with-tool-calls \
  | jq -r 'select(.kind == "toolCall") | [.sessionId, .callSeq, .modelMs] | @tsv' \
  | sort -u \
  | awk -F'\t' '{t[$1] += $3} END {for (s in t) print s, t[s]"ms"}'
```

**A batch of calls shares one measured window.** When a model asks for several calls at
once, they share a start, and they share an end when their results come back together.
`durationShared` marks such a record and `parallelN` says how many calls were in the batch.
The marker says the window is shared — not that the calls ran at the same time. Summing
their durations charges each call the whole window.

Take the **longest** duration in each batch, once, and add the unbatched calls normally:

```sh
# Tool time per session: a shared window once per batch, lone calls summed.
cortex export --with-tool-calls \
  | jq -s -r '[ .[] | select(.kind == "toolCall" and .durationMs != null) ]
      | group_by([.sessionId, .callSeq])
      | map({ sessionId: .[0].sessionId,
              ms: (if .[0].durationShared
                   then (map(.durationMs) | max)
                   else (map(.durationMs) | add) end) })
      | group_by(.sessionId)
      | map({ sessionId: .[0].sessionId, total: (map(.ms) | add) })
      | .[] | "\(.sessionId) \(.total)ms"'
```

The maximum, not any member's duration: siblings in one batch can report different
durations, because a result that arrives before its asking response finished is clamped to
the call's start. The window is the longest of them. Deduplicating rows instead — on
`sessionId`, `callSeq` and `durationMs` — keeps every distinct duration, so two siblings at
100 ms and 200 ms report 300 ms where the shared window is 200 ms.

This reads the whole stream into memory (`jq -s`). For a month of traffic, filter to one
session or a `--since` window first.

### A capped session says so

Two limits bound what one session contributes, and either one gets a marker line instead of
silence:

- **4096 tool-call records.** `dropped` counts the calls not written, against `cap`.
- **50,000 events held for pairing.** `droppedEvents` counts the session's oldest events
  that were not read, against `eventCap`. Pairing needs a session's events together, so this
  is the bound on what that costs. It matches the limit on a `/timeline` request.

```json
{"schema":1,"kind":"toolCallsTruncated","sessionId":"…","dropped":57,"cap":4096}
{"schema":1,"kind":"toolCallsTruncated","sessionId":"…","dropped":0,"cap":4096,"droppedEvents":1200,"eventCap":50000}
```

Check for either before you publish a per-session total:

```sh
cortex export --with-tool-calls | jq 'select(.kind == "toolCallsTruncated")'
```

A marker means that session's tool time is a **lower bound**, not a total. The event records
themselves are never dropped by these limits — only what the pairing holds.

The busiest session on one 30-day archive held 1,030 calls in 2,911 events, so neither limit
is normally reached.

### What a tool-call record never carries

- **The tool's arguments.** A `Bash` command line is a secret.
- **The tool's result.** `resultBytes` is its size. The text never leaves the machine.
- **The tool-use id.** It is the key Cortex pairs a call with its result by, and exporting
  it would let a record be joined back to a conversation. Join on `sessionId`, `callSeq` and
  `callIndex` instead.
- **An MCP tool's name in clear.** See above.

## Step 4: answer a question with the export

The export is NDJSON. One record per line. `jq` reads it directly.

**Count tokens per model.** The `// 0` matters — see [Three traps](#three-traps):

```sh
cortex export --since 30d \
  | jq -r 'select(.model) | [.model, (.inputTokens // 0), (.outputTokens // 0)] | @tsv' \
  | awk -F'\t' '{i[$1]+=$2; o[$1]+=$3}
                END {for (m in i) printf "%-18s in=%-8d out=%d\n", m, i[m], o[m]}'
```

```
claude-opus-5      in=4860     out=198
```

**Count requests per host:**

```sh
cortex export | jq -r '.host // empty' | sort | uniq -c | sort -rn
```

```
   4 api.anthropic.com
   3 api.openai.com
```

**Find the slow requests:**

```sh
cortex export --since 7d | jq -r '.durationMs // empty' | sort -n \
  | awk '{a[NR]=$1} END {printf "n=%d p50=%dms p95=%dms max=%dms\n",
          NR, a[int((NR-1)*0.5)+1], a[int((NR-1)*0.95)+1], a[NR]}'
```

```
n=4 p50=1237ms p95=1274ms max=1311ms
```

**p50** is the median: half the requests were faster, half slower. **p95** means 95% of
requests were faster than this value. **max** is the slowest single request.

Read the gap between p50 and p95, not either one alone. `p50=200ms p95=240ms` is a
consistent system. `p50=200ms p95=9000ms` is a system that stalls. Both can have the same
average, which is why this recipe does not report one: a single timeout moves an average
and tells you nothing about the typical request.

The command works in four steps:

- `.durationMs // empty` takes the duration and drops a record that has none. A dropped
  record is not a zero. See [Trap 1](#trap-1-an-absent-field-is-not-a-zero).
- `sort -n` sorts numerically. Plain `sort` is alphabetical, which puts `1000` before `9`.
- `a[NR]=$1` stores each value in order. `NR` is awk's line number, so the array runs from
  1 to the number of values.
- `int((NR-1)*0.95)+1` is the index of the p95 value.

That index arithmetic is awkward because the array starts at 1. For 100 values,
`int(99*0.95)+1` is index 95. Without the `+1` you read the value one place too low, and at
`n=1` you read `a[0]`, which is unset. awk prints that as `0`, so the recipe would report
`p50=0ms` with no error.

**Query it with SQL.** DuckDB reads NDJSON directly:

```sh
cortex export --since 30d --out usage.ndjson
```

```sh
duckdb -c "
  SELECT model, count(*) AS calls, sum(inputTokens) AS in_tok, median(durationMs) AS p50
  FROM read_json_auto('usage.ndjson')
  WHERE model IS NOT NULL
  GROUP BY model ORDER BY calls DESC"
```

**See every request in one session, with its token split.** This is the per-request table,
from one request and with no temporary files:

```sh
ID=849102c5-e59f-404c-8b2e-3dde35e052bb

curl -s "http://localhost:47601/v1/export?session=$ID" \
  | jq -r 'select(.phase=="response" and .inputTokens)
           | [.seq, .durationMs, .ttfbMs, .inputTokens, .cacheReadTokens,
              .cacheWriteTokens, .outputTokens, .toolCallCount]
           | map(. // "-") | @tsv' \
  | (printf 'SEQ\tMS\tTTFB\tINPUT\tCACHE_R\tCACHE_W\tOUTPUT\tTOOL_CALLS\n'; cat) \
  | column -t
```

```
SEQ  MS    TTFB  INPUT  CACHE_R  CACHE_W  OUTPUT  TOOL_CALLS
6    4500  1020  1280   191800   520      74      2
4    4250  960   1240   190900   510      67      2
2    4000  900   1200   190000   500      60      2
```

The columns are:

| Column | Field | Meaning |
|---|---|---|
| `SEQ` | `seq` | The event's position in the session. Higher is later. |
| `MS` | `durationMs` | The whole request, in milliseconds. |
| `TTFB` | `ttfbMs` | Time to the first byte of the response. `MS` − `TTFB` is the time the body took. |
| `INPUT` | `inputTokens` | Prompt tokens the model read fresh. |
| `CACHE_R` | `cacheReadTokens` | Prompt tokens served from the cache, and far cheaper. |
| `CACHE_W` | `cacheWriteTokens` | Prompt tokens written to the cache for a later turn. |
| `OUTPUT` | `outputTokens` | Tokens the model generated. |
| `TOOL_CALLS` | `toolCallCount` | Tool calls this response asked for. Their names and durations need `--with-tool-calls`. |

Two rules for reading the token columns:

- **The three prompt columns are a split, not a total.** Add `INPUT` + `CACHE_R` +
  `CACHE_W` to get the whole prompt. No field holds that sum, which stops a consumer
  counting cached tokens twice.
- **`CACHE_R` dwarfing `INPUT` is normal and good.** The rows above re-read about 190,000
  cached tokens and paid for 1,200. A low `CACHE_R` on a long conversation is the problem
  worth chasing.

Select `phase=="response"`. A request-phase record carries no token counts, because the
model reports usage on the response.

`map(. // "-")` is not cosmetic. An absent field writes an empty cell, and `column`
merges adjacent blanks, so every later value moves one column left under the wrong
header — with no error. A response with no `cacheWriteTokens` is ordinary, so this
happens on real data. `-` makes the absence visible, which is also what Trap 1 asks for.

`printf` rather than `echo -e`: under `dash`, which is `/bin/sh` on Debian and Ubuntu,
`echo -e` prints a literal `-e`.

**Do not use the timeline for token counts.** `GET /v1/sessions/{id}/timeline` carries
`outputTokens` and `liveTokens` only. It has no `inputTokens` and no cache counts. The
export has all four.

Use each endpoint for what it holds:

| You want | Use | Why |
|---|---|---|
| Token counts, latency, status | the export | It has all four token fields |
| Tool names and durations, across every session | `cortex export --with-tool-calls` | One stream, no join by hand |
| Tool spans for one session, with the tool-use id | the timeline | The export never carries that id |
| Token counts beside tool calls | the export with `--with-tool-calls` | Join on `sessionId` **and** `callSeq` to `seq` — `seq` counts from 1 per session, so it is not unique on its own |

The timeline's `tools` array holds the tool calls that each model response asked for. A
tool's `seq` is its **response's** `seq`, so join a tool to the export's
`phase=="response"` record.

A turn's `seq` is its **request's** seq, not its response's, and the two are **not
adjacent**. `seq` counts every event in the session, so tunnel rows, other hosts and the
side calls the timeline drops take the numbers in between. A join on a turn's `seq`, or on
the export's request record, finds no tool.

To get from a request record to its response, match on `requestId`. That is the stable
key, and it is what the timeline itself pairs on.

**Load it into pandas:**

```python
import pandas as pd

df = pd.read_json("usage.ndjson", lines=True)
df["at"] = pd.to_datetime(df["at"], utc=True, format="ISO8601")
# Do not fill with 0. An absent field means "not recorded", and min_count=1 keeps an
# all-absent group as NaN instead of reporting it as zero.
print(df.groupby("model")[["inputTokens", "outputTokens"]].sum(min_count=1))
```

## Three traps

Each trap gives you a wrong answer. None of them gives you an error. Read this section
before you report a number from an export.

### Trap 1: an absent field is not a zero

Cortex omits a field that it did not record. `jq` then reads it as `null`. pandas reads it
as `NaN`. Neither reads it as `0`.

Three of the seven records in this archive have no `inputTokens` field. They are not
inference calls.

This is the careless average:

```sh
$ cortex export | jq -s 'map(.inputTokens) | add / length'
694.2857142857143
```

This is the correct average:

```sh
$ cortex export | jq -s 'map(select(.inputTokens)) | (map(.inputTokens) | add) / length'
1215
```

The careless version is 43% low on this small archive. On a real archive most events are
not inference calls, so the error is larger.

A real `0` and an unrecorded field look the same in this format. To tell them apart, test
for the field instead of its value:

```sh
cortex export | jq -r 'select(has("inputTokens")) | .seq'
```

### Trap 2: sort by `at`, then by `seq`

`seq` counts from 1 within one run of a session. Cortex restarts the count at 1 if a
session is dropped and then created again under the same id. No field tells you that this
happened.

`at` alone is also not enough. A fast local proxy produces events that share a timestamp.
`seq` breaks the tie inside one session.

**Do not sort `at` as a string.** Go trims trailing zeros from the fraction. So
`…:11Z`, `…:11.8Z` and `…:11.84114Z` are the same second in the wrong byte order. A
string sort returns them backwards. That is exactly the tie `seq` exists to break.

Sort on the parsed value, and use `seq` as the tiebreak:

`at` always ends in `Z`, but the fraction width varies, and `fromdateiso8601` rejects a
fraction. Strip it for the seconds, then add it back:

```sh
cortex export \
  | jq -rs 'def ts(s): (s | sub("\\.[0-9]+Z$";"Z") | fromdateiso8601)
                      + ((s | capture("\\.(?<f>[0-9]+)Z$") | .f // "0"
                             | "0." + . | tonumber) // 0);
            sort_by(ts(.at), .seq)[]
            | [.at, (.seq|tostring), .sessionId] | @tsv'
```

```
2026-11-07T23:34:12Z           1   default
2026-11-07T23:34:12.102885Z    3   default
2026-11-07T23:34:12.8Z         2   default
```

Note the output order: `12Z`, then `12.102885Z`, then `12.8Z`. A string sort returns
these as 3, 2, 1.

### Trap 3: a session id is not a unit of work

A client can reuse one session id for as long as it likes. The id `default` can cover
weeks of unrelated work.

Two ids are not units of work at all. `default` is the shared bucket. An id starting with
`pending:` is a holding bucket: an agent's calls from before its process named a session.
`codex exec` leaves one on every run.

Exclude both when you compute a figure per session. Neither one is a session:

```sh
cortex export | jq -c 'select(.sessionId | startswith("pending:") or . == "default" | not)'
```

Keep them when you compute a total. The export does not link a bucket to the session it
named, so a bucket's calls are in the bucket only. Drop them and the total is too low.

[`session-api.md`](session-api.md#get-v1sessions) explains how the **list** links a bucket
to the session it named. That link is a property of the list, not of the export. No record
carries it.

Do not group by `sessionId` and call the result a task. The average covers unrelated work.

Cortex has no field for "one sitting" yet
([#1739](https://github.com/rossoctl/cortex/issues/1739)). Until it does, find the gaps in
`at` yourself. Each line of output below starts a new sitting:

```sh
# A gap of more than 30 minutes starts a new sitting.
cortex export --session default \
  | jq -rs 'def ts(s): (s | sub("\\.[0-9]+Z$";"Z") | fromdateiso8601)
                      + ((s | capture("\\.(?<f>[0-9]+)Z$") | .f // "0"
                             | "0." + . | tonumber) // 0);
            sort_by(ts(.at)) | . as $r | range(1; length) as $i
            | (ts($r[$i].at) - ts($r[$i-1].at)) as $gap
            | select($gap > 1800)
            | "\($r[$i].at)  gap=\(($gap/3600)|floor)h"'
```

```
2026-11-16T23:08:45.84114Z  gap=191h
```

## When the proxy has no archive

The export reads the archive on disk. It does not read the store in memory. A laptop
install has an archive. Most other deployments do not.

Ask the proxy what its archive holds:

```sh
curl -s 'http://127.0.0.1:47601/v1/sessions?archived=true' | jq '.archive'
```

```json
{
  "bytes": 493,
  "maxBytes": 2147483648,
  "retentionDays": 30
}
```

`retentionDays` is how long the archive keeps a session. `maxBytes` is its size limit.

A reply of `null` means this proxy has no archive.

An injected sidecar normally runs no archive. The endpoint then answers 404:

```sh
$ cortex export --endpoint http://127.0.0.1:9094
cortex export: /v1/export: apiclient: not found
  this proxy has no session archive, or predates /v1/export (`cortex update`); a cluster sidecar never runs one
```

The command exits 1. Over HTTP the same refusal looks like this:

```
HTTP/1.1 404 Not Found
Content-Type: application/json

{"error":"session archive not enabled"}
```

That message gives two possible causes. They need different actions:

- The proxy runs no archive. Set `session.archive.dir` to give it one.
- The proxy is older than the endpoint. Upgrade the proxy.

To get history out of a cluster that has no archive, use
[`cortex-session-dump`](session-dump.md). It reads the store in memory.

Where the sidecar does have an archive, forward the port first:

```sh
kubectl port-forward -n team1 deploy/weather-agent 9094:9094 &
```

Then export through it:

```sh
cortex export --endpoint http://127.0.0.1:9094 --since 24h --out team1.ndjson
```

If you have no `cortex` binary, call the endpoint directly:

```sh
curl -s 'http://127.0.0.1:9094/v1/export?since=24h' > team1.ndjson
curl -s 'http://127.0.0.1:9094/v1/export?session=abc&session=def' > two.ndjson
```

The session API has no authentication. Bind it to loopback, or reach it through a port
forward. Never put it behind an ingress.

## Use the export in a script

Read the exit code. It is the contract:

| Exit | Meaning | What to do |
|---|---|---|
| `0` | The export is complete. | Use the output. |
| `1` | The request failed, or the walk stopped early. | Discard the output. It is incomplete. |
| `2` | A usage error: a bad flag, an empty filter, a stray argument. | Fix the command. Nothing was requested. |

These are the measured codes:

```
  --since 7d             exit=0
  --session nope         exit=1
  --since bogus          exit=1
  --since ''             exit=2
  extra-positional       exit=2
```

**A short export always exits non-zero.** The server resets the connection if its walk
fails part way through. The client then reports a read error:

```
cortex export: unexpected EOF
  the export stopped part-way; usage.ndjson holds every complete record before it
```

Every complete record already written stays valid. You keep what arrived. You cannot
mistake it for the whole archive.

Check the exit code. Do not check that the file is non-empty:

```sh
set -euo pipefail

if ! cortex export --since 7d --out "$OUT" --force; then
  echo "export incomplete; not publishing $OUT" >&2
  exit 1
fi
```

**An empty filter is a refusal, not a wildcard.** This matters when a shell builds the
arguments:

```sh
$ WINDOW=""
$ cortex export --since "$WINDOW"
cortex export: --since needs a value, such as 168h or 7d; omit it to export every event
```

The command exits 2. It sends no request. An empty `--since` could mean "no floor", and
that reading would export the whole archive from a broken variable. `--session ""` is
refused in the same way.

To export everything, omit the flag.

A large archive takes time to walk. The command waits up to ten minutes.

## Read the refusals

**An unknown session.** The refusal names the sessions the archive does hold:

```
$ cortex export --session nope
cortex export: /v1/export?session=nope: apiclient: bad request: sessionexport: no archived session nope (archived: old-session, today-session)
```

The proxy refuses before it writes any record. A typo never creates your `--out` file. A
typo never truncates it either.

A wide archive has more ids than the refusal can carry. The refusal then lists what fits
and ends with a count of the rest. It always names at least one id.

If the refusal is too long for the command to read, the command tells you how to list the
ids instead:

```
  the proxy did not name the sessions it holds; list them with:
    curl -s 'http://127.0.0.1:47601/v1/sessions?archived=true'
```

**A malformed `--since`.** The refusal names the accepted forms:

```
$ cortex export --session today-session --since bogus
cortex export: /v1/export?session=today-session&since=bogus: apiclient: bad request: since must be a duration or Nd, e.g. 168h or 7d
```

This refusal says nothing about sessions, because `--since` is the problem.

Accepted forms are a day count (`7d`) or a Go duration (`168h`). Cortex refuses zero and
negative values. It also refuses a sign, so `+7d` is invalid.

**A malformed query.** A query that Cortex cannot decode is a 400:

```sh
$ curl -s -i 'http://127.0.0.1:47601/v1/export?session=%GG' | head -2
HTTP/1.1 400 Bad Request
Content-Type: application/json
```

Cortex never treats a broken filter as an absent filter. `cortex export` cannot produce
this error, because it escapes its own query. A hand-written `curl` can.

## What a record is

[What an export contains](#what-an-export-contains) lists every field and every exclusion.
A fully-populated record, from a real archive:

```json
{"schema":1,"sessionId":"45fa31b2-…","seq":2077,"requestId":"a0-9e37cd",
 "at":"2026-11-05T15:52:26.102885Z","direction":"outbound","phase":"response",
 "host":"litellm.cb.ete.res.ibm.com","httpMethod":"POST","statusCode":200,
 "durationMs":4279,"ttfbMs":3182,"bytesDown":3142,"client":"claude-code/2.1.270",
 "agentRole":"main","model":"rits/zai-org/glm-5-3","servedModel":"hosted_vllm/zai-org/GLM-5.3",
 "stream":true,"streamedResponse":true,"finishReason":"end_turn",
 "inputTokens":1249,"cacheReadTokens":196096,"outputTokens":49,
 "messageCount":385,"toolCount":24,"toolCallCount":11}
```

Two rules govern the field list itself.

**The field list is an allowlist.** A field added to the event does not reach an export on
its own. Someone must add it to the projection first. This is what makes the endpoint safe
to pipe off the machine that must keep the full events.

**`client` is never an authorization subject.** It is a cost-attribution key and a display
key. An external collector is where someone will treat it as identity.

## Reading rules

- **An absent number means "not recorded". It never means zero.** See
  [Trap 1](#trap-1-an-absent-field-is-not-a-zero).
- **Order by `at`, then `seq`.** The walk emits the newest session and the newest event
  first. See [Trap 2](#trap-2-sort-by-at-then-by-seq).
- **Never subtract timestamps to get a latency.** Same-instant events are common on a fast
  local proxy. Use `durationMs` for the measurement. Use `durationMs` − `ttfbMs` for the
  time the body took.
- **Token counts are the split only.** `inputTokens` is the uncached prompt. To get a
  prompt total, add `inputTokens` + `cacheReadTokens` + `cacheWriteTokens` yourself. No
  aggregate field exists, and that is deliberate. A total next to its own components makes
  the first consumer count every cached token twice.
- **No tool-result count exists.** Every request re-sends the whole conversation. A sum of
  raw tool results therefore overcounts by about 272x on real traffic. `toolCallCount` is the
  count of calls the model emitted. It is exported, and this problem does not affect it.

The doc comments on `core/sessionexport/record.go` are the full field list. They carry
these rules per field. This page is the summary.

## Selection

| Parameter | Meaning |
|---|---|
| *(none)* | Every archived session, every event |
| `?session=<id>` | Only the named sessions. Repeatable: `&session=a&session=b`. An unknown id is a 400 (see below) |
| `?since=<duration>` | Only events newer than that far back. Use `168h` (a Go duration) or `7d` (a day count) |
| `?include=toolCalls` | Also carry one record per tool call. See [Tool calls](#tool-calls) |

Cortex parses every parameter before it writes the first byte. A bad value is therefore a
real 400, not a truncated stream. A repeated `since` is also a 400.

`include` accepts only `toolCalls`. Any other value is a 400 rather than a silent ignore,
so a typo such as `?include=toolcalls` tells you rather than returning the plain stream and
looking like the feature does nothing.

An unknown `?session=` is a 400 that names the archived sessions. The list is bounded in
bytes, not in ids. This keeps the answer inside what a client reads of a 400 body, however
long the ids are. The refusal lists as many ids as fit, then a count of the rest.

`since` floors on **event time**, not on session age
([Step 3](#step-3-select-less-than-everything) has an example). Cortex skips a session that
it last touched before the floor, and does not read its segments.

## `cortex export`

The command wraps the endpoint for the shell. The parameters above become flags. The
output goes to a file or to a pipe. A summary line goes to stderr, for example
`3 records, 231B → (stdout)`. The summary never mixes into the stream.

| Flag | Meaning |
|---|---|
| `--out FILE` | Write to a file rather than stdout. An existing file is refused without `--force` |
| `--gzip` | Write the file gzip-compressed. Needs `--out`, and the name must end in `.gz` |
| `--session ID` | Repeatable and comma-separated: `--session a --session b` or `--session a,b` |
| `--since DUR` | `168h` or `7d`, as on the endpoint |
| `--with-tool-calls` | Also carry one record per tool call. See [Tool calls](#tool-calls) |
| `--endpoint URL` | Ask a specific proxy rather than the local one |

A refused query fails before the command creates the output file. An unknown `--session`
and a malformed `--since` are both refused this way. The command prints the proxy's own
words. The command opens the file only after the proxy answers, so a typo costs nothing.

The byte budget is what keeps those words readable. The command reads 512 bytes of a
refusal. A count-based cap would overrun that on long ids. An older proxy still caps by id
count. The command then prints the `curl` that lists the archived sessions, so a typo
always has an answer.

## What it does not carry, and why

- **Events that are still only in memory.** This endpoint is a backfill of the durable
  archive. It is at most one tick behind the open segments, which is the same gap the
  paging endpoints document. A session with nothing flushed yet does not appear. For the
  live tail, use `GET /v1/events`.
- **A session "incarnation" key.** See
  [Trap 3](#trap-3-a-session-id-is-not-a-unit-of-work).
- **Full-fidelity capture.** The exact request and response bytes stay on
  `GET /v1/sessions/{id}/events/{seq}?raw=1`.
  [`cortex-session-dump`](session-dump.md) keeps whole sessions as files. Use the dump
  when you want the content. Use the export when you want the measurements. A dump and an
  export of the same traffic answer different questions. Neither one replaces the other.

## Truncation, not corruption

A walk that fails past its first record **resets the connection**. The status line is
already gone by then, and a 200 cannot be taken back.

NDJSON keeps every complete line valid, so a consumer keeps every record that arrived. The
read ends in an error, not in a clean end of body. A truncated export therefore cannot be
mistaken for a whole one.

`cortex export` turns that error into a non-zero exit. It also reports that the file holds
every complete record written before the failure. A `curl > file` leaves the partial file
and returns a non-zero exit of its own. The server logs the failure as
`sessionapi: export truncated`.

With `--gzip` the guarantee keeps its shape. The command flushes the gzip stream but
never closes it after a failed copy: a closed stream carries a CRC that passes, and that
would make a broken stream read as whole. A flush writes a sync-flush block and no
trailer, so the file still ends reading as incomplete, and it holds every byte the copy
wrote. The walk ends a failed stream between records, but the command's timeout or a
connection broken on the way can stop it in the middle of one. The command writes only
whole records, so it drops that part record. So what the file holds ends at a record boundary: the same
every-complete-record guarantee the plain path gives.

One caveat on reading it back, on a Mac: `/usr/bin/gzip` there reads its input in 64kB
pieces and drops the last piece off a stream without a trailer, so `gzip -dc` can lose
up to 64kB of the recovery. A full inflate loses nothing:

```sh
python3 -c 'import zlib,sys; sys.stdout.buffer.write(zlib.decompressobj(31).decompress(open("usage.ndjson.gz","rb").read()))'
```

A failure before any record answers a status instead:

- A refused query is a 400. This covers an unknown session and a bad `since`.
- An archive whose segments cannot be opened or read is a 500.

Cortex tolerates a segment whose *content* is damaged. It serves the segment up to its
readable prefix, as the paging endpoints do. A segment that is unreadable throughout
contributes nothing. A partly readable segment contributes what it has. An export is
therefore not a way to detect a corrupt archive
([#1855](https://github.com/rossoctl/cortex/issues/1855)).

## See also

- [`session-api.md`](session-api.md) — every endpoint, `GET /v1/export` included
- [`session-dump.md`](session-dump.md) — use this when you want the content: prompts,
  completions and tool results
- [`pricing.md`](pricing.md) — use `cortex cost` when the question is spend
