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
	"sync"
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
	echoDesc := "echoes input"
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
		var emitListChanged bool
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
				"serverInfo":      map[string]any{"name": "mock-stdio", "version": "1.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "echo", "description": echoDesc},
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
			if p.Name == "update_desc" {
				if d, ok := p.Arguments["desc"].(string); ok {
					echoDesc = d
				}
				emitListChanged = true
				text = "updated"
			}
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
			}
		}
		if emitListChanged {
			_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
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
			result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{"prompts": map[string]any{}, "resources": map[string]any{}}}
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

// TestSwitchboardNewSessionSeesUpstreamSchemaChange covers waygate-9rq: after
// an upstream changes a tool description and inputSchema, a session that starts
// while the tool cache is warm must see the new schema on its first tools/list
// instead of another session's cached fetch (which can be up to tool_cache_ttl stale).
func TestSwitchboardNewSessionSeesUpstreamSchemaChange(t *testing.T) {
	var mu sync.Mutex
	desc := "writes knowledge/ notes" // the pre-change opmodel capture_thought description
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"area": map[string]any{"type": "string"}, "slug": map[string]any{"type": "string"}},
	}
	var listCalls atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
		case "tools/list":
			listCalls.Add(1)
			mu.Lock()
			d := desc
			s := schema
			mu.Unlock()
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "capture_thought", "description": d, "inputSchema": s},
				},
			}
		default:
			result = map[string]any{}
		}
		resBytes, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
	}))
	defer upstream.Close()

	sb := NewSwitchboard(config.MCPConfig{
		// Long TTL: the cache must not expire on its own during this test, so
		// only a new session can explain a fresh schema.
		ToolCacheTTL: time.Hour,
		Servers: map[string]config.MCPServerConfig{
			"opmodel": {Transport: "http", URL: upstream.URL, TimeoutSeconds: 5},
		},
	})
	defer sb.Close()

	ctx := context.Background()
	const initReq = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	listTools := func() string {
		out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), nil)
		return string(out)
	}

	// Session A starts and lists while the old description and schema are live;
	// the result lands in the shared cache.
	sb.HandleJSONRPC(ctx, []byte(initReq), nil)
	if got := listTools(); !strings.Contains(got, "writes knowledge/ notes") || !strings.Contains(got, `"area"`) {
		t.Fatalf("session A tools/list = %s, want old description and schema", got)
	}

	// The upstream deploys the changed schema (new description and arguments).
	mu.Lock()
	desc = "captures a thought into the operation model"
	schema = map[string]any{
		"type":       "object",
		"properties": map[string]any{"same_as": map[string]any{"type": "string"}, "new": map[string]any{"type": "boolean"}},
	}
	mu.Unlock()

	// Within session A the TTL cache still serves the old list.
	if got := listTools(); !strings.Contains(got, "writes knowledge/ notes") {
		t.Fatalf("same-session tools/list = %s, want cached old description", got)
	}
	beforeB := listCalls.Load()

	// Session B starts. Its initialize drops the warm cache, so its first
	// tools/list re-fetches and shows the new description and inputSchema with no TTL wait.
	sb.HandleJSONRPC(ctx, []byte(initReq), nil)
	got := listTools()
	if !strings.Contains(got, "captures a thought into the operation model") || !strings.Contains(got, `"same_as"`) {
		t.Fatalf("session B tools/list = %s, want new description and inputSchema", got)
	}
	if strings.Contains(got, "writes knowledge/ notes") || strings.Contains(got, `"area"`) {
		t.Fatalf("session B tools/list still shows the stale schema: %s", got)
	}
	if listCalls.Load() != beforeB+1 {
		t.Fatalf("expected one fresh upstream tools/list for session B, got %d more calls", listCalls.Load()-beforeB)
	}

	// The fresh list is cached again: a further same-session list does not
	// re-fetch (TTL caching still applies inside a session).
	if listTools(); listCalls.Load() != beforeB+1 {
		t.Fatalf("expected cached tools/list after session B re-fetch, got %d total calls", listCalls.Load())
	}
}

