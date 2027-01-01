package mcp

import (
	"context"
	"encoding/json"

	"github.com/waygate-ai/waygate/internal/config"
)

// Capabilities are the optional MCP features an upstream declared in its
// initialize answer. Known is false until such an answer was read.
type Capabilities struct {
	Known     bool
	Prompts   bool
	Resources bool
}

// parseCapabilities reads an initialize result. An answer that cannot be read
// leaves the capabilities unknown rather than absent.
func parseCapabilities(initResult json.RawMessage) Capabilities {
	var res struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(initResult, &res); err != nil {
		return Capabilities{}
	}
	declared := func(name string) bool {
		raw, ok := res.Capabilities[name]
		return ok && string(raw) != "null"
	}
	return Capabilities{Known: true, Prompts: declared("prompts"), Resources: declared("resources")}
}

// Missing names the optional features the upstream is known not to offer.
func (c Capabilities) Missing() []string {
	var out []string
	if c.Known && !c.Prompts {
		out = append(out, "prompts")
	}
	if c.Known && !c.Resources {
		out = append(out, "resources")
	}
	return out
}

// listOptional calls an optional list method on every upstream vk may use in
// full and that offers the feature. It returns the namespaces that answered
// and their raw results, in namespace order.
func (s *Switchboard) listOptional(ctx context.Context, vk *config.VirtualKey, method string, offers func(Capabilities) bool) ([]string, []json.RawMessage) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	all := s.Namespaces()
	raws := make([]json.RawMessage, len(all))
	eachNamespace(all, func(i int, ns string) {
		if !WholeNamespaceAllowed(vk, ns) {
			return
		}
		entry, ok := s.getEntry(ns)
		if !ok {
			return
		}
		// When initialize fails, the call below fails the same way and is
		// what reports the upstream's trouble.
		caps, err := entry.upstream.Capabilities(ctx)
		if err == nil && caps.Known && !offers(caps) {
			return
		}
		if raw, err := s.callUpstream(ctx, ns, method, json.RawMessage(`{}`)); err == nil {
			raws[i] = raw
		}
	})
	var namespaces []string
	var answers []json.RawMessage
	for i, raw := range raws {
		if raw != nil {
			namespaces = append(namespaces, all[i])
			answers = append(answers, raw)
		}
	}
	return namespaces, answers
}
