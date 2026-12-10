// Package servers is what agentop's `server` subcommand and its TUI share about the
// inference-router: the entry's name, the check every write passes, how a server is shown, and
// which server a host belongs to.
//
// A package of its own because the subcommands live in package main, which the tui package
// cannot import, and because the generic writer in edit must stay generic: it knows nothing about
// any plugin, so the router's rules cannot live there. Two copies of Verify would be two answers
// to "may agentop write this", and the proxy only accepts one.
package servers

import (
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
	"github.com/rossoctl/cortex/core/session"
)

// PluginName is the inference-router plugin's registered name: the outbound entry every server
// write reads and changes.
const PluginName = "inference-router"

// Verify is the check every write of the router's config makes of its result: the router entry
// must pass the plugin's own validation, so agentop never writes a config the proxy will refuse
// to reload. It is edit.ConfigWrite.Verify for every caller.
func Verify(cfg *config.Config) error {
	for _, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name == PluginName {
			if _, err := routerconfig.Decode(e.Config); err != nil {
				return fmt.Errorf("%s config: %w", PluginName, err)
			}
		}
	}
	return nil
}

// Inactive is why a router entry under policy, its on_error, routes nothing, or "" when it
// routes. Under observe the router redirects nothing and records observe/would_route where it
// would have routed; under off it does not run. Either way a server given to an agent changes no
// traffic, and whatever said the agent's sessions now go there would be wrong. file is the config
// file as the caller shows it, for the fix; whether the result is "" does not depend on it.
//
// One wording for `agentop server`, which reads the policy off the file, and the TUI's S, which
// reads it off /v1/pipeline, so the two say the same thing about the same router.
func Inactive(policy pipeline.ErrorPolicy, file string) string {
	fix := fmt.Sprintf("Remove on_error from the entry in %s, or set it to enforce, to route.", file)
	switch policy.Resolved() {
	case pipeline.ErrorPolicyObserve:
		return fmt.Sprintf("The %s entry runs under on_error: observe, so nothing is routed: a request it would "+
			"route is only recorded, as observe/would_route. %s", PluginName, fix)
	case pipeline.ErrorPolicyOff:
		return fmt.Sprintf("The %s entry runs under on_error: off, so it does not run and nothing is routed. %s", PluginName, fix)
	}
	return ""
}

// AgentChanges routes agent's new sessions to server, or stops routing it when
// server is "": the changes `agentop server use`, `agentop server reset` and the
// TUI's S picker make. ONE AGENT'S SPELLINGS AND NOTHING ELSE: a removal for every
// spelling the agent ever had — so a retired one ("bob-shell" beside "bob") cannot
// sit beside the canonical key and fold back into routing once it is gone — plus,
// when routing, the one set of the canonical key.
//
// PER-KEY, NOT A WHOLE-MAP REPLACEMENT, deliberately: the write must not depend on
// a snapshot of the agents: map, or a concurrent write for a different agent — a
// shell `server use` while the TUI's picker is open, its view up to a poll stale —
// is silently reverted. Per-key changes touch only this agent's spellings, so
// sibling keys, their order and their comments survive byte for byte, and a removal
// of a spelling the file does not name is a no-op.
//
// agent is the agent to change, itself canonical — callers fold the name they were
// given.
func AgentChanges(agent, server string) []edit.ConfigChange {
	var changes []edit.ConfigChange
	for _, spelling := range pipeline.AgentSpellings(agent) {
		if server != "" && spelling == agent {
			continue // the set below replaces this key in place
		}
		changes = append(changes, edit.ConfigChange{
			Chain: "outbound", Plugin: PluginName, Path: []string{"agents", spelling},
		})
	}
	if server != "" {
		changes = append(changes, edit.ConfigChange{
			Chain: "outbound", Plugin: PluginName, Path: []string{"agents", agent},
			Value: edit.ScalarValue(server),
		})
	}
	return changes
}

// SessionChanges is the config write that moves one session to server, "" to
// stop routing it: the changes `agentop server move` and the TUI's S picker on a
// session row make. Unlike AgentChanges there are no retired spellings to fold:
// a session id is opaque. Per-key, for the same reason AgentChanges is.
//
// "" IS A VALUE, NOT A REMOVAL: the entry must stay, because the session's pin
// would otherwise route it right back — the pin the move (or the routing the user
// is undoing) settled. The entry is inert once the pin matches it.
func SessionChanges(session, server string) []edit.ConfigChange {
	return []edit.ConfigChange{{
		Chain: "outbound", Plugin: PluginName, Path: []string{"sessions", session},
		Value: edit.ScalarValue(server),
	}}
}

// KeyRouteChanges sends the new sessions that send server from's key to server
// to: the change `agentop server use --key-of` and `agentop server reset --key-of`
// make. Per-key, for the same reason AgentChanges is. When to is "" or from, the
// change removes the entry: a key goes to its own server with no entry. A removal
// of an entry that the file does not have is a no-op.
func KeyRouteChanges(from, to string) []edit.ConfigChange {
	ch := edit.ConfigChange{Chain: "outbound", Plugin: PluginName, Path: []string{"key_routes", from}}
	if to != "" && to != from {
		ch.Value = edit.ScalarValue(to)
	}
	return []edit.ConfigChange{ch}
}

