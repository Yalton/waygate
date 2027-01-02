package config

import "testing"

func TestCallerHeaderRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		srv MCPServerConfig
		ok  bool
	}{
		"unset":                     {MCPServerConfig{Transport: "stdio"}, true},
		"plain":                     {MCPServerConfig{Transport: "http", CallerHeader: "X-Caller"}, true},
		"stdio":                     {MCPServerConfig{Transport: "stdio", CallerHeader: "X-Caller"}, false},
		"not a header name":         {MCPServerConfig{Transport: "http", CallerHeader: "X Caller"}, false},
		"would replace the token":   {MCPServerConfig{Transport: "http", CallerHeader: "authorization"}, false},
		"would replace the session": {MCPServerConfig{Transport: "http", CallerHeader: "MCP-Session-Id"}, false},
		"also a fixed header":       {MCPServerConfig{Transport: "http", CallerHeader: "X-Caller", Headers: map[string]string{"x-caller": "a"}}, false},
	} {
		if err := c.srv.checkCallerHeader(); (err == nil) != c.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
