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
	Budget    BudgetConfig              `yaml:"budget,omitempty"`
}

// ServerConfig controls the HTTP listener and timeouts.
type ServerConfig struct {
	Listen       string        `yaml:"listen" json:"listen"`
	ReadTimeout  time.Duration `yaml:"read_timeout" json:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout" json:"write_timeout"`
	StateFile    string        `yaml:"state_file,omitempty" json:"state_file,omitempty"`
}

// AuthConfig configures virtual bearer keys and the admin control-plane token.
type AuthConfig struct {
	AdminToken  string       `yaml:"admin_token,omitempty" json:"admin_token,omitempty"`
	VirtualKeys []VirtualKey `yaml:"virtual_keys" json:"virtual_keys"`
}

// VirtualKey authenticates a client and scopes which model roles, MCP
// namespaces and MCP tools it may access.
type VirtualKey struct {
	Name string `yaml:"name"`
	Key  string `yaml:"key,omitempty"`
	// KeySHA256 is the SHA-256 (lowercase hex) of the secret, for a key whose
	// secret Waygate does not store. Set exactly one of Key and KeySHA256.
	KeySHA256         string   `yaml:"key_sha256,omitempty"`
	AllowedRoles      []string `yaml:"allowed_roles,omitempty"`
	AllowedNamespaces []string `yaml:"allowed_namespaces,omitempty"`
	// AllowedTools narrows MCP access to single tools, named as clients see
	// them: "<namespace>__<tool>", "<namespace>__*" for every tool in a
	// namespace, or "*". Empty means no tool limit beyond AllowedNamespaces.
	// With a list, a namespace's resources and prompts need "<namespace>__*".
	AllowedTools []string `yaml:"allowed_tools,omitempty"`
	// AllowedToolArgs limits the values the key may pass to single tools;
	// see ToolArgLimits.
	AllowedToolArgs ToolArgLimits `yaml:"allowed_tool_args,omitempty"`
	// ListOnly restricts the key to listing allowed MCP tools; it may not
	// call tools, read resources/prompts, or use any model role.
	ListOnly bool `yaml:"list_only,omitempty" json:"list_only,omitempty"`
}

