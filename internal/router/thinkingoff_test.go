package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

// waygate-qn3: OpenCode sends reasoning_effort=low to its small model. On a
// role that turns thinking off, the model's template refuses that pair, so the
// role's param_map must translate every effort on the way to the provider.
func TestThinkingOffRoleTranslatesReasoningEffort(t *testing.T) {
	var sent map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = nil
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	efforts := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	off := map[string]any{}
	for _, e := range efforts {
		off[e] = "off"
	}
	r, err := New(context.Background(), &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: upstream.URL, Keyless: true}},
		Roles: map[string]config.RoleConfig{"fast": {
			Provider: "local", Model: "m",
			Params:   map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
			ParamMap: map[string]map[string]any{"reasoning_effort": off},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown()

	for _, effort := range append(efforts, "") {
		body := map[string]any{"model": "fast", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		var want any
		if effort != "" {
			body["reasoning_effort"], want = effort, "off"
		}
		raw, _ := json.Marshal(body)
		if _, bErr, err := r.ChatCompletion(context.Background(), raw, nil); err != nil || bErr != nil {
			t.Fatalf("effort %q: %v %v", effort, err, bErr)
		}
		kwargs, _ := sent["chat_template_kwargs"].(map[string]any)
		if sent["reasoning_effort"] != want || kwargs["enable_thinking"] != false {
			t.Errorf("effort %q reached the provider as %v with %v, want %v and enable_thinking false", effort, sent["reasoning_effort"], kwargs, want)
		}
	}
}
