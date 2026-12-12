package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// TestHelperMCPStdioProcess acts as a minimal newline-delimited JSON-RPC MCP
// stdio server when invoked by TestSwitchboardStdioUpstream.
func TestHelperMCPStdioProcess(t *testing.T) {
	if os.Getenv("WAYGATE_TEST_STDIO_MCP") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req JSONRPCRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock-stdio", "version": "1.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "echo", "description": "echoes input"},
				},
			}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			text := fmt.Sprintf("stdio:%s:%v", p.Name, p.Arguments["msg"])
			if p.Name == "getenv" {
				name, _ := p.Arguments["msg"].(string)
				v, ok := os.LookupEnv(name)
				text = fmt.Sprintf("env:%s:%t:%s", name, ok, v)
			}
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
			}
		}
		resBytes, _ := json.Marshal(result)
		resp, _ := json.Marshal(JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  resBytes,
		})
		_, _ = fmt.Fprintln(os.Stdout, string(resp))
	}
	os.Exit(0)
}

func TestSwitchboardHTTPRoutingCachingAndAuth(t *testing.T) {
	var docsListCalls atomic.Int32
	var sseSessionCalls atomic.Int32

	// Mock Streamable HTTP MCP server 1 (JSON responses + Mcp-Session-Id)
	docsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-docs-1")

		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
		case "tools/list":
			docsListCalls.Add(1)
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "search", "description": "search docs"},
				},
			}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "docs:" + p.Name + ":" + fmt.Sprint(p.Arguments["q"])}},
			}
		case "resources/list":
			result = map[string]any{
				"resources": []map[string]any{
					{"uri": "file:///guide.md", "name": "guide"},
				},
			}
		case "resources/read":
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"contents": []map[string]any{{"uri": p.URI, "text": "guide-content"}},
			}
		case "prompts/list":
			result = map[string]any{
				"prompts": []map[string]any{{"name": "summarize"}},
			}
		case "prompts/get":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{"description": "prompt:" + p.Name}
		}
		resBytes, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
	}))
	defer docsServer.Close()

	// Mock Streamable HTTP MCP server 2 (SSE text/event-stream responses)
	opsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Header.Get("Mcp-Session-Id") == "sess-ops-1" {
			sseSessionCalls.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "sess-ops-1")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "status", "description": "ops status"},
				},
			}
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "ops:" + p.Name}}}
		}
		resBytes, _ := json.Marshal(result)
		payload, _ := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
	}))
	defer opsServer.Close()

	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: 30 * time.Second,
		Servers: map[string]config.MCPServerConfig{
			"docs": {Transport: "http", URL: docsServer.URL, TimeoutSeconds: 5},
			"ops":  {Transport: "http", URL: opsServer.URL, TimeoutSeconds: 5},
		},
	})
	defer sb.Close()

	ctx := context.Background()

	// 1. tools/list aggregates both namespaces and caches results.
	respBytes, isNotif := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
	if isNotif {
		t.Fatal("expected response, got notification")
	}
	var listResp JSONRPCResponse
	_ = json.Unmarshal(respBytes, &listResp)
	var toolResult struct {
		Tools []Tool `json:"tools"`
	}
	_ = json.Unmarshal(listResp.Result, &toolResult)
	if len(toolResult.Tools) != 2 || toolResult.Tools[0].Name != "docs__search" || toolResult.Tools[1].Name != "ops__status" {
		t.Fatalf("unexpected tools/list: %+v", toolResult.Tools)
	}

	// Second tools/list should hit cache (docsListCalls stays 1).
	_, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), nil)
	if docsListCalls.Load() != 1 {
		t.Fatalf("expected cached tools/list (1 upstream call), got %d", docsListCalls.Load())
	}

	// Manual Refresh invalidates cache and fetches again.
	errs := sb.Refresh(ctx)
	if len(errs) != 0 {
		t.Fatalf("unexpected refresh errors: %v", errs)
	}
	if docsListCalls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls after Refresh, got %d", docsListCalls.Load())
	}
	if sseSessionCalls.Load() == 0 {
		t.Fatal("expected Mcp-Session-Id to be reused on subsequent calls")
	}

	// 2. tools/call with dot separator AND double-underscore fallback.
	for _, toolName := range []string{"docs.search", "docs__search"} {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{"q":"waygate"}}}`, toolName)
		out, _ := sb.HandleJSONRPC(ctx, []byte(req), nil)
		if !strings.Contains(string(out), "docs:search:waygate") {
			t.Fatalf("tool call %q unexpected output: %s", toolName, string(out))
		}
	}

	// 3. Per-virtual-key namespace allowlist enforcement.
	docsOnlyKey := &config.VirtualKey{Name: "docs-only", AllowedNamespaces: []string{"docs"}}
	out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`), docsOnlyKey)
	if !strings.Contains(string(out), "docs__search") || strings.Contains(string(out), "ops__status") {
		t.Fatalf("expected allowlist-filtered tools/list, got: %s", string(out))
	}
	out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ops.status"}}`), docsOnlyKey)
	var errResp JSONRPCResponse
	_ = json.Unmarshal(out, &errResp)
	if errResp.Error == nil || errResp.Error.Code != -32003 {
		t.Fatalf("expected -32003 forbidden error for disallowed namespace, got: %s", string(out))
	}

	// 4. resources/list + resources/read + prompts/list + prompts/get.
	out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":6,"method":"resources/list"}`), nil)
	if !strings.Contains(string(out), "waygate://docs/file:///guide.md") {
		t.Fatalf("unexpected resources/list: %s", string(out))
	}
	out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"waygate://docs/file:///guide.md"}}`), nil)
	if !strings.Contains(string(out), "guide-content") {
		t.Fatalf("unexpected resources/read: %s", string(out))
	}
	out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":8,"method":"prompts/get","params":{"name":"docs__summarize"}}`), nil)
	if !strings.Contains(string(out), "prompt:summarize") {
		t.Fatalf("unexpected prompts/get: %s", string(out))
	}

	// 5. Catalog snapshot.
	cat := sb.Catalog(ctx, docsOnlyKey, false)
	if len(cat) != 1 || cat[0].Namespace != "docs" || cat[0].ToolCount != 1 {
		t.Fatalf("unexpected filtered catalog: %+v", cat)
	}
}

func TestSwitchboardStdioUpstream(t *testing.T) {
	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: 30 * time.Second,
		Servers: map[string]config.MCPServerConfig{
			"local": {
				Transport:      "stdio",
				Command:        os.Args[0],
				Args:           []string{"-test.run=TestHelperMCPStdioProcess"},
				Env:            map[string]string{"WAYGATE_TEST_STDIO_MCP": "1"},
				TimeoutSeconds: 10,
			},
		},
	})
	defer sb.Close()

	ctx := context.Background()
	out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
	if !strings.Contains(string(out), "local__echo") {
		t.Fatalf("expected local__echo from stdio upstream, got: %s", string(out))
	}
	out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"local__echo","arguments":{"msg":"hi"}}}`), nil)
	if !strings.Contains(string(out), "stdio:echo:hi") {
		t.Fatalf("unexpected stdio tools/call result: %s", string(out))
	}
}
