package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
	"github.com/waygate-ai/waygate/internal/mcp"
)

func boolPtr(v bool) *bool { return &v }

func TestStatusUIRendersRolesNamespacesAndHealth(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:8000"},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {
				Provider:      "local",
				Model:         "qwen3-8b",
				AllowFallback: boolPtr(false),
				Description:   "Fast local role",
			},
			"local-deep": {
				Provider: "local",
				Model:    "qwen3-32b",
				Fallbacks: []config.FallbackTarget{
					{Provider: "local", Model: "qwen3-8b"},
				},
			},
		},
	}

	tr := health.NewTracker(config.HealthConfig{WindowSize: 10, FailureThreshold: 2}, nil)
	tr.Register("provider", "local", "")
	tr.Record("provider", "local", nil)
	tr.Register("mcp", "docs", "")
	tr.Record("mcp", "docs", errors.New("connection refused"))
	tr.Record("mcp", "docs", errors.New("connection refused"))

	sb := mcp.NewSwitchboard(config.MCPConfig{})
	defer sb.Close()

	h := Handler(DataProvider{
		Config:       cfg,
		Switchboard:  sb,
		Health:       tr,
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
	})

	req := httptest.NewRequest(http.MethodGet, "/ui", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html, got %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Waygate",
		"Admin Unlocked",
		"+ Add MCP Server",
		"+ Add Role",
		"+ Add Provider",
		"Test Connection",
		"local-fast",
		"local/qwen3-8b",
		"fail-fast",
		"local-deep",
		"docs",
		"firing",
		"connection refused",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q in rendered /ui HTML", want)
		}
	}
}

