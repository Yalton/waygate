package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level Waygate configuration loaded from waygate.yaml.
type Config struct {
	Server    ServerConfig              `yaml:"server"`
	Auth      AuthConfig                `yaml:"auth"`
	Providers map[string]ProviderConfig `yaml:"providers"`
	Roles     map[string]RoleConfig     `yaml:"roles"`
	MCP       MCPConfig                 `yaml:"mcp"`
	Health    HealthConfig              `yaml:"health"`
}

// ServerConfig controls the HTTP listener and timeouts.
type ServerConfig struct {
	Listen       string        `yaml:"listen"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
}

// AuthConfig configures virtual bearer keys for clients calling Waygate.
type AuthConfig struct {
	VirtualKeys []VirtualKey `yaml:"virtual_keys"`
}

// VirtualKey authenticates a client and scopes which model roles and MCP
// namespaces it may access.
type VirtualKey struct {
	Name              string   `yaml:"name"`
	Key               string   `yaml:"key"`
	AllowedRoles      []string `yaml:"allowed_roles,omitempty"`
	AllowedNamespaces []string `yaml:"allowed_namespaces,omitempty"`
}

// AllowsRole reports whether this virtual key is permitted to call role.
// An empty allowlist or "*" allows all roles.
func (k VirtualKey) AllowsRole(role string) bool {
	if len(k.AllowedRoles) == 0 {
		return true
	}
	for _, r := range k.AllowedRoles {
		if r == "*" || r == role {
			return true
		}
	}
	return false
}

// AllowsNamespace reports whether this virtual key is permitted to access an
// MCP namespace. An empty allowlist or "*" allows all namespaces.
func (k VirtualKey) AllowsNamespace(namespace string) bool {
	if len(k.AllowedNamespaces) == 0 {
		return true
	}
	for _, ns := range k.AllowedNamespaces {
		if ns == "*" || ns == namespace {
			return true
		}
	}
	return false
}

// MCPConfig configures the unified Streamable HTTP MCP switchboard (/mcp).
type MCPConfig struct {
	ToolCacheTTL time.Duration              `yaml:"tool_cache_ttl,omitempty"`
	Servers      map[string]MCPServerConfig `yaml:"servers,omitempty"`
}

// MCPServerConfig defines an upstream MCP server aggregated by Waygate.
type MCPServerConfig struct {
	Transport      string            `yaml:"transport,omitempty"` // "http" (Streamable HTTP) or "stdio"
	URL            string            `yaml:"url,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty"`
	Command        string            `yaml:"command,omitempty"`
	Args           []string          `yaml:"args,omitempty"`
	Env            map[string]string `yaml:"env,omitempty"`
	TimeoutSeconds int               `yaml:"timeout_seconds,omitempty"`
	HealthURL      string            `yaml:"health_url,omitempty"`
	Description    string            `yaml:"description,omitempty"`
	Enabled        *bool             `yaml:"enabled,omitempty"`
}

// IsEnabled reports whether this MCP upstream is enabled (defaults to true).
func (m MCPServerConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// HealthConfig controls rolling upstream health tracking, periodic probes,
// and state-transition failure webhooks.
type HealthConfig struct {
	WindowSize       int             `yaml:"window_size,omitempty"`
	FailureThreshold int             `yaml:"failure_threshold,omitempty"`
	ProbeInterval    time.Duration   `yaml:"probe_interval,omitempty"`
	ProbeTimeout     time.Duration   `yaml:"probe_timeout,omitempty"`
	Webhooks         []WebhookConfig `yaml:"webhooks,omitempty"`
}

// WebhookConfig defines one outbound state-transition webhook sink.
type WebhookConfig struct {
	Name           string            `yaml:"name"`
	URL            string            `yaml:"url"`
	Format         string            `yaml:"format,omitempty"` // "generic" (default), "ntfy", "opmodel"
	Topic          string            `yaml:"topic,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty"`
	TimeoutSeconds int               `yaml:"timeout_seconds,omitempty"`
}

// ProviderConfig defines an upstream model provider backed by Bifrost.
type ProviderConfig struct {
	Type                string            `yaml:"type"`
	BaseURL             string            `yaml:"base_url,omitempty"`
	APIKey              string            `yaml:"api_key,omitempty"`
	PriorityHeader      string            `yaml:"priority_header,omitempty"`
	PriorityKeys        map[string]string `yaml:"priority_keys,omitempty"`
	ExtraHeaders        map[string]string `yaml:"extra_headers,omitempty"`
	TimeoutSeconds      int               `yaml:"timeout_seconds,omitempty"`
	HealthURL           string            `yaml:"health_url,omitempty"`
	MaxRetries          int               `yaml:"max_retries,omitempty"`
	AllowPrivateNetwork *bool             `yaml:"allow_private_network,omitempty"`
	Keyless             bool              `yaml:"keyless,omitempty"`
}

// AllowPrivateNetworkEnabled returns true unless explicitly disabled.
func (p ProviderConfig) AllowPrivateNetworkEnabled() bool {
	if p.AllowPrivateNetwork == nil {
		return true
	}
	return *p.AllowPrivateNetwork
}

// ResolveAPIKey selects the upstream API key for a request, honoring
// priority_header / priority_keys when configured and falling back to api_key.
func (p ProviderConfig) ResolveAPIKey(headerValue string) string {
	if p.PriorityHeader != "" && len(p.PriorityKeys) > 0 {
		trimmed := strings.TrimSpace(headerValue)
		if trimmed != "" {
			if k, ok := p.PriorityKeys[trimmed]; ok && k != "" {
				return k
			}
			// Case-insensitive lookup for convenience.
			for name, k := range p.PriorityKeys {
				if strings.EqualFold(name, trimmed) && k != "" {
					return k
				}
			}
		}
		if def, ok := p.PriorityKeys["default"]; ok && def != "" {
			return def
		}
	}
	return p.APIKey
}

// FallbackTarget names a secondary provider/model pair for a role.
type FallbackTarget struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
}

// RoleConfig maps a logical role alias (e.g. "local-fast", "frontier") to a
// primary provider/model, optional fallbacks, and default request parameters.
type RoleConfig struct {
	Provider       string           `yaml:"provider"`
	Model          string           `yaml:"model"`
	Description    string           `yaml:"description,omitempty"`
	AllowFallback  *bool            `yaml:"allow_fallback,omitempty"`
	Fallbacks      []FallbackTarget `yaml:"fallbacks,omitempty"`
	Params         map[string]any   `yaml:"params,omitempty"`
	TimeoutSeconds int              `yaml:"timeout_seconds,omitempty"`
}

// AllowFallbackEnabled reports whether fallback routing is allowed for this role.
// Defaults to true when omitted; set allow_fallback: false for fail-fast roles.
func (r RoleConfig) AllowFallbackEnabled() bool {
	if r.AllowFallback == nil {
		return true
	}
	return *r.AllowFallback
}

// envVarPattern matches ${VAR} and ${VAR:-default}.
var envVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// ExpandEnv substitutes ${VAR} and ${VAR:-default} references using lookup.
func ExpandEnv(input string, lookup func(string) (string, bool)) string {
	return envVarPattern.ReplaceAllStringFunc(input, func(match string) string {
		sub := envVarPattern.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		name := sub[1]
		hasDefault := sub[2] != ""
		defaultVal := sub[3]
		if val, ok := lookup(name); ok && val != "" {
			return val
		}
		if hasDefault {
			return defaultVal
		}
		return ""
	})
}

// Load reads, env-interpolates, parses, applies defaults, and validates a YAML
// configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(data, os.LookupEnv)
}

// Parse interpolates environment variables using lookup, unmarshals YAML,
// applies defaults, and validates the resulting Config.
func Parse(raw []byte, lookup func(string) (string, bool)) (*Config, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	expanded := ExpandEnv(string(raw), lookup)

	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, fmt.Errorf("parse config yaml: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.Server.Listen) == "" {
		c.Server.Listen = "127.0.0.1:8900"
	}
	if c.Server.ReadTimeout <= 0 {
		c.Server.ReadTimeout = 30 * time.Second
	}
	// WriteTimeout defaults to 0 (disabled) so long-running SSE reasoning or
	// background streams are governed by per-role/per-provider context timeouts
	// instead of being hard-killed by http.Server.
	if c.Server.WriteTimeout < 0 {
		c.Server.WriteTimeout = 0
	}
	for name, p := range c.Providers {
		if strings.TrimSpace(p.Type) == "" {
			p.Type = "openai"
		}
		if p.TimeoutSeconds <= 0 {
			p.TimeoutSeconds = 120
		}
		c.Providers[name] = p
	}
	if c.MCP.ToolCacheTTL <= 0 {
		c.MCP.ToolCacheTTL = 60 * time.Second
	}
	for ns, s := range c.MCP.Servers {
		if strings.TrimSpace(s.Transport) == "" {
			if strings.TrimSpace(s.Command) != "" {
				s.Transport = "stdio"
			} else {
				s.Transport = "http"
			}
		} else {
			s.Transport = strings.ToLower(strings.TrimSpace(s.Transport))
		}
		if s.TimeoutSeconds <= 0 {
			s.TimeoutSeconds = 30
		}
		c.MCP.Servers[ns] = s
	}
	if c.Health.WindowSize <= 0 {
		c.Health.WindowSize = 50
	}
	if c.Health.FailureThreshold <= 0 {
		c.Health.FailureThreshold = 3
	}
	if c.Health.ProbeTimeout <= 0 {
		c.Health.ProbeTimeout = 5 * time.Second
	}
	for i := range c.Health.Webhooks {
		if strings.TrimSpace(c.Health.Webhooks[i].Format) == "" {
			c.Health.Webhooks[i].Format = "generic"
		} else {
			c.Health.Webhooks[i].Format = strings.ToLower(strings.TrimSpace(c.Health.Webhooks[i].Format))
		}
		if c.Health.Webhooks[i].TimeoutSeconds <= 0 {
			c.Health.Webhooks[i].TimeoutSeconds = 10
		}
	}
}

// Validate checks internal consistency of the configuration.
func (c *Config) Validate() error {
	var errs []error

	if len(c.Providers) == 0 {
		errs = append(errs, errors.New("at least one provider must be configured"))
	}
	if len(c.Roles) == 0 {
		errs = append(errs, errors.New("at least one role must be configured"))
	}

	seenKeys := make(map[string]struct{}, len(c.Auth.VirtualKeys))
	for i, vk := range c.Auth.VirtualKeys {
		if strings.TrimSpace(vk.Name) == "" {
			errs = append(errs, fmt.Errorf("auth.virtual_keys[%d]: name is required", i))
		}
		if strings.TrimSpace(vk.Key) == "" {
			errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): key is required", i, vk.Name))
		} else {
			if _, dup := seenKeys[vk.Key]; dup {
				errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): duplicate key", i, vk.Name))
			}
			seenKeys[vk.Key] = struct{}{}
		}
	}

	for roleName, role := range c.Roles {
		if strings.TrimSpace(role.Provider) == "" {
			errs = append(errs, fmt.Errorf("roles.%s: provider is required", roleName))
		} else if _, ok := c.Providers[role.Provider]; !ok {
			errs = append(errs, fmt.Errorf("roles.%s: unknown provider %q", roleName, role.Provider))
		}
		if strings.TrimSpace(role.Model) == "" {
			errs = append(errs, fmt.Errorf("roles.%s: model is required", roleName))
		}
		for i, fb := range role.Fallbacks {
			if _, ok := c.Providers[fb.Provider]; !ok {
				errs = append(errs, fmt.Errorf("roles.%s.fallbacks[%d]: unknown provider %q", roleName, i, fb.Provider))
			}
			if strings.TrimSpace(fb.Model) == "" {
				errs = append(errs, fmt.Errorf("roles.%s.fallbacks[%d]: model is required", roleName, i))
			}
		}
	}

	for ns, srv := range c.MCP.Servers {
		if strings.TrimSpace(ns) == "" || strings.Contains(ns, ".") || strings.Contains(ns, "__") {
			errs = append(errs, fmt.Errorf("mcp.servers.%q: namespace must be non-empty and not contain '.' or '__'", ns))
		}
		if !srv.IsEnabled() {
			continue
		}
		switch srv.Transport {
		case "http":
			if strings.TrimSpace(srv.URL) == "" {
				errs = append(errs, fmt.Errorf("mcp.servers.%s: url is required for http transport", ns))
			}
		case "stdio":
			if strings.TrimSpace(srv.Command) == "" {
				errs = append(errs, fmt.Errorf("mcp.servers.%s: command is required for stdio transport", ns))
			}
		default:
			errs = append(errs, fmt.Errorf("mcp.servers.%s: unsupported transport %q (expected http or stdio)", ns, srv.Transport))
		}
	}

	return errors.Join(errs...)
}
