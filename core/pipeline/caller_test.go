package pipeline

import (
	"context"
	"net/http"
	"testing"
)

type stubBinding struct{ id string }

func (*stubBinding) Admit(http.ResponseWriter, *http.Request, string) (Caller, bool) {
	return Caller{}, true
}

func (*stubBinding) Refusal(a Action, _ string) Action { return a }

func (*stubBinding) Response(*http.Request, *http.Response) *Action { return nil }

func (*stubBinding) Intercept(http.ResponseWriter, *http.Request, string, int, string) (Tunnel, bool) {
	return nil, true
}

func (*stubBinding) Record(*http.Request, RequestOutcome) {}

// recordingBinding keeps the Outcome that Record received, so a test can
// check that the call went through a Binding variable.
type recordingBinding struct {
	stubBinding
	recorded *RequestOutcome
	request  *http.Request
}

func (b *recordingBinding) Record(r *http.Request, o RequestOutcome) {
	b.request, b.recorded = r, &o
}

func TestBindingRecordReceivesOutcome(t *testing.T) {
	r, _ := http.NewRequest(http.MethodGet, "http://example.test/a", nil)
	want := RequestOutcome{
		Status:      200,
		Code:        "credential_revoked",
		Tunnel:      true,
		Intercepted: true,
		DialAddr:    "10.0.0.1:443",
		BytesUp:     11,
		BytesDown:   22,
		Note:        "note",
	}
	b := &recordingBinding{}
	var as Binding = b // Record must be part of the Binding interface.
	as.Record(r, want)
	if b.request != r {
		t.Fatal("Record did not receive the request")
	}
	if *b.recorded != want {
		t.Fatalf("Record received %+v; want %+v", *b.recorded, want)
	}
}

func TestBindingFromBareContext(t *testing.T) {
	if b, ok := BindingFrom(context.Background()); b != nil || ok {
		t.Fatalf("BindingFrom(bare) = %v, %v; want nil, false", b, ok)
	}
}

func TestWithBindingRoundTrip(t *testing.T) {
	want := &stubBinding{id: "a"}
	got, ok := BindingFrom(WithBinding(context.Background(), want))
	if !ok || got != Binding(want) {
		t.Fatalf("BindingFrom = %v, %v; want %v, true", got, ok, want)
	}
}

func TestBindingKeyDoesNotCollide(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, &stubBinding{id: "foreign"})
	if b, ok := BindingFrom(ctx); b != nil || ok {
		t.Fatalf("BindingFrom(foreign struct{} key) = %v, %v; want nil, false", b, ok)
	}
	want := &stubBinding{id: "mine"}
	ctx = WithBinding(ctx, want)
	if got, _ := BindingFrom(ctx); got != Binding(want) {
		t.Fatalf("BindingFrom = %v; want %v", got, want)
	}
	if v := ctx.Value(struct{}{}); v == Binding(want) {
		t.Fatal("WithBinding overwrote the foreign struct{} key")
	}
}
