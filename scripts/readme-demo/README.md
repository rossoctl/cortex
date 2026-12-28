# readme-demo

Generates `docs/assets/cortex-demo.svg`, the animated demo on the repo README.

```sh
go run .                    # regenerate the committed asset
go run . -out /tmp/x.svg    # write somewhere else
go run . -stills            # regenerate the still screens in docs/assets/agentop/
                            # and docs/assets/walkthrough/
go test ./...               # includes the staleness checks
```

## The stills

`stills.yaml` makes the screens of [Using cortex](../../docs/using-cortex.md), and
`walkthrough.yaml` those of [A walkthrough of Cortex](../../docs/walkthrough.md): one
still SVG for each beat, named for its label, in `docs/assets/agentop/` and
`docs/assets/walkthrough/`. They come from the same capture as the demo. Each beat
needs `alt`, the image's description. Keys accumulate from beat to beat, as in the
demo. A fixture's `pipeline:` list gives the Pipeline pane stand-in plugins with real
names (`fixturepipeline.go`), and `available:` the plugins listed under its available
heading. There is no Usage still: the replay puts its tokens in one bucket, so the
chart is one bar. The spend breakdown needs a grid of at least 29 rows.

A beat's `marks:` circle text on its screen, for the doc to point at. Each one names
the text, not a position, so it follows the text when the layout moves, and the run
fails when the text is not there: `{text: "SAVED~", down: 4}` circles a column
heading and the four cells under it. `all: true` circles every place the text is,
`color: green` tells a second kind of thing apart from the red default, and circles
of one color on rows next to each other become one.

`walkthrough.yaml` also uses these fixture fields:

- On a turn: `saved_usd` is what context-guru saved, and `repeat: N` makes the turn
  N turns in a row.
- On a session: `project` is the repository the Agents pane splits its spend by,
  `no_record: true` marks it as not recorded, `agent` is `claude-code` (the default),
  `bob` or `codex`, and `ago` moves it back in time, such as `26h`. With two agents
  or more, agentop opens on the Agents pane, and the capture goes to Sessions first.
- On the replay: `name_subagents: true` names each subagent block by the task of the
  Agent call that started it, `invocations: true` adds the plugin runs that a
  laptop install records on each model call, and `spread_usage: true` files its
  usage at each event's own time, so the Usage pane has a bar for each stretch of it.
- `keep_clock: true` keeps the times on the screen as agentop draws them. It needs a
  replay, which stops the clock.
- A plugin's `requires` and `requires_any` are the dependencies the Pipeline pane's
  DEPS column checks, and its `config` is the running config that `/v1/pipeline`
  serves. The inference-router's `servers` are what the server picker lists.
- `laptop: true` makes the Cortex a laptop install's: the sessions are kept on disk
  too, in a session archive in the scratch HOME, and agentop is attached to it as
  this machine's Cortex, so `S` opens. `import: true` serves `cortex import`, and
  `transcripts` are invented sessions in Claude Code's and Codex's own transcript
  files for it to find. The importers read the scratch HOME only.
- On a beat, `shell` runs a `cortex` command line, such as `cortex cost --window 7d`,
  against the fixture's Cortex, in place of keys. The still is the command and what
  it printed, as tall as the output and as wide as its longest line. The command is
  the real one, so its output in the still changes when the command's does.

## What it is

A 50-second animated SVG that follows the README's quick start: the install one-liner,
`cortex configure claude-code enable` in a new terminal, three Claude Code sessions
started as usual, then `cortex observe`. In the viewer, the Timeline pane shows one
session's main agent and its five subagents as they work: the bars grow, the
subagents hand back one by one, and each row has its `tok/s`. Then the events pane of
another session shows each tool call as its own row, and Enter on one opens the call
and its output.

**The viewer screens are rendered by the real viewer.** `tuicapture.go` starts a real
`session.Store`, `usage.Aggregator` and `ledger.Writer`, attaches the
production Bubble Tea model to them through the real HTTP API, feeds events, and
captures `View()`. So every column heading, bar and figure in the asset came out of
the shipping code path, and a UI change shows up on the next regeneration instead of
quietly making the demo a lie.

**Nothing is screen-recorded, and no text is real.** `demo.yaml` holds the storyboard.
Two of the sessions are invented. The live one is the shape of a real Claude Code
session, scrubbed: only its times, token counts, models, tool names and ids, and the
markers that link a subagent to its parent are kept. Every message is a hash, and the
subagent labels and commands are invented. `testdata/README.md` says how it was made.
`HOME` is redirected to a scratch directory for the whole run, so the generator cannot
read your Claude Code history even by accident.

## Editing the demo

Edit `demo.yaml`, run `go run .`, commit both. The generator fails loudly rather
than producing something subtly wrong: act runtimes must sum to `total`, a shell
act whose content cannot be typed inside its runtime is an error, and so is one
that overflows the grid.

A shell step with `ansi: true` is drawn exactly as the program writes it to a
terminal: its lines carry SGR escapes, spelled `\e` in YAML, and are decoded as the
viewer screens are. The install act is one, because setup's colours are what make it
read as setup. `bar: N` makes line N a progress bar that fills during its own delay.

To see a frame at a chosen moment, inject a global negative delay — every animation
shares one absolute timeline, so this seeks all of them at once:

```sh
python3 - <<'EOF'
import pathlib
p = pathlib.Path('../../docs/assets/cortex-demo.svg')
pathlib.Path('/tmp/t30.svg').write_text(
    p.read_text().replace('</style>', '*{animation-delay:-30s!important}\n</style>'))
EOF
# then open /tmp/t30.svg, or screenshot it with headless Chrome
```

`--virtual-time-budget` does **not** work for this: it leaves an `<img>`-embedded
SVG's animation clock at zero, so every screenshot comes back identical and looks
like proof that nothing animates.

## Why the asset is committed

GitHub cannot build it. The README references the SVG as an image, which camo
proxies and the browser renders in image mode — no scripts, but declarative CSS
animation runs, which is why none of this uses JavaScript.

## Things that will bite you

- **State groups hide with `opacity`, not `visibility`.** `visibility` is
  inheritable, but a descendant may re-declare `visible` and show through a hidden
  ancestor — and every row reveal does exactly that. Using `visibility` drew all
  nine states on top of each other.
- **Fixtures must carry real `Tools` and `Messages` arrays, not just the counts.**
  `sessionapi.summarizeEvent` recomputes `ToolCount = len(Tools)` and then nils the
  array, so counts alone arrive as zero, and the `CTX(1M)` fold skips any
  response with no manifest. Same for `AgentRole: main`.
- **Do not drop Bubble Tea commands that miss their deadline.** Their goroutines
  hold the model's timer chain; dropping them permanently stops the 2s sessions
  refresh. `pump` parks them and reads them later.
- **Give the replay's cost to the ledger before the API server starts.** The spend
  band's four spans each poll on their own cadence, so cost arriving afterwards
  produced screens where `LAST 1H` exceeded `THIS MONTH`. Only the replay's events
  arrive live; its cost goes in at the start, dated then.
- **With a replay, the clock stops at each beat's moment.** The timeline cuts its
  cells from "now", so a clock that moved during a settle moved every cell by however
  long that settle took, and two runs differed. The store also dates a session's
  update by this clock, so events recorded before the start set it to their own time:
  a tie leaves the sessions list's order to chance.
- **A beat's `frames: N` is what makes the replay read as live.** Each frame is a
  capture. Rows that two frames share are drawn once, in `<defs>`, and touching cells
  of one colour merge into one rect: without both, the asset was twice its budget.
