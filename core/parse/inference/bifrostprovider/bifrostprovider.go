// Package bifrostprovider names the bifrost provider (bschemas.ModelProvider) a request path's
// body is read as (cortex#2647 review).
//
// It is its own package, separate from core/parse/inference, ON PURPOSE: core/parse/inference is
// imported by core/sessionapi, and from there by cmd/agentop and scripts/readme-demo. Neither
// wants or needs a bifrost dependency (github.com/maximhq/bifrost/core/schemas, which drags in
// bytedance/sonic) in its module graph -- a bschemas import on core/parse/inference itself once
// did exactly that, and broke "go mod tidy -diff" and the Windows build for both. Only
// core/plugins/contextguru and core/plugins/inferenceparser need bschemas.ModelProvider (the
// context-guru engine's own currency), so only they import this package.
package bifrostprovider

import (
	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/cortex/core/parse/inference"
)

// ProviderFor names the bifrost provider path's body is read as, and the wire API variant within
// it: bschemas.Anthropic for an Anthropic Messages path, bschemas.OpenAI (api "responses") for a
// Responses-API path, and bschemas.OpenAI (api "") for everything else, Chat Completions
// included. Read off inference.ProtocolFor, which applies the identical path-ending rule
// inference.dialectFor uses for parsing, so this package's answer and the parser's own dialect
// can never disagree: ProtocolAnthropicMessages is returned only for the paths dialectFor reads
// as Anthropic Messages, and ProtocolResponses only for the paths it reads as Responses.
func ProviderFor(path string) (bschemas.ModelProvider, string) {
	switch inference.ProtocolFor(path) {
	case inference.ProtocolAnthropicMessages:
		return bschemas.Anthropic, ""
	case inference.ProtocolResponses:
		return bschemas.OpenAI, "responses"
	}
	return bschemas.OpenAI, ""
}
