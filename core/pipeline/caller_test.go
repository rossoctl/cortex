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
