package portable

import (
	"path/filepath"
	"strconv"
)

// Paths are the absolute paths a portable run's config names, derived from the approved
// directory. One derivation, read by the template, by the approval listing's absolute
// form, and by the test that asserts every one of them is inside Dir.
type Paths struct {
	Dir        string
	Config     string
	CADir      string
	Sessions   string
	Cost       string
	StateDB    string
	StateDBWAL string
	StateDBSHM string
	Descriptor string
	PID        string
	Stamp      string
	GitIgnore  string
	// SessionMetadata and Events are the viewer's own files (SessionMetadataFile,
	// EventsDirRel), written only by `r` and `y` in `cortex --portable observe`.
	SessionMetadata     string
	SessionMetadataLock string
	Events              string
	Edits               string
	// Plugins holds the script plugins `cortex --portable script install` copies, and the
	// script SDK the proxy writes beside them (PluginsDirRel).
	Plugins string
}

// PathsFor derives every path from an ABSOLUTE directory. Absolute because core refuses
// a relative cost_ledger.dir, a relative session.archive.dir and a relative
// tls_bridge.ca_dir -- "a relative path resolves against the proxy's working directory,
// which is not a property of the config" (cmd/cortex's costLedgerDir says why at length).
// The caller resolves the directory with filepath.Abs before calling.
func PathsFor(dir string) Paths {
	j := func(elem ...string) string { return filepath.Join(append([]string{dir}, elem...)...) }
	return Paths{
		Dir:        dir,
		Config:     j(ConfigFile),
		CADir:      j(CADirRel),
		Sessions:   j(SessionsDirRel),
		Cost:       j(CostDirRel),
		StateDB:    j(StateDBFile),
		StateDBWAL: j(StateDBWALFile),
		StateDBSHM: j(StateDBSHMFile),
		Descriptor: j(DescriptorFile),
		PID:        j(PIDFile),
		Stamp:      j(UpdateStampFile),
		GitIgnore:  j(GitIgnoreFile),

		SessionMetadata:     j(SessionMetadataFile),
		SessionMetadataLock: j(SessionMetadataLockFile),
		Events:              j(EventsDirRel),
		Edits:               j(EditsDirRel),
		Plugins:             j(PluginsDirRel),
	}
}

// Inside reports whether p is inside the approved directory. The test that holds the
// whole mode together calls this on every path core derives from the generated config,
// so a key that defaults to $HOME fails rather than passing review.
func (p Paths) Inside(q string) bool {
	if q == "" {
		return false
	}
	abs, err := filepath.Abs(q)
	if err != nil {
		return false
	}
	return under(filepath.Clean(abs), filepath.Clean(p.Dir))
}

// MandatoryKeys are the config keys a portable run MUST set, each because core's default
// for it is a path outside the approved directory or a listener on every interface.
//
// A LIST WITH A TEST BEHIND IT, not documentation: TestPortableConfig_SetsEveryMandatoryKey
// asserts the generated YAML names every key here, and
// TestPortableConfig_EveryDerivedPathIsInsideTheDirectory loads it and checks what core
// actually resolves. The prototype on cortex-live-distribution had three of these; this
// tree needs more, which is the argument for deriving the list rather than copying it.
var MandatoryKeys = []string{
	// Writes outside the directory if omitted.
	"cost_ledger.dir",     // LedgerEnabled honours a merely-present key; the dir then falls back to ~/.cortex/cost
	"session.archive.dir", // off entirely outside ~/.cortex without it; with it, history survives a restart
	"tls_bridge.ca_dir",   // would be ~/.cortex/ca, which is an INSTALL's CA
	"memory.limit_mb",     // MemoryLimitBytes(localInstall=false) returns 0 otherwise, so no limit at all
	// Binds something unintended if omitted. ApplyPreset fills an EMPTY address, so
	// omitting a key relocates its listener rather than removing it.
	"listener.bind_loopback_only",
	"listener.forward_proxy_addr",
	"listener.session_api_addr",
	"listener.health_addr",
	"listener.transparent_proxy_addr",
	"stats.address",
	// Sends something unintended if omitted.
	"metrics_push.enabled",
	"events.enabled",
}

