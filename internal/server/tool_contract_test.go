package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
)

type toolContract struct {
	Namespaces map[string][]contractTool `json:"namespaces"`
}

type contractTool struct {
	Name     string            `json:"name"`
	Required map[string]string `json:"required,omitempty"`
}

type toolInputSchema struct {
	Type       string                     `json:"type"`
	Properties map[string]jsonSchemaField `json:"properties"`
	Required   []string                   `json:"required"`
}

type jsonSchemaField struct {
	Type any `json:"type"`
}

func loadToolContract(t *testing.T, relPath string) toolContract {
	t.Helper()
	raw, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read tool contract %s: %v", relPath, err)
	}
	var c toolContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse tool contract %s: %v", relPath, err)
	}
	if len(c.Namespaces) == 0 {
		t.Fatalf("tool contract %s has no namespaces", relPath)
	}
	validTypes := map[string]bool{
		"string": true, "integer": true, "number": true,
		"boolean": true, "array": true, "object": true,
	}
	for ns, tools := range c.Namespaces {
		if ns == "" || strings.Contains(ns, "__") {
			t.Fatalf("invalid namespace %q in contract", ns)
		}
		if len(tools) == 0 {
			t.Fatalf("namespace %q has no tools in contract", ns)
		}
		seen := make(map[string]bool, len(tools))
		for _, tool := range tools {
			if tool.Name == "" || strings.Contains(tool.Name, "__") {
				t.Fatalf("invalid tool name %q in namespace %q", tool.Name, ns)
			}
			if seen[tool.Name] {
				t.Fatalf("duplicate tool %q in namespace %q", tool.Name, ns)
			}
			seen[tool.Name] = true
			for arg, typ := range tool.Required {
				if arg == "" || !validTypes[typ] {
					t.Fatalf("invalid required arg %q type %q on %s__%s", arg, typ, ns, tool.Name)
				}
			}
		}
	}
	return c
}

func buildMockToolsFromContract(c toolContract) map[string][]mcp.Tool {
	out := make(map[string][]mcp.Tool, len(c.Namespaces))
	for ns, tools := range c.Namespaces {
		list := make([]mcp.Tool, 0, len(tools))
		for _, ct := range tools {
			props := make(map[string]map[string]any, len(ct.Required))
			req := make([]string, 0, len(ct.Required))
			for arg, typ := range ct.Required {
				props[arg] = map[string]any{"type": typ}
				req = append(req, arg)
			}
			sort.Strings(req)
			schemaObj := map[string]any{
				"type":       "object",
				"properties": props,
			}
			if len(req) > 0 {
				schemaObj["required"] = req
			}
			rawSchema, _ := json.Marshal(schemaObj)
			list = append(list, mcp.Tool{
				Name:        ct.Name,
				Description: "contract tool " + ct.Name,
				InputSchema: rawSchema,
			})
		}
		out[ns] = list
	}
	return out
}

