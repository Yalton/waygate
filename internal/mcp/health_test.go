package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
)

// fakeUpstream is a tools-only MCP server unless told otherwise. It rejects
// every method it does not know with -32601, as real servers do.
type fakeUpstream struct {
	*httptest.Server
	caps      atomic.Value // map[string]any
	toolsGate chan struct{}
	calls     sync.Map // method -> *atomic.Int32
}

func newFakeUpstream(t *testing.T, caps map[string]any) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.caps.Store(caps)
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUpstream) count(method string) int32 {
	n, _ := f.calls.LoadOrStore(method, new(atomic.Int32))
	return n.(*atomic.Int32).Load()
}

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	var req JSONRPCRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	n, _ := f.calls.LoadOrStore(req.Method, new(atomic.Int32))
	n.(*atomic.Int32).Add(1)
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := JSONRPCResponse{JSONRPC: "2.0", ID: req.ID}
	switch {
	case req.Method == "initialize":
		resp.Result, _ = json.Marshal(map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": f.caps.Load()})
	case req.Method == "tools/list":
		if f.toolsGate != nil {
			<-f.toolsGate
		}
		resp.Result = json.RawMessage(`{"tools":[{"name":"echo","description":"echoes"}]}`)
	case req.Method == "tools/call" && strings.Contains(string(req.Params), `"echo"`):
		resp.Result = json.RawMessage(`{"content":[]}`)
	case req.Method == "tools/call":
		resp.Error = &JSONRPCError{Code: -32602, Message: "unknown tool"}
	default:
		resp.Error = &JSONRPCError{Code: -32601, Message: "Method not found"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func trackedSwitchboard(t *testing.T, urls map[string]string) (*Switchboard, func(ns string) health.UpstreamStatus) {
	t.Helper()
	cfg := config.MCPConfig{ToolCacheTTL: time.Hour, Servers: map[string]config.MCPServerConfig{}}
	for ns, url := range urls {
		cfg.Servers[ns] = config.MCPServerConfig{Transport: "http", URL: url, TimeoutSeconds: 5}
	}
	sb := NewSwitchboard(cfg)
	t.Cleanup(func() { _ = sb.Close() })
	tr := health.NewTracker(config.HealthConfig{}, nil)
	sb.SetObserver(func(ns string, err error) { tr.Record("mcp", ns, err) })
	return sb, func(ns string) health.UpstreamStatus {
		for _, st := range tr.Snapshot() {
			if st.Name == ns {
				return st
			}
		}
		return health.UpstreamStatus{}
	}
}

// waygate-qn3: a tools-only server is not asked for prompts or resources, and
// is not called unhealthy for not having them.
func TestOptionalListsFollowDeclaredCapabilities(t *testing.T) {
	toolsOnly := newFakeUpstream(t, map[string]any{"tools": map[string]any{}})
	// Declares prompts but refuses the list: still no fault.
	liar := newFakeUpstream(t, map[string]any{"prompts": map[string]any{}})
	sb, status := trackedSwitchboard(t, map[string]string{"plain": toolsOnly.URL, "liar": liar.URL})
	ctx := context.Background()

	rpc(t, sb, nil, "tools/list", "")
	rpc(t, sb, nil, "prompts/list", "")
	rpc(t, sb, nil, "resources/list", "")

	if n := toolsOnly.count("prompts/list") + toolsOnly.count("resources/list"); n != 0 {
		t.Errorf("tools-only server got %d optional list calls, want 0", n)
	}
	if liar.count("prompts/list") != 1 || liar.count("resources/list") != 0 {
		t.Errorf("liar calls: prompts %d resources %d, want 1 and 0", liar.count("prompts/list"), liar.count("resources/list"))
	}
	for _, ns := range []string{"plain", "liar"} {
		if st := status(ns); st.State != health.StateHealthy || st.TotalFailures != 0 {
			t.Errorf("%s = %s with %d failures, want healthy with 0", ns, st.State, st.TotalFailures)
		}
	}
	for _, c := range sb.Catalog(ctx, nil, false) {
		if c.Namespace == "plain" && (c.Status != StatusOK || !slices.Equal(c.NotOffered, []string{"prompts", "resources"})) {
			t.Errorf("plain catalog = %s, not offered %v", c.Status, c.NotOffered)
		}
	}
}

// A server without sessions gives no sign of a restart, so its declared
// capabilities expire.
func TestSessionlessCapabilitiesExpire(t *testing.T) {
	f := newFakeUpstream(t, map[string]any{})
	u := NewHTTPUpstream("x", config.MCPServerConfig{URL: f.URL, TimeoutSeconds: 5})
	ctx := context.Background()
	if c, err := u.Capabilities(ctx); err != nil || c.Prompts {
		t.Fatalf("first = %+v, %v", c, err)
	}
	f.caps.Store(map[string]any{"prompts": map[string]any{}})
	if c, _ := u.Capabilities(ctx); c.Prompts {
		t.Fatal("capabilities were re-read before they expired")
	}
	u.mu.Lock()
	u.capsAt = time.Now().Add(-capabilityTTL - time.Second)
	u.mu.Unlock()
	if c, _ := u.Capabilities(ctx); !c.Prompts {
		t.Fatal("expired capabilities were not re-read")
	}
}

// A caller's mistake is the caller's: the upstream answered and is fine.
func TestRefusedCallIsNotAnUpstreamFailure(t *testing.T) {
	f := newFakeUpstream(t, map[string]any{})
	sb, status := trackedSwitchboard(t, map[string]string{"ops": f.URL})
	res := rpc(t, sb, nil, "tools/call", `{"name":"ops__nope"}`)
	if res.Error == nil || !strings.Contains(res.Error.Message, "-32602") {
		t.Fatalf("caller must still see the error, got %+v", res)
	}
	if st := status("ops"); st.State != health.StateHealthy || st.TotalFailures != 0 {
		t.Fatalf("ops = %s with %d failures, want healthy with 0", st.State, st.TotalFailures)
	}
}

// The December 31 fault: a page closed while one slow server was still loading
// left "context canceled" on that server and every one after it, and it stayed.
func TestClosedPageDoesNotMarkServersFailed(t *testing.T) {
	slow := newFakeUpstream(t, map[string]any{})
	slow.toolsGate = make(chan struct{})
	fast := newFakeUpstream(t, map[string]any{})
	sb, _ := trackedSwitchboard(t, map[string]string{"a_slow": slow.URL, "b_fast": fast.URL})

	ctx, closePage := context.WithCancel(context.Background())
	done := make(chan []NamespaceCatalog)
	go func() { done <- sb.Catalog(ctx, nil, false) }()
	waitFor(t, "slow load to start and fast load to finish", func() bool {
		sb.cacheMu.RLock()
		defer sb.cacheMu.RUnlock()
		_, fastLoaded := sb.cache["b_fast"]
		return fastLoaded && slow.count("tools/list") == 1
	})
	closePage()
	got := <-done
	if got[0].Status != StatusLoading || got[0].LastError != "" {
		t.Errorf("slow server after the page closed = %q %q, want loading without an error", got[0].Status, got[0].LastError)
	}
	if got[1].Status != StatusOK || got[1].ToolCount != 1 {
		t.Errorf("fast server = %q with %d tools, want ok with 1", got[1].Status, got[1].ToolCount)
	}

	close(slow.toolsGate)
	again := sb.Catalog(context.Background(), nil, false)
	if again[0].Status != StatusOK || again[0].ToolCount != 1 {
		t.Errorf("slow server on the next page = %q with %d tools, want ok with 1", again[0].Status, again[0].ToolCount)
	}
	if n := slow.count("tools/list"); n != 1 {
		t.Errorf("slow server was asked %d times, want the first load to be reused", n)
	}
}

// A failed load is tried again on the next look, and names its cause.
func TestCatalogRetriesFailedLoadAndNamesCause(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	good := newFakeUpstream(t, map[string]any{})
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			http.Error(w, "who are you", http.StatusUnauthorized)
			return
		}
		good.serve(w, r)
	}))
	defer flaky.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	sb, status := trackedSwitchboard(t, map[string]string{"auth": flaky.URL, "gone": gone.URL})
	got := sb.Catalog(context.Background(), nil, false)
	if got[0].Status != string(health.CauseMisconfigured) || got[1].Status != string(health.CauseDown) {
		t.Fatalf("statuses = %q, %q; want misconfigured, down", got[0].Status, got[1].Status)
	}
	if c := status("auth").Cause; c != health.CauseMisconfigured {
		t.Errorf("health cause = %q, want misconfigured", c)
	}
	broken.Store(false)
	if got = sb.Catalog(context.Background(), nil, false); got[0].Status != StatusOK || got[0].LastError != "" {
		t.Fatalf("after recovery = %q %q, want ok", got[0].Status, got[0].LastError)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
