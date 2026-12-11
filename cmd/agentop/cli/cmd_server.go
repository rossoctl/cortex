package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/cmd/agentop/servers"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
	"github.com/rossoctl/cortex/core/portable"
)

// routerName is the inference-router plugin's registered name: the outbound entry
// every `agentop server` form reads and writes. servers.PluginName, which the TUI's S
// picker writes too.
const routerName = servers.PluginName

const serverUsage = `cortex server — choose the inference server each coding agent's new sessions use

Usage:
  cortex server [--config PATH]
  cortex server add <name> <url> --main WORD --helper WORD [--key-stdin] [--yes] [--config PATH]
                     [--api PROTOCOL=PATH]... [--auth-header NAME] [--header NAME=VALUE]...
  cortex server remove <name> [--yes] [--config PATH]
  cortex server rename <name> <new-name> [--config PATH]
  cortex server use <name> --agent <agent> [--config PATH]
  cortex server reset --agent <agent> [--config PATH]
  cortex server use <name> --key-of <server> [--config PATH]
  cortex server reset --key-of <server> [--config PATH]
  cortex server move <session-id> <name|own> [--config PATH]

With no action, lists the servers, the model each one's main and helper word
names now, and the agents routed to each.

A server is a gateway, such as LiteLLM, with its own URL and key. Routing is per
agent and opt-in: until "use" gives an agent a server, its traffic goes wherever
the agent sends it. Once it does, the agent's inference goes to the server
wherever the agent addressed it — its provider, Anthropic, OpenCode Zen, Bob's
gateway — so the agent itself needs no setting beyond going through Cortex. A
session stays on the server it started on, so a change applies to new sessions
only, and a proxy restart moves none, since each session's server is kept in
~/.cortex. A conversation that began before routing was set up stays where the
agent sends it.

"use <name> --key-of <server>" sends the new sessions that send <server>'s
key to <name>, through the router's key_routes: map. One hop only. An
agent's own server, from "use --agent", wins over it. "reset --key-of
<server>", or "use <server> --key-of <server>", removes the entry.

"add" reads the server's API key at a prompt that does not echo, or from stdin
with --key-stdin; it is never an argument. Adding a name that exists asks before
replacing its URL, key and models (--yes skips the question), which is also how a
key is rotated. --api names a protocol the server serves and its path
(anthropic-messages, chat-completions or responses), --auth-header the header
that carries the key, and --header a fixed header for every request.

"remove" refuses a server an agent is routed to, a session was moved to or a
key_routes: entry names, and names the commands that take them off it.
Removing the only server takes the router's entry out with it, leaving the
config as it was before the first "add". When running sessions last used that
server, or the proxy cannot say, it asks first, since they then go where their
agent sends them (--yes skips the question).

"rename" gives a server a new name, and the agents, sessions and key routes
that name it follow: its URL, key and models stay as they are, and so does its
place in the file. The running sessions on it move with it, and so does a
session moved there earlier. Another the proxy no longer holds gets an error
asking for a new session if it is resumed.

A request goes with the model the agent asked for. Only when the server refuses
that model is it sent again, once and before the agent sees the refusal, with
one of the server's own: the newest model whose name contains --main for a
request with tools, the agent's main work, and the one --helper names for a
request without, such as a title. "add" reads the server's model list and
refuses a word that names none of its models.

Every change is written to ~/.cortex/config.yaml, or to --config PATH, and returns
once the proxy has reloaded it. Nothing restarts. Flags go after the action.

Setting up a server — a gateway's key, or a local model's install, model and
context length — is walked at
https://github.com/rossoctl/cortex/blob/main/docs/inference-servers.md
`

// runServer handles the `server` subcommand. Returns the process exit code.
func runServer(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	action := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	switch action {
	case "":
		return serverList(args, stdout, stderr)
	case "help":
		fmt.Fprint(stdout, portableServerUsage())
		return 0
	case "add":
		return serverAdd(args, stdin, stdout, stderr)
	case "remove":
		return serverRemove(args, stdout, stderr)
	case "rename":
		return serverRename(args, stdout, stderr)
	case "use":
		return serverUse(args, stdout, stderr)
	case "reset":
		return serverReset(args, stdout, stderr)
	case "move":
		return serverMove(args, stdout, stderr)
	}
	fmt.Fprintf(stderr, "cortex server: unknown action %q\n\n", action)
	fmt.Fprint(stderr, portableServerUsage())
	return 2
}

