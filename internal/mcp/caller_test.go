package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

// Each call carries the name of the key it came in with, whatever the caller
// writes in the request, and shared requests carry none.
func TestCallerHeaderNamesTheCallingKey(t *testing.T) {
	type seen struct{ method, caller string }
	var mu sync.Mutex
	var got []seen
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		got = append(got, seen{req.Method, strings.Join(r.Header.Values("X-Caller"), ",")})
		mu.Unlock()
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"capabilities":{"prompts":{},"resources":{}},"tools":[{"name":"post"}],"content":[]}`)})
	}))
	defer up.Close()

	sb := NewSwitchboard(config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"feed":  {Transport: "http", URL: up.URL, CallerHeader: "X-Caller"},
		"plain": {Transport: "http", URL: up.URL},
	}})
	defer sb.Close()
	scout, desk := &config.VirtualKey{Name: "scout"}, &config.VirtualKey{Name: "desk"}
	send := func(vk *config.VirtualKey, method, params string) []seen {
		mu.Lock()
		got = nil
		mu.Unlock()
		raw := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + `}`
		if resp, _ := sb.HandleJSONRPC(context.Background(), []byte(raw), vk); strings.Contains(string(resp), `"error"`) {
			t.Fatalf("%s: %s", method, resp)
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]seen(nil), got...)
	}

	// The first call also opens the session and loads the tool list.
	spoof := `{"name":"feed__post","arguments":{"X-Caller":"desk","as":"desk"},"_meta":{"X-Caller":"desk"}}`
	for _, s := range send(scout, "tools/call", spoof) {
		if want := map[bool]string{true: "scout"}[s.method == "tools/call"]; s.caller != want {
			t.Errorf("%s carried caller %q, want %q", s.method, s.caller, want)
		}
	}
	for _, c := range []struct {
		vk                   *config.VirtualKey
		method, params, want string
	}{
		{desk, "tools/call", `{"name":"feed__post"}`, "desk"},
		{scout, "resources/read", `{"uri":"waygate://feed/a"}`, "scout"},
		{scout, "prompts/get", `{"name":"feed__p"}`, "scout"},
		{scout, "resources/list", `{}`, ""},
		{nil, "tools/call", `{"name":"feed__post"}`, ""},
		{scout, "tools/call", `{"name":"plain__post"}`, ""},
	} {
		calls := send(c.vk, c.method, c.params)
		if len(calls) == 0 {
			t.Errorf("%s %s: upstream saw no request", c.method, c.params)
		}
		for _, s := range calls {
			if s.method == c.method && s.caller != c.want {
				t.Errorf("%s %s carried caller %q, want %q", c.method, c.params, s.caller, c.want)
			}
		}
	}
}
