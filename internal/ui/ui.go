package ui

import (
	"bytes"
	"embed"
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

// RoleRow is a display row for a configured model role.
type RoleRow struct {
	Name            string
	Provider        string
	Model           string
	FallbackSummary string
	Description     string
}

// PageData holds the view model rendered into templates/index.html.
type PageData struct {
	GeneratedAt string
	Roles       []RoleRow
	Namespaces  []mcp.NamespaceCatalog
	Health      []health.UpstreamStatus
	TotalTools  int
	FiringCount int
}

// DataProvider supplies live snapshots to the status UI handler.
type DataProvider struct {
	Config      *config.Config
	Switchboard *mcp.Switchboard
	Health      *health.Tracker
}

// Handler returns an http.Handler serving the read-only Waygate status UI.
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
		GeneratedAt: time.Now().Format(time.RFC3339),
	}

	if dp.Config != nil {
		roleNames := make([]string, 0, len(dp.Config.Roles))
		for name := range dp.Config.Roles {
			roleNames = append(roleNames, name)
		}
		sort.Strings(roleNames)
		for _, name := range roleNames {
			rc := dp.Config.Roles[name]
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
			data.Roles = append(data.Roles, RoleRow{
				Name:            name,
				Provider:        rc.Provider,
				Model:           rc.Model,
				FallbackSummary: fbSummary,
				Description:     rc.Description,
			})
		}
	}

	if dp.Switchboard != nil {
		data.Namespaces = dp.Switchboard.Catalog(r.Context(), nil, false)
		for _, ns := range data.Namespaces {
			data.TotalTools += ns.ToolCount
		}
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