// Action buttons must sit in a flex wrapper inside the cell. A flex <td>
// stops behaving as a table cell and its border drifts out of line with the
// rest of the row (bead waygate-u0d).
func TestActionCellsKeepTableCellDisplay(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai"}},
		Roles:     map[string]config.RoleConfig{"fast": {Provider: "local", Model: "m"}},
	}
	sb := mcp.NewSwitchboard(config.MCPConfig{})
	defer sb.Close()
	h := Handler(DataProvider{
		Config:       cfg,
		Switchboard:  sb,
		Health:       health.NewTracker(config.HealthConfig{WindowSize: 10, FailureThreshold: 2}, nil),
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	body := rec.Body.String()

	if strings.Contains(body, ".actions { display: flex") || strings.Contains(body, "td.actions { display: flex") {
		t.Fatal("td.actions must not use display:flex; put the flex layout on an inner .actions-row")
	}
	cells := strings.Count(body, `<td class="actions">`)
	rows := strings.Count(body, `<td class="actions">
              <div class="actions-row">`)
	if cells == 0 || cells != rows {
		t.Fatalf("every action cell needs an .actions-row wrapper: %d cells, %d wrapped", cells, rows)
	}
}

func TestDisabledMCPShowsDisabledBadge(t *testing.T) {
	cfg := &config.Config{MCP: config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"parked": {Transport: "http", URL: "http://127.0.0.1:9/mcp", Enabled: boolPtr(false)},
	}}}
	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()
	h := Handler(DataProvider{
		Config:       cfg,
		Switchboard:  sb,
		Health:       health.NewTracker(config.HealthConfig{WindowSize: 10, FailureThreshold: 2}, nil),
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	body := rec.Body.String()
	row := body[strings.Index(body, "<code>parked</code>"):]
	row = row[:strings.Index(row, "</tr>")]
	if !strings.Contains(row, ">disabled</span>") || strings.Contains(row, ">loaded</span>") {
		t.Fatalf("expected a disabled badge and no loaded badge for a disabled server, row: %s", row)
	}
}

func TestStaticAssetsServeEmbeddedFiles(t *testing.T) {
	cases := []struct {
		name, contentType string
	}{
		{"favicon.ico", "image/x-icon"},
		{"logo.png", "image/png"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		StaticHandler(tc.name).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+tc.name, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.name, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != tc.contentType {
			t.Fatalf("%s: Content-Type %q, want %q", tc.name, got, tc.contentType)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("%s: empty body", tc.name)
		}
	}
}

func TestPageLinksFaviconAndLogo(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(DataProvider{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	body := rec.Body.String()
	for _, want := range []string{`rel="icon" href="/favicon.ico"`, `src="/ui/logo.png"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("page missing %q", want)
		}
	}
}

func TestSignedOutPageShowsNoUpstreamData(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"secret-provider": {Type: "openai", BaseURL: "http://10.9.9.9:8000"},
		},
		Roles: map[string]config.RoleConfig{
			"secret-role": {Provider: "secret-provider", Model: "m"},
		},
	}
	tr := health.NewTracker(config.HealthConfig{WindowSize: 10, FailureThreshold: 1}, nil)
	tr.Register("mcp", "secret-mcp", "")
	tr.Record("mcp", "secret-mcp", errors.New("dial tcp 10.9.9.9:443: connection refused"))
	sb := mcp.NewSwitchboard(config.MCPConfig{})
	defer sb.Close()

	for _, adminEnabled := range []bool{true, false} {
		h := Handler(DataProvider{
			Config:       cfg,
			Switchboard:  sb,
			Health:       tr,
			AdminEnabled: func() bool { return adminEnabled },
			IsAdmin:      func(*http.Request) bool { return false },
		})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("adminEnabled=%v: status %d", adminEnabled, rec.Code)
		}
		for _, leak := range []string{"10.9.9.9", "connection refused", "secret-provider", "secret-role", "secret-mcp"} {
			if strings.Contains(body, leak) {
				t.Errorf("adminEnabled=%v: signed-out page contains %q", adminEnabled, leak)
			}
		}
		if adminEnabled && !strings.Contains(body, "admin-token-input") {
			t.Errorf("signed-out page has no sign-in form")
		}
		if !adminEnabled && !strings.Contains(body, "WAYGATE_ADMIN_TOKEN") {
			t.Errorf("page without an admin token does not say how to enable sign-in")
		}
	}
}

func TestKeysPanelListsScopesWithoutSecrets(t *testing.T) {
	sb := mcp.NewSwitchboard(config.MCPConfig{})
	defer sb.Close()
	views := []config.KeyView{
		{Name: "paperclip", AllowedRoles: []string{"disabled"}, AllowedNamespaces: []string{"forgejo", "agora"}, Overridden: []string{"allowed_namespaces"}},
		{Name: "desk", AllowedRoles: []string{"*"}, AllowedNamespaces: []string{"*"}},
	}
	h := Handler(DataProvider{
		Config:       &config.Config{MCP: config.MCPConfig{Servers: map[string]config.MCPServerConfig{"forgejo": {}, "agora": {}}}},
		Switchboard:  sb,
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
		Keys:         func() []config.KeyView { return views },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	body := rec.Body.String()
	if strings.Contains(body, "<code>disabled</code>") {
		t.Errorf("a role list naming no configured role should read as none")
	}
	for _, want := range []string{"Virtual Keys", `<span class="scope-all">none</span>`, "<code>paperclip</code>", "<code>agora</code> <code>forgejo</code>", `<span class="scope-all">all</span>`, "changed at runtime", "resetKey(this.dataset.key)", `"name":"paperclip"`} {
		if !strings.Contains(body, want) {
			t.Errorf("keys panel missing %q", want)
		}
	}
	if strings.Count(body, "resetKey(this.dataset.key)") != 1 {
		t.Errorf("Reset should show only for the overridden key")
	}

	h = Handler(DataProvider{
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	if strings.Contains(rec.Body.String(), "Virtual Keys") {
		t.Errorf("keys panel shown without a state store")
	}
}

// The MCP Switchboard and Upstream Health tables measure different things
// (tool-list load vs recent calls), so their columns must say which.
func TestStatusColumnsSayWhatTheyMeasure(t *testing.T) {
	cfg := &config.Config{MCP: config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"down": {Transport: "http", URL: "http://127.0.0.1:9/mcp"},
	}}}
	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()
	tr := health.NewTracker(config.HealthConfig{WindowSize: 10, FailureThreshold: 2}, nil)
	tr.Record("mcp", "down", errors.New("connection refused"))
	h := Handler(DataProvider{
		Config:       cfg,
		Switchboard:  sb,
		Health:       tr,
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	body := rec.Body.String()
	for _, want := range []string{"<th>Tool list</th>", `data-label="Tool list"`, "<th>Recent calls</th>", `data-label="Recent calls"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(body, "<th>Status</th>") || strings.Contains(body, "<th>State</th>") {
		t.Error("ambiguous Status/State column header is back")
	}
}

func TestUpstreamHealthListsTroubleFirst(t *testing.T) {
	tr := health.NewTracker(config.HealthConfig{WindowSize: 10, FailureThreshold: 2}, nil)
	fail := errors.New("down")
	tr.Record("mcp", "a-ok", nil)
	tr.Record("mcp", "b-firing", fail)
	tr.Record("mcp", "b-firing", fail)
	tr.Record("provider", "c-ok", nil)
	tr.Record("provider", "d-degraded", fail)
	tr.Record("mcp", "e-degraded", fail)
	data := BuildPageData(httptest.NewRequest(http.MethodGet, "/ui", nil), DataProvider{
		Health:       tr,
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
	})
	var got []string
	for _, h := range data.Health {
		got = append(got, string(h.State)+":"+h.Kind+"/"+h.Name)
	}
	want := []string{
		"firing:mcp/b-firing",
		"degraded:mcp/e-degraded",
		"degraded:provider/d-degraded",
		"healthy:mcp/a-ok",
		"healthy:provider/c-ok",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("health order = %v, want %v", got, want)
	}
}

// waygate-snm: keys created at runtime are marked and can be deleted; keys
// from waygate.yaml cannot. The New Key dialog is offered.
func TestKeysPanelRuntimeKeys(t *testing.T) {
	sb := mcp.NewSwitchboard(config.MCPConfig{})
	defer sb.Close()
	views := []config.KeyView{
		{Name: "yaml-key", AllowedRoles: []string{"*"}, AllowedNamespaces: []string{"*"}, Source: config.KeySourceConfig},
		{Name: "picker", AllowedRoles: []string{"none"}, AllowedNamespaces: []string{"opmodel"}, Source: config.KeySourceRuntime},
		{Name: "supervisor", AllowedRoles: []string{"none"}, AllowedNamespaces: []string{"vapula"}, AllowedTools: []string{"vapula__add_label", "vapula__create_bead"},
			AllowedToolArgs: config.ToolArgLimits{
				"vapula__add_label":   {"label": {"agent:hands-on"}},
				"vapula__create_bead": {"labels[]": {"order:*", "needs:owner"}, "parent!": nil},
			}, Source: config.KeySourceConfig},
	}
	h := Handler(DataProvider{
		Config:       &config.Config{MCP: config.MCPConfig{Servers: map[string]config.MCPServerConfig{"opmodel": {}}}},
		Switchboard:  sb,
		AdminEnabled: func() bool { return true },
		IsAdmin:      func(*http.Request) bool { return true },
		Keys:         func() []config.KeyView { return views },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	body := rec.Body.String()
	for _, want := range []string{"+ New Key", `id="new-key-modal"`, `id="key-secret-modal"`, "created here", `"runtime":true`, `<div class="tool-item limited-tool"><code>vapula__add_label</code> <span class="limit-text">label must be <code class="limit-value">agent:hands-on</code></span></div>`,
		`<span class="limit-text">each labels must be <code class="limit-value">order:*</code> or <code class="limit-value">needs:owner</code></span>`,
		`<span class="limit-text">parent not allowed</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("keys panel missing %q", want)
		}
	}
	if n := strings.Count(body, "deleteKey(this.dataset.key)"); n != 1 {
		t.Errorf("Delete buttons = %d, want 1 (runtime key only)", n)
	}
}

func TestToolEntriesPutsLimitsOnTheirTool(t *testing.T) {
	limits := config.ToolArgLimits{"v__add_label": {"label": {"a", "b"}}}
	got, all := toolEntries([]string{"v__show", "v__add_label"}, limits)
	if all || len(got) != 2 || got[0].Name != "v__add_label" || len(got[0].Limits) != 1 || strings.Join(got[0].Limits[0].Values, ",") != "a,b" || got[1].Limits != nil {
		t.Fatalf("entries = %+v all=%v", got, all)
	}
	got, all = toolEntries(nil, limits)
	if !all || len(got) != 1 || got[0].Name != "v__add_label" {
		t.Fatalf("all-tools key: entries = %+v all=%v", got, all)
	}
}

// fakeMCP answers initialize with the given capabilities and lists tools.
func fakeMCP(t *testing.T, capabilities, tools string, gate <-chan struct{}) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		result := `{}`
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-03-26","capabilities":` + capabilities + `}`
		case "tools/list":
			if gate != nil {
				<-gate
			}
			result = `{"tools":` + tools + `}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":` + result + `}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// renderAdmin renders the page for a signed-in admin. cancelled renders it for
// a caller that has already gone, so it waits for no server.
func renderAdmin(dp DataProvider, cancelled bool) string {
	dp.AdminEnabled = func() bool { return true }
	dp.IsAdmin = func(*http.Request) bool { return true }
	req := httptest.NewRequest(http.MethodGet, "/ui", nil)
	if cancelled {
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	Handler(dp).ServeHTTP(rec, req)
	return rec.Body.String()
}

// rowOf returns the switchboard table row of one namespace.
func rowOf(t *testing.T, body, ns string) string {
	t.Helper()
	_, row, ok := strings.Cut(body, `<td data-label="Namespace"><code>`+ns+`</code>`)
	if !ok {
		t.Fatalf("no row for %s", ns)
	}
	row, _, _ = strings.Cut(row, "</tr>")
	return row
}

// waygate-qn3: down, wrongly configured, still loading and lacking an optional
// feature each read differently.
func TestSwitchboardTellsFaultsApart(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer denied.Close()
	gate := make(chan struct{})
	servers := map[string]config.MCPServerConfig{
		"plain":  {Transport: "http", URL: fakeMCP(t, `{"tools":{}}`, `[{"name":"echo"}]`, nil)},
		"denied": {Transport: "http", URL: denied.URL},
		"gone":   {Transport: "http", URL: "http://127.0.0.1:9/mcp"},
	}
	cfg := &config.Config{MCP: config.MCPConfig{Servers: servers}}
	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()
	body := renderAdmin(DataProvider{Config: cfg, Switchboard: sb}, false)
	for ns, want := range map[string]string{
		"plain":  "no prompts or resources (optional)",
		"denied": `badge-misconfigured">misconfigured<`,
		"gone":   `badge-down">down<`,
	} {
		if row := rowOf(t, body, ns); !strings.Contains(row, want) {
			t.Errorf("%s row is missing %q: %s", ns, want, row)
		}
	}
	if row := rowOf(t, body, "plain"); !strings.Contains(row, ">loaded<") {
		t.Errorf("a server without optional features must read as loaded: %s", row)
	}
	if !strings.Contains(body, "2 upstreams need attention") {
		t.Error("the summary does not count the two failing servers")
	}

	slow := config.MCPConfig{Servers: map[string]config.MCPServerConfig{"slow": {Transport: "http", URL: fakeMCP(t, `{}`, `[]`, gate)}}}
	slowSB := mcp.NewSwitchboard(slow)
	defer slowSB.Close()
	defer close(gate)
	body = renderAdmin(DataProvider{Config: &config.Config{MCP: slow}, Switchboard: slowSB}, true)
	if row := rowOf(t, body, "slow"); !strings.Contains(row, ">loading<") || strings.Contains(body, "need attention") {
		t.Errorf("a server still loading must not read as a fault: %s", row)
	}
}

func TestToolsPanelListsEveryToolByNamespace(t *testing.T) {
	long := strings.Repeat("words ", 60) + "needle"
	cfg := &config.Config{MCP: config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"ops": {Transport: "http", URL: fakeMCP(t, `{}`, `[{"name":"start","description":"Starts a job"},{"name":"stop","description":"`+long+`"}]`, nil)},
	}}}
	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()
	body := renderAdmin(DataProvider{Config: cfg, Switchboard: sb}, false)
	for _, want := range []string{`<details class="tool-group" data-namespace="ops">`, "<code>ops__start</code>", "Starts a job", "<code>ops__stop</code>", long, "2 tools in", "filterTools('tools-panel'"} {
		if !strings.Contains(body, want) {
			t.Errorf("tools panel is missing %q", want)
		}
	}
}

func TestProblemsNameEachFailingUpstreamOnce(t *testing.T) {
	got := problems(
		[]MCPRow{
			{Namespace: "both", LastError: "x", Status: "down"},
			{Namespace: "listonly", LastError: "x", Status: "misconfigured"},
			{Namespace: "off", LastError: "x", Status: "down", Disabled: true},
			{Namespace: "fine", Status: mcp.StatusOK},
		},
		[]health.UpstreamStatus{
			{Kind: "mcp", Name: "both", State: health.StateFiring, Cause: health.CauseDown, RecentTotal: 4, RecentFailures: 4},
			{Kind: "provider", Name: "listonly", State: health.StateHealthy, TotalFailures: 9},
		})
	if len(got) != 2 || got[0].Name != "both" || got[1].Name != "listonly" || got[1].Cause != "misconfigured" {
		t.Fatalf("problems = %+v", got)
	}
}

func TestToolGroupsFoldLongListsButNotLimits(t *testing.T) {
	var tools []string
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		tools = append(tools, "big__"+n, "limited__"+n)
	}
	entries, _ := toolEntries(append(tools, "small__*"), config.ToolArgLimits{"limited__a": {"x": {"1"}}})
	groups := toolGroups(entries)
	var got []string
	for _, g := range groups {
		got = append(got, fmt.Sprintf("%s:%d:%v", g.Namespace, len(g.Entries), g.Open))
	}
	if want := "big:5:false limited:5:true small:1:true"; strings.Join(got, " ") != want {
		t.Fatalf("groups = %v, want %s", got, want)
	}
}