// serverFlags parses flags and positional arguments in any order, so
// `agentop server use glm --agent claude-code` reads as written; the flag package
// alone stops at the first positional argument and would leave --agent unparsed.
// ok is false when the command should stop, with code its exit status: 0 for a help
// request, which goes to stdout, and 2 for a bad flag.
func serverFlags(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) (pos []string, code int, ok bool) {
	return actionFlags(flags, args, stdout, stderr, portableServerUsage)
}

// actionFlags is serverFlags for any command whose actions parse this way, with usage the
// text a help request or a bad flag prints. `script` parses through here too and passes its
// own usage, so `script list --help` describes script rather than server (clawgenti on
// #2478).
func actionFlags(flags *flag.FlagSet, args []string, stdout, stderr io.Writer, usage func() string) (pos []string, code int, ok bool) {
	flags.SetOutput(stderr)
	flags.Usage = func() {}
	for {
		if err := flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(stdout, usage())
				return nil, 0, false
			}
			fmt.Fprint(stderr, usage())
			return nil, 2, false
		}
		rest := flags.Args()
		if len(rest) == 0 {
			return pos, 0, true
		}
		// Parse consumed a "--": everything after it is positional.
		if used := len(args) - len(rest); used > 0 && args[used-1] == "--" {
			return append(pos, rest...), 0, true
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// portableServerUsage is serverUsage, with a first paragraph in portable mode saying where
// the changes go instead of ~/.cortex (clawgenti on #2477).
func portableServerUsage() string {
	if !portableReq.On {
		return serverUsage
	}
	return portableSpell("In portable mode (cortex --portable server): every change is written to this\n"+
		"directory's ./"+portable.DirName+"/config.yaml, or to --config PATH, and the portable\n"+
		"proxy keeps each session's server in memory, not in ~/.cortex.\n\n") +
		// The body too, not only the paragraph above it: it named `cortex server ...` and said a
		// session's server is kept in ~/.cortex, both of which are the install's (bingo run on
		// #2478).
		portableUsageText(strings.Replace(serverUsage, "a proxy restart moves none, since each session's server is kept in\n~/.cortex.",
			"a session's server is kept in the portable\nproxy's memory, so a restart forgets it.", 1))
}

// serverCmd is a server command line for the user to run: `cortex server ARGS`, or in
// portable mode `cortex --portable server ARGS` (spelled as the binary is named), so a hint
// keeps the user in this directory's config instead of sending them to ~/.cortex
// (clawgenti on #2477). Unchanged with portable mode off.
func serverCmd(args string) string { return serverCommandName() + " " + args }

// serverCommandName is the server command itself: `cortex server`, or in portable mode
// `cortex --portable server`, spelled as the binary is named.
func serverCommandName() string {
	if portableReq.On {
		return portableSpell("cortex --portable server")
	}
	return "cortex server"
}

// observeCmdName is the viewer's command as the user should run it: `cortex observe`, or in
// portable mode `cortex --portable observe`, spelled as the binary is named (bingo run on #2478:
// "press S on cortex's agents pane" named the install's viewer).
func observeCmdName() string { return portableUsageText("cortex observe") }

// serverTarget is the config `agentop server` reads and writes, and the stats URL
// whose /reload/status confirms a write — "" when no proxy answers there.
//
// Not localEditTargets, which it otherwise mirrors: that returns no path at all when
// the proxy is down, and a write with no proxy running is still worth making, since
// it applies at the next start. And --config names a file localEditTargets cannot.
func serverTarget(configPath string) (cfg *config.Config, path, statsURL string, err error) {
	if configPath == "" && portableReq.On {
		// Portable mode: this directory's own config, which its proxy watches and reloads
		// (#2474). Never ~/.cortex/config.yaml, which would change an install from inside a
		// portable directory; and not a borrowed Cortex's, whose directory is not this one.
		own, ok := portableOwnDir()
		if !ok {
			return nil, "", "", errors.New(portableSpellf("no portable Cortex was started in this " +
				"directory, so there is no config here to change. Start one with `cortex --portable`, " +
				"or name a config with --config"))
		}
		if err := portableOwnLinks(own); err != nil {
			return nil, "", "", err
		}
		configPath = own.Config
		// A change is checked by loading the whole config from a temporary file: in this
		// directory's edits/, as observe's e does, not the system temp directory (CodeRabbit
		// on #2477).
		edit.SetTempDir(own.Edits)
	}
	if configPath == "" {
		cfg, path, err = localCortexConfig()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", "", errors.New("no Cortex config at ~/.cortex/config.yaml; install Cortex with `cortex setup`, or name a config with --config")
		}
	} else {
		path = configPath
		cfg, err = config.Load(path)
	}
	if err != nil {
		return nil, "", "", err
	}
	if statsURL = dialURL(cfg.Stats.StatsAddress); statsURL != "" && !localStatsUp(statsURL) {
		statsURL = ""
	}
	return cfg, path, statsURL, nil
}

