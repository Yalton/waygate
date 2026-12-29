package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGenerateClientConfigAllTargets(t *testing.T) {
	opts := ClientConfigOptions{
		BaseURL:    "http://waygate.example.internal:8900/",
		Token:      "wg-test-token",
		Model:      "deep",
		SmallModel: "fast",
	}

	checks := map[string][]string{
		"claude":      {"http://waygate.example.internal:8900/mcp", "Bearer wg-test-token", "ANTHROPIC_BASE_URL"},
		"codex":       {"http://waygate.example.internal:8900/v1", "http://waygate.example.internal:8900/mcp", `model = "deep"`},
		"antigravity": {"serverUrl", "http://waygate.example.internal:8900/mcp", "Bearer wg-test-token"},
		"opencode":    {`"model": "waygate/deep"`, `"small_model": "waygate/fast"`, `"baseURL": "http://waygate.example.internal:8900/v1"`, `"url": "http://waygate.example.internal:8900/mcp"`},
		"hermes":      {`base_url: "http://waygate.example.internal:8900/v1"`, `default: "deep"`, `fast: "fast"`, `url: "http://waygate.example.internal:8900/mcp"`},
		"chezmoi":     {"dot_config/opencode/opencode.jsonc.tmpl", "dot_hermes/config.yaml.tmpl", ".waygate_url", `"model": "waygate/deep"`},
	}

	for client, wants := range checks {
		o := opts
		o.Client = client
		out, err := GenerateClientConfig(o)
		if err != nil {
			t.Fatalf("GenerateClientConfig(%q) error: %v", client, err)
		}
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Fatalf("client %q output missing %q:\n%s", client, w, out)
			}
		}
	}
}

func TestGenerateClientConfigUnsupported(t *testing.T) {
	_, err := GenerateClientConfig(ClientConfigOptions{Client: "unknown"})
	if err == nil {
		t.Fatal("expected error for unsupported client")
	}
}

// Claude Code gives an HTTP MCP server 60 s per request unless the entry sets
// "timeout" (milliseconds). Waygate tools such as mlbox run for minutes, so
// the generated entry must carry the longer limit.
func TestClaudeSnippetSetsMCPTimeout(t *testing.T) {
	out, err := GenerateClientConfig(ClientConfigOptions{Client: "claude", Token: "wg-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	var doc struct {
		MCPServers map[string]struct {
			Type    string `json:"type"`
			Timeout int    `json:"timeout"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(out[start:end+1]), &doc); err != nil {
		t.Fatalf("claude snippet JSON does not parse: %v\n%s", err, out)
	}
	wg, ok := doc.MCPServers["waygate"]
	if !ok {
		t.Fatalf("no waygate entry:\n%s", out)
	}
	if wg.Timeout != ClaudeMCPTimeoutMS {
		t.Fatalf("waygate timeout = %d, want %d", wg.Timeout, ClaudeMCPTimeoutMS)
	}
	if ClaudeMCPTimeoutMS <= 300_000 {
		t.Fatalf("ClaudeMCPTimeoutMS = %d must exceed the longest upstream timeout (mlbox 300 s)", ClaudeMCPTimeoutMS)
	}
}
