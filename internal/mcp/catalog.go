package mcp

import (
	"context"
	"slices"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// NamespaceCatalog describes one MCP namespace in /api/v1/catalog.
type NamespaceCatalog struct {
	Namespace   string    `json:"namespace"`
	Transport   string    `json:"transport"`
	Description string    `json:"description,omitempty"`
	ToolCount   int       `json:"tool_count"`
	Tools       []string  `json:"tools"`
	LastRefresh time.Time `json:"last_refresh,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	// Status says whether the last tool-list load worked: "ok", "loading"
	// (none has finished yet), or why it failed (a health.Cause).
	Status string `json:"status"`
	// NotOffered names optional MCP features (prompts, resources) the
	// server does not have. That is normal and not a fault.
	NotOffered []string `json:"not_offered,omitempty"`
	// Details repeats Tools with descriptions, for the control panel.
	Details []ToolInfo `json:"-"`
}

// Values of NamespaceCatalog.Status besides the health causes.
const (
	StatusOK      = "ok"
	StatusLoading = "loading"
)

// ToolInfo is one tool's prefixed name and description.
type ToolInfo struct {
	Name        string
	Description string
}

// Catalog returns a snapshot of registered MCP namespaces and their cached
// tools, filtered by vk's namespace allowlist. Lists that are missing, expired
// or failed are loaded first, all of them if refresh is true. When ctx ends
// before a load does, the catalog shows what was last known.
func (s *Switchboard) Catalog(ctx context.Context, vk *config.VirtualKey, refresh bool) []NamespaceCatalog {
	namespaces := slices.DeleteFunc(s.Namespaces(), func(ns string) bool { return !NamespaceAllowed(vk, ns) })
	eachNamespace(namespaces, func(_ int, ns string) {
		_, _ = s.fetchToolsForNamespace(ctx, ns, refresh)
	})

	out := make([]NamespaceCatalog, 0, len(namespaces))
	for _, ns := range namespaces {
		entry, ok := s.getEntry(ns)
		if !ok {
			continue
		}
		s.cacheMu.RLock()
		c, loaded := s.cache[ns]
		s.cacheMu.RUnlock()

		cat := NamespaceCatalog{
			Namespace:   ns,
			Transport:   entry.upstream.Transport(),
			Description: entry.cfg.Description,
			Tools:       make([]string, 0, len(c.tools)),
			LastRefresh: c.fetchedAt,
			LastError:   c.lastErr,
			Status:      StatusOK,
			NotOffered:  entry.upstream.KnownCapabilities().Missing(),
		}
		if !loaded {
			cat.Status = StatusLoading
		} else if c.lastErr != "" {
			cat.Status = string(c.cause)
		}
		for _, t := range c.tools {
			if !ToolAllowed(vk, ns, t.Name) {
				continue
			}
			name := PrefixName(ns, t.Name)
			cat.Tools = append(cat.Tools, name)
			cat.Details = append(cat.Details, ToolInfo{Name: name, Description: t.Description})
		}
		cat.ToolCount = len(cat.Tools)
		out = append(out, cat)
	}
	return out
}
