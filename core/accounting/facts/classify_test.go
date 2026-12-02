package facts

import (
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		name, path string
		want       Provider
	}{
		{"anthropic api", "/v1/messages", ProviderAnthropic},
		{"openai api", "/v1/chat/completions", ProviderOpenAI},
		// A LiteLLM gateway is classified by the wire dialect of the path it was called on, not
		// by its own hostname, because the dialect is what decides which provider's cache rules
		// apply on the wire.
		{"litellm anthropic dialect", "/v1/messages", ProviderAnthropic},
		{"unknown path", "/v1/embeddings", ProviderUnknown},
		// Classify shares wire.FormatOf's table, so these two endpoints — which a narrower,
		// package-local path table previously missed — are recognized here too.
		{"azure chat completions", "/openai/deployments/gpt4/chat/completions", ProviderOpenAI},
		{"codex responses", "/backend-api/codex/responses", ProviderOpenAI},
		// Legacy completions: wire.FormatOf deliberately excludes these (no messages array, no
		// cache_control), so Classify gives them ProviderUnknown rather than guessing OpenAI.
		{"legacy completions", "/v1/completions", ProviderUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Classify(c.path); got != c.want {
				t.Errorf("Classify(%q) = %v, want %v", c.path, got, c.want)
			}
		})
	}
}
