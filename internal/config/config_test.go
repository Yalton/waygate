package config

import (
	"strings"
	"testing"
)

func TestParseAndEnvInterpolation(t *testing.T) {
	raw := `
server:
  listen: "${WAYGATE_LISTEN:-0.0.0.0:8900}"
auth:
  virtual_keys:
    - name: default-client
      key: "${CLIENT_KEY}"
      allowed_roles: ["local-fast", "local-deep"]
providers:
  local-llm:
    type: openai
    base_url: "${LOCAL_LLM_URL:-http://127.0.0.1:8000}"
    api_key: "${LOCAL_DEFAULT_KEY:-default-tok}"
    priority_header: "X-Priority"
    priority_keys:
      foreground: "${FG_TOKEN}"
      background: "${BG_TOKEN}"
  cloud:
    type: anthropic
    api_key: "${CLOUD_KEY}"
roles:
  local-fast:
    provider: local-llm
    model: fast-model
    allow_fallback: false
    params:
      temperature: 0.2
      chat_template_kwargs:
        enable_thinking: false
  local-deep:
    provider: local-llm
    model: deep-model
    fallbacks:
      - provider: cloud
        model: claude-sonnet-4-20250514
`
	env := map[string]string{
		"CLIENT_KEY": "wg-secret-1",
		"FG_TOKEN":   "fg-tok",
		"BG_TOKEN":   "bg-tok",
		"CLOUD_KEY":  "sk-ant-test",
	}
	cfg, err := Parse([]byte(raw), func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Server.Listen != "0.0.0.0:8900" {
		t.Fatalf("unexpected listen: %q", cfg.Server.Listen)
	}
	if len(cfg.Auth.VirtualKeys) != 1 || cfg.Auth.VirtualKeys[0].Key != "wg-secret-1" {
		t.Fatalf("unexpected virtual keys: %+v", cfg.Auth.VirtualKeys)
	}
	if !cfg.Auth.VirtualKeys[0].AllowsRole("local-fast") || cfg.Auth.VirtualKeys[0].AllowsRole("frontier") {
		t.Fatalf("unexpected AllowsRole behavior")
	}

	p := cfg.Providers["local-llm"]
	if p.BaseURL != "http://127.0.0.1:8000" {
		t.Fatalf("unexpected base_url: %q", p.BaseURL)
	}
	if got := p.ResolveAPIKey("foreground"); got != "fg-tok" {
		t.Fatalf("expected fg-tok, got %q", got)
	}
	if got := p.ResolveAPIKey("BACKGROUND"); got != "bg-tok" {
		t.Fatalf("expected case-insensitive bg-tok, got %q", got)
	}
	if got := p.ResolveAPIKey("unknown"); got != "default-tok" {
		t.Fatalf("expected default-tok fallback, got %q", got)
	}

	fast := cfg.Roles["local-fast"]
	if fast.AllowFallbackEnabled() {
		t.Fatalf("expected allow_fallback=false for local-fast")
	}
	deep := cfg.Roles["local-deep"]
	if !deep.AllowFallbackEnabled() {
		t.Fatalf("expected allow_fallback default true for local-deep")
	}
}

func TestValidateErrors(t *testing.T) {
	raw := `
providers:
  p1:
    type: openai
roles:
  broken:
    provider: missing-provider
    model: ""
`
	_, err := Parse([]byte(raw), nil)
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, `unknown provider "missing-provider"`) || !strings.Contains(msg, "model is required") {
		t.Fatalf("unexpected validation error: %s", msg)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load("../../waygate.example.yaml")
	if err != nil {
		t.Fatalf("waygate.example.yaml failed to load: %v", err)
	}
	if len(cfg.Providers) < 3 || len(cfg.Roles) < 4 {
		t.Fatalf("unexpected example config counts: providers=%d roles=%d", len(cfg.Providers), len(cfg.Roles))
	}
}

func TestRoleParamOverridesAndMapParseAndClone(t *testing.T) {
	raw := `
providers:
  local:
    type: openai
roles:
  deep:
    provider: local
    model: qwen
    params:
      temperature: 0.6
    param_map:
      reasoning_effort:
        medium: high
    param_overrides:
      chat_template_kwargs:
        enable_thinking: true
`
	cfg, err := Parse([]byte(raw), nil)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	role := cfg.Roles["deep"]
	if role.ParamMap["reasoning_effort"]["medium"] != "high" {
		t.Fatalf("unexpected param_map: %#v", role.ParamMap)
	}
	ctk, ok := role.ParamOverrides["chat_template_kwargs"].(map[string]any)
	if !ok || ctk["enable_thinking"] != true {
		t.Fatalf("unexpected param_overrides: %#v", role.ParamOverrides)
	}

	cloned := cfg.Clone()
	cloned.Roles["deep"].ParamMap["reasoning_effort"]["medium"] = "low"
	cloned.Roles["deep"].ParamOverrides["chat_template_kwargs"].(map[string]any)["enable_thinking"] = false

	if cfg.Roles["deep"].ParamMap["reasoning_effort"]["medium"] != "high" {
		t.Fatalf("Clone aliased ParamMap")
	}
	if cfg.Roles["deep"].ParamOverrides["chat_template_kwargs"].(map[string]any)["enable_thinking"] != true {
		t.Fatalf("Clone aliased ParamOverrides")
	}
}

func TestRoleLimitsParseAndValidate(t *testing.T) {
	raw := `
providers:
  local:
    type: openai
roles:
  deep:
    provider: local
    model: qwen
    context_length: 262144
    max_output_tokens: 32768
  plain:
    provider: local
    model: small
`
	cfg, err := Parse([]byte(raw), nil)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Roles["deep"].ContextLength != 262144 || cfg.Roles["deep"].MaxOutputTokens != 32768 {
		t.Fatalf("unexpected limits on deep: %+v", cfg.Roles["deep"])
	}
	if cfg.Roles["plain"].ContextLength != 0 || cfg.Roles["plain"].MaxOutputTokens != 0 {
		t.Fatalf("expected absent limits to be zero on plain: %+v", cfg.Roles["plain"])
	}

	neg := `
providers:
  local:
    type: openai
roles:
  bad:
    provider: local
    model: qwen
    context_length: -1
    max_output_tokens: -5
`
	_, err = Parse([]byte(neg), nil)
	if err == nil {
		t.Fatal("expected validation error for negative limits, got nil")
	}
	if !strings.Contains(err.Error(), "context_length") || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

// Configs written before waygate-8ht carry timeout_seconds on roles and
// providers. The key is gone, but those files must still load.
func TestLegacyRoleAndProviderTimeoutsStillLoad(t *testing.T) {
	raw := []byte(`
providers:
  agentbox:
    type: openai
    base_url: "http://127.0.0.1:8080/v1"
    keyless: true
    timeout_seconds: 86400
roles:
  deep:
    provider: agentbox
    model: m
    timeout_seconds: 600
`)
	cfg, err := Parse(raw, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse legacy config: %v", err)
	}
	if _, ok := cfg.Roles["deep"]; !ok {
		t.Fatalf("role deep missing after parse")
	}
	if cfg.Providers["agentbox"].BaseURL == "" {
		t.Fatalf("provider agentbox missing after parse")
	}
}