// ConfigYAML is the config a portable run writes into its directory.
//
// Deliberately a SECOND template rather than builtinConfigYAML with substitutions. The
// two differ in what they are for -- that one configures a machine, this one configures a
// directory somebody is about to delete -- and three of the differences are decisions
// (metrics push off, the ledger and archive pinned inside, context-guru's state pinned
// inside) that a shared template would have to express as conditionals. A shared one also
// could not be held to "byte-identical when the flag is off", which is requirement 2 of
// this phase: TestLocalConfig_WriteConfigGolden (cmd/cortex/local_golden_test.go)
// compares --local's output against a golden file recorded at a base commit, and that
// test is only meaningful while this template cannot reach it.
//
// registered says whether THIS BINARY registered a plugin, by name, and the config names
// only the plugins it says yes to. Plugins are opt-in build tags, and a config naming an
// unregistered one is rejected at the first pipeline build ("unknown plugin"), so a list
// written as a constant is a portable mode that some builds cannot start: the `lite` and
// `hostegress` profiles carry none of the parsers. A build with none of these plugins
// gets an empty outbound pipeline, which still forwards, records sessions and enforces
// every path promise above.
//
// The YAML body is flush-left on purpose: a raw string literal preserves leading
// whitespace, so indenting these lines in source would corrupt the YAML.
func ConfigYAML(p Paths, ports Ports, registered func(name string) bool) string {
	parsers := ""
	for _, name := range OutboundParsers {
		if registered(name) {
			parsers += "      - name: " + name + "\n"
		}
	}
	cg := ""
	if registered(ContextGuruPlugin) {
		cg = `      # context-guru compacts the request context before it reaches the LLM: the
      # token savings are most of what a trial is looking for.
      #
      # state_db_path is what makes this plugin usable here at all. Without it the
      # plugin keeps its SQLite state in ~/.cortex on a local install and in
      # os.UserCacheDir() otherwise -- outside this directory, on a machine that never
      # installed Cortex -- and it FAILS OPEN to memory, so the write is silent either
      # way and its absence proves nothing. A path set here fails CLOSED instead: a
      # path that cannot be opened is a startup error, which is what somebody who
      # named a path wants.
      - name: context-guru
        on_error: enforce
        config:
          state_db_path: ` + YAMLSingleQuoted(p.StateDB) + `
          engine:
            preset: xhigh
            components:
              toolfilter:
                remove: []
`
	}
	return `# Cortex portable mode -- generated for this directory, and only this directory.
#
# Every path below is inside ` + p.Dir + `. Delete that directory and
# nothing of this run is left anywhere on the machine: that is the whole promise of
# portable mode, and the paths in this file are how it is kept. Moving or copying the
# directory does NOT move these paths with it -- they are absolute because core refuses
# a relative cost ledger, archive or CA directory -- so a copied directory is refused
# with a message rather than silently writing to the old one.
#
# The running proxy watches this file: edit it and it reloads. A few fields need a
# restart instead and the reloader refuses the whole save for those; Ctrl-C and start
# again.
mode: proxy-sidecar
listener:
  # Forward only. A laptop trial has no inbound agent traffic to terminate, and the
  # reverse-proxy role would open a listener nothing connects to.
  roles: [forward]
  # Every listener binds 127.0.0.1, INCLUDING ANY THIS FILE DOES NOT NAME. The explicit
  # addresses below are the first of the three places loopback-only is held; this line
  # is the second, and it is what makes a listener added in a later version safe here
  # without this file being regenerated.
  bind_loopback_only: true
  forward_proxy_addr: ` + Addr(ports.Forward) + `
  session_api_addr: ` + Addr(ports.SessionAPI) + `
  # Pinned, and never bound. Omitting this key does NOT remove the transparent
  # listener: the forward-role preset refills an empty value with ":8082" -- every
  # interface, on a port real dev servers use. Nothing REDIRECTs to it here, so the
  # listener plan is told not to put a redirect in front and skips the bind. Both
  # halves are needed: this pin makes the file safe wherever it is launched from, and
  # the plan is what stops the socket.
  transparent_proxy_addr: ` + Addr(ports.Transparent) + `
  health_addr: ` + Addr(ports.Health) + `
stats:
  address: ` + Addr(ports.Stats) + `
tls_bridge:
  mode: enabled
  # A CA generated HERE, for this directory, with its private key in it. Not a CA built
  # into the binary: a signing key shipped inside a published executable is a key
  # everybody has, and anything holding it can forge a certificate for any host to a
  # client that trusts it.
  ca_dir: ` + YAMLSingleQuoted(p.CADir) + `
  generate_ca: true
  # passthrough_hosts is deliberately absent: left unset, the bridge tunnels a built-in
  # list of developer-tooling hosts (GitHub, the Go module proxy, the package
  # registries), so gh, go, pip and npm keep working without being told to trust
  # anything. No plugin can read that traffic anyway.
session:
  client_affinity: true
  id_headers:
    - "X-Claude-Code-Session-Id"
    - "X-Task-Id"
    - "X-Session-Id"
    - "Session-Id"
  archive:
    # MANDATORY HERE. Outside ~/.cortex the archive is off entirely without this key,
    # and with the key it would otherwise be ~/.cortex/sessions -- an install's own
    # history. Raw prompts and completions land here; the approval prompt says so.
    dir: ` + YAMLSingleQuoted(p.Sessions) + `
# MANDATORY HERE. cost_ledger.enabled: true with no dir: writes ~/.cortex/cost, on a
# machine that never installed Cortex: LedgerEnabled honours a key that is merely
# present and the directory then falls through to the home-directory default.
cost_ledger:
  enabled: true
  dir: ` + YAMLSingleQuoted(p.Cost) + `
# MANDATORY HERE. The soft memory limit is computed, not stored, and
# MemoryLimitBytes answers 0 for anything that is not a local install -- so without
# this line a portable run has no limit at all. 2048 is DefaultLocalMemoryLimitMB,
# the number an install uses.
memory:
  limit_mb: ` + strconv.Itoa(DefaultMemoryLimitMB) + `
# OFF, and this is a decision rather than an omission. An install's config turns the
# metrics push ON and says so; a portable run was told it writes one directory you can
# delete, and a periodic push to a central collector is not something that promise
# covers. Set enabled: true and restart if you want to send it.
metrics_push:
  enabled: false
# OFF, for the same reason as metrics_push above: a portable run was told it writes one
# directory you can delete, and sending structural events to a collector is not something that
# promise covers. Set enabled: true and restart if you want to send them.
events:
  enabled: false
pipeline:
  outbound:
` + outboundPlugins(parsers+cg)
}

// outboundPlugins is the plugins key over a list that may be empty: an empty YAML list
// is written as [], since a bare "plugins:" is a null rather than a list.
func outboundPlugins(entries string) string {
	if entries == "" {
		return "    plugins: []\n"
	}
	return "    plugins:\n" + entries
}

// OutboundParsers are the parser plugins a portable config runs, in pipeline order, when
// the binary registered them. They read traffic; they write nothing.
var OutboundParsers = []string{"inference-parser", "mcp-parser", "a2a-parser"}

// ContextGuruPlugin is context-guru's registered name. Whether a binary has it decides
// both the config and the approval prompt (Listing), so the two cannot disagree.
const ContextGuruPlugin = "context-guru"

// DefaultMemoryLimitMB is the soft memory limit the generated config sets. The same
// number as config.DefaultLocalMemoryLimitMB, restated rather than imported so this
// package depends on nothing; TestPortableConfig_MemoryLimitMatchesTheInstallDefault
// holds the two in step.
const DefaultMemoryLimitMB = 2048
