package ui

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
	"github.com/waygate-ai/waygate/internal/mcp"
)

//go:embed templates/index.html
var templateFS embed.FS

var indexTmpl = template.Must(template.ParseFS(templateFS, "templates/index.html"))

//go:embed static/favicon.ico static/logo.png
var staticFS embed.FS

var staticTypes = map[string]string{
	"favicon.ico": "image/x-icon",
	"logo.png":    "image/png",
}

// StaticHandler serves one embedded image (favicon.ico or logo.png).
// It panics for any other name, so a typo fails at startup, not per request.
func StaticHandler(name string) http.Handler {
	data, err := staticFS.ReadFile("static/" + name)
	ctype, ok := staticTypes[name]
	if err != nil || !ok {
		panic(fmt.Sprintf("ui: no embedded static file %q", name))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(data)
	})
}

// RoleRow is a display row for a configured model role.
type RoleRow struct {
	Name            string
	Provider        string
	Model           string
	AllowFallback   bool
	FallbackSummary string
	ParamsJSON      string
	Description     string
}

// ProviderRow is a redacted display row for a configured model provider.
type ProviderRow struct {
	Name           string
	Type           string
	BaseURL        string
	Keyless        bool
	HasAPIKey      bool
	PriorityHeader string
}

// MCPRow combines live catalog metadata with redacted server configuration.
type MCPRow struct {
	Namespace      string
	Transport      string
	Endpoint       string
	Description    string
	ToolCount      int
	Tools          []string
	LastError      string
	HasAuthHeader  bool
	TimeoutSeconds int
	// Disabled is true when the server is configured with enabled: false, so
	// it has no live tools and is not probed.
	Disabled bool
}

// PageData holds the view model rendered into templates/index.html.
type PageData struct {
	GeneratedAt  string
	AdminEnabled bool
	IsAdmin      bool
	// Locked is true when the viewer is not signed in as admin. The page then
	// shows only the sign-in form and none of the roles, providers, MCP
	// servers or health below.
	Locked        bool
	Roles         []RoleRow
	Providers     []ProviderRow
	ProviderNames []string
	Namespaces    []MCPRow
	Health        []health.UpstreamStatus
	TotalTools    int
	FiringCount   int
}

// DataProvider supplies live snapshots to the status UI handler.
type DataProvider struct {
	Config       *config.Config
	ConfigFunc   func() *config.Config
	Switchboard  *mcp.Switchboard
	Health       *health.Tracker
	AdminEnabled func() bool
	IsAdmin      func(*http.Request) bool
}

// Handler returns an http.Handler serving the Waygate operator UI.
func Handler(dp DataProvider) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := BuildPageData(r, dp)
		var buf bytes.Buffer
		if err := indexTmpl.Execute(&buf, data); err != nil {
			http.Error(w, "render error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
	})
}

// BuildPageData assembles the PageData snapshot for rendering.
func BuildPageData(r *http.Request, dp DataProvider) PageData {
	data := PageData{
		GeneratedAt: time.Now().Format("2006-01-02 15:04:05 MST"),
	}
	if dp.AdminEnabled != nil {
		data.AdminEnabled = dp.AdminEnabled()
	}
	if dp.IsAdmin != nil && r != nil {
		data.IsAdmin = dp.IsAdmin(r)
	}
	if !data.IsAdmin {
		data.Locked = true
		return data
	}

	cfg := dp.Config
	if dp.ConfigFunc != nil {
		if live := dp.ConfigFunc(); live != nil {
			cfg = live
		}
	}

	if cfg != nil {
		providerNames := make([]string, 0, len(cfg.Providers))
		for name := range cfg.Providers {
			providerNames = append(providerNames, name)
		}
		sort.Strings(providerNames)
		data.ProviderNames = providerNames
		for _, name := range providerNames {
			p := config.RedactProvider(cfg.Providers[name])
			data.Providers = append(data.Providers, ProviderRow{
				Name:           name,
				Type:           p.Type,
				BaseURL:        p.BaseURL,
				Keyless:        p.Keyless,
				HasAPIKey:      p.APIKey != "",
				PriorityHeader: p.PriorityHeader,
			})
		}

		roleNames := make([]string, 0, len(cfg.Roles))
		for name := range cfg.Roles {
			roleNames = append(roleNames, name)
		}
		sort.Strings(roleNames)
		for _, name := range roleNames {
			rc := cfg.Roles[name]
			fbSummary := "fail-fast"
			if rc.AllowFallbackEnabled() {
				if len(rc.Fallbacks) == 0 {
					fbSummary = "none configured"
				} else {
					parts := make([]string, 0, len(rc.Fallbacks))
					for _, fb := range rc.Fallbacks {
						parts = append(parts, fmt.Sprintf("%s/%s", fb.Provider, fb.Model))
					}
					fbSummary = strings.Join(parts, " -> ")
				}
			}
			paramsJSON := ""
			if len(rc.Params) > 0 {
				if b, err := json.Marshal(rc.Params); err == nil {
					paramsJSON = string(b)
				}
			}
			data.Roles = append(data.Roles, RoleRow{
				Name:            name,
				Provider:        rc.Provider,
				Model:           rc.Model,
				AllowFallback:   rc.AllowFallbackEnabled(),
				FallbackSummary: fbSummary,
				ParamsJSON:      paramsJSON,
				Description:     rc.Description,
			})
		}
	}

	catalogByNS := make(map[string]mcp.NamespaceCatalog)
	if dp.Switchboard != nil {
		for _, c := range dp.Switchboard.Catalog(r.Context(), nil, false) {
			catalogByNS[c.Namespace] = c
		}
	}

	nsSet := make(map[string]struct{})
	if cfg != nil {
		for ns := range cfg.MCP.Servers {
			nsSet[ns] = struct{}{}
		}
	}
	for ns := range catalogByNS {
		nsSet[ns] = struct{}{}
	}
	nsList := make([]string, 0, len(nsSet))
	for ns := range nsSet {
		nsList = append(nsList, ns)
	}
	sort.Strings(nsList)

	for _, ns := range nsList {
		cat := catalogByNS[ns]
		row := MCPRow{
			Namespace:   ns,
			Transport:   cat.Transport,
			Description: cat.Description,
			ToolCount:   cat.ToolCount,
			Tools:       cat.Tools,
			LastError:   cat.LastError,
		}
		if cfg != nil {
			if srv, ok := cfg.MCP.Servers[ns]; ok {
				red := config.RedactMCPServer(srv)
				if row.Transport == "" {
					row.Transport = red.Transport
				}
				if row.Description == "" {
					row.Description = red.Description
				}
				if red.Transport == "stdio" {
					row.Endpoint = strings.TrimSpace(red.Command + " " + strings.Join(red.Args, " "))
				} else {
					row.Endpoint = red.URL
				}
				row.TimeoutSeconds = red.TimeoutSeconds
				row.Disabled = !srv.IsEnabled()
				for k, v := range red.Headers {
					if v != "" && config.IsSensitiveHeader(k) {
						row.HasAuthHeader = true
						break
					}
				}
			}
		}
		data.TotalTools += row.ToolCount
		data.Namespaces = append(data.Namespaces, row)
	}

	if dp.Health != nil {
		data.Health = dp.Health.Snapshot()
		for _, h := range data.Health {
			if h.State == health.StateFiring {
				data.FiringCount++
			}
		}
	}

	return data
}
