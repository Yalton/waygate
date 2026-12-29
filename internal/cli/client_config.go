package cli

import (
	"fmt"
	"strings"
)

// ClientConfigOptions parameterizes generated client config snippets.
type ClientConfigOptions struct {
	Client     string
	BaseURL    string
	Token      string
	Model      string
	SmallModel string
}

// ClaudeMCPTimeoutMS is the per-server "timeout" (milliseconds) written into
// the Claude Code MCP entry. Without it Claude Code gives an HTTP MCP server
// 60 s to answer each request, which cuts long Waygate tools (mlbox runs for
// minutes and has a 300 s upstream timeout). It stays above the longest
// upstream timeout_seconds so Waygate, not the client, reports a slow upstream.
const ClaudeMCPTimeoutMS = 330000

// SupportedClients lists all client targets accepted by GenerateClientConfig.
var SupportedClients = []string{
	"claude",
	"codex",
	"antigravity",
	"opencode",
	"hermes",
	"chezmoi",
}

// snippetVars holds the normalized values substituted into client snippets.
type snippetVars struct {
	baseURL, token, model, smallModel string
}

func normalizeOptions(opts ClientConfigOptions) snippetVars {
	v := snippetVars{
		baseURL:    strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"),
		token:      strings.TrimSpace(opts.Token),
		model:      strings.TrimSpace(opts.Model),
		smallModel: strings.TrimSpace(opts.SmallModel),
	}
	if v.baseURL == "" {
		v.baseURL = "http://127.0.0.1:8900"
	}
	if v.token == "" {
		v.token = "${WAYGATE_API_KEY}"
	}
	if v.model == "" {
		v.model = "deep"
	}
	if v.smallModel == "" {
		v.smallModel = "fast"
	}
	return v
}

var snippetRenderers = map[string]func(snippetVars) string{
	"claude":      claudeSnippet,
	"codex":       codexSnippet,
	"antigravity": antigravitySnippet,
	"opencode":    opencodeSnippet,
	"hermes":      hermesSnippet,
	"chezmoi":     chezmoiSnippet,
}

// GenerateClientConfig renders a ready-to-paste client configuration snippet
// for the requested coding harness or dotfiles manager.
func GenerateClientConfig(opts ClientConfigOptions) (string, error) {
	render, ok := snippetRenderers[strings.ToLower(strings.TrimSpace(opts.Client))]
	if !ok {
		return "", fmt.Errorf("unsupported client %q (supported: %s)", opts.Client, strings.Join(SupportedClients, ", "))
	}
	return render(normalizeOptions(opts)), nil
}

// claudeSnippet renders the Claude Code .mcp.json entry plus optional Anthropic base URL exports.
func claudeSnippet(v snippetVars) string {
	return fmt.Sprintf(`# Claude Code — MCP (.mcp.json) + Anthropic-compatible base URL
# Add to ~/.claude.json or project .mcp.json. "timeout" (ms) raises Claude
# Code's 60 s per-request limit for HTTP MCP servers so long tools can finish:
{
  "mcpServers": {
    "waygate": {
      "type": "http",
      "url": "%s/mcp",
      "headers": {
        "Authorization": "Bearer %s"
      },
      "timeout": %d
    }
  }
}

# Optional: route Claude Code model calls through Waygate:
export ANTHROPIC_BASE_URL="%s"
export ANTHROPIC_AUTH_TOKEN="%s"
`, v.baseURL, v.token, ClaudeMCPTimeoutMS, v.baseURL, v.token)
}

// codexSnippet renders the Codex CLI ~/.codex/config.toml provider and MCP entries.
func codexSnippet(v snippetVars) string {
	return fmt.Sprintf(`# Codex CLI — ~/.codex/config.toml
model = "%s"
model_provider = "waygate"

[model_providers.waygate]
name = "Waygate"
base_url = "%s/v1"
env_key = "WAYGATE_API_KEY"
wire_api = "chat"

[mcp_servers.waygate]
url = "%s/mcp"
bearer_token_env_var = "WAYGATE_API_KEY"
`, v.model, v.baseURL, v.baseURL)
}