func startContractWaygate(t *testing.T, upstreams map[string][]mcp.Tool) (string, string) {
	t.Helper()
	const token = "wg-contract-test-key"

	servers := make(map[string]config.MCPServerConfig, len(upstreams))
	for ns, tools := range upstreams {
		toolList := slices.Clone(tools)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req mcp.JSONRPCRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
			case "tools/list":
				result = map[string]any{"tools": toolList}
			default:
				result = map[string]any{}
			}
			resBytes, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
		}))
		t.Cleanup(up.Close)
		servers[ns] = config.MCPServerConfig{
			Transport:      "http",
			URL:            up.URL,
			TimeoutSeconds: 5,
		}
	}

	cfg := &config.Config{
		Auth: config.AuthConfig{
			VirtualKeys: []config.VirtualKey{
				{Name: "contract-test", Key: token, AllowedRoles: []string{"*"}, AllowedNamespaces: []string{"*"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {Provider: "local", Model: "m"},
		},
		MCP: config.MCPConfig{Servers: servers},
	}

	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	t.Cleanup(r.Shutdown)

	sb := mcp.NewSwitchboard(cfg.MCP)
	t.Cleanup(func() { _ = sb.Close() })

	srv := httptest.NewServer(New(r, WithSwitchboard(sb)).Handler())
	t.Cleanup(srv.Close)
	return srv.URL, token
}

func fetchWaygateTools(t *testing.T, baseURL, token string) (map[string]map[string]bool, map[string]mcp.Tool) {
	t.Helper()

	// 1. GET /api/v1/catalog
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/catalog", nil)
	if err != nil {
		t.Fatalf("new catalog request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/catalog: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/catalog status = %d", resp.StatusCode)
	}
	var catBody struct {
		MCPNamespaces []mcp.NamespaceCatalog `json:"mcp_namespaces"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&catBody); err != nil {
		t.Fatalf("decode /api/v1/catalog: %v", err)
	}
	catalogByNS := make(map[string]map[string]bool, len(catBody.MCPNamespaces))
	for _, ns := range catBody.MCPNamespaces {
		tools := make(map[string]bool, len(ns.Tools))
		for _, name := range ns.Tools {
			tools[name] = true
		}
		catalogByNS[ns.Namespace] = tools
	}

	// 2. POST /mcp tools/list
	rpcReq, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("new mcp request: %v", err)
	}
	rpcReq.Header.Set("Authorization", "Bearer "+token)
	rpcReq.Header.Set("Content-Type", "application/json")
	rpcResp, err := http.DefaultClient.Do(rpcReq)
	if err != nil {
		t.Fatalf("POST /mcp tools/list: %v", err)
	}
	defer rpcResp.Body.Close()
	if rpcResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp tools/list status = %d", rpcResp.StatusCode)
	}
	var rpcBody mcp.JSONRPCResponse
	if err := json.NewDecoder(rpcResp.Body).Decode(&rpcBody); err != nil {
		t.Fatalf("decode /mcp tools/list: %v", err)
	}
	if rpcBody.Error != nil {
		t.Fatalf("/mcp tools/list error: %+v", rpcBody.Error)
	}
	var listRes struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(rpcBody.Result, &listRes); err != nil {
		t.Fatalf("unmarshal /mcp tools/list result: %v", err)
	}
	mcpTools := make(map[string]mcp.Tool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		mcpTools[tool.Name] = tool
	}
	return catalogByNS, mcpTools
}

func schemaPropType(schema toolInputSchema, arg string) string {
	field, ok := schema.Properties[arg]
	if !ok || field.Type == nil {
		return ""
	}
	if s, ok := field.Type.(string); ok {
		return s
	}
	raw, _ := json.Marshal(field.Type)
	return string(raw)
}

func verifyToolContract(contract toolContract, catalogByNS map[string]map[string]bool, mcpTools map[string]mcp.Tool) []string {
	var violations []string

	namespaces := make([]string, 0, len(contract.Namespaces))
	for ns := range contract.Namespaces {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	for _, ns := range namespaces {
		catTools, nsOK := catalogByNS[ns]
		if !nsOK {
			violations = append(violations, fmt.Sprintf("missing namespace %q in /api/v1/catalog", ns))
		}
		for _, ct := range contract.Namespaces[ns] {
			fullName := mcp.PrefixName(ns, ct.Name)
			if nsOK && !catTools[fullName] {
				violations = append(violations, fmt.Sprintf("missing tool %q in /api/v1/catalog", fullName))
			}
			tool, ok := mcpTools[fullName]
			if !ok {
				violations = append(violations, fmt.Sprintf("missing tool %q in /mcp tools/list", fullName))
				continue
			}

			var schema toolInputSchema
			if len(tool.InputSchema) > 0 {
				if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
					violations = append(violations, fmt.Sprintf("%s: invalid inputSchema JSON: %v", fullName, err))
					continue
				}
			}
			gotReq := make(map[string]bool, len(schema.Required))
			for _, r := range schema.Required {
				gotReq[r] = true
			}

			wantArgs := make([]string, 0, len(ct.Required))
			for arg := range ct.Required {
				wantArgs = append(wantArgs, arg)
			}
			sort.Strings(wantArgs)
			for _, arg := range wantArgs {
				wantType := ct.Required[arg]
				if !gotReq[arg] {
					violations = append(violations, fmt.Sprintf("%s: missing required argument %q (want type %q)", fullName, arg, wantType))
					continue
				}
				if gotType := schemaPropType(schema, arg); gotType != wantType {
					violations = append(violations, fmt.Sprintf("%s: required argument %q has type %q, want %q", fullName, arg, gotType, wantType))
				}
			}

			gotArgs := slices.Clone(schema.Required)
			sort.Strings(gotArgs)
			for _, arg := range gotArgs {
				if _, expected := ct.Required[arg]; !expected {
					violations = append(violations, fmt.Sprintf("%s: unexpected new required argument %q (type %q)", fullName, arg, schemaPropType(schema, arg)))
				}
			}
		}
	}
	return violations
}

// waygate-r03: contract check verifying that Waygate exposes every checked-in
// agent-depended namespace__tool in /api/v1/catalog and preserves its required
// argument names and types in /mcp tools/list.
func TestAgentToolContract(t *testing.T) {
	contract := loadToolContract(t, filepath.Join("testdata", "agent_tool_contract.json"))
	baseURL, token := startContractWaygate(t, buildMockToolsFromContract(contract))
	catalogByNS, mcpTools := fetchWaygateTools(t, baseURL, token)

	if violations := verifyToolContract(contract, catalogByNS, mcpTools); len(violations) > 0 {
		t.Fatalf("agent tool contract failed:\n- %s", strings.Join(violations, "\n- "))
	}
}

func TestAgentToolContractDetectsBreakingChanges(t *testing.T) {
	contract := loadToolContract(t, filepath.Join("testdata", "agent_tool_contract.json"))

	cases := []struct {
		name      string
		mutate    func(upstreams map[string][]mcp.Tool)
		wantMatch []string
	}{
		{
			name: "tool_removed",
			mutate: func(upstreams map[string][]mcp.Tool) {
				upstreams["beelze"] = slices.DeleteFunc(upstreams["beelze"], func(tool mcp.Tool) bool {
					return tool.Name == "search"
				})
			},
			wantMatch: []string{
				`missing tool "beelze__search" in /api/v1/catalog`,
				`missing tool "beelze__search" in /mcp tools/list`,
			},
		},
		{
			name: "namespace_renamed",
			mutate: func(upstreams map[string][]mcp.Tool) {
				upstreams["tasks"] = upstreams["vikunja"]
				delete(upstreams, "vikunja")
			},
			wantMatch: []string{
				`missing namespace "vikunja" in /api/v1/catalog`,
				`missing tool "vikunja__board_cards" in /mcp tools/list`,
			},
		},
		{
			name: "tool_renamed",
			mutate: func(upstreams map[string][]mcp.Tool) {
				for i := range upstreams["beelze"] {
					if upstreams["beelze"][i].Name == "search" {
						upstreams["beelze"][i].Name = "web_search"
					}
				}
			},
			wantMatch: []string{
				`missing tool "beelze__search" in /api/v1/catalog`,
				`missing tool "beelze__search" in /mcp tools/list`,
			},
		},
		{
			name: "required_arg_removed",
			mutate: func(upstreams map[string][]mcp.Tool) {
				for i := range upstreams["beelze"] {
					if upstreams["beelze"][i].Name == "search" {
						upstreams["beelze"][i].InputSchema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)
					}
				}
			},
			wantMatch: []string{
				`beelze__search: missing required argument "query" (want type "string")`,
			},
		},
		{
			name: "required_arg_added",
			mutate: func(upstreams map[string][]mcp.Tool) {
				for i := range upstreams["beelze"] {
					if upstreams["beelze"][i].Name == "search" {
						upstreams["beelze"][i].InputSchema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query","limit"]}`)
					}
				}
			},
			wantMatch: []string{
				`beelze__search: unexpected new required argument "limit" (type "integer")`,
			},
		},
		{
			name: "required_arg_type_changed",
			mutate: func(upstreams map[string][]mcp.Tool) {
				for i := range upstreams["beelze"] {
					if upstreams["beelze"][i].Name == "search" {
						upstreams["beelze"][i].InputSchema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"integer"}},"required":["query"]}`)
					}
				}
			},
			wantMatch: []string{
				`beelze__search: required argument "query" has type "integer", want "string"`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstreams := buildMockToolsFromContract(contract)
			tc.mutate(upstreams)
			baseURL, token := startContractWaygate(t, upstreams)
			catalogByNS, mcpTools := fetchWaygateTools(t, baseURL, token)

			violations := verifyToolContract(contract, catalogByNS, mcpTools)
			if len(violations) == 0 {
				t.Fatalf("expected contract violations for %s, got none", tc.name)
			}
			joined := strings.Join(violations, "\n")
			for _, want := range tc.wantMatch {
				if !strings.Contains(joined, want) {
					t.Errorf("violations missing %q;\ngot:\n%s", want, joined)
				}
			}
		})
	}
}
