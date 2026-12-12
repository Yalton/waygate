package router

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

// waygate-xv1: a Hermes review call (a long system prompt, one user turn and
// 105 tool schemas, sent to a thinking-off role) must reach the upstream
// with every tool, the messages unchanged and the role's params added.
func TestLongToolsListReachesUpstreamIntact(t *testing.T) {
	upstream, got := captureUpstream(t)
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: upstream.URL, Keyless: true},
		},
		Roles: map[string]config.RoleConfig{
			"fast": {Provider: "local", Model: "m",
				Params: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}},
		},
	}
	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	t.Cleanup(r.Shutdown)

	const nTools = 105
	tools := make([]map[string]any, nTools)
	for i := range tools {
		tools[i] = map[string]any{"type": "function", "function": map[string]any{
			"name":        fmt.Sprintf("mcp__ns%d__tool_%d", i%9, i),
			"description": strings.Repeat("Does one thing well. ", 20),
			"parameters": map[string]any{"type": "object", "properties": map[string]any{
				"path":  map[string]any{"type": "string"},
				"count": map[string]any{"type": "integer", "minimum": 1},
			}, "required": []string{"path"}},
		}}
	}
	system := strings.Repeat("You are a careful reviewer. ", 2000)
	req := map[string]any{"model": "fast", "reasoning_effort": "none", "max_tokens": 6000, "stream": false,
		"messages": []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": "Review shot 3."}},
		"tools":    tools}
	body, _ := json.Marshal(req)
	if _, bErr, err := r.ChatCompletion(context.Background(), body, nil); err != nil || bErr != nil {
		t.Fatalf("ChatCompletion: err=%v bifrost=%+v", err, bErr)
	}

	var sent struct {
		Model              string            `json:"model"`
		ReasoningEffort    string            `json:"reasoning_effort"`
		ChatTemplateKwargs map[string]any    `json:"chat_template_kwargs"`
		Messages           []json.RawMessage `json:"messages"`
		Tools              []struct {
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Required []string `json:"required"`
				} `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(<-got, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if sent.Model != "m" {
		t.Errorf("model = %q, want the role's model m", sent.Model)
	}
	if v, ok := sent.ChatTemplateKwargs["enable_thinking"]; !ok || v != false {
		t.Errorf("chat_template_kwargs = %v, want enable_thinking false from the role", sent.ChatTemplateKwargs)
	}
	if sent.ReasoningEffort != "none" {
		t.Errorf("reasoning_effort = %q, want the client's none", sent.ReasoningEffort)
	}
	if len(sent.Tools) != nTools {
		t.Fatalf("upstream got %d tools, want %d", len(sent.Tools), nTools)
	}
	for i, tool := range sent.Tools {
		if want := fmt.Sprintf("mcp__ns%d__tool_%d", i%9, i); tool.Function.Name != want ||
			len(tool.Function.Parameters.Required) != 1 {
			t.Fatalf("tool %d = %+v, want %s with its required list", i, tool.Function, want)
		}
	}
	if len(sent.Messages) != 2 || !strings.Contains(string(sent.Messages[0]), system) {
		t.Fatalf("messages changed on the way through: %d messages", len(sent.Messages))
	}
}
