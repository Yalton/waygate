package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
	"github.com/waygate-ai/waygate/internal/router"
)

// waygate-nug: the catalog's health list must not show MCP namespaces the
// caller's key cannot reach. Provider health stays visible.
func TestCatalogHealthFiltersMCPNamespacesByKey(t *testing.T) {
	cfg := &config.Config{
		Auth: config.AuthConfig{
			VirtualKeys: []config.VirtualKey{
				{Name: "scoped", Key: "wg-scoped", AllowedRoles: []string{"*"}, AllowedNamespaces: []string{"beelze"}},
				{Name: "all", Key: "wg-all", AllowedRoles: []string{"*"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{"fast": {Provider: "local", Model: "m"}},
	}
	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	tr := health.NewTracker(config.HealthConfig{}, nil)
	tr.Register("mcp", "beelze", "")
	tr.Register("mcp", "desk_write", "")
	tr.Register("provider", "local", "")

	srv := httptest.NewServer(New(r, WithHealthTracker(tr)).Handler())
	defer srv.Close()

	names := func(key string) map[string]bool {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/catalog", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/catalog: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("catalog status %d", resp.StatusCode)
		}
		var body struct {
			Health []health.UpstreamStatus `json:"health"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode catalog: %v", err)
		}
		out := map[string]bool{}
		for _, h := range body.Health {
			out[h.Kind+"/"+h.Name] = true
		}
		return out
	}

	scoped := names("wg-scoped")
	if !scoped["mcp/beelze"] || !scoped["provider/local"] || scoped["mcp/desk_write"] {
		t.Fatalf("scoped key health = %v; want mcp/beelze and provider/local only", scoped)
	}
	all := names("wg-all")
	if !all["mcp/beelze"] || !all["mcp/desk_write"] || !all["provider/local"] {
		t.Fatalf("unscoped key health = %v; want every upstream", all)
	}
}

// waygate-3np: provider health (status, last error) is shown only for
// providers a role the key may use can route to, as primary or fallback.
func TestCatalogHealthFiltersProvidersByRole(t *testing.T) {
	noFallback := false
	cfg := &config.Config{
		Auth: config.AuthConfig{
			VirtualKeys: []config.VirtualKey{
				{Name: "fast-only", Key: "wg-fast", AllowedRoles: []string{"fast"}},
				{Name: "strict-only", Key: "wg-strict", AllowedRoles: []string{"strict"}},
				{Name: "all", Key: "wg-all", AllowedRoles: []string{"*"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local":  {Type: "openai", BaseURL: "http://127.0.0.1:1", APIKey: "k"},
			"backup": {Type: "openai", BaseURL: "http://127.0.0.1:2", APIKey: "k"},
			"cloud":  {Type: "openai", BaseURL: "http://127.0.0.1:3", APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"fast":   {Provider: "local", Model: "m", Fallbacks: []config.FallbackTarget{{Provider: "backup", Model: "m"}}},
			"strict": {Provider: "local", Model: "m", AllowFallback: &noFallback, Fallbacks: []config.FallbackTarget{{Provider: "backup", Model: "m"}}},
			"deep":   {Provider: "cloud", Model: "m"},
		},
	}
	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	tr := health.NewTracker(config.HealthConfig{}, nil)
	for _, p := range []string{"local", "backup", "cloud"} {
		tr.Register("provider", p, "")
	}
	srv := httptest.NewServer(New(r, WithHealthTracker(tr)).Handler())
	defer srv.Close()

	providers := func(key string) map[string]bool {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/catalog", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/catalog: %v", err)
		}
		defer resp.Body.Close()
		var body struct {
			Health []health.UpstreamStatus `json:"health"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode catalog: %v", err)
		}
		out := map[string]bool{}
		for _, h := range body.Health {
			if h.Kind == "provider" {
				out[h.Name] = true
			}
		}
		return out
	}

	cases := []struct {
		key  string
		want map[string]bool
	}{
		{"wg-fast", map[string]bool{"local": true, "backup": true}},
		{"wg-strict", map[string]bool{"local": true}},
		{"wg-all", map[string]bool{"local": true, "backup": true, "cloud": true}},
	}
	for _, c := range cases {
		got := providers(c.key)
		if len(got) != len(c.want) {
			t.Errorf("%s: provider health = %v; want %v", c.key, got, c.want)
			continue
		}
		for p := range c.want {
			if !got[p] {
				t.Errorf("%s: provider health = %v; want %v", c.key, got, c.want)
			}
		}
	}
}
