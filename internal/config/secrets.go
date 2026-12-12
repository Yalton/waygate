package config

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// PlainSecretFields lists the config fields in raw (the YAML as written, before
// ${VAR} expansion) that hold a secret value directly instead of a ${VAR}
// reference. It returns field paths only, never values, so the result is safe
// to log.
func PlainSecretFields(raw []byte) ([]string, error) {
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config yaml: %w", err)
	}
	var out []string
	add := func(path, value string) {
		if isPlainSecret(value) {
			out = append(out, path)
		}
	}
	addMap := func(prefix string, m map[string]string, onlySensitive bool) {
		for k, v := range m {
			if onlySensitive && !IsSensitiveHeader(k) {
				continue
			}
			add(prefix+"."+k, v)
		}
	}

	add("auth.admin_token", cfg.Auth.AdminToken)
	for _, vk := range cfg.Auth.VirtualKeys {
		add("auth.virtual_keys["+vk.Name+"].key", vk.Key)
	}
	for name, p := range cfg.Providers {
		add("providers."+name+".api_key", p.APIKey)
		addMap("providers."+name+".priority_keys", p.PriorityKeys, false)
		addMap("providers."+name+".extra_headers", p.ExtraHeaders, true)
	}
	for name, s := range cfg.MCP.Servers {
		addMap("mcp.servers."+name+".headers", s.Headers, true)
		addMap("mcp.servers."+name+".env", s.Env, true)
	}
	for _, w := range cfg.Health.Webhooks {
		addMap("health.webhooks["+w.Name+"].headers", w.Headers, true)
	}
	sort.Strings(out)
	return out, nil
}

// ReadableConfigWithPlainSecrets reports the plain-text secret fields of the
// config file at path when users other than its owner can read the file. It
// returns nil when the file is private or holds only ${VAR} references.
func ReadableConfigWithPlainSecrets(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o044 == 0 {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return PlainSecretFields(raw)
}

// isPlainSecret reports whether v is a non-empty value with no ${VAR}
// reference in it.
func isPlainSecret(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && !envVarPattern.MatchString(v)
}

// ReferenceSecrets returns a copy of cfg in which every secret field that
// holds a plain value (not a ${VAR} reference) is replaced by a ${VAR}
// reference, plus the sorted names of the variables it invented. The fields
// covered are the ones PlainSecretFields checks. Use it on a config that was
// never env-expanded, so existing ${VAR} references survive as written.
func ReferenceSecrets(cfg *Config) (*Config, []string) {
	out := cfg.Clone()
	var names []string
	ref := func(v *string, parts ...string) {
		if !isPlainSecret(*v) {
			return
		}
		name := envName(parts...)
		names = append(names, name)
		*v = "${" + name + "}"
	}
	refMap := func(m map[string]string, onlySensitive bool, parts ...string) {
		for k, v := range m {
			if onlySensitive && !IsSensitiveHeader(k) {
				continue
			}
			ref(&v, append(parts, k)...)
			m[k] = v
		}
	}

	ref(&out.Auth.AdminToken, "WAYGATE_ADMIN_TOKEN")
	for i := range out.Auth.VirtualKeys {
		ref(&out.Auth.VirtualKeys[i].Key, "WAYGATE_KEY", out.Auth.VirtualKeys[i].Name)
	}
	for name, p := range out.Providers {
		ref(&p.APIKey, "WAYGATE_PROVIDER", name, "API_KEY")
		refMap(p.PriorityKeys, false, "WAYGATE_PROVIDER", name, "PRIORITY")
		refMap(p.ExtraHeaders, true, "WAYGATE_PROVIDER", name, "HEADER")
		out.Providers[name] = p
	}
	for name, s := range out.MCP.Servers {
		refMap(s.Headers, true, "WAYGATE_MCP", name, "HEADER")
		refMap(s.Env, true, "WAYGATE_MCP", name, "ENV")
	}
	for i, w := range out.Health.Webhooks {
		// Clone shares webhook header maps with cfg; copy before editing.
		if w.Headers != nil {
			h := make(map[string]string, len(w.Headers))
			for k, v := range w.Headers {
				h[k] = v
			}
			w.Headers = h
		}
		refMap(w.Headers, true, "WAYGATE_WEBHOOK", w.Name, "HEADER")
		out.Health.Webhooks[i] = w
	}
	sort.Strings(names)
	return out, names
}

// envName joins parts into an upper-case environment variable name with
// every character outside [A-Z0-9_] turned into "_".
func envName(parts ...string) string {
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte('_')
		}
		for _, r := range strings.ToUpper(p) {
			if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
	}
	return b.String()
}
