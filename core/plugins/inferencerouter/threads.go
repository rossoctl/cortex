package inferencerouter

import (
	"fmt"
	"net/http"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/cortex/core/parse/inference"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/translate"
)

// anthropicAPIHost is the one server that keeps Anthropic message threads.
const anthropicAPIHost = "api.anthropic.com"

// continuesThread reports whether a request to path is an Anthropic Messages request that
// continues a message thread: it carries only the new messages, and the server supplies the rest.
func continuesThread(path string, body []byte) bool {
	return inference.ProtocolFor(path) == translate.Anthropic &&
		gjson.GetBytes(body, "thread.type").String() == "continue"
}

// refuseThread answers a thread continuation for a server that does not keep threads, which
// would read it as the whole conversation. The 400 names threads, so the client resends the
// request in full without one.
func refuseThread(pctx *pipeline.Context, server string, details map[string]string) pipeline.Action {
	pctx.Record(pipeline.Invocation{Action: pipeline.ActionDeny, Reason: "thread_not_kept", Details: details})
	msg := fmt.Sprintf("thread: inference server %q does not keep message threads; "+
		"send the whole conversation without thread", server)
	return pipeline.Action{Type: pipeline.Reject, Violation: &pipeline.Violation{
		Code: "inference.thread_unsupported", Reason: msg, Status: http.StatusBadRequest,
		Body:     translate.ErrorBody(translate.Anthropic, http.StatusBadRequest, "invalid_request_error", msg),
		BodyType: "application/json",
	}}
}
