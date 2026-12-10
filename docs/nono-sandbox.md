# Running agents in a nono sandbox

[nono](https://nono.sh) runs agents in a sandbox to enable kernel-enforced
boundaries. Cortex can be used in series with nono: your agent sends its requests to
nono's proxy, nono's proxy sends them to Cortex on `127.0.0.1:47600`, and Cortex sends
them to the inference server.

The instructions below are for Claude Code. Any agent that nono can sandbox can, in
principle, go through Cortex the same way. If you have instructions for another agent,
please add them.

This page is for an installed Cortex. For a portable Cortex, with no install, see
[Running a portable Cortex and your agent in nono sandboxes](nono-sandbox-portable.md).

## Before you start

1. Install nono 0.81.0 or later, then pull its Claude Code package:
   `nono pull nolabs-ai/claude`.
2. Install Cortex without `--claude-code`. See the [README quick start](../README.md#quick-start).
   Check that `cortex doctor` shows ✓ for `installed`, `started` and `CA`, and that
   `cortex service status` says Cortex is healthy.
3. Don't point Claude Code at Cortex yourself; nono's proxy takes care of that. Skip
   `cortex configure claude-code enable` and `cortex setup --claude-code`: both set
   `HTTPS_PROXY` in `~/.claude/settings.json`, which overrides nono's proxy. If you've
   already run one, undo it with `cortex configure claude-code disable`.
   `disable` removes only the keys that `enable` added, so an `HTTPS_PROXY` you set
   yourself, such as a corporate proxy, stays. Before you start `claude`, check the
   `env` block of `~/.claude/settings.json` for an `HTTPS_PROXY`, and remove it or
   reconcile it with nono's proxy.
4. You don't need an `env` block in `~/.claude/settings.json`, not even for model
   names. The nono profile sets what Claude Code needs, and `--main` and `--helper`
   (below) take care of the models. If you do have one, keep keys out of it, since the
   sandbox can read that file.

## Add the inference servers

Add servers to Cortex:

```sh
cortex server add gw1 https://gateway-one.example.com --main opus --helper haiku   # asks for the key
cortex server add gw2 https://gateway-two.example.com --main opus --helper haiku
cortex server use gw1 --agent claude-code                                          # set the default
cortex server                                                                      # lists the servers
```

These gateways use HTTPS on port 443, which Cortex's TLS bridge decrypts by default,
as it does 8443. An HTTPS gateway on another port, such as `:4000`, stays an opaque
`CONNECT` tunnel: Cortex neither routes the request nor swaps in the key
([details](agents/claude-code.md#router-behavior)). To have Cortex decrypt it, add
`ports` to the `tls_bridge` block of `~/.cortex/config.yaml`. The list replaces the
default ports, so keep 443 and 8443 in it:

```yaml
tls_bridge:
  # ...the keys already here stay as they are
  ports: [443, 8443, 4000]
```

Then run `cortex service restart`, or restart Cortex yourself
[without a service](no-service.md#restart-cortex-without-a-service). Cortex reads `tls_bridge` only when it starts.

To switch, run `cortex server use` again. New sessions go to the new server. See
[Choosing an inference server](../cmd/agentop/README.md#choosing-an-inference-server-cortex-server).

## Write the nono profile

Save this as `~/.config/nono/profiles/claude-cortex.json`:

```json
{
  "extends": ["nolabs-ai/claude"],
  "meta": { "name": "claude-cortex" },
  "network": {
    "upstream_proxy": "127.0.0.1:47600"
  },
  "environment": {
    "set_vars": {
      "ANTHROPIC_BASE_URL": "https://gateway-one.example.com",
      "ANTHROPIC_AUTH_TOKEN": "cortex-substitutes-the-real-key",
      "NODE_EXTRA_CA_CERTS": "$HOME/.cortex/ca/ca.crt",
      "SSL_CERT_FILE": "$HOME/.cortex/ca/bundle.crt",
      "GIT_SSL_CAINFO": "$HOME/.cortex/ca/bundle.crt",
      "REQUESTS_CA_BUNDLE": "$HOME/.cortex/ca/bundle.crt",
      "CURL_CA_BUNDLE": "$HOME/.cortex/ca/bundle.crt",
      "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"
    }
  },
  "filesystem": {
    "read_file": [
      "$HOME/.cortex/ca/ca.crt",
      "$HOME/.cortex/ca/bundle.crt"
    ],
    "deny": ["$HOME/.cortex/config.yaml"]
  }
}
```

- `upstream_proxy` makes nono's proxy send everything on to Cortex.
- `ANTHROPIC_BASE_URL` names one of the servers you added. It has to be up even when
  Claude Code is routed to a different server
  ([why](agents/claude-code.md#router-behavior)).
- `ANTHROPIC_AUTH_TOKEN` is a placeholder. Cortex swaps in the real key.
- The CA variables let Claude Code, and the tools it runs, trust Cortex's certificate
  ([details](agents/claude-code.md#ca-trust)).
- `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` is optional. It turns off Claude Code's
  telemetry, feature flags and auto-updates.
- `filesystem` lets the sandbox read the two CA files, and hides
  `~/.cortex/config.yaml`, which holds your server keys in plain text.

Check the profile:

```sh
nono profile validate ~/.config/nono/profiles/claude-cortex.json
nono why --path ~/.cortex/config.yaml --op read --profile claude-cortex   # prints DENIED
nono why --path ~/.cortex/ca/ca.crt --op read --profile claude-cortex     # prints ALLOWED
```

## Run it

```sh
cd ~/some-project
nono run --profile claude-cortex --allow-cwd -- claude
```

Check: in another terminal, run `cortex observe`, send one prompt, and find a
`claude-code` row.

## Other agents

If you're adapting this for another agent, `upstream_proxy`, the CA variables and the
`filesystem` block carry over unchanged. Swap out the parts that name Claude Code: the
`extends` profile, the `ANTHROPIC_*` variables, `--agent claude-code` and the `claude`
command. And as with Claude Code, don't run `cortex configure <agent> enable`, since
it can send the agent around nono's proxy.

## Known issues

- **`cortex doctor` suggests `cortex setup --claude-code` on the `routed` row.**
  Do not run it. It writes `HTTPS_PROXY` to `~/.claude/settings.json` again,
  and Claude Code then skips nono's proxy. If the row is a `✗` rather than a
  faint `·`, the record from an earlier `enable` is left over. Run
  `cortex configure claude-code disable` to clear it.
