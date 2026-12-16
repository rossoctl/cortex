# `inference-router`

Sends a coding agent's new sessions to the inference server chosen for it — a
LiteLLM gateway or a local model server such as Ollama, with its own URL and key —
and keeps every session on the
server it started on until you move it (see **Moving a running session**), wherever the agent addressed its requests: its provider,
Anthropic, OpenCode Zen or Bob's gateway, so the agent needs no setting of its own
beyond going through the proxy. Routing is opt-in: an agent not listed
under `agents` is not routed, and its requests go where it sent them, keys untouched,
unless a request sends the key of a listed server (see **Choosing a server by the key a
request sends**). Manage it
with [`cortex server`](../cmd/agentop/README.md#choosing-an-inference-server-cortex-server);
the config stays hand-editable. Built for the laptop: it needs a listener that
honors a redirect, so `cortex-envoy` and a config with an `mtls:` block refuse it
at startup, and in-cluster use has not been examined.

- `servers` (map, required) — inference servers by name: lowercase letters, digits, `.`, `_` and `-`. Each has:
  - `url` (string, required) — `scheme://host[:port][/path]`, `http` or `https`, no query, fragment or user info. A path is a prefix: the router puts it before each path it builds, which is a captured request's path, a path from `api`, or the path of a request moved off another server's host with that server's prefix taken off. A request sent to the server's own host and routed there keeps its own path, so the router never adds the prefix two times. One trailing `/` is dropped, so `https://h/inference/` is `https://h/inference`. A `.`, `..`, empty or escaped path segment is refused. A port must be 1–65535; the scheme's default is dropped, so `https://x:443` is `x`. Two or more servers may have the same URL, for example one server for each key on one gateway. The router names a session's server from the `server` detail of its `routed` record, not from the host. A plain-`http` server on another machine logs a WARN at load, since routed requests would cross the network decrypted.
  - `key` (string, required) — the API key sent to this server in place of the client's, in the header the client used: `X-Api-Key` when it sent one, `Authorization: Bearer` otherwise, both when it sent both. `auth_header` and a translated request change this (see **Servers that serve another protocol**). Printable ASCII, no spaces. `/config` and `/v1/pipeline` redact it.
  - `main` (string, required) — a word naming this server's model for an agent's main work, a request that carries tools, sent in place of a model the server refuses (see **Models**). It resolves to the newest model on the server's list whose name, without its provider prefix, contains the word, case ignored: `opus` against `aws/claude-opus-5-5` and `claude-opus-4-8` is the first. No `/` and no whitespace. The fields `opus`, `sonnet` and `haiku` it replaced are refused by name.
  - `helper` (string, required) — the same for a request without tools, such as a title.
  - `api` (map) — protocols the server serves, by protocol name, to the path it serves each at. Empty: requests go in the agent's protocol, to the agent's path. Valid keys: `anthropic-messages`, `chat-completions` and `responses`. Each path must be absolute, with no query, fragment or `..` segment. See **Servers that serve another protocol**.
  - `auth_header` (string) — header that carries `key`. `authorization` sends `Bearer <key>`; any other name sends the raw key. Empty: the agent's header, or the target protocol's usual one for a translated request.
  - `headers` (map) — fixed headers set on every request to this server after the plugins run. Values may use `${ENV_VAR}`.
- `agents` (map) — agent name, as the viewer shows it (`claude-code`, `opencode`), to a server name. Each value must name a listed server. `unknown`, the name for requests with no User-Agent, cannot be routed.
- `key_routes` (map) — server name to server name. A request that sends the key of the first server goes to the second server. Both names must name a listed server. An `agents` entry wins over it. One hop only. See **Choosing a server by the key a request sends**.
- `sessions` (map) — session id to a server name, moving one running session to that server. Each value must name a listed server, or be `""` to stop routing that session. An entry beats the session's pin and every rule below, and the pin follows it, so removing the entry does not move the session back; `cortex server move` and the TUI's `S` on a session row write these; a `server move` from the shell also prunes an entry whose session is neither live nor archived. A synthetic id (`default`, `pending:<agent>`) is refused: it holds many conversations, not one to move.

```yaml
      - name: inference-router
        config:
          servers:
            ete:
              url: https://ete-litellm.example.com
              key: sk-…
              main: opus          # the newest listed model whose name contains it
              helper: haiku
            glm:
              url: https://glm-litellm.example.com
              key: sk-…
              main: glm
              helper: nemotron
          agents:
            claude-code: glm     # only agents listed here are routed
            opencode: glm
          sessions:
            8e298f11-8bf1-…: ete  # one running session, moved ("" to stop routing it)
```

**What it does to a request.** Only a request the forward proxy re-sends — a plain
proxied one, or one decrypted by the TLS bridge — can be routed. A `CONNECT` or a
transparently redirected connection is dialed where the client chose, and is
`skip/not_redirectable`. On a server's host every path is handled,
`/v1/models` and `count_tokens` included. A request to any other host is
**captured** when it is a `POST` that `inference-parser` read as
inference, with a path ending in `/chat/completions`, `/v1/messages` or
`/responses`, from a routed agent or with the key of a listed server: it is sent to the agent's server at `/v1/chat/completions`,
`/v1/messages` or `/v1/responses`, after the prefix of the server's `url`, the query string kept, and its `modify/routed`
carries `captured` with that path. The parse is required, not just the path: an
agent's own tools can `POST` to any API whose path ends the same way. Anything else
to a host no server has is `skip/not_an_inference_server`. Then the session
decides:

- A session is pinned by the first request that decides it, by the order below,
  to where that request went: a server when the redirect took effect, or "not
  routed" when the request stayed where the client sent it — because the agent is
  not routed, or because the router runs under `on_error: observe`, even for an
  agent with a server. A session started under observe therefore stays unrouted
  after a switch to enforce. A request whose redirect failed pins nothing, and the
  next one decides again. Every request renews
  the pin, which lapses 30 days after the last. On a local install pins are kept in
  `~/.cortex/plugin-state.json`, which a restart keeps; elsewhere in the process
  store, which a restart empties.
- A request in a session its agent has not pinned is decided in this order, for a
  routed agent. "Its agent's current server" is the server that the `agents` entry
  names. With no `agents` entry, it is the server that `key_routes` gives for the
  server whose key the request sent, or else that server (see **Choosing a server by
  the key a request sends**). With neither, the request is not routed.
  1. The session's history: the latest earlier inference request, other than a
     side request (3), that agent sent in the session to a server's host keeps
     the session on that server, from then with that server's key. A
     request the router would capture, recorded where the agent sent it, was
     made while the router was not routing the agent — before it was routed, or
     under observe — so the session ran unrouted and is not routed now: routing
     an agent does not move a conversation already running on its provider. Any
     other request is no evidence.

     **Where the history comes from.** The router reads the session's
     `InferenceHosts` table, not the session's events. The session store and
     the session archive keep this table. It has one row for each agent and
     host, with the newest such request of that agent to that host. The
     router maps each host to a server by the current config when it reads
     the table.
     - The table survives a restart: the archive keeps it in the session's
       `session.json`.
     - It has no event limit. A `session.max_events` trim does not remove a
       row. When retention removes a segment, the rows stay. When retention
       removes the session's last segment, the archive drops the session and
       its table.

     The router uses the table only when the request's session facts say
     that the table is known (`HostsKnown`). Otherwise it scans the history
     as before. That history is the store's events and, where the proxy
     keeps a session archive, up to 2000 archived events before the oldest
     the store holds. The table is unknown in these cases:
     - No session store gave the table. The listener has no store, or sets
       no facts, or sets facts with no table (a listener outside this repo
       can). Or the request has no session view.
     - The session's `session.json` is from before the table, or from another
       version of the table's rule.
     - The `session.json` has segments and no summary.
     - The archive renamed the session and could not split the history from
       the renamed events, or could not read one of the renamed segments.
     - A recorder holds history for the session and keeps no table.

     An unknown table stays unknown for the life of the session, also after
     new events. This applies to a session from an old `session.json` and to
     a rename that the archive could not split.

     The table has evidence that the scan did not find. In each case below,
     the scan found no evidence, and rules 2 to 4 decided. The router now
     keeps the session on the server its agent last used:
     - The newest evidence is more than 2000 archived events back.
     - The archive read fails. The scan logged a WARN.
     - Retention removed the segment with the evidence, and newer segments
       remain.
     - The store dropped the session's entry and then made a new one, and the
       archive did not flush the evidence to disk yet.
     - `session.max_events` is set, and the evidence is between the pinned
       A2A intent and the oldest event in memory.
     - `session.max_events` is set, a trim removed the evidence from memory,
       and the archive is off or dropped the event.
  2. A request `inference-parser` did not read as inference — `count_tokens`,
     `/v1/models` — goes to its agent's current server and pins nothing.
  3. A Claude Code request's own turn: an opening turn, with no assistant reply
     yet, goes to its agent's current server; a continuation, a conversation the
     router did not see begin, is not routed, and is pinned so; a one-shot with no
     tools, or a subagent's request, pins nothing. A one-shot — the title request,
     auto mode's classifier, the permission monitor — goes to its agent's current
     server, since it is no part of the conversation and a new session's title
     request can arrive before its opening turn. A subagent's request to a server's
     host is not routed: it is a conversation of its own, which a `/clear` can carry
     onto a new session id mid-task.
  4. Otherwise its agent's current server.

  The router reads the `inference` record `inference-parser` puts on each request,
  so a chain without `inference-parser` before the router is refused.
- **Moving a running session.** A `sessions:` entry is the user's explicit move, and
  it is the one thing that moves a running conversation: the request goes to the
  entry's server (or, for `""`, where the client sent it), and the session's pin is
  settled to it, so removing the entry later leaves the session where the move put
  it. An entry applies to the session id whatever agent's request carries it; the
  pin it settles keeps its agent binding. The moved history loses only the
  reasoning the new server cannot read (see Reasoning below); what a move costs is
  the cache — the session's whole context is
  re-sent uncached on its first turn at the new server, which `cortex server move`
  and the TUI's confirmation say before the write.
- A pin is its agent's. A request from another agent filed under the same session
  id — by process attribution, which files a command an agent runs under that
  agent's session and is on by default on a laptop; by the active-session fallback
  with client affinity off; or by a header id two clients share — is decided as if
  the session were unpinned, from that agent's own history and server, and leaves
  the pin alone.
- Changing `agents` or `key_routes` therefore moves only new sessions: the pins and the history
  survive a hot reload, and on a local install a restart too. A proxy with neither
  a plugin store nor a session archive loses both on restart, and a running
  session's next request is then decided as an unpinned one's. The store also drops
  quiet sessions while the proxy runs — `session.max_sessions` (100 by default)
  evicts the least recently used, and a configured `session.ttl` expires them — and
  a session dropped before the router pinned it has only the archive's history,
  where there is one; a pin outlives that. A request with no session follows its agent's
  current server, unpinned, and so does one filed under a synthetic session — the
  `default` bucket or a `pending:<agent>` id — since each holds many conversations,
  not one.
- Not routed: `skip/not_routed`, and the request goes where the client sent it, its key
  untouched. Its body changes only for a moved session (see Reasoning).
- Pinned to a server since removed: `deny/pinned_server_removed`, a 503 asking for
  a new session. The router never moves the conversation on its own; a
  `sessions:` entry can move it.
- Otherwise the request is redirected to the server, and the key is replaced only
  once the redirect has taken effect, so it goes to the server and nowhere else.
  Every routed request is redirected, even one that already names the server's
  host: the `Host` header is the client's word, and a TLS-bridged request is
  otherwise dialed to the host the client `CONNECT`ed to, which need not be the
  same. Each therefore carries the framework's `modify/redirected` record — with
  `from` equal to `to` when the agent's base URL (`ANTHROPIC_BASE_URL`, for Claude
  Code) already names the server — followed by the router's `modify/routed` with
  `server` and `pin` (`new`, `existing`, `moved` or `none`; `moved` is a `sessions:`
  entry moving a session that already held a pin).
