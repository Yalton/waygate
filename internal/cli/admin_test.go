package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRemoteAdminCLICommands(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer adm-tok" {
			http.Error(w, `{"error":{"message":"unauthorized"}}`, http.StatusUnauthorized)
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/mcp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"servers": map[string]any{
					"docs": map[string]any{"transport": "http", "url": "http://127.0.0.1:9100/mcp"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/mcp/docs/test":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "tool_count": 2, "tools": []string{"docs.a", "docs.b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/roles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"roles": map[string]any{
					"fast": map[string]any{"provider": "local", "model": "qwen3-8b"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/providers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"providers": map[string]any{
					"local": map[string]any{"type": "openai", "base_url": "http://127.0.0.1:8080", "keyless": true},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	common := []string{"--url", srv.URL, "--admin-token", "adm-tok"}

	var buf bytes.Buffer
	if err := RunMCPCommand(append([]string{"list"}, common...), &buf); err != nil {
		t.Fatalf("mcp list: %v", err)
	}
	if !strings.Contains(buf.String(), "docs") {
		t.Fatalf("unexpected mcp list output: %s", buf.String())
	}

	buf.Reset()
	if err := RunMCPCommand(append([]string{"add", "docs", "http://127.0.0.1:9100/mcp", "--bearer", "tok1", "--header", "X-Env=prod"}, common...), &buf); err != nil {
		t.Fatalf("mcp add: %v", err)
	}

	buf.Reset()
	if err := RunMCPCommand(append([]string{"test", "docs"}, common...), &buf); err != nil {
		t.Fatalf("mcp test: %v", err)
	}
	if !strings.Contains(buf.String(), "2 tools") {
		t.Fatalf("unexpected mcp test output: %s", buf.String())
	}

	buf.Reset()
	if err := RunMCPCommand(append([]string{"remove", "docs"}, common...), &buf); err != nil {
		t.Fatalf("mcp remove: %v", err)
	}

	buf.Reset()
	if err := RunRoleCommand(append([]string{"set", "fast", "--provider", "local", "--model", "m2", "--no-fallback", "--timeout", "180", "--param", "temperature=0.1"}, common...), &buf); err != nil {
		t.Fatalf("role set: %v", err)
	}
	if err := RunRoleCommand(append([]string{"list"}, common...), &buf); err != nil {
		t.Fatalf("role list: %v", err)
	}
	if err := RunRoleCommand(append([]string{"remove", "fast"}, common...), &buf); err != nil {
		t.Fatalf("role remove: %v", err)
	}

	buf.Reset()
	if err := RunProviderCommand(append([]string{"set", "local", "--base-url", "http://127.0.0.1:8080/v1", "--keyless"}, common...), &buf); err != nil {
		t.Fatalf("provider set: %v", err)
	}
	if err := RunProviderCommand(append([]string{"list"}, common...), &buf); err != nil {
		t.Fatalf("provider list: %v", err)
	}
	if err := RunProviderCommand(append([]string{"remove", "local"}, common...), &buf); err != nil {
		t.Fatalf("provider remove: %v", err)
	}

	if len(calls) != 10 {
		t.Fatalf("expected 10 admin API calls, got %d: %v", len(calls), calls)
	}
}
