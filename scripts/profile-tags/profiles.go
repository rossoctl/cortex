package main

import (
	"fmt"
	"slices"
	"sort"
)

// PluginName is a plugin's build-tag suffix, which may differ from the plugin's
// registered name (e.g. `litellm_budgettrack` vs `litellm-budget-track`).
type PluginName string

// ProfileName names one shipped artifact's plugin set.
type ProfileName string

// DriverName is a host integration's build-tag suffix: `include_driver_<name>`
// links the code that speaks that host's protocol into cmd/cortex.
type DriverName string

// The profiles that exist. Kept as an explicit list rather than derived from
// membership below, so a typo in a membership entry is a missing profile the
// guards can report rather than a silently empty tag list.
const (
	ProfileLocal ProfileName = "local"
	ProfileFull  ProfileName = "full"
	ProfileLite  ProfileName = "lite"
	ProfileEnvoy ProfileName = "envoy"
	ProfileCpex  ProfileName = "cpex"
	// ProfileFullCpex is full plus the cpex plugin. CI's go-ci-cpex job builds
	// it. Build with the `cpex` tag alongside these.
	ProfileFullCpex ProfileName = "fullcpex"
	// ProfileHostegress is the shared egress proxy on a MOCA host. It is the one
	// profile that carries the moca driver.
	ProfileHostegress ProfileName = "hostegress"
)

var allProfiles = []ProfileName{
	ProfileLocal, ProfileFull, ProfileLite, ProfileEnvoy, ProfileCpex, ProfileFullCpex,
	ProfileHostegress,
}

// membership is the single source of truth for plugin packaging: every plugin has
// exactly one entry listing the profiles that carry it. Keyed by plugin rather
// than by profile so that adding a plugin is one edit in one place, and so that
// "carried by a profile" and "deliberately carried by none" cannot disagree — an
// entry with no profiles IS the optional case, instead of a second list that
// could name the same plugin twice.
//
// Artifact contents:
//
//	local       desktop cortex — the three parsers, tool-prune, context-guru and script
//	full        authbridge image, Kubernetes proxy-sidecar, release tarballs,
//	            make dev-install — all seventeen
//	lite        authbridge-lite image — sidecar minimum
//	envoy       authbridge-envoy image
//	cpex        authbridge-cpex image
//	fullcpex    full plus cpex — the go-ci-cpex CI job, a cgo build
//	hostegress  the MOCA host's egress proxy, built by CI only — static-inject and
//	            the moca driver
var membership = map[PluginName][]ProfileName{
	"a2aparser":       {ProfileLocal, ProfileFull, ProfileFullCpex, ProfileEnvoy, ProfileCpex},
	"inferenceparser": {ProfileLocal, ProfileFull, ProfileFullCpex, ProfileEnvoy, ProfileCpex},
	"mcpparser":       {ProfileLocal, ProfileFull, ProfileFullCpex, ProfileEnvoy, ProfileCpex},
	"toolprune":       {ProfileLocal, ProfileFull, ProfileFullCpex, ProfileEnvoy},

	// Laptop only by behaviour, not by profile: it runs nothing unless cmd/cortex
	// says the process is a local install. The full profiles carry it because the
	// laptop's release tarballs are built from them. envoy does not: cortex-envoy
	// is never a local install.
	"script": {ProfileLocal, ProfileFull, ProfileFullCpex},

	"ibac":        {ProfileFull, ProfileFullCpex, ProfileEnvoy, ProfileCpex},
	"sparc":       {ProfileFull, ProfileFullCpex, ProfileEnvoy, ProfileCpex},
	"tokenbroker": {ProfileFull, ProfileFullCpex, ProfileEnvoy, ProfileCpex},
	"lineage":     {ProfileFull, ProfileFullCpex, ProfileEnvoy},
	"opa":         {ProfileFull, ProfileFullCpex, ProfileEnvoy},

	// Full (and fullcpex) only. Its redirect needs the forward proxy, so cortex-envoy would refuse
	// it at build time. Full is what the release
	// tarballs and make dev-install build, so it reaches laptops; it changes no
	// traffic until an agent is routed.
	"inferencerouter": {ProfileFull, ProfileFullCpex},

	// Full only, like inference-router: it reaches laptops through the release tarballs and
	// changes no traffic until a pipeline names it. It needs an altk-evolve MCP server beside
	// it, which only a laptop runs today.
	"evolve": {ProfileFull, ProfileFullCpex},

	// The credential and identity plugins lite exists for, plus budget tracking.
	"jwtvalidation": {ProfileFull, ProfileFullCpex, ProfileLite, ProfileEnvoy, ProfileCpex},
	"tokenexchange": {ProfileFull, ProfileFullCpex, ProfileLite, ProfileEnvoy, ProfileCpex},
	// The route-free alternative to tokenexchange, so it ships wherever that does.
	// Linked is not active: it changes no traffic until a pipeline names it.
	"tokenexchangeaiac":   {ProfileFull, ProfileFullCpex, ProfileLite, ProfileEnvoy, ProfileCpex},
	"litellm_budgettrack": {ProfileFull, ProfileFullCpex, ProfileLite, ProfileEnvoy},
	"staticinject":        {ProfileFull, ProfileFullCpex, ProfileLite, ProfileEnvoy, ProfileHostegress},

	// Needs cgo and the `cpex` build tag, so only the cpex builds carry it.
	"cpex": {ProfileCpex, ProfileFullCpex},

	// context-guru is heavy: it pulls bifrost/core, tiktoken-go, tree-sitter
	// grammars and starlark (~16 MiB). It ships in local and full anyway, because
	// the --local config (cmd/cortex/local.go) enables it by default, and a binary
	// that cannot load a plugin its config names refuses to start.
	"contextguru": {ProfileLocal, ProfileFull, ProfileFullCpex},

	// No profile: heavy and linked only when a caller asks. session-budget pulls
	// go-redis (~6 MiB).
	"sessionbudget": {},
}

