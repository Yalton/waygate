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
