package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
)

func TestHTTPServerHealthAuthModelsAndRouting(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-srv",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "upstream-m",
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "ok"},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Auth: config.AuthConfig{
			VirtualKeys: []config.VirtualKey{
				{Name: "restricted", Key: "wg-restricted", AllowedRoles: []string{"local-fast"}},
				{Name: "admin", Key: "wg-admin"},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: upstream.URL, APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {Provider: "local", Model: "upstream-m"},
			"frontier":   {Provider: "local", Model: "upstream-m"},
		},
	}

	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	srv := httptest.NewServer(New(r).Handler())
	defer srv.Close()

	// 1. /healthz and /readyz work without auth.
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", path, resp.StatusCode)
		}
	}

	// 2. /v1/models requires auth.
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", resp.StatusCode)
	}

	// 3. Restricted key sees only local-fast in /v1/models.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer wg-restricted")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/models with restricted key: %v", err)
	}
	var models router.ModelList
	_ = json.NewDecoder(resp.Body).Decode(&models)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(models.Data) != 1 || models.Data[0].ID != "local-fast" {
		t.Fatalf("unexpected restricted models response: status=%d data=%+v", resp.StatusCode, models.Data)
	}

	// 4. Restricted key gets 403 on disallowed role "frontier".
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"frontier","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer wg-restricted")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions forbidden: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed role, got %d", resp.StatusCode)
	}

	// 5. Restricted key succeeds on allowed role "local-fast".
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"local-fast","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer wg-restricted")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions allowed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for allowed role, got %d", resp.StatusCode)
	}
}

func TestHTTPServerStreamingChatCompletions(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"upstream-m","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"upstream-m","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":"stop"}]}`,
		}
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: upstream.URL, APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {Provider: "local", Model: "upstream-m"},
		},
	}

	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	srv := httptest.NewServer(New(r).Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"local-fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if !strings.Contains(body, `"hel"`) || !strings.Contains(body, `"lo"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("unexpected SSE stream body:\n%s", body)
	}
}

func TestHTTPServerMCPEndpointAndCatalog(t *testing.T) {
	mcpUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcp.JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{"name": "ping", "description": "ping tool"}}}
		case "tools/call":
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}}
		}
		resBytes, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
	}))
	defer mcpUpstream.Close()

	cfg := &config.Config{
		Auth: config.AuthConfig{
			VirtualKeys: []config.VirtualKey{
				{Name: "client", Key: "wg-mcp-key", AllowedRoles: []string{"*"}, AllowedNamespaces: []string{"demo"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {Provider: "local", Model: "m"},
		},
		MCP: config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"demo": {Transport: "http", URL: mcpUpstream.URL, Description: "demo mcp"},
			},
		},
	}

	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()

	srv := httptest.NewServer(New(r, WithSwitchboard(sb)).Handler())
	defer srv.Close()

	// POST /mcp tools/call
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"demo.ping"}}`))
	req.Header.Set("Authorization", "Bearer wg-mcp-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "pong") {
		t.Fatalf("unexpected /mcp response: status=%d body=%s", resp.StatusCode, string(raw))
	}

	// GET /api/v1/catalog
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/api/v1/catalog", nil)
	req.Header.Set("Authorization", "Bearer wg-mcp-key")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/catalog: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "demo__ping") || !strings.Contains(string(raw), "local-fast") {
		t.Fatalf("unexpected /api/v1/catalog response: status=%d body=%s", resp.StatusCode, string(raw))
	}

	// GET /ui without an admin session renders the locked page: no roles or
	// MCP namespaces. With no admin token configured it says how to enable one.
	resp, err = http.Get(srv.URL + "/ui")
	if err != nil {
		t.Fatalf("GET /ui: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Waygate") || strings.Contains(string(raw), "local-fast") || !strings.Contains(string(raw), "WAYGATE_ADMIN_TOKEN") {
		t.Fatalf("unexpected /ui response: status=%d", resp.StatusCode)
	}
}

func TestModelsEndpointPublishesRoleLimits(t *testing.T) {
	cfg := &config.Config{
		Auth: config.AuthConfig{
			VirtualKeys: []config.VirtualKey{
				{Name: "client", Key: "wg-key"},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", Keyless: true},
		},
		Roles: map[string]config.RoleConfig{
			"deep": {
				Provider:        "local",
				Model:           "qwen4",
				Description:     "Deep role",
				ContextLength:   262144,
				MaxOutputTokens: 32768,
			},
			"plain": {
				Provider: "local",
				Model:    "small",
			},
		},
	}

	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	srv := httptest.NewServer(New(r).Handler())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer wg-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var raw struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	if len(raw.Data) != 2 {
		t.Fatalf("expected 2 models, got %d: %+v", len(raw.Data), raw.Data)
	}

	byID := make(map[string]map[string]any, len(raw.Data))
	for _, entry := range raw.Data {
		id, _ := entry["id"].(string)
		byID[id] = entry
	}

	deep := byID["deep"]
	if deep["context_length"] != float64(262144) {
		t.Fatalf("expected deep context_length=262144, got %#v", deep["context_length"])
	}
	if deep["max_output_tokens"] != float64(32768) {
		t.Fatalf("expected deep max_output_tokens=32768, got %#v", deep["max_output_tokens"])
	}

	plain := byID["plain"]
	if _, exists := plain["context_length"]; exists {
		t.Fatalf("expected context_length omitted on plain, got %#v", plain["context_length"])
	}
	if _, exists := plain["max_output_tokens"]; exists {
		t.Fatalf("expected max_output_tokens omitted on plain, got %#v", plain["max_output_tokens"])
	}
}