- **Models.** A routed request goes with the model the agent asked for: the router
  does not read the server's list to judge it, because a LiteLLM server serves
  aliases it does not list. When the server refuses the model — LiteLLM's 403
  `team_model_access_denied` or 400 `Invalid model name passed in model=`, Ollama's
  404 or llama.cpp's 400 `model <m> not found`, or vLLM's 404 ``The model `<m>`
  does not exist.``, where `<m>` is the name the request was sent with, quoted in
  any of the styles a server has been seen to use — the router
  records the refusal for an hour and, through `pipeline.Resender`, has the forward proxy send the request
  again, once and before the agent sees anything, with the server's substitute:
  `main` for a request with tools, `helper` for one without, as the server's list
  resolves them. The re-sent request's row carries `modify/resent` with `server`,
  `model` and `substitute`, after the framework's `modify/body_rewritten` and
  `modify/model_rewritten`; the refused attempt has rows of its own, under its own
  request id. While a refusal is recorded, requests for that model are sent with
  the substitute from the start, with no refused round trip. A session keeps the
  substitute it was given, so a conversation never changes model part-way. The
  inference record's `model` becomes the server's, with `requestedModel` keeping
  the agent's: settlement prices the server's model, and the viewer's detail pane
  shows both.

  A request already sent with a substitute is never sent again, so a refused
  substitute reaches the agent; so does a refusal when the server's list names no
  model for the word, or none has been read yet, recorded as `skip/no_substitute`.
  The session drops a refused substitute, so its next request is decided again.
  Any other answer — a bad key's `401`, a rate limit, a server error — reaches the
  agent as the server sent it. The lists are fetched from `GET /v1/models` with
  each server's key when the router starts and hourly after, the last good one
  kept in the plugin store. A request whose body names no model is routed as it is.
