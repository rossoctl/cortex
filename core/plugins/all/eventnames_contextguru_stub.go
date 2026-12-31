//go:build !include_plugin_contextguru

package all

import events "github.com/rossoctl/accountant/events"

// ContextGuruEventNames is empty in a build with no context-guru engine: see
// eventnames_contextguru.go, which this file's build tag excludes.
func ContextGuruEventNames() events.Names {
	return events.Names{}
}

// ContextGuruEventOptions is empty in a build with no context-guru engine: see
// eventnames_contextguru.go, which this file's build tag excludes.
func ContextGuruEventOptions() []events.Option {
	return nil
}
