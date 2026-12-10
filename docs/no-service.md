# Without a service

A service suits daily use: it starts the proxy at login, and it installs new releases on its own.
For a first look, or on a machine where you do not want a service, run Cortex one of
these two ways.

## Try it in a terminal

Nothing runs on its own this way. `Ctrl-C` stops Cortex.

1. Install the binaries and `PATH` only, with the install command from the
   [README quick start](../README.md#quick-start) and `--install-only`:

   ```sh
   curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh -s -- --install-only
   ```

   This writes no config, installs no service and starts nothing. Open a new terminal.
2. Start the proxy:

   ```sh
   cortex serve --local
   ```

   If `~/.cortex/config.yaml` does not exist, it writes it, with the metrics push on, and
   prints what the push sends and how to turn it off. It listens on `127.0.0.1:47600`.
   Leave this terminal open.

   To write the config with the push off, run `cortex serve --local --metrics-push=off`
   the first time. The flag applies only to a new config.
3. In a second terminal, [connect your agent](getting-started.md#connect-your-agent) and start it.
   To send one session only, without changing any settings, run `cortex exec -- <command>`.
4. In a third terminal, run `cortex observe`.

**Start `cortex serve --local` before your agent.** A connected agent sends its traffic
to Cortex, so while Cortex is not running, the agent's requests fail. Start
`cortex serve --local` again, or disconnect the agent with
`cortex configure <agent> disable` and restart the agent.

Nothing installs new releases this way. To update, stop Cortex with `Ctrl-C`, run the
install command from step 1 again, with `--install-only`, and start `cortex serve --local`
again. Do not use `cortex update` here: once `~/.cortex/config.yaml` exists, it runs a
full setup, which installs a service.

To undo it, press `Ctrl-C`, disconnect each agent, and run `cortex uninstall`
(see [Undo it](getting-started.md#undo-it)).

## Keep it running without a service

Add `--no-service` to the install command:

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh -s -- --no-service
```

Setup does each step in [What setup did](getting-started.md#what-setup-did), but it does not install a service.
It runs the proxy in the background as `cortex --local --supervise`.
The process id is in `~/.cortex/proxy.pid`, and the output goes to `~/.cortex/proxy.log`.

- The `--supervise` parent restarts the proxy after a crash.
- Nothing starts it again after a reboot or at login. To start it, run
  `cortex setup --no-service`.
- Nothing installs new releases. Run `cortex update` to update, while the proxy runs.
- To stop it, run `kill $(cat ~/.cortex/proxy.pid)`. `install.sh --stop` and
  `cortex uninstall` also stop it.
- `cortex update` and `cortex doctor` know that Cortex runs without a service while
  `~/.cortex/proxy.pid` is there. Then `cortex update` keeps `--no-service`, and so do
  the fixes that doctor names, so neither installs a service. `install.sh --stop`
  deletes that file, so after it, both install a service. Start Cortex again with
  `cortex setup --no-service` first.

The same rule applies here: while the proxy is stopped, a connected agent's requests fail.

## Restart Cortex without a service

Some pages say to run `cortex service restart` after a change, because Cortex reads some
settings only when it starts. Without a service, that command restarts nothing.
Restart Cortex this way instead:

- In a terminal: press `Ctrl-C` where `cortex serve --local` runs, and run it again.
- In the background: run `cortex setup --no-service --restart`. It stops the background
  proxy, waits for it to exit, and starts it again. Do not run `kill` and then
  `cortex setup --no-service` back to back: setup can find the old proxy still running,
  start nothing, and leave no Cortex once it exits.

The same goes for `cortex service stop` and `cortex service start`: stop or start Cortex
in the way that matches how you run it.

## Move to a service later

Run the install command again, without `--no-service`.
Setup stops the background proxy in `~/.cortex/proxy.pid` and installs the service in its place.
It does not stop a `cortex serve --local` in a terminal: press `Ctrl-C` there first.
If a later step fails, setup removes the service and starts the background proxy again.

The service install and its updates are in [Laptop service](laptop-service.md).
To go back to the start, read [Getting started](getting-started.md).
