# Run Cortex with DAM

A DAM agent runs in a VM. Its traffic goes out through DAM's gateway. Cortex can run in
the agent's VM, in the gateway pod, or in both. This page tells you how to set up each
way.

## The three ways

| Where Cortex runs | Sees | Blocks |
|---|---|---|
| In the agent's VM: the forward proxy, as an openrc user service | The process, the session, the subagent, the model calls, the tools and the bodies | Nothing. The agent is root in its VM, so it can stop or change Cortex |
| In the gateway pod: `cortex-extproc` as Envoy's `ext_proc`, after `ext_authz` and before the credential injectors | Each model call after TLS, each tool call in the answer, and the hosts that DAM decrypts | Yes. The gateway pod is out of the agent's reach. With `failure_mode_allow: true`, traffic passes unchecked when Cortex is down (see [The Envoy filter and cluster](#the-envoy-filter-and-cluster)) |
| Both | The VM Cortex stamps `X-Cortex-Session`, `X-Cortex-Proc` and `X-Cortex-Agent`. The gateway Cortex files each request under that session and makes the decisions | As in the gateway. The VM's tag selects the session. IBAC judges a request, such as an MCP call, against that session's intent. IBAC judges the tool calls in a model answer against the intent of the same request only. The tag never selects the requester (see [Trust rules](#trust-rules)) |

The gateway has a cost. With `ext_proc_body_mode: full_duplex`, Cortex collects a
whole SSE answer before it sends it on
([details](framework-architecture.md#bodies-over-1-mib-listenerext_proc_body_mode)).
The user sees no tokens until the model finishes. This is also true when IBAC is off.

The VM Cortex has a small cost. In the spike, a tool call took 27 ms (median) direct
and 45 ms through the VM Cortex, because of a second TLS termination. A model call had
no measurable cost.

## In the VM

### Where the VM Cortex sits

The VM Cortex sits before DAM's Model Router:

```text
harness → VM Cortex → Model Router → gateway
```

Today you must set each harness by hand. The Claude Code `settings.json` below is the
example. One agent-runtime setting for all harnesses needs a change in DAM.

If you cannot put the VM Cortex before the Model Router, send only tool traffic through
the VM Cortex. The gateway Cortex then handles all model calls.

Keep Cortex's `inference-router` plugin off. The Model Router already routes the model
calls. We measured only Claude Code.

### Start Cortex as a user service

1. Make the config: `~/bin/cortex --local --write-config`.
2. Edit `~/.cortex/config.yaml` (see [Config](#config)).
3. Write the Startup Item `~/.config/rc/init.d/cortex`:

   ```sh
   #!/sbin/openrc-run
   supervisor=supervise-daemon
   command=/home/agent/bin/cortex
   command_args="--local"
   supervise_daemon_args="--env HOME=/home/agent"
   ```

   openrc reads `supervise_daemon_args` only with `supervisor=supervise-daemon`.
   DAM's `/etc/rc/user/rc.conf` already makes it the default for user services. The
   line keeps the script correct without that default.

4. Make it executable: `chmod 755 ~/.config/rc/init.d/cortex`. A new file gets mode
   0644, and `rc-service` cannot run it.
5. Link it into the default runlevel:
   `ln -s ../../init.d/cortex ~/.config/rc/runlevels/default/cortex`.
6. Start it: `rc-service --user cortex start`.

### Config

```yaml
listener:
  upstream_proxy: "http://<host>:<port>"   # the HTTPS_PROXY value in ~/.config/rc/profile.env
  stamp_attribution: true                  # only for the third way: both
tls_bridge:
  passthrough_hosts: []
metrics_push:
  enabled: false
```

- `listener.upstream_proxy`: the parent proxy for the forward proxy's own egress. Set
  it to the VM's gateway proxy, the `HTTPS_PROXY` value in `~/.config/rc/profile.env`.
  It must be `http://host:port`: the `http` scheme, a host and a port, with no user,
  path, query or fragment. Cortex refuses it together with `mtls`. Cortex never reads
  `HTTPS_PROXY` in its place. The VM has no DNS on a runner outside the cluster, so
  Cortex must send its own traffic through the gateway.
- `listener.stamp_attribution`: the forward proxy adds `X-Cortex-*` attribution
  headers to the requests that it sends upstream. Then a gateway Cortex can file them
  under the session that the VM resolved. The default is off. The stamp files nothing
  unless the gateway Cortex lists `x-cortex-session` in `session.id_headers` (see
  [In the gateway](#in-the-gateway)).
- `tls_bridge.passthrough_hosts: []`: a set list replaces the built-in list. GitHub and
  the package registries are on the built-in passthrough list. To see and tag them,
  bridge every host. The empty list intercepts every host except
  `passthrough_hosts_extra`.
- `metrics_push.enabled: false`: the built-in local config pushes metrics to
  `cortex-central`. In a DAM VM, that push goes out through the gateway, and DAM's gate
  asks a human to approve it.

Cortex reads these fields only when it starts. After a change, run
`rc-service --user cortex restart`.

### Point Claude Code at Cortex

DAM forces the harness's `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`. A user env var
cannot change them. The `env` block of `~/.claude/settings.json` can change them, and
DAM's settings sync keeps it. The sync replaces only the `OTEL_*` keys.

```json
{
  "env": {
    "HTTP_PROXY": "http://127.0.0.1:47600",
    "HTTPS_PROXY": "http://127.0.0.1:47600",
    "http_proxy": "http://127.0.0.1:47600",
    "https_proxy": "http://127.0.0.1:47600",
    "NO_PROXY": "::1,100.64.0.0/10,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16",
    "no_proxy": "::1,100.64.0.0/10,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16",
    "NODE_EXTRA_CA_CERTS": "/home/agent/.cortex/dam-ca-bundle.crt",
    "SSL_CERT_FILE": "/home/agent/.cortex/dam-ca-bundle.crt",
    "CURL_CA_BUNDLE": "/home/agent/.cortex/dam-ca-bundle.crt",
    "GIT_SSL_CAINFO": "/home/agent/.cortex/dam-ca-bundle.crt",
    "REQUESTS_CA_BUNDLE": "/home/agent/.cortex/dam-ca-bundle.crt"
  }
}
```

- Claude Code sends its plain-HTTP calls to the Model Router
  (`http://127.0.0.1:<port>`) through `HTTPS_PROXY`, not through `HTTP_PROXY`.
- Do not put `127.0.0.1` or `localhost` in `NO_PROXY` or `no_proxy`. If you do, the
  model calls to the Model Router skip the VM Cortex.

### Make the CA bundle

`curl`, `git`, Python and Node must trust DAM's CA and Cortex's CA. Put both in one
bundle:

```sh
cat /run/platform/ca-certificates.crt ~/.cortex/ca/ca.crt > ~/.cortex/dam-ca-bundle.crt
```

### Read the VM's sessions

```sh
dam ssh connect <agent> -- 'curl -s http://127.0.0.1:47601/v1/sessions'
```

The session API has no authentication, and its payloads hold raw prompts and
completions. See [`session-api.md`](session-api.md).

## In the gateway

### The image

Use `ghcr.io/rossoctl/cortex/cortex-extproc`. It holds only `cortex-envoy`, built with
the `envoy` profile tags, which include `ibac`. It has no Envoy and no shell. Give it
the args `--config <path>`. It serves gRPC `ext_proc` on `:9090` (the config below
binds it to `127.0.0.1`).

### Config

```yaml
mode: envoy-sidecar
listener:
  ext_proc_addr: 127.0.0.1:9090
  session_api_addr: 127.0.0.1:9094
  ext_proc_outbound_only: true
  ext_proc_record_all: true
  ext_proc_body_mode: full_duplex
  ext_proc_identity_header: "<the requester header that DAM's ext_authz sets>"
session:
  id_headers: [x-cortex-session, x-platform-session]
  archive:
    dir: "<an absolute path on a volume>"
stats:
  address: 127.0.0.1:9093
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: mcp-parser
      - name: ibac
        config:
          judge_endpoint: "<judge base URL>"
          judge_model: "<judge model>"
          judge_tool_calls: true
          refuse_tool_calls: true
          trusted_requesters: [owner]
          judge_failure: refuse
          no_intent_policy: deny
```

- `mode: envoy-sidecar`: Cortex runs as Envoy's `ext_proc` server.
- `listener.ext_proc_addr`, `listener.session_api_addr` and `stats.address`: bind
  them to `127.0.0.1`. Without these lines, Cortex binds `ext_proc` on `*:9090`, the
  session API on `*:9094` and the stats server on `*:9093`, on every pod interface. The
  session API has no authentication. It holds the raw prompts of every agent behind the
  gateway. On `*:9090`, a pod that reaches the gateway pod can send `ext_proc` traffic
  with its own identity header and session stamps. Envoy reaches Cortex on `127.0.0.1`
  (see [The Envoy filter and cluster](#the-envoy-filter-and-cluster)).
- `listener.ext_proc_outbound_only: true`: the listener runs the outbound pipeline for
  every request and ignores `x-authbridge-direction`. Cortex refuses it when
  `pipeline.inbound` has plugins.
- `listener.ext_proc_record_all: true`: the listener records every outbound request,
  also the agent's own `curl` and `git`. Without it, the gateway records only model
  calls, MCP calls and requests that a plugin marks. Each row takes memory, and disk in
  the archive. A request with no session claim files under the active session.
- `listener.ext_proc_body_mode: full_duplex`: the other value is `buffered`, the
  default. Cortex refuses other values. The Envoy filter below needs `full_duplex`.
- `listener.ext_proc_max_body_bytes`: not set here. It is the largest body that
  Cortex collects in `full_duplex`. 0 means 32 MiB (33554432). Cortex refuses it with
  `buffered`, and refuses a negative value.
- `listener.ext_proc_identity_header`: the request header from which Cortex takes the
  requester's identity (the subject) on the outbound path. The listener removes it
  before the request goes upstream. Set it only when an authorizer before `ext_proc`
  always overwrites or removes the client's copy. Cortex cannot check who set it. It
  must be a valid header name. It must not start with `x-cortex-`. It must not be in
  `session.id_headers`. If DAM does not overwrite this header, the VM can choose its
  own requester (see [Trust rules](#trust-rules)).
- `session.id_headers`: the headers that name a session. This field makes the VM's
  `X-Cortex-Session` stamp file anything. Without it, the stamp files nothing.
- `session.stamp_max_new_per_minute`: not set here. It caps the new sessions that
  `X-Cortex-Session` stamps can make per minute. Over the cap, Cortex ignores the
  stamp. 0 means 30. Cortex refuses a value below 0.
- `session.archive.dir`: an absolute path. The archive owns everything under it.
  `cortex-envoy` opens the archive only when this field is set and
  `session.archive.enabled` is not false. The archive holds raw prompts and
  completions. Put it on a volume and protect it.

Cortex reads the `listener`, `session` and `stats` fields above only when it starts.

### IBAC

IBAC needs `mcp-parser` or `inference-parser` before it in the same chain. The `envoy`
profile includes both. List both, with `inference-parser` first. See
[`ibac-plugin.md`](ibac-plugin.md).

- `judge_endpoint` and `judge_model` are required. They name the judge. The plugin
  sends a POST to `{judge_endpoint}/v1/chat/completions`. The gateway pod must reach
  that endpoint.
- `judge_tool_calls: true`: IBAC judges the tool calls of each inference response.
  Alone, this field only observes. It never blocks a tool call.
- `refuse_tool_calls: true`: IBAC replaces a refused tool call with a note. It holds
  every answer until the answer ends. It requires `judge_tool_calls`.
- `trusted_requesters: [owner]`: IBAC does not judge the answers of these requesters
  (the `pctx.Identity` subject). Cortex refuses an empty entry.
- `judge_failure: refuse`: what IBAC does with a tool call when the judge times out or
  fails, or when the call is over `tool_call_max_chars`. The values are `refuse` (the
  default) and `allow`.
- `no_intent_policy: deny`: an action with no recorded intent gets 403. Under `allow`
  (the default), IBAC skips that action, so a subagent's tool calls pass unjudged.

Cortex refuses `trusted_requesters` and `judge_failure` without `refuse_tool_calls`.

### Answers that IBAC cannot rebuild

When IBAC cannot rebuild an answer, the client gets `502 ibac.rewrite_failed`. IBAC
also gives this error for a compressed answer, an answer with a `Content-Encoding`. So
the answer must reach `ext_proc` uncompressed. With `refuse_tool_calls: true`, Cortex
removes `Accept-Encoding` from each model, MCP or A2A request, so the upstream sends the
answer uncompressed. The 502 occurs only when the upstream ignores that, or when an
Envoy filter after `ext_proc` compresses the answer.

### The Envoy filter and cluster

Add this filter on each decrypted chain, after `ext_authz` and before the credential
injectors. Add the cluster beside it.

```yaml
- name: envoy.filters.http.ext_proc
  typed_config:
    "@type": type.googleapis.com/envoy.extensions.filters.http.ext_proc.v3.ExternalProcessor
    grpc_service:
      envoy_grpc: { cluster_name: cortex_extproc }
      timeout: 30s
    failure_mode_allow: false        # false: traffic stops when Cortex is down; true: it passes unchecked
    message_timeout: 30s
    allow_content_length_header: true
    processing_mode:
      request_header_mode: SEND
      response_header_mode: SEND
      request_body_mode: FULL_DUPLEX_STREAMED
      response_body_mode: FULL_DUPLEX_STREAMED
      request_trailer_mode: SEND
      response_trailer_mode: SEND

# cluster
- name: cortex_extproc
  type: STATIC
  connect_timeout: 1s
  typed_extension_protocol_options:
    envoy.extensions.upstreams.http.v3.HttpProtocolOptions:
      "@type": type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions
      explicit_http_config: { http2_protocol_options: {} }
  load_assignment:
    cluster_name: cortex_extproc
    endpoints:
      - lb_endpoints:
          - endpoint: { address: { socket_address: { address: 127.0.0.1, port_value: 9090 } } }
```

- `grpc_service`: Envoy calls the `cortex_extproc` cluster, with a 30 s timeout.
- `failure_mode_allow: false`: when Cortex is down, traffic stops. The agent's calls
  fail while Cortex restarts. With `true`, traffic passes without checks when Cortex
  is down, so IBAC blocks nothing during a crash or a restart. Choose `true` only if
  you accept that gap.
- `message_timeout: 30s`: how long Envoy waits for Cortex's reply to a header or
  trailer message. Envoy applies no timeout to `FULL_DUPLEX_STREAMED` body messages.
  Only IBAC's `timeout_ms` limits each judge call in the body phase.
- `allow_content_length_header: true`: without it, Envoy removes `Content-Length`
  before the body comes back from Cortex.
- `processing_mode`: Envoy sends the headers, bodies and trailers of the request and
  the response. The bodies stream in `FULL_DUPLEX_STREAMED`.
- `allow_mode_override` is not set. Envoy does not support mode override with
  `FULL_DUPLEX_STREAMED`. So Cortex must run with `ext_proc_body_mode: full_duplex`.
- The cluster: a static HTTP/2 cluster to Cortex on `127.0.0.1:9090`, with a 1 s
  connect timeout.

## Trust rules

The agent is root in its VM. So the VM's tag and DAM's `x-platform-session` are
claims.

- A claim names a session. Cortex gives it the trust that DAM gives its own Model
  Router.
- A claim never names the requester. Only DAM's `ext_authz` header names the
  requester. DAM must set that header with overwrite (`OVERWRITE_IF_EXISTS_OR_ADD`),
  so that DAM replaces the VM's copy. If DAM does not overwrite it, the VM chooses its
  own requester.

These rules hold against a prompt injection that acts through tool calls, but only for
the calls that the gateway judges. The gateway judges each tool call before it runs,
except for these calls:

- The calls of a requester in `trusted_requesters`. The config above trusts `owner`.
  If `owner` is the subject of the agent's main traffic, IBAC judges no tool call of
  that traffic.
- The calls to hosts that DAM does not decrypt (see [Seeing more hosts](#seeing-more-hosts)).
- The calls to DAM's platform MCP server.

These rules do not hold against an agent that already changed its VM.

DAM's platform MCP server is not on the `ext_proc` path. Only DAM's gate decides on
those calls. A hard boundary between requesters needs separate Agents.

## Seeing more hosts

A host that DAM does not decrypt passes the gateway as opaque bytes. So `ext_proc`
never sees it. An egress rule that narrows by path makes DAM decrypt that host:

```sh
dam network create <agent> --host <h> --path '<p>*' --yes
```
