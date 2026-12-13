package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

func TestNormalizeToolResult(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"valid result kept byte for byte",
			`{"content":[{"type":"text","text":"hi"}],"isError":false}`,
			`{"content":[{"type":"text","text":"hi"}],"isError":false}`},
		{"object structuredContent kept",
			`{"content":[{"type":"text","text":"{}"}],"structuredContent":{"a":1}}`,
			`{"content":[{"type":"text","text":"{}"}],"structuredContent":{"a":1}}`},
		{"list structuredContent wrapped",
			`{"content":[{"type":"text","text":"[]"}],"structuredContent":[]}`,
			`{"content":[{"type":"text","text":"[]"}],"structuredContent":{"result":[]}}`},
		{"scalar structuredContent wrapped, isError kept",
			`{"content":[{"type":"text","text":"3"}],"structuredContent":3,"isError":true}`,
			`{"content":[{"type":"text","text":"3"}],"isError":true,"structuredContent":{"result":3}}`},
		{"missing content filled from structuredContent",
			`{"structuredContent":{"a":1}}`,
			`{"content":[{"type":"text","text":"{\"a\":1}"}],"structuredContent":{"a":1}}`},
		{"bare list result wrapped",
			`[{"id":1}]`,
			`{"content":[{"type":"text","text":"[{\"id\":1}]"}],"structuredContent":{"result":[{"id":1}]}}`},
	} {
		got := normalizeToolResult(json.RawMessage(tc.in))
		if !jsonEqual(t, got, tc.want) {
			t.Errorf("%s:\n got  %s\n want %s", tc.name, got, tc.want)
		}
		if tc.in == tc.want && string(got) != tc.in {
			t.Errorf("%s: valid result was rewritten: %s", tc.name, got)
		}
	}
}

func jsonEqual(t *testing.T, a json.RawMessage, b string) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return string(xa) == string(ya)
}

// Ancilla-Suite-y5qhi: an upstream tool that returns a list (the opmodel
// server's find) must reach clients as a valid CallToolResult, with
// structuredContent an object, or strict clients such as Hermes reject it.
func TestToolsCallWrapsListStructuredContent(t *testing.T) {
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
			result = `{"tools":[{"name":"find"}]}`
		case "tools/call":
			result = `{"content":[{"type":"text","text":"[{\"id\":\"waygate\"}]"}],"structuredContent":[{"id":"waygate"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
	}))
	defer up.Close()
	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: time.Minute,
		Servers:      map[string]config.MCPServerConfig{"opmodel": {Transport: "http", URL: up.URL, TimeoutSeconds: 5}},
	})
	defer sb.Close()

	resp := rpc(t, sb, &config.VirtualKey{Name: "k"}, "tools/call", `{"name":"opmodel__find","arguments":{"query":"waygate"}}`)
	var res struct {
		Content           []map[string]any `json:"content"`
		StructuredContent map[string]any   `json:"structuredContent"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("result is not a CallToolResult: %v: %s", err, resp.Result)
	}
	list, ok := res.StructuredContent["result"].([]any)
	if !ok || len(list) != 1 || len(res.Content) != 1 {
		t.Fatalf("result = %s", resp.Result)
	}
}