- **Limits.** When the server refuses a switched request — one the router sent to
  another host, or with another model, than the agent asked for — because its output
  field or its prompt is too large for the model it was sent with, the router learns
  that limit from the error message
  (`inference-router/limit/<server>/<model>`, 30 days), fits the request and resends it
  once (`modify/resent` with `limit`, `value`, `stated`). Later requests are fitted
  before they are sent: `modify/output_capped` lowers `max_tokens`,
  `max_completion_tokens` or `max_output_tokens`, except that it is left alone when the
  new value would not be above the body's `thinking.budget_tokens`, which Anthropic and
  Bedrock refuse; `modify/context_trimmed` drops the oldest turns after the first user
  message once a request passes 85% of the window, down to under 60%, and puts a
  one-line note in the first message kept. Trimming applies to Anthropic messages and
  OpenAI chat-completions bodies only: a responses-format request (`input`) has only
  its output field lowered. A request one turn of which is larger than the window has
  no turns dropped, though its output field may still be lowered (`skip/limit_unfittable`);
  one for which a limit is learned but fitting changes nothing is recorded as
  `skip/limit_not_fitted`. The agent is not told: its own display keeps the whole
  conversation.
- **Reasoning.** A session's reasoning artifacts can be read only by the server
  that wrote them: `thinking` and `redacted_thinking` blocks in Anthropic messages,
  and `reasoning` items in a responses-format `input`. Another server ignores them
  at best; Bedrock 4.6 models stop thinking with another server's in their history,
  and Bedrock refuses Ollama's unsigned blocks. So once a session has moved, each
  request it sends keeps the artifacts its destination wrote and drops the rest,
  before it is sent (a message the drop empties goes whole: an empty content array
  is refused at Anthropic). A session moved back gets its first server's artifacts
  back. Chat-completions bodies are never touched: their reasoning fields are plain
  text every server measured accepts. A session that never moves has nothing
  dropped and nothing recorded. To know who wrote what, the router keeps, per moved
  session, which server each artifact was first sent after: an artifact first
  appears in the request that follows its writer's answer, so its writer is where
  that conversation's previous request went (`inference-router/reasoning/<session>`,
  in the plugin store with the pin's TTL, renewed with the pin). Moves to the
  client's own provider are covered too, though their requests are not routed.
  Each drop is recorded as `modify/reasoning_stripped` with the number of
  artifacts dropped.
