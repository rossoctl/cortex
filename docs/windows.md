# Cortex on Windows

Windows support is a preview (#1520). Cortex records and shows your agent sessions on Windows as it does on macOS and Linux. The difference is that it runs in a terminal, not as a background service, so you start it yourself and it runs while its terminal is open.

This guide covers Windows 10 and 11 on `amd64` and `arm64`, in Windows PowerShell 5.1 or PowerShell 7.

## Install

In PowerShell (no administrator rights needed):

```powershell
irm https://www.rossoctl.dev/cortex/install.ps1 | iex
```

rossoctl.dev unreachable? The same script is in this repository: `irm https://raw.githubusercontent.com/rossoctl/cortex/main/scripts/install.ps1 | iex`.

The installer:

- downloads `cortex` and `agentop` for your PC's architecture from the latest release, with `checksums.txt`;
- checks each download's SHA-256 against `checksums.txt`, and stops without installing anything if one does not match;
- removes the "downloaded from the internet" mark, so SmartScreen does not block the unsigned binaries;
- unpacks both into `$HOME\.local\bin` and adds that folder to your **user** `Path` (not the machine `Path`);
- if there is no `~/.cortex/config.yaml`, has `cortex` write one, and prints what its [metrics push](#metrics-push) sends and how to stop it. A config that is there already is kept as it is.

Running it again installs over the same files. To choose a version or a folder, to leave `Path` alone, or to write the config with the metrics push off, set these before the one-liner:

```powershell
$env:CORTEX_VERSION = 'v0.10.1'          # default: the latest release
$env:CORTEX_INSTALL_DIR = 'C:\tools\cortex'  # default: $HOME\.local\bin
$env:CORTEX_NO_PATH = '1'                # don't add the folder to Path
$env:CORTEX_NO_METRICS_PUSH = '1'        # write a new config with the metrics push off
irm https://www.rossoctl.dev/cortex/install.ps1 | iex
```

The same options are parameters too (`-NoMetricsPush` for the last). Without saving a file:

```powershell
& ([scriptblock]::Create((irm https://www.rossoctl.dev/cortex/install.ps1))) -Version v0.10.1 -InstallDir C:\tools\cortex -NoPath -NoMetricsPush
```

PowerShell's default execution policy blocks a saved copy of a script (`running scripts is disabled on this system`), so run a saved copy with `powershell -ExecutionPolicy Bypass -File .\install.ps1 -Version v0.10.1`. That applies to this one run only and changes no setting. The script is [`scripts/install.ps1`](../scripts/install.ps1) in this repository; read it first if you like.

The installer adds the folder to your user `Path` in place: entries such as `%USERPROFILE%\...` keep their variables.

**Then open a new terminal.** A terminal that is already open keeps the old `Path`.

### Install by hand

1. From the [releases page](https://github.com/rossoctl/cortex/releases), download `agentop_<version>_windows_amd64.zip` and `cortex_<version>_windows_amd64.zip` (`arm64` on an Arm PC), and `checksums.txt`.
2. Check each zip. `checksums.txt` has lower-case hashes, and `Get-FileHash` prints upper case, so compare `(Get-FileHash .\agentop_<version>_windows_amd64.zip -Algorithm SHA256).Hash.ToLower()` with the line for that file, and the same for `cortex`.
3. Unblock both: `Unblock-File .\agentop_<version>_windows_amd64.zip`, and the same for `cortex`.
4. Unzip both into one folder, for example `$HOME\.local\bin`, and add that folder to your user `Path`.
5. Open a new terminal.

## First run

1. In a new terminal, start the proxy:

   ```powershell
   cortex serve --local
   ```

   `cortex --local`, with no `serve`, does the same thing. That shorter form is what
   the installer's own closing message prints, and it is what a release older than
   `cortex serve` accepts, so both are supported.

   If the installer did not write `~/.cortex/config.yaml`, it writes it on the first run and prints what its [metrics push](#metrics-push) sends. It listens on `127.0.0.1:47600`. Leave this terminal open. `Ctrl-C` stops it.
2. In a second new terminal, open the viewer:

   ```powershell
   cortex observe
   ```

## Connect Claude Code

To send every Claude Code session through Cortex:

```powershell
cortex configure claude-code enable
```

Then restart Claude Code. `claude --resume` opens your conversation again. To undo it: `cortex configure claude-code disable`, then restart Claude Code.

To send one session only, without changing any settings:

```powershell
cortex exec -- claude
```

Other agents connect the same way; see the agent guides in the [documentation index](README.md#start-using-cortex).

**Start `cortex serve --local` before Claude Code.** An agent that is connected sends its traffic to Cortex, so while Cortex is not running its requests fail (see [Troubleshooting](#troubleshooting)).

## Don't record a session

To run one Claude Code session through Cortex without recording it:

```powershell
cortex exec --no-record -- claude
```

Or set `$env:CORTEX_RECORD = 'off'` before `cortex exec -- claude`: it does the same. Cortex then keeps no content for that session, and `cortex observe` marks it as not recorded. This works for Claude Code only for now.

## Metrics push

The built-in config pushes Cortex's savings counters to a central collector every 60 seconds, as it does on macOS and Linux. It sends the savings, inference, keep-alive and cache counters, with a random machine id. It sends no prompt, path, host, session or key. [What it sends, in full](laptop-service.md#the-metrics_push-configuration).

To turn it off:

1. In `~/.cortex/config.yaml`, under `metrics_push:`, set `enabled: false`.
2. Restart the proxy: `Ctrl-C` in the terminal running `cortex serve --local`, and start it again. (`cortex service restart` does not run on Windows.) Until the restart, the running proxy refuses the edited file, the rest of the save with it.

To turn it back on, set `enabled: true` and restart the same way. If `METRICS_PUSH=false` is set in the proxy's environment, remove it: the environment wins over the file.

To install with it off from the start, use `-NoMetricsPush` or `$env:CORTEX_NO_METRICS_PUSH = '1'` (see [Install](#install)), or write the config yourself before the first run: `cortex serve --local --write-config --metrics-push=off`. Both apply to a new config only; an existing one keeps its setting. Either way, the built-in config still turns on structural events (below): `-NoMetricsPush` affects only `metrics_push`.

## Structural events

The built-in config also exports structural events (one record per request and per keep-alive ping) to the same central collector, on by default, as it does on macOS and Linux. [What it sends, in full](laptop-service.md#the-events-configuration).

To turn it off, in `~/.cortex/config.yaml`, under `events:`, set `enabled: false`, then restart the proxy the same way as for the metrics push, above. If `EVENTS` is set to anything other than `false` in the proxy's environment, remove it or set it to `false`: the environment wins over the file. There is no installer flag for this; edit the file.

## Update

`cortex update` does not run on Windows yet. To update, run the install one-liner again. Then restart `cortex serve --local` (`Ctrl-C` in its terminal, and start it again in a new terminal) to run the new version.

You don't need to stop anything first. Windows cannot write over a program while it runs, but it can rename one: so the installer renames a `cortex.exe` or `agentop.exe` that is in use to `<name>.exe.old-<time>` and puts the new one in its place. What is running, such as a `cortex exec` session or `cortex observe`, keeps running on the old copy until it exits; what starts next gets the new version. The next install deletes the old copies that nothing uses any more.

If the installer says `Could not replace ...: another program holds it open`, another program holds the file open without letting it be renamed (an antivirus scan, for example). Close it, or wait, and run the installer again: nothing was changed.

## Uninstall

`cortex uninstall` does not run on Windows yet. Remove Cortex by hand:

1. Disconnect each agent you connected: `cortex configure <agent> disable`. Then restart the agent.
2. Stop the proxy: `Ctrl-C` in its terminal.
3. Delete `agentop.exe` and `cortex.exe` (and any `agentop.exe.old-*`, `cortex.exe.old-*`, `agentop.exe.new-*` or `cortex.exe.new-*` an update left beside them), and remove their folder from your user `Path` if you added it only for them.
4. Optional, and separate: delete `~/.cortex`. That deletes everything Cortex kept, including the session archive, the cost ledger and the TLS bridge's CA.

## Not on Windows yet

These are tracked in #1520:

- A background service: `cortex service` refuses on Windows, so the proxy runs only while its terminal is open.
- `cortex setup`, `cortex update` and `cortex uninstall` refuse and say so. Use the steps above.
- Inside a session, tools other than Node (`git`, `curl`, Python) don't trust the TLS bridge yet, so their HTTPS requests through Cortex can fail certificate checks.
- `agentop.exe` is a shim: the commands are in `cortex.exe`, and `agentop <command>` runs `cortex.exe <command>`. On Unix the shim replaces itself with `cortex`; Windows has no such call, so it stays as the parent and Task Manager shows both. `agentop` passes the exit code through either way, and a console `Ctrl-C` reaches the child because Windows sends it to the whole group. Both `.exe` files have to be in the same folder, or `cortex.exe` on your `Path`.

## Troubleshooting

Run `cortex doctor` first. Each line that starts with `✗` names the command that repairs it.

**The viewer has dark stripes on a light terminal.** The viewer cannot ask a Windows terminal for its background colour, so it uses the dark palette. On a light terminal, set `$env:AGENTOP_THEME = 'light'` before `cortex observe`, or put `theme: light` in `~/.cortex/agentop-config.yaml`. `dark` and `auto` are the other values.

**SmartScreen blocks `cortex.exe` or `agentop.exe`.** The binaries are not signed yet. The installer removes the "downloaded from the internet" mark; after a manual install, run `Unblock-File` on each `.exe` (or on the zips before unzipping).

**`cortex` or `agentop` is not recognized.** Open a new terminal: an open terminal keeps the `Path` it started with. If a new terminal still does not find them, check that the install folder is on your user `Path`: `[Environment]::GetEnvironmentVariable('Path', 'User')`.

**Claude Code says `502 Cortex is routed in this environment (HTTPS_PROXY) but is not serving`.** Claude Code is connected but Cortex is not running. Start `cortex serve --local` in a terminal, or disconnect Claude Code with `cortex configure claude-code disable`.

**A tool in the session fails with a certificate error.** On Windows only Node tools trust the TLS bridge's CA so far. `cortex exec --print` lists the CA files; tools that read `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE` or `GIT_SSL_CAINFO` can be pointed at `~/.cortex/ca/bundle.crt` (the bridge CA plus the platform roots). See [Any other agent](agents/any-agent.md).

**`cortex serve --local` says it can't parse `~/.cortex/config.yaml`.** A config written by an earlier Windows build can hold a Windows path that is not valid YAML. Delete `~/.cortex/config.yaml` and run `cortex serve --local` again: it writes a fresh one.

**A port is already in use.** Cortex listens on `127.0.0.1:47600` (the proxy), `47601` (the session API), `47602` (stats) and `47604` (health). Another `cortex` still running in another terminal is the usual cause. To see what holds a port: `Get-NetTCPConnection -LocalPort 47600 | Select-Object OwningProcess`, then `Get-Process -Id <pid>`.

**The download fails, or the agent's requests fail, on a corporate network.** The installer downloads from `github.com` and `api.github.com`; if your network blocks them, install by hand from a machine that can reach them. Cortex connects to the model server itself, so it needs the network access your agent had: on a network that needs a VPN to reach the server, connect the VPN before you start `cortex serve --local`. Rows that show `dial-failed` in `cortex observe` mean Cortex could not reach the server.

For more, read [Troubleshooting](troubleshooting.md).