// drivers lists the profiles that carry each driver, as membership does for
// plugins. A driver serves one host's control protocol, so it belongs only in
// the profile built for that host.
var drivers = map[DriverName][]ProfileName{
	// cmd/cortex/internal/vmcontrol and the MOCA_* settings in cmd/cortex.
	"moca": {ProfileHostegress},
}

// Tags returns the include_plugin_* and include_driver_* build tags for a named
// profile, sorted so the output is stable across runs and diffable in CI logs.
func Tags(profile ProfileName) ([]string, error) {
	if !isKnownProfile(profile) {
		return nil, fmt.Errorf("unknown profile %q (known: %v)", profile, known())
	}
	var tags []string
	for plugin, carriedBy := range membership {
		for _, p := range carriedBy {
			if p == profile {
				tags = append(tags, "include_plugin_"+string(plugin))
				break
			}
		}
	}
	for driver, carriedBy := range drivers {
		if slices.Contains(carriedBy, profile) {
			tags = append(tags, "include_driver_"+string(driver))
		}
	}
	// Fail closed on an empty profile: an empty CSV becomes `go build -tags ""`,
	// which under an all-opt-in convention links no plugins at all and would ship
	// a proxy that refuses every config it is handed.
	if len(tags) == 0 {
		return nil, fmt.Errorf("profile %q carries no plugins or drivers", profile)
	}
	sort.Strings(tags)
	return tags, nil
}

// isOptional reports whether a plugin deliberately belongs to no profile.
func isOptional(plugin PluginName) bool {
	carriedBy, ok := membership[plugin]
	return ok && len(carriedBy) == 0
}

func isKnownProfile(profile ProfileName) bool {
	for _, p := range allProfiles {
		if p == profile {
			return true
		}
	}
	return false
}

// known lists the defined profile names, for error messages.
func known() []string {
	out := make([]string, 0, len(allProfiles))
	for _, p := range allProfiles {
		out = append(out, string(p))
	}
	sort.Strings(out)
	return out
}