// AllowsRole reports whether this virtual key is permitted to call role.
// An empty allowlist or "*" allows all roles.
func (k VirtualKey) AllowsRole(role string) bool {
	if k.ListOnly {
		return false
	}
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

// AllowsTool reports whether this virtual key may call tool in namespace,
// where tool is the client-facing tool name (dots replaced by "_"). Each
// allowed_tools entry is split at its first "__" and compared field by field,
// so "a__*" never matches a namespace "a_". It does not check
// AllowedNamespaces; callers check both.
func (k VirtualKey) AllowsTool(namespace, tool string) bool {
	if len(k.AllowedTools) == 0 {
		return true
	}
	for _, entry := range k.AllowedTools {
		if entry == "*" {
			return true
		}
		ns, t, ok := strings.Cut(entry, "__")
		if ok && ns == namespace && (t == "*" || t == tool) {
			return true
		}
	}
	return false
}

// AllowsWholeNamespace reports whether AllowedTools grants every tool in
// namespace (no list, "*" or "<namespace>__*"). Resources and prompts of a
// namespace require this, since they are not tools.
func (k VirtualKey) AllowsWholeNamespace(namespace string) bool {
	if len(k.AllowedTools) == 0 {
		return true
	}
	for _, t := range k.AllowedTools {
		if t == "*" || t == namespace+"__*" {
			return true
		}
	}
	return false
}

// validAllowedTool reports whether entry is "*", "<namespace>__*" or
// "<namespace>__<tool>" with no other wildcard.
func validAllowedTool(entry string) bool {
	if entry == "*" {
		return true
	}
	ns, tool, ok := strings.Cut(entry, "__")
	if !ok || ns == "" || tool == "" || strings.ContainsAny(ns, ".*") || strings.Contains(entry, ".") {
		return false
	}
	return tool == "*" || !strings.Contains(tool, "*")
}

// MCPConfig configures the unified Streamable HTTP MCP switchboard (/mcp).
type MCPConfig struct {
	ToolCacheTTL time.Duration              `yaml:"tool_cache_ttl,omitempty"`
	Servers      map[string]MCPServerConfig `yaml:"servers,omitempty"`
}

// MCPServerConfig defines an upstream MCP server aggregated by Waygate.
type MCPServerConfig struct {
	Transport      string            `yaml:"transport,omitempty" json:"transport,omitempty"` // "http" (Streamable HTTP) or "stdio"
	URL            string            `yaml:"url,omitempty" json:"url,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Command        string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args           []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env            map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	TimeoutSeconds int               `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	HealthURL      string            `yaml:"health_url,omitempty" json:"health_url,omitempty"`
	// CallerHeader names an HTTP header that tells the upstream who is
	// calling: the name of the virtual key, which no caller can choose.
	// Empty sends nothing.
	CallerHeader string `yaml:"caller_header,omitempty" json:"caller_header,omitempty"`
	Description  string `yaml:"description,omitempty" json:"description,omitempty"`
	Enabled      *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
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
	Type                string            `yaml:"type" json:"type"`
	BaseURL             string            `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey              string            `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	PriorityHeader      string            `yaml:"priority_header,omitempty" json:"priority_header,omitempty"`
	PriorityKeys        map[string]string `yaml:"priority_keys,omitempty" json:"priority_keys,omitempty"`
	ExtraHeaders        map[string]string `yaml:"extra_headers,omitempty" json:"extra_headers,omitempty"`
	HealthURL           string            `yaml:"health_url,omitempty" json:"health_url,omitempty"`
	MaxRetries          int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	AllowPrivateNetwork *bool             `yaml:"allow_private_network,omitempty" json:"allow_private_network,omitempty"`
	Keyless             bool              `yaml:"keyless,omitempty" json:"keyless,omitempty"`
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
	Provider string `yaml:"provider" json:"provider"`
	Model    string `yaml:"model" json:"model"`
}

// RoleConfig maps a logical role alias (e.g. "local-fast", "frontier") to a
// primary provider/model, optional fallbacks, and request parameter rules
// (defaults, value translations, and forced overrides).
type RoleConfig struct {
	Provider        string                    `yaml:"provider" json:"provider"`
	Model           string                    `yaml:"model" json:"model"`
	Description     string                    `yaml:"description,omitempty" json:"description,omitempty"`
	AllowFallback   *bool                     `yaml:"allow_fallback,omitempty" json:"allow_fallback,omitempty"`
	Fallbacks       []FallbackTarget          `yaml:"fallbacks,omitempty" json:"fallbacks,omitempty"`
	Params          map[string]any            `yaml:"params,omitempty" json:"params,omitempty"`
	ParamOverrides  map[string]any            `yaml:"param_overrides,omitempty" json:"param_overrides,omitempty"`
	ParamMap        map[string]map[string]any `yaml:"param_map,omitempty" json:"param_map,omitempty"`
	ContextLength   int                       `yaml:"context_length,omitempty" json:"context_length,omitempty"`
	MaxOutputTokens int                       `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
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
	if strings.TrimSpace(cfg.Server.StateFile) == "" {
		if v, ok := lookup("WAYGATE_STATE_FILE"); ok && strings.TrimSpace(v) != "" {
			cfg.Server.StateFile = strings.TrimSpace(v)
		}
	}
	if strings.TrimSpace(cfg.Auth.AdminToken) == "" {
		if v, ok := lookup("WAYGATE_ADMIN_TOKEN"); ok && strings.TrimSpace(v) != "" {
			cfg.Auth.AdminToken = strings.TrimSpace(v)
		}
	}
	if strings.TrimSpace(cfg.Budget.LedgerFile) == "" {
		if v, ok := lookup("WAYGATE_BUDGET_LEDGER_FILE"); ok && strings.TrimSpace(v) != "" {
			cfg.Budget.LedgerFile = strings.TrimSpace(v)
		}
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaults populates default values across Server, Providers, MCP, and Health.
func (c *Config) ApplyDefaults() {
	if strings.TrimSpace(c.Server.Listen) == "" {
		c.Server.Listen = "127.0.0.1:8900"
	}
	if c.Server.ReadTimeout <= 0 {
		c.Server.ReadTimeout = 30 * time.Second
	}
	// WriteTimeout defaults to 0 (disabled) so long-running SSE reasoning or
	// background streams are never hard-killed by http.Server. Model calls
	// end only when the client disconnects or the upstream finishes or fails.
	if c.Server.WriteTimeout < 0 {
		c.Server.WriteTimeout = 0
	}
	for name, p := range c.Providers {
		if strings.TrimSpace(p.Type) == "" {
			p.Type = "openai"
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
	if strings.TrimSpace(c.Budget.LedgerFile) == "" && len(c.Budget.Scopes) > 0 {
		if sf := strings.TrimSpace(c.Server.StateFile); sf != "" {
			c.Budget.LedgerFile = sf + ".budget.json"
		} else {
			c.Budget.LedgerFile = "waygate-budget.json"
		}
	}
	for name, s := range c.Budget.Scopes {
		if s.ImageTokens == 0 {
			s.ImageTokens = DefaultBudgetImageTokens
		}
		c.Budget.Scopes[name] = s
	}
}

// DefaultBudgetImageTokens is the default worst-case image token charge per
// image block when a budget scope does not set image_tokens.
const DefaultBudgetImageTokens = 4096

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
		hasKey, hasHash := strings.TrimSpace(vk.Key) != "", vk.KeySHA256 != ""
		switch {
		case !hasKey && !hasHash:
			errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): key or key_sha256 is required", i, vk.Name))
		case hasKey && hasHash:
			errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): set key or key_sha256, not both", i, vk.Name))
		case hasHash && !sha256Hex.MatchString(vk.KeySHA256):
			errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): key_sha256 must be 64 lowercase hex characters", i, vk.Name))
		default:
			id := vk.identity()
			if _, dup := seenKeys[id]; dup {
				errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): duplicate key", i, vk.Name))
			}
			seenKeys[id] = struct{}{}
		}
		if err := vk.AllowedToolArgs.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): %w", i, vk.Name, err))
		}
		for _, entry := range vk.AllowedTools {
			if !validAllowedTool(entry) {
				errs = append(errs, fmt.Errorf("auth.virtual_keys[%d] (%s): allowed_tools entry %q must be \"*\", \"<namespace>__*\" or \"<namespace>__<tool>\"", i, vk.Name, entry))
			}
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
		if role.ContextLength < 0 {
			errs = append(errs, fmt.Errorf("roles.%s: context_length must be non-negative", roleName))
		}
		if role.MaxOutputTokens < 0 {
			errs = append(errs, fmt.Errorf("roles.%s: max_output_tokens must be non-negative", roleName))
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
		if err := srv.checkCallerHeader(); err != nil {
			errs = append(errs, fmt.Errorf("mcp.servers.%s: %w", ns, err))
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

	if err := c.Budget.Validate(); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// RedactedSecret is the placeholder used in admin GET responses and UI views.
const RedactedSecret = "••••••••"

// Clone returns a deep copy of Config safe for overlay mutation.
func (c *Config) Clone() *Config {
	if c == nil {
		return &Config{}
	}
	cp := *c
	if len(c.Auth.VirtualKeys) > 0 {
		cp.Auth.VirtualKeys = make([]VirtualKey, len(c.Auth.VirtualKeys))
		for i, vk := range c.Auth.VirtualKeys {
			vkCopy := vk
			if vk.AllowedRoles != nil {
				vkCopy.AllowedRoles = append([]string(nil), vk.AllowedRoles...)
			}
			if vk.AllowedNamespaces != nil {
				vkCopy.AllowedNamespaces = append([]string(nil), vk.AllowedNamespaces...)
			}
			if vk.AllowedTools != nil {
				vkCopy.AllowedTools = append([]string(nil), vk.AllowedTools...)
			}
			vkCopy.AllowedToolArgs = vk.AllowedToolArgs.Clone()
			cp.Auth.VirtualKeys[i] = vkCopy
		}
	}
	cp.Providers = make(map[string]ProviderConfig, len(c.Providers))
	for k, p := range c.Providers {
		cp.Providers[k] = cloneProvider(p)
	}
	cp.Roles = make(map[string]RoleConfig, len(c.Roles))
	for k, r := range c.Roles {
		cp.Roles[k] = cloneRole(r)
	}
	cp.MCP.Servers = make(map[string]MCPServerConfig, len(c.MCP.Servers))
	for k, s := range c.MCP.Servers {
		cp.MCP.Servers[k] = cloneMCPServer(s)
	}
	if len(c.Health.Webhooks) > 0 {
		cp.Health.Webhooks = append([]WebhookConfig(nil), c.Health.Webhooks...)
	}
	if c.Budget.Scopes != nil {
		cp.Budget.Scopes = make(map[string]BudgetScopeConfig, len(c.Budget.Scopes))
		for k, v := range c.Budget.Scopes {
			cp.Budget.Scopes[k] = v.Clone()
		}
	}
	return &cp
}

func cloneProvider(p ProviderConfig) ProviderConfig {
	cp := p
	if p.AllowPrivateNetwork != nil {
		v := *p.AllowPrivateNetwork
		cp.AllowPrivateNetwork = &v
	}
	if p.PriorityKeys != nil {
		cp.PriorityKeys = make(map[string]string, len(p.PriorityKeys))
		for k, v := range p.PriorityKeys {
			cp.PriorityKeys[k] = v
		}
	}
	if p.ExtraHeaders != nil {
		cp.ExtraHeaders = make(map[string]string, len(p.ExtraHeaders))
		for k, v := range p.ExtraHeaders {
			cp.ExtraHeaders[k] = v
		}
	}
	return cp
}

func cloneRole(r RoleConfig) RoleConfig {
	cp := r
	if r.AllowFallback != nil {
		v := *r.AllowFallback
		cp.AllowFallback = &v
	}
	if r.Fallbacks != nil {
		cp.Fallbacks = append([]FallbackTarget(nil), r.Fallbacks...)
	}
	if r.Params != nil {
		cp.Params = cloneAnyMap(r.Params)
	}
	if r.ParamOverrides != nil {
		cp.ParamOverrides = cloneAnyMap(r.ParamOverrides)
	}
	if r.ParamMap != nil {
		cp.ParamMap = make(map[string]map[string]any, len(r.ParamMap))
		for k, v := range r.ParamMap {
			if v != nil {
				cp.ParamMap[k] = cloneAnyMap(v)
			}
		}
	}
	return cp
}

func cloneMCPServer(s MCPServerConfig) MCPServerConfig {
	cp := s
	if s.Enabled != nil {
		v := *s.Enabled
		cp.Enabled = &v
	}
	if s.Args != nil {
		cp.Args = append([]string(nil), s.Args...)
	}
	if s.Headers != nil {
		cp.Headers = make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			cp.Headers[k] = v
		}
	}
	if s.Env != nil {
		cp.Env = make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			cp.Env[k] = v
		}
	}
	return cp
}

func cloneAnyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch tv := v.(type) {
		case map[string]any:
			out[k] = cloneAnyMap(tv)
		case []any:
			arr := make([]any, len(tv))
			copy(arr, tv)
			out[k] = arr
		default:
			out[k] = v
		}
	}
	return out
}

// IsSensitiveHeader reports whether a header name likely carries a secret.
func IsSensitiveHeader(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "authorization" ||
		strings.Contains(low, "token") ||
		strings.Contains(low, "key") ||
		strings.Contains(low, "secret") ||
		strings.Contains(low, "password")
}

// RedactProvider returns a copy of p with secret values replaced by RedactedSecret.
func RedactProvider(p ProviderConfig) ProviderConfig {
	cp := cloneProvider(p)
	if cp.APIKey != "" {
		cp.APIKey = RedactedSecret
	}
	for k, v := range cp.PriorityKeys {
		if v != "" {
			cp.PriorityKeys[k] = RedactedSecret
		}
	}
	for k, v := range cp.ExtraHeaders {
		if v != "" && IsSensitiveHeader(k) {
			cp.ExtraHeaders[k] = RedactedSecret
		}
	}
	return cp
}

// RedactMCPServer returns a copy of s with sensitive headers and env values redacted.
func RedactMCPServer(s MCPServerConfig) MCPServerConfig {
	cp := cloneMCPServer(s)
	for k, v := range cp.Headers {
		if v != "" && IsSensitiveHeader(k) {
			cp.Headers[k] = RedactedSecret
		}
	}
	for k, v := range cp.Env {
		if v != "" {
			cp.Env[k] = RedactedSecret
		}
	}
	return cp
}

// ExpandProviderEnv expands ${VAR} references in a ProviderConfig using lookup.
func ExpandProviderEnv(p ProviderConfig, lookup func(string) (string, bool)) ProviderConfig {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	cp := cloneProvider(p)
	cp.BaseURL = ExpandEnv(cp.BaseURL, lookup)
	cp.APIKey = ExpandEnv(cp.APIKey, lookup)
	cp.HealthURL = ExpandEnv(cp.HealthURL, lookup)
	for k, v := range cp.PriorityKeys {
		cp.PriorityKeys[k] = ExpandEnv(v, lookup)
	}
	for k, v := range cp.ExtraHeaders {
		cp.ExtraHeaders[k] = ExpandEnv(v, lookup)
	}
	return cp
}

// ExpandMCPServerEnv expands ${VAR} references in an MCPServerConfig using lookup.
func ExpandMCPServerEnv(s MCPServerConfig, lookup func(string) (string, bool)) MCPServerConfig {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	cp := cloneMCPServer(s)
	cp.URL = ExpandEnv(cp.URL, lookup)
	cp.HealthURL = ExpandEnv(cp.HealthURL, lookup)
	cp.Command = ExpandEnv(cp.Command, lookup)
	for i, a := range cp.Args {
		cp.Args[i] = ExpandEnv(a, lookup)
	}
	for k, v := range cp.Headers {
		cp.Headers[k] = ExpandEnv(v, lookup)
	}
	for k, v := range cp.Env {
		cp.Env[k] = ExpandEnv(v, lookup)
	}
	return cp
}
