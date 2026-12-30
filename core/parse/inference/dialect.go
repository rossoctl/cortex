package inference

import (
	"strings"

	bschemas "github.com/maximhq/bifrost/core/schemas"
)

// dialect is the wire format an inference endpoint speaks, which decides how both its
// request and its response are read.
type dialect int

const (
	dialectNone      dialect = iota // not an endpoint this parser reads
	dialectOpenAI                   // OpenAI chat completions, or legacy completions
	dialectAnthropic                // Anthropic Messages
	dialectResponses                // OpenAI Responses API
)

// anthropicMessagesPath is the Anthropic Messages endpoint, and the ending that marks the
// dialect under any prefix: Anthropic's own /v1/messages, OpenCode Zen's /zen/v1/messages
// and /zen/go/v1/messages, and the /anthropic/v1/messages that gateways mount. Clients
// such as Claude Code POST here instead of to /v1/chat/completions, so the parser must
// recognise both dialects.
const anthropicMessagesPath = "/v1/messages"

// completionsSuffix ends every OpenAI-dialect inference path: /v1/chat/completions and the
// legacy /v1/completions, at the root or under any prefix — IBM Bob's /inference, OpenCode
// Zen's /zen and /zen/go, OpenRouter's /api, Groq's /openai, Azure's
// /openai/deployments/<d>.
const completionsSuffix = "/completions"

// responsesSuffix ends every OpenAI Responses-API path: the public /v1/responses, and
// Codex's chatgpt.com-hosted gateway at /backend-api/codex/responses — both end in
// "/responses" even though they share no common prefix, which is why this is a suffix of
// just the last segment rather than anchored to "/v1" the way completionsSuffix could
// afford to be loose about its own prefix. The same "match by ending, verify by body"
// split applies as it does for the other two dialects: a path that happens to end this
// way but whose body carries no `input` array is rejected by parseResponsesRequest, not
// here.
const responsesSuffix = "/responses"

// dialectFor reports which dialect path speaks, from how it ends. One function for the
// request and every response-side call site, so a request and its response cannot be read
// as different dialects.
//
// THE END OF THE PATH, NOT THE WHOLE OF IT. Providers mount these APIs under prefixes of
// their own, and matching whole paths needed a code change for each one. What keeps an
// unrelated endpoint that happens to end the same way out of the inference record is the
// body check in parseOpenAIRequest, parseAnthropicRequest and parseResponsesRequest, not
// this function.
//
// path must already be query-free (endpointPath). A trailing slash is not trimmed: no
// client is known to send one, and TestInferenceParser_BobNonInferencePathsAreIgnored pins
// it as not inference.
func dialectFor(path string) dialect {
	switch {
	case strings.HasSuffix(path, anthropicMessagesPath):
		return dialectAnthropic
	case strings.HasSuffix(path, completionsSuffix):
		return dialectOpenAI
	case strings.HasSuffix(path, responsesSuffix):
		return dialectResponses
	}
	return dialectNone
}

// chatCompletionsSuffix ends a chat-completions path. The OpenAI dialect also reads
// legacy completions, which have no translation protocol.
const chatCompletionsSuffix = "/chat/completions"

// The protocol names ProtocolFor returns. Exported so a caller that switches on them — such as
// core/accounting/wire's FormatOf — gets a compile error on a rename here, instead of silently
// falling through to "no protocol" the way a copied string literal would.
const (
	ProtocolAnthropicMessages = "anthropic-messages"
	ProtocolChatCompletions   = "chat-completions"
	ProtocolResponses         = "responses"
)

// ProtocolFor names the translation protocol of path, by the same rule as dialectFor, so that the
// parser and the translator cannot disagree: ProtocolAnthropicMessages, ProtocolChatCompletions,
// ProtocolResponses, or "" for a path with no protocol (legacy completions included).
func ProtocolFor(path string) string {
	switch dialectFor(path) {
	case dialectAnthropic:
		return ProtocolAnthropicMessages
	case dialectOpenAI:
		if strings.HasSuffix(path, chatCompletionsSuffix) {
			return ProtocolChatCompletions
		}
	case dialectResponses:
		return ProtocolResponses
	}
	return ""
}

// ProviderFor names the bifrost provider path's body is read as, and the wire API variant within
// it: bschemas.Anthropic for an Anthropic Messages path, bschemas.OpenAI (api "responses") for a
// Responses-API path (by the same rule as ProtocolFor/ProtocolResponses, so the two cannot
// disagree), and bschemas.OpenAI (api "") for everything else, Chat Completions included — the
// same host-independent provider/api pair core/plugins/contextguru used to compute on its own
// (cortex#2647), moved here so core/plugins/inferenceparser can call it too without either
// package importing the other's host concept.
func ProviderFor(path string) (bschemas.ModelProvider, string) {
	switch {
	case strings.HasSuffix(path, anthropicMessagesPath):
		return bschemas.Anthropic, ""
	case ProtocolFor(path) == ProtocolResponses:
		return bschemas.OpenAI, "responses"
	}
	return bschemas.OpenAI, ""
}