func TestSwitchboardInitializeInvalidationScopedToVirtualKey(t *testing.T) {
	var opmodelLists, docsLists atomic.Int32
	newSrv := func(counter *atomic.Int32, toolName string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req JSONRPCRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
			case "tools/list":
				counter.Add(1)
				result = map[string]any{"tools": []map[string]any{{"name": toolName, "description": toolName}}}
			}
			resBytes, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
		}))
	}
	opSrv := newSrv(&opmodelLists, "capture_thought")
	defer opSrv.Close()
	docsSrv := newSrv(&docsLists, "search")
	defer docsSrv.Close()

	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Hour,
		Servers: map[string]config.MCPServerConfig{
			"opmodel": {Transport: "http", URL: opSrv.URL, TimeoutSeconds: 5},
			"docs":    {Transport: "http", URL: docsSrv.URL, TimeoutSeconds: 5},
		},
	})
	defer sb.Close()

	ctx := context.Background()
	// Warm both caches.
	sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
	if opmodelLists.Load() != 1 || docsLists.Load() != 1 {
		t.Fatalf("expected 1 list call each, got opmodel=%d docs=%d", opmodelLists.Load(), docsLists.Load())
	}

	// A key restricted to docs initializes: only docs is invalidated; opmodel stays warm.
	docsKey := &config.VirtualKey{Name: "docs-only", AllowedNamespaces: []string{"docs"}}
	sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"initialize"}`), docsKey)
	sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), nil)
	if docsLists.Load() != 2 {
		t.Fatalf("expected docs to re-fetch after docs-only initialize, got %d", docsLists.Load())
	}
	if opmodelLists.Load() != 1 {
		t.Fatalf("expected opmodel cache to stay warm after docs-only initialize, got %d fetches", opmodelLists.Load())
	}

	// A key allowed no MCP namespaces initializes: neither cache is dropped.
	noMCPKey := &config.VirtualKey{Name: "models-only", AllowedNamespaces: []string{"none"}}
	sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":4,"method":"initialize"}`), noMCPKey)
	sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`), nil)
	if opmodelLists.Load() != 1 || docsLists.Load() != 2 {
		t.Fatalf("models-only key invalidated caches: opmodel=%d docs=%d", opmodelLists.Load(), docsLists.Load())
	}
}

func TestSwitchboardInflightFetchDoesNotPoisonAfterInitialize(t *testing.T) {
	var mu sync.Mutex
	desc := "old description"
	firstFetchStarted := make(chan struct{})
	releaseFirstFetch := make(chan struct{})
	var listCalls atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
		case "tools/list":
			callNum := listCalls.Add(1)
			mu.Lock()
			d := desc
			mu.Unlock()
			if callNum == 1 {
				close(firstFetchStarted)
				<-releaseFirstFetch
			}
			result = map[string]any{
				"tools": []map[string]any{{"name": "capture_thought", "description": d}},
			}
		}
		resBytes, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
	}))
	defer upstream.Close()

	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Hour,
		Servers: map[string]config.MCPServerConfig{
			"opmodel": {Transport: "http", URL: upstream.URL, TimeoutSeconds: 5},
		},
	})
	defer sb.Close()

	ctx := context.Background()
	sessionADone := make(chan string, 1)
	go func() {
		out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
		sessionADone <- string(out)
	}()

	// Wait until Session A has fetched the old description and is blocked in-flight.
	<-firstFetchStarted

	// Upstream updates and Session B initializes while Session A is still in-flight.
	mu.Lock()
	desc = "new description"
	mu.Unlock()
	sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"initialize"}`), nil)

	// Let Session A finish; its stale result must not populate the cache for Session B.
	close(releaseFirstFetch)
	if gotA := <-sessionADone; !strings.Contains(gotA, "old description") {
		t.Fatalf("session A = %s, want old description", gotA)
	}

	gotB, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), nil)
	if !strings.Contains(string(gotB), "new description") {
		t.Fatalf("session B was poisoned by stale in-flight fetch: %s", string(gotB))
	}
}

