package llm

import (
	"context"
	"testing"
)

type fakeProvider struct{ name string }

func (f *fakeProvider) Name() string { return f.name }
func (f *fakeProvider) Stream(context.Context, CompletionRequest, func(string)) (StreamResult, error) {
	return StreamResult{}, nil
}

func TestModelRegistryResolveRoute(t *testing.T) {
	r := NewModelRegistry()
	a := &fakeProvider{name: "p-a"}
	b := &fakeProvider{name: "p-b"}
	r.Register(a)
	r.Register(b)
	// No route and two providers → ambiguous → nil.
	if p, ok := r.ResolveRoute("model-x"); ok || p != nil {
		t.Fatal("expected no route for ambiguous resolve")
	}
	r.Route("model-x", "p-b")
	if p, ok := r.ResolveRoute("model-x"); !ok || p != b {
		t.Fatal("expected routed provider p-b")
	}
	r.Unregister("p-b")
	// The model route was removed; no implicit sole-provider fallback is allowed.
	if p, ok := r.ResolveRoute("model-x"); ok || p != nil {
		t.Fatal("expected no route after unregistering p-b")
	}
	if p, ok := r.ResolveRoute("p-a"); !ok || p != a {
		t.Fatal("expected exact provider-name route")
	}
}

func TestModelRegistryDisposer(t *testing.T) {
	r := NewModelRegistry()
	dispose := r.Register(&fakeProvider{name: "temp"})
	if len(r.Names()) != 1 {
		t.Fatal("expected one provider")
	}
	dispose()
	if len(r.Names()) != 0 {
		t.Fatal("provider should be gone after dispose")
	}
}

func TestModelRegistryDisposerDoesNotRemoveReplacement(t *testing.T) {
	r := NewModelRegistry()
	first := &fakeProvider{name: "same"}
	second := &fakeProvider{name: "same"}
	oldDispose := r.Register(first)
	r.Route("alias", "same")
	newDispose := r.Register(second)
	oldDispose()
	if got, ok := r.ResolveRoute("alias"); !ok || got != second {
		t.Fatalf("old disposer removed replacement route: provider=%v ok=%v", got, ok)
	}
	newDispose()
	if got, ok := r.ResolveRoute("alias"); ok || got != nil {
		t.Fatalf("replacement disposer left route: provider=%v ok=%v", got, ok)
	}
}

func TestModelRegistryFreezeKeepsOldProvider(t *testing.T) {
	r := NewModelRegistry()
	first := &fakeProvider{name: "same"}
	r.Register(first)
	r.Route("alias", "same")
	frozen := r.Freeze()
	second := &fakeProvider{name: "same"}
	r.Register(second)
	if got, ok := frozen.ResolveRoute("alias"); !ok || got != first {
		t.Fatalf("frozen registry changed after replacement: provider=%v ok=%v", got, ok)
	}
	if got, ok := r.ResolveRoute("alias"); !ok || got != second {
		t.Fatalf("live registry did not follow replacement: provider=%v ok=%v", got, ok)
	}
}

func TestModelRegistryDefaultRouteMatchesConnection(t *testing.T) {
	r := NewModelRegistry()
	p := &fakeProvider{name: "model"}
	r.Register(p)
	r.RouteDefault("model", "model", HTTPBinding{Endpoint: "https://a.example/v1", APIKey: "key-a", Wire: "chat"})
	if got, ok := r.ResolveDefault("model", HTTPBinding{Endpoint: "https://a.example/v1", APIKey: "key-a", Wire: "chat"}); !ok || got != p {
		t.Fatalf("expected matching default route: provider=%v ok=%v", got, ok)
	}
	if got, ok := r.ResolveDefault("model", HTTPBinding{Endpoint: "https://b.example/v1", APIKey: "key-b", Wire: "chat"}); ok || got != nil {
		t.Fatalf("stale default route reused: provider=%v ok=%v", got, ok)
	}
	if got, ok := r.ResolveDefault("model", HTTPBinding{Endpoint: "https://a.example/v1", APIKey: "key-a", Wire: "responses"}); ok || got != nil {
		t.Fatalf("adapter speaking the previous wire format was reused: provider=%v ok=%v", got, ok)
	}
}