- **Message threads.** An Anthropic Messages request with a `continue` thread
  carries only the new messages, and the server supplies the rest. Routed anywhere
  but Anthropic's own Messages API, translated or not, it is answered here with a
  400 that names `thread` (`deny/thread_not_kept`), and Pi resends the whole
  conversation without threads.
- A redirect the listener refuses: `deny/redirect_failed`, a 503.
- Under `on_error: observe` nothing moves, the client's key stays and no model is
  chosen or re-sent. The timeline shows two rows: the framework's shadow
  `modify/redirected`, and the router's `observe/would_route`.

**Put it last in the outbound chain**, where `cortex server add` puts it. A
redirect moves `pctx.Host`, so the plugins before the router decide on the host
the client asked for, and a plugin after it would see the server's instead; put
nothing after it that keys on the host. Session events, usage and cost follow the
server's host, and each event's `requestedHost` keeps the one asked for when it
differs. The router also rewrites the request body to send a substitute, so the
framework holds it after every body reader: a chain with a parser after the router
is refused, at startup and on reload.

## Choosing a server by the key a request sends

A request can select its server by the key it sends. Some terminals send a team key
of a gateway, and a listed server has that key. Then the router routes the request
to that server, also when its agent has no `agents` entry.

For a request with no `sessions:` entry and no pin, the router uses this order:

1. The `agents` entry of the request's agent.
2. The `key_routes` entry of the server whose key the request sent.
3. The server whose key the request sent.
4. Otherwise, the request is not routed.

The history rules 1 to 4 above apply to a key choice as they apply to an `agents`
choice.

**How the router finds the key.** The router reads these values:

- The bearer token of each `Authorization` header.
- Each `X-Api-Key` header.
- Each header that the `auth_header` of a listed server names.

The router compares each value with the key of each server in constant time. A
request selects a server only when all its matching values match that one server.
When two values match two different servers, the request selects no server. A
request with no User-Agent (agent `unknown`) is not routed by its key.

**Two servers with one key.** This config is valid. At load, the proxy logs one
WARN that names the two servers and not the key. A request that sends this key
selects no server.

**`key_routes`.** An entry sends the requests that have the key of one server to
another server. The router then sends that server's key. Rules:

- Both names must name a listed server. The router refuses an unknown name at load
  and on a reload.
- An entry whose two names are the same is valid and has no effect.
- One hop only. With `{team-b: team-a, team-a: team-c}`, a request with team B's key
  goes to `team-a`, not to `team-c`.
- It hot-reloads, as `agents` does.
- A session's pin and its history win over an entry. So a change to `key_routes`
  moves only new sessions.

```yaml
servers:
  team-a: {url: https://gw.example.com/litellm, key: ${TEAM_A_KEY}, main: opus, helper: haiku}
  team-b: {url: https://gw.example.com/litellm, key: ${TEAM_B_KEY}, main: opus, helper: haiku}
key_routes:
  team-b: team-a   # terminals that send team B's key use team A's server and key
```

**What the router records.** When the key of a request matches a server, each
router record of the request has `key_of: <server name>`. This is also true when
the session is pinned to another server. The record holds a server name, not a key.

**Change in behavior.** Before this feature, the router did not route an agent with
no `agents` entry. Now, when such an agent calls a listed server with that server's
key, the router routes and pins its session to that server. The session gets model
substitution, limit fitting and the server's `headers:`. A session that has a "not
routed" pin from before the upgrade keeps that pin.

## Servers that serve another protocol

A server's `api` map says which protocols it serves, and at which path. DeepSeek
serves two, at different paths:

```yaml
servers:
  deepseek:
    url: https://api.deepseek.com
    key: sk-…
    main: chat
    helper: chat
    api:
      chat-completions: /chat/completions
      anthropic-messages: /anthropic/v1/messages
```

The router uses the agent's protocol, from the request path, and these rules in
this order:

1. The map is empty: the request goes in the agent's protocol, to the agent's path,
   as before.
2. The request is `/v1/messages/count_tokens`, and the map has no
   `anthropic-messages`: the proxy answers a 404 Anthropic `not_found_error` and
   sends nothing upstream (`deny/count_tokens_local`). This applies only to a
   `count_tokens` request that is routed to this server. The router does not
   capture `count_tokens`, so when the agent sends it to another host, it goes there.
3. The agent's protocol is a key of the map: the request goes to that key's path,
   with no translation. Claude Code's `/v1/messages` goes to DeepSeek's
   `/anthropic/v1/messages`.
4. Cortex can read the agent's protocol (`anthropic-messages`, `responses` and
   `chat-completions` at this time): Cortex translates the request. The target is the first of
   `chat-completions`, `anthropic-messages`, `responses` that is in the map and that
   Cortex can write (`chat-completions`, then `anthropic-messages`, at this time). A
   map with both gets Chat Completions. Only a map that has `anthropic-messages` and
   no `chat-completions` gets Anthropic Messages. The request goes to the
   target's path, with no query string. Codex's `/backend-api/codex/responses` goes
   to a Chat-only server's `/chat/completions`. If no protocol in the map is a
   target, Cortex sends nothing and answers a 502 `api_error` in the agent's
   protocol (`deny/cannot_translate`): "Cortex cannot translate \<source\> to
   \<keys\> yet. Use a translation server for this pair". The message names each
   map key, sorted, joined with " or ". For that pair, see
   [`translation-server.md`](translation-server.md). Cortex does not translate
   `/v1/completions` (the legacy completions API).
