package inferenceparser

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/tidwall/gjson"
)

// This file builds the §6.5 "Message shape" counts (docs/events/events.md, accountant#85/#150):
// <copy>.msg.user/.assistant, <copy>.blk.text/.tool_use/.tool_result/.thinking,
// <copy>.blk.image.*, <copy>.blk.document.*, <copy>.tool_result.bytes/.max_bytes and
// <copy>.opaque_bytes. accountant.Body (the A-sourced facts.Client/facts.Forwarded this package
// already has) carries only hashes and byte counts, never a block's role or type (internal/
// engine/fingerprint.go's PosHash: "holds hashes and sizes only", R2), so none of this can come
// from it. It has to come from a fresh read of the wire body.
//
// ONLY THE ANTHROPIC "messages" DIALECT IS COUNTED. accwire's own Wire splits a body into
// tools/system/messages the same way for both "messages" (Anthropic) and "chat" (OpenAI Chat
// Completions) — see accwire.kind's own doc comment, "messages kind is Anthropic Messages and
// Chat Completions. Both keep the conversation in a 'messages' array, and every read below
// treats them alike" — but that sameness is only true for BYTE HASHING. The block shapes this
// file classifies differ: Anthropic content blocks are {type: "tool_use"|"tool_result"|
// "thinking"|"redacted_thinking"|"image"|"document", ...}; OpenAI Chat messages carry no such
// content-block array for a tool call (it is message.tool_calls) or a tool result (a whole
// message of role "tool"), and "responses" (OpenAI Responses) has its own item shapes again. A
// classifier for either would have to be written from nothing, not extended from this one, so it
// is out of scope for this change (see events_emit.go's task comment). route.dialect "chat" and
// "responses" get Parsed=false (absent, §7 E4): a real gap, not a silent wrong answer.
//
// It reads only role, block type and byte/source info, never text (anti-goal 1, §2): no case
// below reads a "text" field's value, only its presence/length for the size fields the spec
// itself asks for (tool_result.bytes/.max_bytes, opaque_bytes).

// messageShapeFacts classifies raw, a wire-format request body, into the §6.5 message-shape
// counts. dialect is route.dialect's own spelling (events_emit.go's dialectFor): only "messages"
// is counted; every other value, and an empty or non-conversation body, gives the zero value
// (Parsed false, §7 E4 "absent is unknown").
func messageShapeFacts(raw []byte, dialect string) events.MessageShape {
	if dialect != "messages" || len(raw) == 0 {
		return events.MessageShape{}
	}
	// Only the top-level "messages" field is read (never tools/system): dialect == "messages" is
	// already pinned by the caller from the request's path (wire.FormatOf / dialectFor), not by
	// sniffing the body, so this needs none of accwire.Wire's per-provider section-splitting (its
	// Responses instructions/input fallback included) -- just the one field this dialect always
	// keeps its conversation in.
	messages := gjson.GetBytes(raw, "messages")
	if !messages.IsArray() {
		return events.MessageShape{}
	}
	var s events.MessageShape
	s.Parsed = true
	messages.ForEach(func(_ /* index */, msg gjson.Result) bool {
		classifyMessage(&s, msg)
		return true
	})
	return s
}

// classifyMessage adds one message's role and content blocks to s. A string content value is one
// text block, Anthropic's shorthand for a single-block text message; an array is walked block by
// block. A message with neither (malformed, or a role this dialect does not use) still counts
// toward msg.user/.assistant when its role matches, but adds no block.
func classifyMessage(s *events.MessageShape, msg gjson.Result) {
	switch msg.Get("role").String() {
	case "user":
		s.UserMessages++
	case "assistant":
		s.AssistantMessages++
	}
	content := msg.Get("content")
	switch {
	case content.Type == gjson.String:
		s.TextBlocks++
	case content.IsArray():
		content.ForEach(func(_ /* index */, blk gjson.Result) bool {
			classifyBlock(s, blk)
			return true
		})
	}
}

// classifyBlock adds one content block's type, and for the types the spec sizes, its byte/source
// info, to s. An unrecognized or missing "type" (a provider server-tool block this schema does
// not name, say) adds nothing: the spec's field list has no "other" bucket for a content block,
// unlike an enum field.
func classifyBlock(s *events.MessageShape, blk gjson.Result) {
	switch blk.Get("type").String() {
	case "text":
		s.TextBlocks++
	case "tool_use":
		s.ToolUseBlocks++
	case "tool_result":
		s.ToolResultBlocks++
		n := toolResultBytes(blk)
		s.ToolResultBytes += n
		if n > s.ToolResultMaxBytes {
			s.ToolResultMaxBytes = n
		}
	case "thinking":
		s.ThinkingBlocks++
		// opaque_bytes: "thinking signatures ... They change the ratio of tokens to bytes" (§6.5).
		// The signature's own length, not the thinking text: the text is already counted as
		// billed bytes elsewhere (body.*.messages.bytes), and the signature is the opaque part.
		s.OpaqueBytes += len(blk.Get("signature").String())
	case "redacted_thinking":
		// redacted_thinking has no separate "thinking" block to pair with: the whole block is
		// opaque (§6.5's own list names "redacted_thinking.data" by name).
		s.OpaqueBytes += len(blk.Get("data").String())
	case "image":
		classifyImageSource(s, blk.Get("source"))
	case "document":
		classifyDocumentSource(s, blk.Get("source"))
	}
}

// toolResultBytes is the spec's "size of tool results" (§6.5) for one tool_result block: the
// size of its own "content" field, the part a tool result actually varies by (is_error and
// tool_use_id are fixed-size bookkeeping). content is a plain string for a text-only result, or
// an array of blocks (text/image) for a multi-part one. A string payload counts its own decoded
// length (content.Str), not the JSON-wire-encoded length with surrounding quotes and escapes --
// that quoting is a wire-format artifact of this one field being inline JSON, not part of "how
// big is this tool result" (review finding: .Raw always over-counted a string payload by the 2
// quote bytes, plus any escaping). A structured (array) payload has no decoded string to read, so
// it falls back to .Raw, the JSON bytes of the whole array -- the same choice context-guru's own
// countToolResultBytes (accrec/eventshape.go) makes, so the two proxies agree on this number.
func toolResultBytes(blk gjson.Result) int {
	content := blk.Get("content")
	if !content.Exists() {
		return 0
	}
	if content.Type == gjson.String {
		return len(content.Str)
	}
	return len(content.Raw)
}

// imageSources and documentSources map an Anthropic content block's source.type to the §6.5
// field it counts under. "base64" sources carry the bytes in the body; "url" and "file" do not
// (§6.5: "A url or file source has no bytes in the body") — classifying by source.type, not by
// presence of a "data" field, keeps that distinction exact.
func classifyImageSource(s *events.MessageShape, source gjson.Result) {
	switch source.Get("type").String() {
	case "base64":
		s.ImageBase64++
	case "url":
		s.ImageURL++
	case "file":
		s.ImageFile++
	}
}

// classifyDocumentSource is classifyImageSource's sibling for a document block, which has one
// more source kind: "text" (a document given as plain text, not an encoded file).
func classifyDocumentSource(s *events.MessageShape, source gjson.Result) {
	switch source.Get("type").String() {
	case "base64":
		s.DocumentBase64++
	case "url":
		s.DocumentURL++
	case "file":
		s.DocumentFile++
	case "text":
		s.DocumentText++
	}
}