// serverWriteTarget is serverTarget for an action that changes the router. It
// refuses in praxis mode, where the change has no effect. A list does not refuse:
// it shows the file.
func serverWriteTarget(configPath string) (cfg *config.Config, path, statsURL string, err error) {
	if cfg, path, statsURL, err = serverTarget(configPath); err == nil {
		err = praxisRefusal(cfg, path, statsURL)
	}
	if err != nil {
		return nil, "", "", err
	}
	return cfg, path, statsURL, nil
}

// readRouter is the router entry's config, decoded without the plugin's validation
// so a listing still works on a config the proxy would refuse. present is false
// when the outbound chain has no router entry.
func readRouter(cfg *config.Config) (c routerconfig.Config, present bool, err error) {
	for _, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name != routerName {
			continue
		}
		if len(e.Config) > 0 {
			if err := json.Unmarshal(e.Config, &c); err != nil {
				return routerconfig.Config{}, true, fmt.Errorf("the %s entry's config: %w", routerName, err)
			}
		}
		// Agents keyed by CANONICAL name, the same fold the router keys its routing
		// table with (pipeline.FoldAgentNames), so what `server` lists, checks and
		// changes agrees with what the proxy routes: a config written before an
		// agent-name rename still names the agent today's spelling on both sides.
		c.Agents = pipeline.FoldAgentNames(c.Agents)
		return c, true, nil
	}
	return routerconfig.Config{}, false, nil
}

// routerInactive is why the router entry in cfg routes nothing although it is in
// the chain, or "" when it routes: its on_error, worded by servers.Inactive, which
// the TUI's S shares. path is the config file, for the fix.
func routerInactive(cfg *config.Config, path string) string {
	for _, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name == routerName {
			return servers.Inactive(e.OnError, homeTilde(path))
		}
	}
	return ""
}

// agentsOn lists the agents routed to server, sorted.
func agentsOn(c routerconfig.Config, server string) []string {
	var out []string
	for agent, s := range c.Agents {
		if s == server {
			out = append(out, agent)
		}
	}
	slices.Sort(out)
	return out
}

// agentsCell is the last cell of server's row in the listing: the agents routed to
// it and, when its key goes to another server, "its key → <server>".
func agentsCell(c routerconfig.Config, server string) string {
	cell := agentsOn(c, server)
	if to := c.KeyRoutes[server]; to != "" && to != server {
		cell = append(cell, "its key → "+to)
	}
	return strings.Join(cell, ", ")
}

