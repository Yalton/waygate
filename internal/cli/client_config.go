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

// SupportedClients lists all client targets accepted by GenerateClientConfig.
var SupportedClients = []string{
	"claude",
	"codex",
	"antigravity",
	"opencode",
	"hermes",
	"chezmoi",
}

// GenerateClientConfig renders a ready-to-paste client configuration snippet
// for the requested coding harness or dotfiles manager.
func GenerateClientConfig(opts ClientConfigOptions) (string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8900"
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		token = "${WAYGATE_API_KEY}"
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "deep"
	}
	smallModel := strings.TrimSpace(opts.SmallModel)
	if smallModel == "" {
		smallModel = "fast"
	}

	switch strings.ToLower(strings.TrimSpace(opts.Client)) {
	case "claude":
		return fmt.Sprintf(`# Claude Code — MCP (.mcp.json) + Anthropic-compatible base URL
# Add to ~/.claude.json or project .mcp.json:
{
  "mcpServers": {
    "waygate": {
      "type": "http",
      "url": "%s/mcp",
      "headers": {
        "Authorization": "Bearer %s"
      }
    }
  }
}

# Optional: route Claude Code model calls through Waygate:
export ANTHROPIC_BASE_URL="%s"
export ANTHROPIC_AUTH_TOKEN="%s"
`, baseURL, token, baseURL, token), nil

	case "codex":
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
`, model, baseURL, baseURL), nil

	case "antigravity":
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
`, baseURL, token, baseURL, token), nil

	case "opencode":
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
`, baseURL, token, model, model, smallModel, smallModel, model, smallModel, baseURL, token), nil

	case "hermes":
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
`, baseURL, token, model, smallModel, baseURL, token), nil

	case "chezmoi":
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
`, baseURL, model, model, smallModel, smallModel, model, smallModel, baseURL, baseURL, model, smallModel, baseURL), nil

	default:
		return "", fmt.Errorf("unsupported client %q (supported: %s)", opts.Client, strings.Join(SupportedClients, ", "))
	}
}
