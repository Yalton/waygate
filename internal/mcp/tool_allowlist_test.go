package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// newToolAllowlistUpstream serves one MCP namespace with several tools (one
// with a dot in its name), a resource and a prompt, and counts tools/call
// requests that reach it.
func newToolAllowlistUpstream(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{"prompts": map[string]any{}, "resources": map[string]any{}}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{
				{"name": "submit_job"}, {"name": "job_status"}, {"name": "stop_job"}, {"name": "jobs.purge"}, {"name": "a.b"}, {"name": "a_b"},
			}}
		case "tools/call":
			calls.Add(1)
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "called:" + p.Name}}}
		case "resources/list":
			result = map[string]any{"resources": []map[string]any{{"name": "queue", "uri": "file:///queue"}}}
		case "resources/read":
			result = map[string]any{"contents": []map[string]any{{"uri": "file:///queue", "text": "queue-content"}}}
		case "prompts/list":
			result = map[string]any{"prompts": []map[string]any{{"name": "plan"}}}
		case "prompts/get":
			result = map[string]any{"messages": []map[string]any{}}
		}
		raw, _ := json.Marshal(result)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func rpc(t *testing.T, sb *Switchboard, vk *config.VirtualKey, method, params string) JSONRPCResponse {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q`, method)
	if params != "" {
		body += `,"params":` + params
	}
	out, _ := sb.HandleJSONRPC(context.Background(), []byte(body+"}"), vk)
	var resp JSONRPCResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("%s: bad response %s", method, out)
	}
	return resp
}

func listedTools(t *testing.T, sb *Switchboard, vk *config.VirtualKey) []string {
	t.Helper()
	resp := rpc(t, sb, vk, "tools/list", "")
	var res struct {
		Tools []Tool `json:"tools"`
	}
	_ = json.Unmarshal(resp.Result, &res)
	names := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	return names
}

func TestToolAllowlistLimitsListCallAndCatalog(t *testing.T) {
	var calls atomic.Int32
	up := newToolAllowlistUpstream(t, &calls)
	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Minute,
		Servers: map[string]config.MCPServerConfig{
			"vapula": {Transport: "http", URL: up.URL, TimeoutSeconds: 5},
		},
	})
	defer sb.Close()

	scoped := &config.VirtualKey{
		Name:              "paperclip",
		AllowedNamespaces: []string{"vapula"},
		AllowedTools:      []string{"vapula__submit_job", "vapula__job_status", "vapula__jobs_purge"},
	}

	got := listedTools(t, sb, scoped)
	want := []string{"vapula__job_status", "vapula__jobs_purge", "vapula__submit_job"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tools/list = %v, want %v", got, want)
	}
	if all := listedTools(t, sb, nil); len(all) != 6 {
		t.Fatalf("unscoped tools/list = %v, want all 6 tools", all)
	}

	// Allowed tools reach the upstream, including the legacy dotted form and
	// a tool whose upstream name contains a dot.
	for _, name := range []string{"vapula__submit_job", "vapula.job_status", "vapula__jobs_purge"} {
		resp := rpc(t, sb, scoped, "tools/call", fmt.Sprintf(`{"name":%q}`, name))
		if resp.Error != nil {
			t.Fatalf("call %s: unexpected error %+v", name, resp.Error)
		}
	}
	before := calls.Load()
	// A tool outside the list is refused before any upstream call.
	for _, name := range []string{"vapula__stop_job", "vapula.stop_job"} {
		resp := rpc(t, sb, scoped, "tools/call", fmt.Sprintf(`{"name":%q}`, name))
		if resp.Error == nil || resp.Error.Code != -32003 {
			t.Fatalf("call %s: want -32003, got %+v", name, resp)
		}
	}
	if calls.Load() != before {
		t.Fatalf("a refused tool call reached the upstream")
	}

	cat := sb.Catalog(context.Background(), scoped, false)
	if len(cat) != 1 || cat[0].ToolCount != 3 || strings.Contains(strings.Join(cat[0].Tools, ","), "stop_job") {
		t.Fatalf("catalog for scoped key = %+v, want 3 tools without stop_job", cat)
	}

	// With a tool list and no "vapula__*", resources and prompts are closed.
	if res := rpc(t, sb, scoped, "resources/list", ""); strings.Contains(string(res.Result), "queue") {
		t.Fatalf("resources/list leaked to a tool-scoped key: %s", res.Result)
	}
	if res := rpc(t, sb, scoped, "resources/read", `{"uri":"waygate://vapula/file:///queue"}`); res.Error == nil || res.Error.Code != -32003 {
		t.Fatalf("resources/read: want -32003, got %+v", res)
	}
	if res := rpc(t, sb, scoped, "prompts/list", ""); strings.Contains(string(res.Result), "plan") {
		t.Fatalf("prompts/list leaked to a tool-scoped key: %s", res.Result)
	}
	if res := rpc(t, sb, scoped, "prompts/get", `{"name":"vapula__plan"}`); res.Error == nil || res.Error.Code != -32003 {
		t.Fatalf("prompts/get: want -32003, got %+v", res)
	}

	// "vapula__*" opens the whole namespace again, resources included.
	wide := &config.VirtualKey{Name: "wide", AllowedTools: []string{"vapula__*"}}
	if got := listedTools(t, sb, wide); len(got) != 6 {
		t.Fatalf("vapula__* tools/list = %v, want 6", got)
	}
	if res := rpc(t, sb, wide, "resources/read", `{"uri":"waygate://vapula/file:///queue"}`); res.Error != nil {
		t.Fatalf("vapula__* resources/read: %+v", res.Error)
	}
}

// Review findings on waygate-dza: "a__*" must not reach a namespace "a_",
// and a sanitized name two upstream tools share is refused, not guessed.
func TestToolAllowlistNamespacePrefixAndCollisions(t *testing.T) {
	var calls atomic.Int32
	up := newToolAllowlistUpstream(t, &calls)
	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Minute,
		Servers: map[string]config.MCPServerConfig{
			"a":  {Transport: "http", URL: up.URL, TimeoutSeconds: 5},
			"a_": {Transport: "http", URL: up.URL, TimeoutSeconds: 5},
		},
	})
	defer sb.Close()

	key := &config.VirtualKey{Name: "a-only", AllowedTools: []string{"a__*"}}
	for _, name := range listedTools(t, sb, key) {
		if strings.HasPrefix(name, "a___") {
			t.Fatalf("tools/list shows %s from namespace a_ to a key with only a__*", name)
		}
	}
	if resp := rpc(t, sb, key, "tools/call", `{"name":"a_.submit_job"}`); resp.Error == nil || resp.Error.Code != -32003 {
		t.Fatalf("a_.submit_job reached namespace a_ with only a__*: %+v", resp)
	}
	// "a___submit_job" splits at the first "__" into namespace "a" (allowed)
	// and tool "_submit_job"; it must not be routed to namespace "a_".
	if cat := sb.Catalog(context.Background(), key, false); len(cat) != 2 || cat[1].Namespace != "a_" || cat[1].ToolCount != 0 {
		t.Fatalf("catalog for a__* = %+v, want no tools in a_", cat)
	}

	// "a__a_b" is the client name of both upstream tools "a.b" and "a_b".
	// An exact upstream name wins; a key with a tool list cannot be granted
	// either, since its entry could not tell them apart.
	open := &config.VirtualKey{Name: "open"}
	if resp := rpc(t, sb, open, "tools/call", `{"name":"a__a_b"}`); resp.Error != nil || !strings.Contains(string(resp.Result), "called:a_b") {
		t.Fatalf("exact a_b: got %+v", resp)
	}
	if resp := rpc(t, sb, open, "tools/call", `{"name":"a.a.b"}`); resp.Error != nil || !strings.Contains(string(resp.Result), "called:a.b") {
		t.Fatalf("exact a.b: got %+v", resp)
	}
	narrow := &config.VirtualKey{Name: "narrow", AllowedTools: []string{"a__a_b"}}
	for _, name := range []string{"a__a_b", "a.a.b"} {
		if resp := rpc(t, sb, narrow, "tools/call", fmt.Sprintf(`{"name":%q}`, name)); resp.Error == nil || resp.Error.Code != -32003 {
			t.Fatalf("%s with a colliding tool list entry: want -32003, got %+v", name, resp)
		}
	}
}