5. Otherwise (a `/v1/completions` request, or a path with no known protocol): the
   request goes as it is, with no translation and no 502.

**A translated request.** Every plugin, the session store, the timeline and the
cost ledger see only the agent's side: the request as the agent sent it (Anthropic
Messages or Responses), and the reply as the agent gets it. The proxy converts the
request after the last request plugin, and it converts the reply before a reply
plugin reads it. Streams stay incremental. The request row carries the framework's
`modify/translated` record, with `from`, `to`, `path` (the path sent upstream), and
`dropped` when the conversion removed fields (for example `metadata,top_k`). A
request that the target cannot carry gets a 400 `invalid_request_error` in the
agent's protocol (`deny/translation_refused`), and nothing goes upstream. Examples:
an Anthropic request with a PDF document, and the Codex requests in
[Codex on a Chat Completions server](agents/codex.md#on-a-chat-completions-server).
The raw capture keeps the translated request and the server's reply before
translation.

**The auth header.** The sent request has only the header that this table picks.
The router removes the agent's `Authorization`, `X-Api-Key` and `Api-Key` first,
except in the first row. In each row, it also removes the `auth_header` of each
server in the config, so the key of a different server does not stay on the request:

| `auth_header` | Request | Header sent |
|---|---|---|
| empty | not translated | as before: the header the agent used (see `key`) |
| empty | translated to `chat-completions` | `Authorization: Bearer <key>` |
| empty | translated to `anthropic-messages` | `X-Api-Key: <key>` |
| `authorization` | each request | `Authorization: Bearer <key>` |
| any other name | each request | that header, with the raw key |

For example, Azure uses `api-key`. Bob accepts its key as `x-api-key`, and refuses
it as Bearer.

**Fixed headers.** `headers` values replace the agent's header of the same name,
after the plugins run, on translated and not translated requests. The config load
refuses these names: `Host`, `Content-Length`, the hop-by-hop headers
(`Connection`, `Keep-Alive`, `Proxy-Connection`, `Transfer-Encoding`, `Upgrade`,
`TE`, `Trailer`, `Proxy-Authenticate`, `Proxy-Authorization`), the auth headers
(`Authorization`, `X-Api-Key`, `Api-Key`) and the server's own `auth_header`. It
also refuses a value with CR, LF or NUL. `/config` and `/v1/pipeline` show the
header names and hide the values, as they hide `key`. Bob needs
`User-Agent: bob-shell`.

**The model list.** The router reads each server's model list with these requests,
in this order. The first 200 wins. Each request carries the server's `headers`.

1. `GET <url>/v1/models`, with `auth_header`, or with `Authorization: Bearer <key>`
   when `auth_header` is empty.
2. Only when step 1 gives 403 or 404: `GET <url>/v1/model/info`. The router reads
   the model names from `data[].model_name`. This is LiteLLM's model list.
3. Only when `auth_header` is empty and steps 1 and 2 gave 401 or 403: steps 1 and
   2 again, with `X-Api-Key: <key>`.

A 200 with a body that is not a model list stops the fetch with an error. A
configured `auth_header` is the only header that the fetch sends.

**Bob.** IBM Bob's gateway needs `auth_header: x-api-key` and the header
`User-Agent: bob-shell`. Neither the router nor `cortex server add` sets them
for a Bob host. Give both on the command line. Without the User-Agent, Bob's
edge refuses each request with an HTML 403, the model list included. It is
expected to serve `chat-completions` under the `/inference` prefix. Nobody has
run the probe on a live Bob gateway. Use a static Bob API key from Bob's
settings:

```sh
cortex server add bob https://api.us-east.bob.ibm.com/inference \
  --main premium-ide --helper fast \
  --auth-header x-api-key --header User-Agent=bob-shell
cortex server use bob --agent claude-code
```

`cortex server add` is expected to write this entry (see
[`cortex server add`](../cmd/agentop/README.md#choosing-an-inference-server-cortex-server)):

```yaml
servers:
  bob:
    url: https://api.us-east.bob.ibm.com/inference
    key: …
    main: premium-ide
    helper: fast
    api:
      chat-completions: /v1/chat/completions
    auth_header: x-api-key
    headers:
      User-Agent: bob-shell
```
