package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// waygate-9ql: the supervisor key may call vapula__add_label only with the
// label agent:hands-on. tools/list shows the limit as an enum; any other
// label is refused before it reaches Vapula.
func TestToolArgLimitOnAddLabel(t *testing.T) {
	var calls atomic.Int32
	var lastLabel atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"` + mcpProtocolVersion + `","capabilities":{}}`
		case "tools/list":
			result = `{"tools":[
				{"name":"add_label","inputSchema":{"type":"object","properties":{"repo":{"type":"string"},"id":{"type":"string"},"label":{"type":"string","description":"label to add"}},"required":["repo","id","label"]}},
				{"name":"show_bead","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}}}]}`
		case "tools/call":
			calls.Add(1)
			var p struct {
				Arguments struct {
					Label string `json:"label"`
				} `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			lastLabel.Store(p.Arguments.Label)
			result = `{"content":[{"type":"text","text":"ok"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
	}))
	defer up.Close()
	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Minute,
		Servers:      map[string]config.MCPServerConfig{"vapula": {Transport: "http", URL: up.URL, TimeoutSeconds: 5}},
	})
	defer sb.Close()
	vk := &config.VirtualKey{
		Name:              "supervisor",
		AllowedNamespaces: []string{"vapula"},
		AllowedTools:      []string{"vapula__add_label", "vapula__show_bead"},
		AllowedToolArgs:   config.ToolArgLimits{"vapula__add_label": {"label": {"agent:hands-on"}}},
	}

	resp := rpc(t, sb, vk, "tools/list", "")
	var list struct {
		Tools []Tool `json:"tools"`
	}
	_ = json.Unmarshal(resp.Result, &list)
	if len(list.Tools) != 2 {
		t.Fatalf("tools = %s", resp.Result)
	}
	for _, tl := range list.Tools {
		schema := string(tl.InputSchema)
		switch tl.Name {
		case "vapula__add_label":
			if !strings.Contains(schema, `"enum":["agent:hands-on"]`) || !strings.Contains(schema, `"description":"label to add"`) {
				t.Errorf("add_label schema = %s", schema)
			}
		case "vapula__show_bead":
			if strings.Contains(schema, "enum") {
				t.Errorf("show_bead schema changed: %s", schema)
			}
		}
	}

	ok := rpc(t, sb, vk, "tools/call", `{"name":"vapula__add_label","arguments":{"repo":"r","id":"r-1","label":"agent:hands-on"}}`)
	if ok.Error != nil || calls.Load() != 1 || lastLabel.Load() != "agent:hands-on" {
		t.Fatalf("allowed call: err=%v calls=%d label=%v", ok.Error, calls.Load(), lastLabel.Load())
	}
	for _, args := range []string{
		`{"repo":"r","id":"r-1","label":"needs:owner"}`,
		`{"repo":"r","id":"r-1"}`,
	} {
		bad := rpc(t, sb, vk, "tools/call", `{"name":"vapula__add_label","arguments":`+args+`}`)
		if bad.Error == nil || bad.Error.Code != -32003 || !strings.Contains(bad.Error.Message, "agent:hands-on") {
			t.Fatalf("%s: error = %+v", args, bad.Error)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("a refused call reached the upstream: calls = %d", calls.Load())
	}
	if r := rpc(t, sb, vk, "tools/call", `{"name":"vapula__show_bead","arguments":{"id":"r-1"}}`); r.Error != nil {
		t.Fatalf("unlimited tool refused: %+v", r.Error)
	}
}

func TestLimitToolSchemaWithoutSchema(t *testing.T) {
	got := string(limitToolSchema(nil, map[string][]string{"label": {"a", "b"}}))
	if got != `{"properties":{"label":{"enum":["a","b"],"type":"string"}},"required":["label"],"type":"object"}` {
		t.Fatalf("schema = %s", got)
	}
	if out := limitToolSchema(json.RawMessage(`{"type":"object"}`), nil); string(out) != `{"type":"object"}` {
		t.Fatalf("unlimited schema changed: %s", out)
	}
}
