package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
)

func TestAdminAuthSplitLiveCRUDAndHotReload(t *testing.T) {
	// Mock LLM upstream 1 & 2
	llm1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c1", "object": "chat.completion", "created": 1700000000, "model": "m1",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-llm1"}, "finish_reason": "stop"}},
		})
	}))
	defer llm1.Close()

	llm2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c2", "object": "chat.completion", "created": 1700000000, "model": "m2",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-llm2"}, "finish_reason": "stop"}},
		})
	}))
	defer llm2.Close()

	// Mock MCP upstream
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The upstream insists on the token the admin saved, so a call that
		// succeeds proves Waygate decrypted it from the state file.
		if r.Header.Get("Authorization") != "Bearer mcp-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req mcp.JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var res any
		switch req.Method {
		case "initialize":
			res = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
		case "tools/list":
			res = map[string]any{"tools": []map[string]any{{"name": "hello", "description": "say hello"}}}
		case "tools/call":
			res = map[string]any{"content": []map[string]any{{"type": "text", "text": "mcp-live-ok"}}}
		}
		rb, _ := json.Marshal(res)
		_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: rb})
	}))
	defer mcpSrv.Close()

	seed := &config.Config{
		Auth: config.AuthConfig{
			AdminToken: "super-admin-secret",
			VirtualKeys: []config.VirtualKey{
				{Name: "client1", Key: "wg-client-only"},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"p1": {Type: "openai", BaseURL: llm1.URL, APIKey: "provider-secret-1"},
		},
		Roles: map[string]config.RoleConfig{
			"fast": {Provider: "p1", Model: "m1"},
		},
	}
	seed.ApplyDefaults()

	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := state.NewStoreWithKey(seed, statePath, "test-state-key")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	eff := st.EffectiveConfig()

	r, err := router.New(context.Background(), eff)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	sb := mcp.NewSwitchboard(eff.MCP)
	defer sb.Close()
	tr := health.NewTracker(eff.Health, nil)

	srv := httptest.NewServer(New(r, WithSwitchboard(sb), WithHealthTracker(tr), WithStateStore(st)).Handler())
	defer srv.Close()

	doReq := func(method, path, token, body string, cookie *http.Cookie) (*http.Response, string) {
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(raw)
	}

	// 1. Auth split: unauthenticated -> 401; client virtual key -> 403.
	resp, _ := doReq(http.MethodGet, "/api/v1/admin/providers", "", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin token, got %d", resp.StatusCode)
	}
	resp, _ = doReq(http.MethodGet, "/api/v1/admin/providers", "wg-client-only", "", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for client virtual key on admin API, got %d", resp.StatusCode)
	}

	// 2. GET providers with admin token redacts secret.
	resp, body := doReq(http.MethodGet, "/api/v1/admin/providers", "super-admin-secret", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin GET providers, got %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(body, "provider-secret-1") || !strings.Contains(body, config.RedactedSecret) {
		t.Fatalf("expected redacted provider secret, got: %s", body)
	}

	// 3. /ui/login sets HttpOnly cookie that grants admin API access.
	resp, _ = doReq(http.MethodPost, "/ui/login", "", `{"token":"super-admin-secret"}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /ui/login, got %d", resp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == adminSessionCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil || !adminCookie.HttpOnly {
		t.Fatalf("expected HttpOnly admin session cookie, got %+v", adminCookie)
	}

	// 3b. /ui shows configuration and health only to a signed-in admin.
	for _, anon := range []struct{ name, token string }{{"no credentials", ""}, {"client virtual key", "wg-client-only"}} {
		resp, body = doReq(http.MethodGet, "/ui", anon.token, "", nil)
		if resp.StatusCode != http.StatusOK || strings.Contains(body, llm1.URL) || !strings.Contains(body, "admin-token-input") {
			t.Fatalf("/ui with %s: want sign-in form and no provider data, got status=%d leaked=%v", anon.name, resp.StatusCode, strings.Contains(body, llm1.URL))
		}
	}
	resp, body = doReq(http.MethodGet, "/ui", "", "", adminCookie)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, llm1.URL) {
		t.Fatalf("/ui with admin cookie: want provider data, got status=%d", resp.StatusCode)
	}

	// 4. Test draft MCP server BEFORE saving using cookie auth.
	draftMCP := `{"transport":"http","url":"` + mcpSrv.URL + `","headers":{"Authorization":"Bearer mcp-secret"}}`
	resp, body = doReq(http.MethodPost, "/api/v1/admin/mcp/live/test", "", draftMCP, adminCookie)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"live__hello"`) {
		t.Fatalf("unexpected draft MCP test response: status=%d body=%s", resp.StatusCode, body)
	}

	// 5. Save MCP server live and verify immediate /mcp tools/call without restart!
	resp, body = doReq(http.MethodPut, "/api/v1/admin/mcp/live", "super-admin-secret", draftMCP, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "mcp-secret") {
		t.Fatalf("unexpected PUT MCP response: status=%d body=%s", resp.StatusCode, body)
	}
	if raw, err := os.ReadFile(statePath); err != nil || bytes.Contains(raw, []byte("mcp-secret")) {
		t.Fatalf("state file must not hold the MCP bearer token in plain text (read err %v)", err)
	}
	resp, body = doReq(http.MethodPost, "/mcp", "wg-client-only", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"live.hello"}}`, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "mcp-live-ok") {
		t.Fatalf("expected live MCP call to succeed immediately, got status=%d body=%s", resp.StatusCode, body)
	}

	hasHealth := func(kind, name string) bool {
		for _, st := range tr.Snapshot() {
			if st.Kind == kind && st.Name == name {
				return true
			}
		}
		return false
	}
	if !hasHealth("mcp", "live") {
		t.Fatal("expected saved MCP live to be health-tracked")
	}

	// 5b. Disabling keeps the config (secrets intact) but drops tools and health tracking.
	disabled := `{"transport":"http","url":"` + mcpSrv.URL + `","headers":{"Authorization":"` + config.RedactedSecret + `"},"enabled":false}`
	resp, body = doReq(http.MethodPut, "/api/v1/admin/mcp/live", "super-admin-secret", disabled, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("disable MCP live failed: %d %s", resp.StatusCode, body)
	}
	if hasHealth("mcp", "live") {
		t.Fatal("disabled MCP live must not stay in health tracking")
	}
	if got := st.EffectiveConfig().MCP.Servers["live"].Headers["Authorization"]; got != "Bearer mcp-secret" {
		t.Fatalf("masked Authorization must keep the saved secret on disable, got %q", got)
	}
	resp, body = doReq(http.MethodPost, "/mcp", "wg-client-only", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"live.hello"}}`, nil)
	if strings.Contains(body, "mcp-live-ok") {
		t.Fatalf("disabled MCP live must not serve tools, got status=%d body=%s", resp.StatusCode, body)
	}
	resp, body = doReq(http.MethodPut, "/api/v1/admin/mcp/live", "super-admin-secret", strings.Replace(disabled, `"enabled":false`, `"enabled":true`, 1), nil)
	if resp.StatusCode != http.StatusOK || !hasHealth("mcp", "live") {
		t.Fatalf("re-enable MCP live failed: %d %s", resp.StatusCode, body)
	}

	// 6. Add provider p2 and swap role fast -> p2/m2 live without restart!
	resp, body = doReq(http.MethodPut, "/api/v1/admin/providers/p2", "super-admin-secret", `{"type":"openai","base_url":"`+llm2.URL+`","keyless":true}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT provider p2 failed: %d %s", resp.StatusCode, body)
	}
	resp, body = doReq(http.MethodPut, "/api/v1/admin/roles/fast", "super-admin-secret", `{"provider":"p2","model":"m2"}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT role fast failed: %d %s", resp.StatusCode, body)
	}

	resp, body = doReq(http.MethodPost, "/v1/chat/completions", "wg-client-only", `{"model":"fast","messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "from-llm2") {
		t.Fatalf("expected hot-reloaded role fast to hit llm2, got status=%d body=%s", resp.StatusCode, body)
	}

	// 7. Delete MCP live and verify it's gone.
	resp, _ = doReq(http.MethodDelete, "/api/v1/admin/mcp/live", "super-admin-secret", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE mcp live failed: %d", resp.StatusCode)
	}
	if hasHealth("mcp", "live") {
		t.Fatal("deleted MCP live must not stay in health tracking")
	}
}
