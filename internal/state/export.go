package state

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
	"gopkg.in/yaml.v3"
)

// Export is the live configuration (waygate.yaml plus the state file) written
// back out as waygate.yaml, with no secret values in it.
type Export struct {
	// YAML is the merged config. Secrets that were ${VAR} references stay
	// as written; plain secrets become new ${VAR} references.
	YAML []byte
	// NewEnvVars names the variables invented for plain secrets. Their
	// values are not exported; set them in .env before using YAML as
	// waygate.yaml.
	NewEnvVars []string
	// Drift lists what the state file changes relative to waygate.yaml, as
	// "<section>.<name>: added|changed|removed". Empty means no drift.
	Drift []string
}

// BuildExport merges seedYAML (waygate.yaml as written, before ${VAR}
// expansion) with stateJSON (the state file, may be empty). It reads only
// the two inputs and never the environment, so no expanded secret can reach
// the output.
func BuildExport(seedYAML, stateJSON []byte) (*Export, error) {
	var seed config.Config
	if err := yaml.Unmarshal(seedYAML, &seed); err != nil {
		return nil, fmt.Errorf("parse config yaml: %w", err)
	}
	var ov Overlay
	if len(strings.TrimSpace(string(stateJSON))) > 0 {
		if err := json.Unmarshal(stateJSON, &ov); err != nil {
			return nil, fmt.Errorf("parse state file: %w", err)
		}
	}
	ov.initMaps()

	merged := seed.Clone()
	applyOverlay(merged, ov,
		func(p config.ProviderConfig) config.ProviderConfig { return p },
		func(s config.MCPServerConfig) config.MCPServerConfig { return s })

	drift := diffConfigs(seed.Clone(), merged)
	safe, names := config.ReferenceSecrets(merged)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(safe); err != nil {
		return nil, fmt.Errorf("marshal export: %w", err)
	}
	_ = enc.Close()
	out := buf.Bytes()
	header := "# Exported by `waygate config export`: waygate.yaml merged with runtime\n" +
		"# changes from the state file. Key secrets, admin token, API keys and\n" +
		"# secret-named headers and env vars are ${VAR} references. URLs, stdio\n" +
		"# args and other headers are copied as written: check them before sharing.\n"
	return &Export{YAML: append([]byte(header), out...), NewEnvVars: names, Drift: drift}, nil
}

func diffConfigs(seed, merged *config.Config) []string {
	var out []string
	out = append(out, diffMap("providers", seed.Providers, merged.Providers)...)
	out = append(out, diffMap("roles", seed.Roles, merged.Roles)...)
	out = append(out, diffMap("mcp.servers", seed.MCP.Servers, merged.MCP.Servers)...)
	out = append(out, diffMap("budget.scopes", seed.Budget.Scopes, merged.Budget.Scopes)...)
	out = append(out, diffMap("auth.virtual_keys", keysByName(seed), keysByName(merged))...)
	sort.Strings(out)
	return out
}

func keysByName(c *config.Config) map[string]config.VirtualKey {
	m := make(map[string]config.VirtualKey, len(c.Auth.VirtualKeys))
	for _, vk := range c.Auth.VirtualKeys {
		m[vk.Name] = vk
	}
	return m
}

func diffMap[V any](section string, a, b map[string]V) []string {
	var out []string
	for name, av := range a {
		bv, ok := b[name]
		switch {
		case !ok:
			out = append(out, section+"."+name+": removed")
		case !reflect.DeepEqual(av, bv):
			out = append(out, section+"."+name+": changed")
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			out = append(out, section+"."+name+": added")
		}
	}
	return out
}