// antigravitySnippet renders the Antigravity mcp_config.json entry plus model endpoint notes.
func antigravitySnippet(v snippetVars) string {
	return fmt.Sprintf(`# Antigravity — ~/.gemini/antigravity/mcp_config.json
{
  "mcpServers": {
    "waygate": {
      "serverUrl": "%s/mcp",
      "headers": {
        "Authorization": "Bearer %s"
      }
    }
  }
}

# OpenAI-compatible model endpoint:
#   Base URL: %s/v1
#   API Key:  %s
`, v.baseURL, v.token, v.baseURL, v.token)
}

// opencodeSnippet renders the OpenCode opencode.jsonc provider and remote MCP entries.
func opencodeSnippet(v snippetVars) string {
	return fmt.Sprintf(`// OpenCode — ~/.config/opencode/opencode.jsonc
// Routes model calls and network MCP tools through Waygate while preserving
// any local stdio MCP servers (e.g. serena, playwright, headroom) alongside it.
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "waygate": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Waygate",
      "options": {
        "baseURL": "%s/v1",
        "apiKey": "%s"
      },
      "models": {
        "%s": { "name": "Waygate %s" },
        "%s": { "name": "Waygate %s" }
      }
    }
  },
  "model": "waygate/%s",
  "small_model": "waygate/%s",
  "mcp": {
    "waygate": {
      "type": "remote",
      "url": "%s/mcp",
      "headers": {
        "Authorization": "Bearer %s"
      },
      "enabled": true
    }
    // Preserve your local stdio MCP entries here (e.g. serena, playwright, headroom)
  }
}
`, v.baseURL, v.token, v.model, v.model, v.smallModel, v.smallModel, v.model, v.smallModel, v.baseURL, v.token)
}

// hermesSnippet renders the Hermes ~/.hermes/config.yaml model and MCP entries.
func hermesSnippet(v snippetVars) string {
	return fmt.Sprintf(`# Hermes — ~/.hermes/config.yaml (Linux workstation & macOS)
model:
  provider: custom
  base_url: "%s/v1"
  api_key: "%s"
  default: "%s"
  fast: "%s"

mcp_servers:
  waygate:
    url: "%s/mcp"
    headers:
      Authorization: "Bearer %s"
`, v.baseURL, v.token, v.model, v.smallModel, v.baseURL, v.token)
}

// chezmoiSnippet renders the chezmoi templates for the OpenCode and Hermes configs.
func chezmoiSnippet(v snippetVars) string {
	return fmt.Sprintf(`# chezmoi templates (drop into your machine-setup repo to keep Linux & macOS in lockstep)
# Expects .waygate_url and .waygate_token in ~/.config/chezmoi/chezmoi.toml (or env vars).

# --- dot_config/opencode/opencode.jsonc.tmpl ---
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "waygate": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Waygate",
      "options": {
        "baseURL": "{{ .waygate_url | default %q }}/v1",
        "apiKey": "{{ .waygate_token | default "{env:WAYGATE_API_KEY}" }}"
      },
      "models": {
        "%s": { "name": "Waygate %s" },
        "%s": { "name": "Waygate %s" }
      }
    }
  },
  "model": "waygate/%s",
  "small_model": "waygate/%s",
  "mcp": {
    "waygate": {
      "type": "remote",
      "url": "{{ .waygate_url | default %q }}/mcp",
      "headers": {
        "Authorization": "Bearer {{ .waygate_token | default "{env:WAYGATE_API_KEY}" }}"
      },
      "enabled": true
    }
    // Preserve local stdio MCP entries (serena, playwright, headroom, etc.)
  }
}

# --- dot_hermes/config.yaml.tmpl ---
model:
  provider: custom
  base_url: "{{ .waygate_url | default %q }}/v1"
  api_key: "{{ .waygate_token | default "${WAYGATE_API_KEY}" }}"
  default: "%s"
  fast: "%s"

mcp_servers:
  waygate:
    url: "{{ .waygate_url | default %q }}/mcp"
    headers:
      Authorization: "Bearer {{ .waygate_token | default "${WAYGATE_API_KEY}" }}"
`, v.baseURL, v.model, v.model, v.smallModel, v.smallModel, v.model, v.smallModel, v.baseURL, v.baseURL, v.model, v.smallModel, v.baseURL)
}
