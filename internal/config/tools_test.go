package config

import (
	"strings"
	"testing"
)

func TestVirtualKeyAllowsTool(t *testing.T) {
	k := VirtualKey{AllowedTools: []string{"vapula__submit_job", "docs__*"}}
	cases := []struct {
		ns, tool string
		want     bool
	}{
		{"vapula", "submit_job", true},
		{"vapula", "stop_job", false},
		{"docs", "anything", true},
		{"docsx", "anything", false},
		// "docs__*" must not reach a namespace "docs_" whose joined
		// name "docs___x" starts with "docs__".
		{"docs_", "x", false},
	}
	for _, c := range cases {
		if got := k.AllowsTool(c.ns, c.tool); got != c.want {
			t.Errorf("AllowsTool(%q, %q) = %v, want %v", c.ns, c.tool, got, c.want)
		}
	}
	if !k.AllowsWholeNamespace("docs") || k.AllowsWholeNamespace("vapula") {
		t.Errorf("AllowsWholeNamespace: docs should be whole, vapula should not")
	}
	open := VirtualKey{}
	if !open.AllowsTool("x", "y") || !open.AllowsWholeNamespace("x") {
		t.Errorf("a key without allowed_tools must allow every tool")
	}
	star := VirtualKey{AllowedTools: []string{"*"}}
	if !star.AllowsTool("x", "y") || !star.AllowsWholeNamespace("x") {
		t.Errorf(`"*" must allow every tool`)
	}
}

func TestValidateRejectsMalformedAllowedTools(t *testing.T) {
	for _, bad := range []string{"submit_job", "vapula__", "__job", "vapula.submit_job", "vapula__sub*"} {
		yaml := `
auth:
  virtual_keys:
    - name: k
      key: wg-k
      allowed_tools: ["` + bad + `"]
providers: {up: {type: openai, base_url: "http://127.0.0.1:1/v1", keyless: true}}
roles: {fast: {provider: up, model: m}}
`
		_, err := Parse([]byte(yaml), func(string) (string, bool) { return "", false })
		if err == nil || !strings.Contains(err.Error(), "allowed_tools") {
			t.Errorf("entry %q: want an allowed_tools validation error, got %v", bad, err)
		}
	}
}
