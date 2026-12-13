package mcp

import (
	"bytes"
	"encoding/json"
)

// normalizeToolResult makes an upstream tools/call result a valid MCP
// CallToolResult before it reaches the client. Strict clients (the Python
// MCP SDK, for one) reject a result whose structuredContent is not a JSON
// object, or that has no content list. Upstreams that return a bare list
// get it wrapped the way FastMCP wraps non-object output:
// structuredContent {"result": <value>}, plus a text content block holding
// the JSON. A result that is already valid is returned byte for byte.
func normalizeToolResult(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw
	}
	var fields map[string]json.RawMessage
	if trimmed[0] != '{' || json.Unmarshal(trimmed, &fields) != nil {
		// The whole result is not an object: treat it as the tool's value.
		return marshalToolValue(trimmed)
	}
	changed := false
	sc, hasSC := fields["structuredContent"]
	sc = bytes.TrimSpace(sc)
	if hasSC && len(sc) > 0 && sc[0] != '{' && !bytes.Equal(sc, []byte("null")) {
		wrapped, _ := json.Marshal(map[string]json.RawMessage{"result": sc})
		fields["structuredContent"] = wrapped
		changed = true
	}
	if c, ok := fields["content"]; !ok || !isJSONArray(c) {
		text := sc
		if len(text) == 0 || bytes.Equal(text, []byte("null")) {
			text = []byte("{}")
		}
		block, _ := json.Marshal([]map[string]string{{"type": "text", "text": string(text)}})
		fields["content"] = block
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

func marshalToolValue(value json.RawMessage) json.RawMessage {
	out, _ := json.Marshal(map[string]any{
		"content":           []map[string]string{{"type": "text", "text": string(value)}},
		"structuredContent": map[string]json.RawMessage{"result": value},
	})
	return out
}

func isJSONArray(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && t[0] == '['
}
