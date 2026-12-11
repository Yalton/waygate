package mcp

import (
	"context"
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
}

// Catalog returns a snapshot of registered MCP namespaces and their cached
// tools, filtered by vk's namespace allowlist. If refresh is true, tool caches
// are refreshed before building the catalog.
func (s *Switchboard) Catalog(ctx context.Context, vk *config.VirtualKey, refresh bool) []NamespaceCatalog {
	namespaces := s.Namespaces()
	out := make([]NamespaceCatalog, 0, len(namespaces))
	for _, ns := range namespaces {
		if !NamespaceAllowed(vk, ns) {
			continue
		}
		entry, ok := s.getEntry(ns)
		if !ok {
			continue
		}

		if refresh {
			_, _ = s.fetchToolsForNamespace(ctx, ns, true)
		} else {
			// Populate cache lazily if not yet fetched.
			s.cacheMu.RLock()
			_, hasCache := s.cache[ns]
			s.cacheMu.RUnlock()
			if !hasCache {
				_, _ = s.fetchToolsForNamespace(ctx, ns, false)
			}
		}

		s.cacheMu.RLock()
		c := s.cache[ns]
		s.cacheMu.RUnlock()

		toolNames := make([]string, 0, len(c.tools))
		for _, t := range c.tools {
			if !ToolAllowed(vk, ns, t.Name) {
				continue
			}
			toolNames = append(toolNames, PrefixName(ns, t.Name))
		}

		out = append(out, NamespaceCatalog{
			Namespace:   ns,
			Transport:   entry.upstream.Transport(),
			Description: entry.cfg.Description,
			ToolCount:   len(toolNames),
			Tools:       toolNames,
			LastRefresh: c.fetchedAt,
			LastError:   c.lastErr,
		})
	}
	return out
}
