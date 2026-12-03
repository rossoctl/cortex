package pipeline

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/rossoctl/cortex/core/intent"
)

// The 3 rules of LastIntent and LastInference, in order.
func TestContext_SessionFacts(t *testing.T) {
	intentEv := SessionEvent{Seq: 1, Direction: Inbound, Phase: SessionRequest, A2A: &A2AExtension{Method: "message/send"}}
	inferEv := SessionEvent{Seq: 2, Direction: Outbound, Phase: SessionRequest, Inference: &InferenceExtension{Model: "m"}}
	other := SessionEvent{Seq: 3, Direction: Outbound, Phase: SessionResponse, Inference: &InferenceExtension{}}

	t.Run("2: the facts the listener set win", func(t *testing.T) {
		set := SessionFacts{LastIntent: SessionFact{State: FactNone}, LastInference: SessionFact{Event: &inferEv, State: FactPresent}}
		c := &Context{Session: &SessionView{ID: "s", Events: []SessionEvent{intentEv}}}
		c.SetSessionFacts(set)
		if got := c.LastIntent(); got != set.LastIntent {
			t.Errorf("LastIntent = %+v, want the set %+v", got, set.LastIntent)
		}
		if got := c.LastInference(); got != set.LastInference {
			t.Errorf("LastInference = %+v, want the set %+v", got, set.LastInference)
		}
	})

	t.Run("1: no session", func(t *testing.T) {
		c := &Context{}
		if got := c.LastIntent(); got != (SessionFact{State: FactNoSession}) {
			t.Errorf("LastIntent = %+v, want FactNoSession", got)
		}
		if got := c.LastInference(); got != (SessionFact{State: FactNoSession}) {
			t.Errorf("LastInference = %+v, want FactNoSession", got)
		}
	})

	t.Run("1: facts set, Session nil", func(t *testing.T) {
		c := &Context{}
		c.SetSessionFacts(SessionFacts{LastIntent: SessionFact{State: FactNone}, LastInference: SessionFact{State: FactNone}})
		if got := c.LastIntent(); got != (SessionFact{State: FactNoSession}) {
			t.Errorf("LastIntent = %+v, want FactNoSession", got)
		}
		if got := c.LastInference(); got != (SessionFact{State: FactNoSession}) {
			t.Errorf("LastInference = %+v, want FactNoSession", got)
		}
	})

	t.Run("2: zero facts set, with a session", func(t *testing.T) {
		c := &Context{Session: &SessionView{ID: "s", Events: []SessionEvent{intentEv, inferEv}}}
		c.SetSessionFacts(SessionFacts{})
		if got := c.LastIntent(); got != (SessionFact{State: FactNone}) {
			t.Errorf("LastIntent = %+v, want FactNone", got)
		}
		if got := c.LastInference(); got != (SessionFact{State: FactNone}) {
			t.Errorf("LastInference = %+v, want FactNone", got)
		}
	})

	t.Run("InferenceHosts: the 3 rules", func(t *testing.T) {
		table := InferenceHosts{{Agent: "claude-code", Host: "glm.example.com:8443", Last: 2}}
		view := &SessionView{ID: "s", Events: []SessionEvent{inferEv}}
		for _, tc := range []struct {
			name    string
			session *SessionView
			set     *SessionFacts
			want    InferenceHosts
			known   bool
		}{
			{"1: facts set, Session nil", nil, &SessionFacts{InferenceHosts: table, HostsKnown: true}, nil, false},
			{"2: the table the listener set", view, &SessionFacts{InferenceHosts: table, HostsKnown: true}, table, true},
			{"2: zero facts are unknown", view, &SessionFacts{}, nil, false},
			{"2: a table the store cannot vouch for", view, &SessionFacts{InferenceHosts: table}, table, false},
			{"3: no facts, a view", view, nil, nil, false},
		} {
			c := &Context{Session: tc.session}
			if tc.set != nil {
				c.SetSessionFacts(*tc.set)
			}
			got, known := c.InferenceHosts()
			if known != tc.known || len(got) != len(tc.want) || len(got) > 0 && got[0] != tc.want[0] {
				t.Errorf("%s: InferenceHosts = %+v, %v; want %+v, %v", tc.name, got, known, tc.want, tc.known)
			}
		}
	})

	t.Run("3: derived from the view", func(t *testing.T) {
		c := &Context{Session: &SessionView{ID: "s", Events: []SessionEvent{intentEv, inferEv, other}}}
		if got := c.LastIntent(); got.State != FactPresent || got.Event != &c.Session.Events[0] {
			t.Errorf("LastIntent = %+v, want FactPresent at Events[0]", got)
		}
		if got := c.LastInference(); got.State != FactPresent || got.Event != &c.Session.Events[1] {
			t.Errorf("LastInference = %+v, want FactPresent at Events[1]", got)
		}

		empty := &Context{Session: &SessionView{ID: "s", Events: []SessionEvent{other}}}
		if got := empty.LastIntent(); got != (SessionFact{State: FactNone}) {
			t.Errorf("empty view: LastIntent = %+v, want FactNone", got)
		}
		if got := empty.LastInference(); got != (SessionFact{State: FactNone}) {
			t.Errorf("empty view: LastInference = %+v, want FactNone", got)
		}
	})
}

