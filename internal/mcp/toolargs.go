package mcp

import (
	"encoding/json"
	"sort"
)

// limitToolSchema shows a key's argument limits in a tool's inputSchema, so
// a model sees which values it may send: each limited argument gets an
// "enum" of its allowed strings and becomes required. Waygate still checks
// every call; this only describes the limit. On a schema it cannot read, the
// schema is returned unchanged.
func limitToolSchema(schema json.RawMessage, limits map[string][]string) json.RawMessage {
	if len(limits) == 0 {
		return schema
	}
	var s map[string]any
	if len(schema) > 0 {
		if err := json.Unmarshal(schema, &s); err != nil || s == nil {
			return schema
		}
	} else {
		s = map[string]any{"type": "object"}
	}
	props, _ := s["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}
	required := map[string]bool{}
	if list, ok := s["required"].([]any); ok {
		for _, r := range list {
			if name, ok := r.(string); ok {
				required[name] = true
			}
		}
	}
	for name, allowed := range limits {
		prop, _ := props[name].(map[string]any)
		if prop == nil {
			prop = map[string]any{}
		}
		prop["type"] = "string"
		prop["enum"] = append([]string(nil), allowed...)
		props[name] = prop
		required[name] = true
	}
	s["properties"] = props
	names := make([]string, 0, len(required))
	for n := range required {
		names = append(names, n)
	}
	sort.Strings(names)
	s["required"] = names
	out, err := json.Marshal(s)
	if err != nil {
		return schema
	}
	return out
}