// PruneSessions is the removals for every sessions: override whose session is
// neither live nor archived — inert config a move left behind. The caller decides
// liveness; a nil or empty set means nothing can be seen dead, and nothing is
// pruned: a live session must never lose its override to a blind prune.
func PruneSessions(cfg routerconfig.Config, live map[string]bool) []edit.ConfigChange {
	if len(live) == 0 {
		return nil
	}
	var changes []edit.ConfigChange
	for _, id := range slices.Sorted(maps.Keys(cfg.Sessions)) {
		if !live[id] {
			changes = append(changes, edit.ConfigChange{
				Chain: "outbound", Plugin: PluginName, Path: []string{"sessions", id},
			})
		}
	}
	return changes
}

// Host is how a server's URL is shown: its host, or the whole URL for plain http, so a server
// whose traffic crosses the network unencrypted says so.
//
// A URL the router refuses shows nothing of itself, not even its host: the likeliest reason it
// is refused is a pasted key, and a key given as a username that contains '/', '?' or '#' ends
// the authority early, so url.Parse takes the key for the host (https://sk-.../x@gw.example
// parses with Host "sk-..."). No parentheses either: `server add` already puts this in some.
func Host(s routerconfig.Server) string {
	ep, err := routerconfig.ParseURL(s.URL)
	if err != nil {
		return "not a valid URL"
	}
	if ep.Scheme == "http" {
		return ep.URL()
	}
	return ep.Host
}

// Mapping is a server's main and helper words in one phrase, as the config gives
// them; what each resolves to is the server's list's to say.
func Mapping(s routerconfig.Server) string {
	return "main " + s.Main + " · helper " + s.Helper
}

// ForHost is the server whose host hostport names, compared as the plugin matches a request.
// ok is false for a host no server has, and for "".
//
// With two servers on one host, ForHost returns the first name in sorted order. To name a
// session's server, use ForSession.
func ForHost(c routerconfig.Config, hostport string) (name string, ok bool) {
	if names := OnHost(c, hostport); len(names) > 0 {
		return names[0], true
	}
	return "", false
}

// OnHost is every server on hostport's host, compared as the plugin matches a request, in sorted
// order. Servers share a host when they differ by key or by path on one gateway.
func OnHost(c routerconfig.Config, hostport string) []string {
	if hostport == "" {
		return nil
	}
	h := routerconfig.Key(hostport)
	var names []string
	for _, name := range slices.Sorted(maps.Keys(c.Servers)) {
		if ep, err := routerconfig.ParseURL(c.Servers[name].URL); err == nil && ep.Key() == h {
			names = append(names, name)
		}
	}
	return names
}

// OnEndpoint is OnHost narrowed to the servers on hostport's port, where that port tells them
// apart. A usage endpoint keeps the port that the plugin's match drops on a remote host; no port,
// or a scheme's default, names the servers on their default port.
func OnEndpoint(c routerconfig.Config, hostport string) []string {
	names := OnHost(c, hostport)
	if len(names) < 2 {
		return names
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]"), ""
	}
	want := strings.ToLower(host)
	if port != "" {
		want = net.JoinHostPort(want, port)
	}
	if exact := serversWhere(c, names, func(ep routerconfig.Endpoint) bool { return ep.Host == want }); len(exact) > 0 {
		return exact
	}
	if onDefault := serversWhere(c, names, func(ep routerconfig.Endpoint) bool {
		_, _, err := net.SplitHostPort(ep.Host)
		return err != nil && (port == "" || port == defaultPort(ep.Scheme)) // Host carries only a non-default port
	}); len(onDefault) > 0 {
		return onDefault
	}
	return names
}

// defaultPort is the port scheme uses when a URL names none.
func defaultPort(scheme string) string {
	if scheme == "http" {
		return "80"
	}
	return "443"
}

// serversWhere is the names whose server endpoint satisfies keep.
func serversWhere(c routerconfig.Config, names []string, keep func(routerconfig.Endpoint) bool) []string {
	var out []string
	for _, name := range names {
		if ep, err := routerconfig.ParseURL(c.Servers[name].URL); err == nil && keep(ep) {
			out = append(out, name)
		}
	}
	return out
}

// ForSession is the server of session s. It is s.InferenceServer when the config has a server of
// that name. Else it is ForHost of s.InferenceHost: that fallback is for a proxy that does not send
// inferenceServer, and for a name that the config no longer has.
func ForSession(c routerconfig.Config, s session.SessionSummary) (name string, ok bool) {
	if _, ok := c.Servers[string(s.InferenceServer)]; ok {
		return string(s.InferenceServer), true
	}
	return ForHost(c, s.InferenceHost)
}
