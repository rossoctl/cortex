# Trusting Cortex's CA

The TLS bridge shows each program a certificate that Cortex's CA signs. The CA is
`~/.cortex/ca/ca.crt`. A program that trusts the CA connects, and Cortex reads its
traffic. A program that does not trust the CA refuses the certificate. Cortex then
passes that program's traffic through unread: the program works, but no plugin sees
its content. [Why traffic disappears from the viewer](troubleshooting.md#why-traffic-disappears-from-the-viewer)
lists the reasons that Cortex records.

This page tells which programs trust the CA, and how to make more of them trust it.

## Two ways to trust the CA

| Way | What sets it | Which processes it reaches |
|---|---|---|
| **CA variables** | `cortex configure <agent>` writes them into the agent's settings. `cortex exec` sets them for one command. | Only the processes that get the variables: the agent and the commands that it starts. A tool that you start in your own terminal does not get them. |
| **The macOS keychain** | You, with one `security` command. Cortex never changes the keychain. | Every process of your user that reads the keychain, in every terminal and app. |

The CA variables are defined in
[The variables](agents/any-agent.md#the-variables). `NODE_EXTRA_CA_CERTS` gets
`ca.crt` and adds it to Node's roots. `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`,
`CURL_CA_BUNDLE` and `GIT_SSL_CAINFO` get `bundle.crt` and replace the tool's roots.
On macOS, `bundle.crt` is `/etc/ssl/cert.pem` plus the Cortex CA.

## Which programs trust it on macOS

Each way reaches a different set of programs. Together they reach all the programs
in this table. Measured on macOS 26 on 2026-12-04, with a test CA:

| Program | Keychain only | CA variables only |
|---|---|---|
| Go programs (`go`, `gh`, `helm`) | **trusts** | refuses |
| Chromium apps: Chrome, and the network service of Electron apps such as IBM Bob, Cursor and Slack | **trusts** | refuses |
| `/usr/bin/curl` 8.7.1 | trusts | trusts |
| git 2.51 (Homebrew, which uses Apple's libcurl) | trusts | trusts |
| pip 25.1.1 | trusts | trusts |
| uv 0.7.17 with `--native-tls` | trusts | trusts |
| uv 0.7.17 | refuses | **trusts** |
| Python `requests` | refuses | **trusts** |
| Node 24.3 (and npm), with or without `--use-system-ca` | refuses | **trusts** |

- **Go and Chromium read only the keychain.** No variable changes this. `SSL_CERT_FILE`
  has no effect on Go on macOS. On Linux, Go reads `SSL_CERT_FILE`.
- **Node, uv and Python `requests` read only their own roots.** The keychain does not
  change them.
- **Node 24.3 with `--use-system-ca` reads the keychain but does not use it.** It finds
  the CA, but a default connection still refuses the certificate. Node versions after
  24.3 were not measured.
- Cortex does not show its certificate to a Go program while macOS does not trust the CA.
  The row says `os-trust-only`, and the program works unread.
  [Go tools on macOS](troubleshooting.md#go-tools-on-macos-are-passed-through-unread)
  tells more.
- A Chromium app refuses the certificate. Cortex records `client-rejected-ca`. After 3
  rejections, it passes that program through until Cortex restarts. See
  [Chromium apps on macOS](troubleshooting.md#chromium-apps-on-macos-are-passed-through-unread).

The Electron apps in the table were not measured one by one. Chrome stood for them.

## Trust the CA in the keychain (optional)

Do this when you want Cortex to read Go programs and Chromium apps. Cortex works
without it: those programs then work unread.

```sh
security add-trusted-cert -k ~/Library/Keychains/login.keychain-db \
  -p ssl ~/.cortex/ca/ca.crt
```

macOS asks for your password. The trust applies to your user only, so no `sudo` is
necessary. `-p ssl` is sufficient for every program in the table.

Use `ca.crt`. Never trust `bundle.crt` in the keychain: it holds about 150 public
roots, and this command would make each one a root that you trust explicitly.

To check the trust:

```sh
security dump-trust-settings | grep -A1 authbridge-tls-bridge-ca
```

After the trust:

- **Go programs:** Cortex sees the trust within a minute, without a restart.
- **Chromium apps:** a Chromium app that Cortex already passes through stays passed
  through until Cortex restarts. Run `cortex service restart`, or restart it yourself
  [without a service](getting-started.md#restart-cortex-without-a-service). That restart cuts the
  connections of every agent that uses Cortex.

### Remove the trust

```sh
security delete-certificate -t -c authbridge-tls-bridge-ca \
  ~/Library/Keychains/login.keychain-db
```

`-t` also removes the trust settings. Without `-t`, the certificate goes but your
user's trust settings for it stay. The command does not need `~/.cortex`, so it also
works after an uninstall with `--purge`. If the keychain holds two CAs with this name,
the command removes neither. Then remove each one by its hash, with `-Z` in place of `-c`.

## When the CA changes

Cortex makes a CA that is valid for 365 days. At startup, when fewer than 30 days
remain, it makes a new CA. A reinstall after `--purge` also makes a new CA.

Each program that trusted the old CA must then trust the new one:

- **CA variables:** restart the program, because it reads the CA file at startup.
- **Keychain:** remove the trust for the old CA, then add the trust for the new
  `ca.crt` with the commands above.

## Before you trust the CA in the keychain

- **It reaches every program.** Each program that reads the keychain then trusts any
  certificate that this CA signs, for any host. The CA has no name constraints.
- **The private key is the risk.** A process that can read `~/.cortex/ca/tls.key` can
  then intercept all those programs. The file is readable only by your user.
- **It is optional.** Cortex does not need it, and no `cortex` command runs it.

## Known gaps

- **A tool that you start in your own terminal** gets no CA variable. To give it the
  variables, run it with `cortex exec -- <command>`. For Go programs and Chromium apps,
  use the keychain.
- **The CA variables can remove company roots.** On macOS, curl and git trust roots
  that are only in the keychain, such as a company's internal root. The variables
  replace their roots with `bundle.crt`, which does not hold those roots. A host that
  Cortex passes through, and whose certificate chains to such a root, can then fail.
  This was not measured.
- **Not measured:** the System keychain (`-d`), IBM Bob itself, Claude Code, Node after
  24.3, and Linux and Windows.