func serverList(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	cfgPath := flags.String("config", "", configFlagUsage())
	pos, code, ok := serverFlags(flags, args, stdout, stderr)
	if !ok {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "cortex server: unexpected argument %q; the action comes first: %s\n", pos[0], serverCmd("<action> [flags]"))
		return 2
	}
	cfg, path, statsURL, err := serverTarget(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "cortex server: %v\n", err)
		return 1
	}
	c, _, err := readRouter(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "cortex server: %v\n", err)
		return 1
	}
	if len(c.Servers) == 0 {
		if praxisRefusal(cfg, path, statsURL) != nil {
			fmt.Fprintln(stdout, "No inference servers yet. Praxis mode is on, so `"+serverCmd("add")+"` has no effect.")
			return 0
		}
		fmt.Fprintln(stdout, "No inference servers yet. Add one:")
		fmt.Fprintln(stdout, "  "+serverCmd("add <name> <url> --main WORD --helper WORD"))
		return 0
	}

	// Every row has all four cells, the agents one empty when no agent is routed
	// there: tabwriter aligns a column only across consecutive rows that have it, so
	// a short row would restart the alignment below it. The padding that leaves after
	// the mapping of such a row is trimmed.
	var table strings.Builder
	tw := tabwriter.NewWriter(&table, 0, 0, 3, ' ', 0)
	for _, name := range slices.Sorted(maps.Keys(c.Servers)) {
		s := c.Servers[name]
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", name, servers.Host(s), resolvedWords(s), agentsCell(c, name))
	}
	tw.Flush()
	// The detail lines go under each row after the table is aligned: a line with no
	// tab would restart tabwriter's columns below it.
	names := slices.Sorted(maps.Keys(c.Servers))
	i := 0
	for line := range strings.Lines(table.String()) {
		fmt.Fprintln(stdout, strings.TrimRight(line, " \n"))
		for _, d := range protocolLines(c.Servers[names[i]]) {
			fmt.Fprintln(stdout, "      "+d)
		}
		i++
	}
	fmt.Fprintln(stdout)

	if why := routerInactive(cfg, path); why != "" {
		printCheck(stdout, false, why)
	}
	return 0
}

// protocolLines is s's api, auth_header and header names, one line each that s has.
// Header values are never shown: they can hold a credential.
func protocolLines(s routerconfig.Server) []string {
	var out []string
	if len(s.API) > 0 {
		var api []string
		for _, p := range slices.Sorted(maps.Keys(s.API)) {
			api = append(api, p+"="+s.API[p])
		}
		out = append(out, "api: "+strings.Join(api, ", "))
	}
	if s.AuthHeader != "" {
		out = append(out, "auth header: "+s.AuthHeader)
	}
	if len(s.Headers) > 0 {
		out = append(out, "headers: "+strings.Join(slices.Sorted(maps.Keys(s.Headers)), ", "))
	}
	return out
}

// resolvedWords is a server's main and helper words with the models they name on its
// list now, read with the server's own key, as the router resolves them. A server
// whose list cannot be read says why rather than showing a model it may not name.
func resolvedWords(s routerconfig.Server) string {
	ids, _, err := serverModels(s)
	if err != nil {
		return fmt.Sprintf("%s (model list unavailable: %v)", servers.Mapping(s), err)
	}
	named := func(word string) string {
		if m := routerconfig.Resolve(word, ids); m != "" {
			return word + " → " + m
		}
		return word + " → none of its models"
	}
	return "main " + named(s.Main) + " · helper " + named(s.Helper)
}

// serverModels is s's model list and the auth header that worked. A var so tests
// can stand in for a server.
var serverModels = fetchServerModels

func fetchServerModels(s routerconfig.Server) ([]string, string, error) {
	ep, err := routerconfig.ParseURL(s.URL)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return routerconfig.FetchModels(ctx, routerconfig.NewModelsClient(), ep,
		routerconfig.Auth{Key: s.Key, Header: s.AuthHeader, Headers: routerconfig.HeaderOf(s.Headers)})
}

// printCheck writes one check as "  ✓ text", wrapped at 80 columns with the
// continuation lines under the text.
func printCheck(w io.Writer, ok bool, text string) {
	mark := "✓"
	if !ok {
		mark = "✗"
	}
	line, words := "  "+mark, 0
	for _, word := range strings.Fields(text) {
		if words > 0 && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) > 80 {
			fmt.Fprintln(w, line)
			line = "   "
		}
		line += " " + word
		words++
	}
	fmt.Fprintln(w, line)
}

// homeTilde shows path with the home directory as ~, the way the docs name it.
func homeTilde(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if rel, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.Join("~", rel)
	}
	return path
}