// mainTurn is a main-agent request with one user message.
func mainTurn(text string) *InferenceExtension {
	return &InferenceExtension{Tools: []InferenceTool{{Name: "Bash"}},
		Messages: []InferenceMessage{{Role: "user", Content: text}}}
}

func TestTypedPrompts_CurrentMainTurn(t *testing.T) {
	c := &Context{Headers: http.Header{"User-Agent": {"claude-cli/2.1.0"}}}
	c.Extensions.Inference = mainTurn("hello")
	want := []intent.Prompt{{Kind: intent.KindTyped, Text: "hello"}}
	if got := c.TypedPrompts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("TypedPrompts = %+v, want %+v", got, want)
	}
}

func TestTypedPrompts_SubagentUsesFact(t *testing.T) {
	c := &Context{Headers: http.Header{"User-Agent": {"claude-cli/2.1.0"}, "X-Claude-Code-Agent-Id": {"a1"}},
		Session: &SessionView{ID: "s"}}
	c.Extensions.Inference = mainTurn("subagent task")
	parent := SessionEvent{Seq: 1, Direction: Outbound, Phase: SessionRequest,
		Client: &EventClient{Name: "claude-code"}, Inference: mainTurn("parent task")}
	c.SetSessionFacts(SessionFacts{LastMainTurn: SessionFact{Event: &parent, State: FactPresent}})
	want := []intent.Prompt{{Kind: intent.KindTyped, Text: "parent task"}}
	if got := c.TypedPrompts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("TypedPrompts = %+v, want %+v", got, want)
	}
}

func TestTypedPrompts_NoSession(t *testing.T) {
	if got := (&Context{}).TypedPrompts(); got != nil {
		t.Fatalf("TypedPrompts = %+v, want nil", got)
	}
}

func TestTypedPrompts_FromEventsWithoutFacts(t *testing.T) {
	ev := SessionEvent{Seq: 1, Direction: Outbound, Phase: SessionRequest,
		Client: &EventClient{Name: "claude-code"}, Inference: mainTurn("from the view")}
	side := SessionEvent{Seq: 2, Direction: Outbound, Phase: SessionRequest, Inference: &InferenceExtension{}}
	c := &Context{Session: &SessionView{ID: "s", Events: []SessionEvent{ev, side}}}
	want := []intent.Prompt{{Kind: intent.KindTyped, Text: "from the view"}}
	if got := c.TypedPrompts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("TypedPrompts = %+v, want %+v", got, want)
	}
}
