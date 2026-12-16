# Your data

Where Cortex keeps what it records, what it sends, and how to turn that off.

- **Local only.** Cortex listens on `127.0.0.1`. It contacts the servers your agent asks
  for, or the one you route it to. What else it sends, and to where, is in
  [What leaves your machine](#what-leaves-your-machine).
- **Your own CA,** created locally in `~/.cortex/ca`. Never added to a keychain by Cortex.
- **Bad certificates aren't intercepted.** When a server's certificate fails, Cortex
  leaves that connection encrypted end to end.
- **Changes requests by default** to make the context smaller
  ([context-guru](plugin-catalog.md#plugins-on-a-laptop)). The same page shows
  how to only measure.
- **The effort offer reads two short pieces of a request** when it is on (`ultrahigh` with
  `engine.effort_experiment.enabled: true`, or `engine.effort_offer.enabled: true`): its own offer
  marker in an assistant message, and the one short reply after it. It keeps no text. It keeps one
  flag for each thread in the engine's store. The effort guide block reads no text.
  [Details](context-guru-plugin.md#effort-offer-engineeffort_experiment-engineeffort_offer).
- **History on disk** in [`~/.cortex/sessions`](laptop-service.md#session-history-is-kept-in-cortexsessions)
  and `~/.cortex/cost`. `cortex uninstall` removes Cortex;
  `--purge` also deletes `~/.cortex`.

## What leaves your machine

- **Savings metrics go to a central collector.** Every 60s Cortex pushes its counters (tokens
  and dollars saved, request counts and timings, by model) to
  `https://cortex-central.apps.epoc001.ete14.res.ibm.com/cortex`. No prompt, path, host,
  session or key is sent. It is on in the built-in config, and the installer, `cortex setup`
  and `cortex serve --local` say so when they write that config.
  [How to turn it off, and the details](laptop-service.md#the-metrics_push-configuration).
- **Cortex's own calls:** LiteLLM's public [price list](pricing.md), hourly
  (`pricing.bundled: false` turns it off), the model list of any server you add, and
  the context-guru model calls and the cache keep-alive pings, on your agent's own key.
