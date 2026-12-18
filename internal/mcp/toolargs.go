package mcp

import (
	"encoding/json"
	"regexp"
	"sort"

	"github.com/waygate-ai/waygate/internal/config"
)

// stringConstraint describes a string limited to allowed values: an "enum"
// when every value is exact, else "anyOf" an enum and one "^prefix" pattern
// per prefix value.
func stringConstraint(allowed []string) map[string]any {
	var exact, alts []any
	for _, a := range allowed {
		if text, prefix := config.PrefixValue(a); prefix {
			alts = append(alts, map[string]any{"pattern": "^" + regexp.QuoteMeta(text)})
		} else {
			exact = append(exact, a)
		}
	}
	out := map[string]any{"type": "string"}
	if len(alts) == 0 {
		out["enum"] = exact
		return out
	}
	if len(exact) > 0 {
		alts = append([]any{map[string]any{"enum": exact}}, alts...)
	}
	out["anyOf"] = alts
	return out
}

// limitToolSchema shows a key's argument limits in a tool's inputSchema, so
// a model sees which values it may send. A limited string argument gets an
// "enum" of its allowed strings (or "anyOf" enum and "^prefix" patterns when
// a value is a prefix) and becomes required. A limited array argument
// ("labels[]") gets the same constraint on its "items" and stays optional.
// A forbidden argument ("parent!") is removed from the schema.
// Waygate still checks every call; this only describes the limit. On a
// schema it cannot read, the schema is returned unchanged.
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
		if base, forbidden := config.ForbiddenArg(name); forbidden {
			delete(props, base)
			delete(required, base)
			continue
		}
		base, isArray := config.ArrayArg(name)
		prop, _ := props[base].(map[string]any)
		if prop == nil {
			prop = map[string]any{}
		}
		if isArray {
			prop["type"] = "array"
			prop["items"] = stringConstraint(allowed)
		} else {
			delete(prop, "anyOf")
			delete(prop, "enum")
			for k, v := range stringConstraint(allowed) {
				prop[k] = v
			}
			required[base] = true
		}
		props[base] = prop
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
