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

//go:embed templates/index.html templates/keys.html
var templateFS embed.FS

var indexTmpl = template.Must(template.ParseFS(templateFS, "templates/index.html", "templates/keys.html"))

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

// KeyRow is one virtual key in the Keys panel. It never carries the key
// secret. Empty lists mean "all" (the waygate.yaml default).
type KeyRow struct {
	Name       string   `json:"name"`
	Roles      []string `json:"allowed_roles"`
	Namespaces []string `json:"allowed_namespaces"`
	Tools      []string `json:"allowed_tools"`
	Overridden []string `json:"overridden"`
	// NoRoles is true when allowed_roles names no configured role (for
	// example [disabled]), so the key cannot call any model.
	NoRoles bool `json:"no_roles"`
	// Runtime is true for a key created through the admin API rather than
	// defined in waygate.yaml; only such keys can be deleted from the UI.
	Runtime bool `json:"runtime"`
	// ToolEntries is set when the key has argument limits: its tools, each
	// with the limits on its arguments, so a limit shows on its own tool.
	ToolEntries []ToolEntry `json:"-"`
	// ToolsAll is true when the key may reach every tool (the list is empty
	// or "*"), shown before any limited tools.
	ToolsAll bool `json:"-"`
}

// ToolEntry is one tool in the Keys panel with its argument limits.
type ToolEntry struct {
	Name   string
	Limits []ArgLimit
}

// ArgLimit is one limited argument: it must be one of Values.
type ArgLimit struct {
	Arg    string
	Values []string
	// Each is set for an array-argument limit ("arg[]"): every element
	// must be one of Values. Arg then holds the base name.
	Each bool
	// Forbidden is set for a forbidding limit ("arg!"): the argument may
	// not be passed at all. Arg then holds the base name.
	Forbidden bool
}

// argLimitView turns one tool argument limit into its display form.
func argLimitView(name string, values []string) ArgLimit {
	if base, ok := config.ForbiddenArg(name); ok {
		return ArgLimit{Arg: base, Forbidden: true}
	}
	if base, ok := config.ArrayArg(name); ok {
		return ArgLimit{Arg: base, Values: values, Each: true}
	}
	return ArgLimit{Arg: name, Values: values}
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
	Keys          []KeyRow
	KeysEditable  bool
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
	// Keys lists the virtual keys without their secrets. When nil the page
	// has no Keys panel (no state store to save changes in).
	Keys func() []config.KeyView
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

		data.Roles = roleRows(cfg.Roles)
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

	if dp.Keys != nil {
		data.KeysEditable = true
		var roles map[string]config.RoleConfig
		if cfg != nil {
			roles = cfg.Roles
		}
		data.Keys = keyRows(dp.Keys(), roles)
	}

	if dp.Health != nil {
		data.Health = unhealthyFirst(dp.Health.Snapshot())
		for _, h := range data.Health {
			if h.State == health.StateFiring {
				data.FiringCount++
			}
		}
	}

	return data
}

// healthRank orders Upstream Health rows so trouble shows first.
var healthRank = map[health.State]int{
	health.StateFiring:   0,
	health.StateDegraded: 1,
	health.StateUnknown:  2,
	health.StateHealthy:  3,
}

// unhealthyFirst sorts firing, then degraded, unknown and healthy upstreams,
// keeping the snapshot's kind and name order within each state.
func unhealthyFirst(rows []health.UpstreamStatus) []health.UpstreamStatus {
	rank := func(s health.State) int {
		if r, ok := healthRank[s]; ok {
			return r
		}
		return len(healthRank)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rank(rows[i].State) < rank(rows[j].State) })
	return rows
}

// keyRows turns the store's secret-free key views into Keys panel rows.
func keyRows(views []config.KeyView, roles map[string]config.RoleConfig) []KeyRow {
	rows := make([]KeyRow, 0, len(views))
	for _, v := range views {
		noRoles := len(v.AllowedRoles) > 0
		for _, r := range v.AllowedRoles {
			if _, ok := roles[r]; ok || r == "*" {
				noRoles = false
			}
		}
		rows = append(rows, KeyRow{
			Name:       v.Name,
			Roles:      v.AllowedRoles,
			Namespaces: sortedCopy(v.AllowedNamespaces),
			Tools:      sortedCopy(v.AllowedTools),
			Overridden: v.Overridden,
			NoRoles:    noRoles,
			Runtime:    v.Source == config.KeySourceRuntime,
		})
		if len(v.AllowedToolArgs) > 0 {
			rows[len(rows)-1].ToolEntries, rows[len(rows)-1].ToolsAll = toolEntries(v.AllowedTools, v.AllowedToolArgs)
		}
	}
	return rows
}

// roleRows builds the Model Roles table rows, sorted by role name.
func roleRows(roles map[string]config.RoleConfig) []RoleRow {
	var rows []RoleRow
	roleNames := make([]string, 0, len(roles))
	for name := range roles {
		roleNames = append(roleNames, name)
	}
	sort.Strings(roleNames)
	for _, name := range roleNames {
		rc := roles[name]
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
		rows = append(rows, RoleRow{
			Name:            name,
			Provider:        rc.Provider,
			Model:           rc.Model,
			AllowFallback:   rc.AllowFallbackEnabled(),
			FallbackSummary: fbSummary,
			ParamsJSON:      paramsJSON,
			Description:     rc.Description,
		})
	}
	return rows
}

// sortedCopy returns list sorted, leaving the caller's slice untouched.
func sortedCopy(list []string) []string {
	if list == nil {
		return nil
	}
	out := append([]string(nil), list...)
	sort.Strings(out)
	return out
}

// toolEntries lists a key's tools with their argument limits; limited tools
// not in the tool list (a key allowed every tool) come after it.
func toolEntries(tools []string, limits config.ToolArgLimits) ([]ToolEntry, bool) {
	all := len(tools) == 0
	names := []string{}
	seen := map[string]bool{}
	for _, t := range sortedCopy(tools) {
		if t == "*" {
			all = true
			continue
		}
		names = append(names, t)
		seen[t] = true
	}
	for _, t := range limits.Tools() {
		if !seen[t] {
			names = append(names, t)
		}
	}
	out := make([]ToolEntry, 0, len(names))
	for _, name := range names {
		e := ToolEntry{Name: name}
		args := limits[name]
		argNames := make([]string, 0, len(args))
		for a := range args {
			argNames = append(argNames, a)
		}
		sort.Strings(argNames)
		for _, a := range argNames {
			e.Limits = append(e.Limits, argLimitView(a, args[a]))
		}
		out = append(out, e)
	}
	return out, all
}