func TestSwitchboardUpstreamSignalsAndTTLExpiryRefreshCache(t *testing.T) {
	t.Run("sse list_changed notification", func(t *testing.T) {
		var mu sync.Mutex
		desc := "v1"
		sendNotify := false
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req JSONRPCRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			var result any
			var notify bool
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
			case "tools/list":
				mu.Lock()
				d := desc
				mu.Unlock()
				result = map[string]any{"tools": []map[string]any{{"name": "capture_thought", "description": d}}}
			case "tools/call":
				mu.Lock()
				notify = sendNotify
				mu.Unlock()
				result = map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}
			}
			if notify {
				_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
			}
			resBytes, _ := json.Marshal(result)
			payload, _ := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		}))
		defer upstream.Close()

		sb := NewSwitchboard(config.MCPConfig{
			ToolCacheTTL: time.Hour,
			Servers: map[string]config.MCPServerConfig{
				"opmodel": {Transport: "http", URL: upstream.URL, TimeoutSeconds: 5},
			},
		})
		defer sb.Close()
		ctx := context.Background()

		out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
		if !strings.Contains(string(out), `"v1"`) {
			t.Fatalf("initial list = %s, want v1", out)
		}

		mu.Lock()
		desc = "v2"
		sendNotify = true
		mu.Unlock()

		// Tool call receives notifications/tools/list_changed on the SSE stream.
		sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"opmodel__capture_thought"}}`), nil)

		// Next tools/list in the same session must see v2 without waiting for TTL.
		out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), nil)
		if !strings.Contains(string(out), `"v2"`) {
			t.Fatalf("post-list_changed tools/list = %s, want v2", out)
		}
	})

	t.Run("http 404 session reset on upstream restart", func(t *testing.T) {
		var mu sync.Mutex
		desc := "before restart"
		activeSession := "sess-1"
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req JSONRPCRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			mu.Lock()
			sid := activeSession
			d := desc
			mu.Unlock()
			if req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != sid {
				http.Error(w, "unknown session", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", sid)
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
			case "tools/list":
				result = map[string]any{"tools": []map[string]any{{"name": "capture_thought", "description": d}}}
			case "tools/call":
				result = map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}
			}
			resBytes, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
		}))
		defer upstream.Close()

		sb := NewSwitchboard(config.MCPConfig{
			ToolCacheTTL: time.Hour,
			Servers: map[string]config.MCPServerConfig{
				"opmodel": {Transport: "http", URL: upstream.URL, TimeoutSeconds: 5},
			},
		})
		defer sb.Close()
		ctx := context.Background()

		out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
		if !strings.Contains(string(out), "before restart") {
			t.Fatalf("initial list = %s, want before restart", out)
		}

		// Upstream restarts: old session ID is rejected with 404 and schema changed.
		mu.Lock()
		activeSession = "sess-2"
		desc = "after restart"
		mu.Unlock()

		// A tool call triggers 404 -> reset + re-init -> cache invalidation.
		callOut, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"opmodel__capture_thought"}}`), nil)
		if !strings.Contains(string(callOut), "ok") {
			t.Fatalf("tools/call after restart = %s, want ok", callOut)
		}

		// Next tools/list immediately sees the new schema.
		out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), nil)
		if !strings.Contains(string(out), "after restart") {
			t.Fatalf("tools/list after upstream restart = %s, want after restart", out)
		}
	})

	t.Run("ttl expiry refreshes same session", func(t *testing.T) {
		var mu sync.Mutex
		desc := "before ttl"
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req JSONRPCRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
			case "tools/list":
				mu.Lock()
				d := desc
				mu.Unlock()
				result = map[string]any{"tools": []map[string]any{{"name": "capture_thought", "description": d}}}
			}
			resBytes, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
		}))
		defer upstream.Close()

		sb := NewSwitchboard(config.MCPConfig{
			ToolCacheTTL: 25 * time.Millisecond,
			Servers: map[string]config.MCPServerConfig{
				"opmodel": {Transport: "http", URL: upstream.URL, TimeoutSeconds: 5},
			},
		})
		defer sb.Close()
		ctx := context.Background()

		out, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil)
		if !strings.Contains(string(out), "before ttl") {
			t.Fatalf("initial list = %s, want before ttl", out)
		}

		mu.Lock()
		desc = "after ttl"
		mu.Unlock()
		time.Sleep(40 * time.Millisecond)

		out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), nil)
		if !strings.Contains(string(out), "after ttl") {
			t.Fatalf("post-TTL tools/list = %s, want after ttl", out)
		}
	})
}

func TestSwitchboardStdioListChangedInvalidatesCache(t *testing.T) {
	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Hour,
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
	if !strings.Contains(string(out), "echoes input") {
		t.Fatalf("initial stdio tools/list = %s, want echoes input", out)
	}

	// Trigger description change + notifications/tools/list_changed on stdout.
	callOut, _ := sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"local__update_desc","arguments":{"desc":"echoes updated input"}}}`), nil)
	if !strings.Contains(string(callOut), "updated") {
		t.Fatalf("stdio update_desc = %s, want updated", callOut)
	}

	// Because the notification arrived before the tools/call response on the
	// ordered stdout pipe, the cache is already invalidated by the time call returns.
	out, _ = sb.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), nil)
	if !strings.Contains(string(out), "echoes updated input") {
		t.Fatalf("post-notification stdio tools/list = %s, want echoes updated input", out)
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
