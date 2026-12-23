// Package evolveconfig holds what agentop shares with the evolve plugin. It imports
// nothing, so agentop can use it without linking the plugin.
package evolveconfig

// DefaultEndpoint is the endpoint evolve uses when its entry sets none: where
// docs/evolve-plugin.md starts evolve's server.
const DefaultEndpoint = "http://127.0.0.1:8201/sse"
