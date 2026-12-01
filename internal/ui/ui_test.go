package ui

import (
	"errors"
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
