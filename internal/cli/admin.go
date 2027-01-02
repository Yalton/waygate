package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// AdminClient talks to a live Waygate server's /api/v1/admin/* endpoints.
type AdminClient struct {
	BaseURL    string
	AdminToken string
	HTTPClient *http.Client
}

func newAdminClient(baseURL, token string) (*AdminClient, error) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		u = strings.TrimRight(strings.TrimSpace(os.Getenv("WAYGATE_URL")), "/")
	}
	if u == "" {
		u = "http://127.0.0.1:8900"
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("WAYGATE_ADMIN_TOKEN"))
	}
	if tok == "" {
		return nil, errors.New("--admin-token or WAYGATE_ADMIN_TOKEN is required")
	}
	return &AdminClient{
		BaseURL:    u,
		AdminToken: tok,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

func (c *AdminClient) do(method, path string, body any) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.BaseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.AdminToken)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && errObj.Error.Message != "" {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, errObj.Error.Message)
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func postMCPToolsList(baseURL, key string) ([]byte, error) {
	c := &AdminClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		AdminToken: key,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	}
	raw, err := c.do(http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return nil, errors.New("waygate could not be reached")
		}
		return nil, fmt.Errorf("waygate request failed: %v", err)
	}
	return raw, nil
}

// reorderFlagsFirst moves --flag / --flag=val tokens ahead of positional
// arguments so users can pass flags before or after positional args.
func reorderFlagsFirst(args []string, boolFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") || boolFlags[name] {
				continue
			}
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

// headerMap turns repeated K=V flags and an optional bearer token into headers.
func headerMap(pairs []string, bearer string) (map[string]string, error) {
	hdrMap := make(map[string]string)
	for _, h := range pairs {
		k, v, ok := strings.Cut(h, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("invalid --header %q (expected K=V)", h)
		}
		hdrMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if b := strings.TrimSpace(bearer); b != "" {
		if !strings.HasPrefix(strings.ToLower(b), "bearer ") {
			b = "Bearer " + b
		}
		hdrMap["Authorization"] = b
	}
	return hdrMap, nil
}

// RunMCPCommand executes `waygate mcp <list|add|remove|test> ...`.
func RunMCPCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: waygate mcp <list|add|remove|test> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	fs := flag.NewFlagSet("mcp "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	baseURL := fs.String("url", "", "Waygate base URL")
	token := fs.String("admin-token", "", "Waygate admin token")

	switch sub {
	case "list":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		raw, err := c.do(http.MethodGet, "/api/v1/admin/mcp", nil)
		if err != nil {
			return err
		}
		var resp struct {
			Servers map[string]config.MCPServerConfig `json:"servers"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return err
		}
		names := make([]string, 0, len(resp.Servers))
		for ns := range resp.Servers {
			names = append(names, ns)
		}
		sort.Strings(names)
		if len(names) == 0 {
			fmt.Fprintln(out, "No MCP servers configured.")
			return nil
		}
		for _, ns := range names {
			s := resp.Servers[ns]
			target := s.URL
			if s.Transport == "stdio" {
				target = strings.TrimSpace(s.Command + " " + strings.Join(s.Args, " "))
			}
			fmt.Fprintf(out, "%-16s %-6s %s\n", ns, s.Transport, target)
		}
		return nil

	case "add":
		var headers stringSliceFlag
		bearer := fs.String("bearer", "", "Bearer token for Authorization header")
		desc := fs.String("description", "", "Description")
		timeout := fs.Int("timeout", 30, "Timeout in seconds")
		fs.Var(&headers, "header", "Extra header K=V (repeatable)")
		callerHeader := fs.String("caller-header", "", "Header that carries the calling key's name to the server")
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		pos := fs.Args()
		if len(pos) < 2 {
			return errors.New("usage: waygate mcp add <namespace> <url> [--header K=V] [--bearer TOKEN] [--caller-header NAME]")
		}
		ns, targetURL := pos[0], pos[1]
		hdrMap, err := headerMap(headers, *bearer)
		if err != nil {
			return err
		}
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		payload := config.MCPServerConfig{
			Transport:      "http",
			URL:            targetURL,
			Headers:        hdrMap,
			Description:    *desc,
			TimeoutSeconds: *timeout,
			CallerHeader:   *callerHeader,
		}
		if _, err := c.do(http.MethodPut, "/api/v1/admin/mcp/"+url.PathEscape(ns), payload); err != nil {
			return err
		}
		fmt.Fprintf(out, "MCP server %q saved (%s)\n", ns, targetURL)
		return nil

	case "remove":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: waygate mcp remove <namespace>")
		}
		ns := fs.Arg(0)
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		if _, err := c.do(http.MethodDelete, "/api/v1/admin/mcp/"+url.PathEscape(ns), nil); err != nil {
			return err
		}
		fmt.Fprintf(out, "MCP server %q removed\n", ns)
		return nil

	case "test":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: waygate mcp test <namespace>")
		}
		ns := fs.Arg(0)
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		raw, err := c.do(http.MethodPost, "/api/v1/admin/mcp/"+url.PathEscape(ns)+"/test", nil)
		if err != nil {
			return err
		}
		var resp struct {
			OK        bool     `json:"ok"`
			ToolCount int      `json:"tool_count"`
			Tools     []string `json:"tools"`
			Error     string   `json:"error"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return err
		}
		if !resp.OK {
			return fmt.Errorf("mcp %q test failed: %s", ns, resp.Error)
		}
		fmt.Fprintf(out, "MCP %q OK (%d tools): %s\n", ns, resp.ToolCount, strings.Join(resp.Tools, ", "))
		return nil

	default:
		return fmt.Errorf("unknown mcp subcommand %q (expected list|add|remove|test)", sub)
	}
}

// RunRoleCommand executes `waygate role <list|set|remove> ...`.
func RunRoleCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: waygate role <list|set|remove> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	fs := flag.NewFlagSet("role "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	baseURL := fs.String("url", "", "Waygate base URL")
	token := fs.String("admin-token", "", "Waygate admin token")

	switch sub {
	case "list":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		raw, err := c.do(http.MethodGet, "/api/v1/admin/roles", nil)
		if err != nil {
			return err
		}
		var resp struct {
			Roles map[string]config.RoleConfig `json:"roles"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return err
		}
		names := make([]string, 0, len(resp.Roles))
		for n := range resp.Roles {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			r := resp.Roles[n]
			fb := "fallback"
			if !r.AllowFallbackEnabled() {
				fb = "fail-fast"
			}
			fmt.Fprintf(out, "%-16s %s/%s (%s)\n", n, r.Provider, r.Model, fb)
		}
		return nil

	case "set":
		provider := fs.String("provider", "", "Upstream provider name")
		model := fs.String("model", "", "Upstream model identifier")
		noFallback := fs.Bool("no-fallback", false, "Set allow_fallback: false (fail-fast)")
		desc := fs.String("description", "", "Role description")
		var params stringSliceFlag
		fs.Var(&params, "param", "Default request param k=v (repeatable; JSON values supported)")
		if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"no-fallback": true})); err != nil {
			return err
		}
		if fs.NArg() < 1 || strings.TrimSpace(*provider) == "" || strings.TrimSpace(*model) == "" {
			return errors.New("usage: waygate role set <role> --provider <p> --model <m> [--no-fallback] [--param k=v]")
		}
		roleName := fs.Arg(0)
		allowFB := !*noFallback
		paramMap := make(map[string]any)
		for _, kv := range params {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return fmt.Errorf("invalid --param %q (expected k=v)", kv)
			}
			paramMap[strings.TrimSpace(k)] = parseParamValue(strings.TrimSpace(v))
		}
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		payload := config.RoleConfig{
			Provider:      strings.TrimSpace(*provider),
			Model:         strings.TrimSpace(*model),
			AllowFallback: &allowFB,
			Description:   *desc,
		}
		if len(paramMap) > 0 {
			payload.Params = paramMap
		}
		if _, err := c.do(http.MethodPut, "/api/v1/admin/roles/"+url.PathEscape(roleName), payload); err != nil {
			return err
		}
		fmt.Fprintf(out, "Role %q -> %s/%s saved\n", roleName, payload.Provider, payload.Model)
		return nil

	case "remove":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: waygate role remove <role>")
		}
		roleName := fs.Arg(0)
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		if _, err := c.do(http.MethodDelete, "/api/v1/admin/roles/"+url.PathEscape(roleName), nil); err != nil {
			return err
		}
		fmt.Fprintf(out, "Role %q removed\n", roleName)
		return nil

	default:
		return fmt.Errorf("unknown role subcommand %q (expected list|set|remove)", sub)
	}
}

// RunProviderCommand executes `waygate provider <list|set|remove> ...`.
func RunProviderCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: waygate provider <list|set|remove> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	fs := flag.NewFlagSet("provider "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	baseURL := fs.String("url", "", "Waygate base URL")
	token := fs.String("admin-token", "", "Waygate admin token")

	switch sub {
	case "list":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		raw, err := c.do(http.MethodGet, "/api/v1/admin/providers", nil)
		if err != nil {
			return err
		}
		var resp struct {
			Providers map[string]config.ProviderConfig `json:"providers"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return err
		}
		names := make([]string, 0, len(resp.Providers))
		for n := range resp.Providers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			p := resp.Providers[n]
			auth := p.APIKey
			if p.Keyless {
				auth = "keyless"
			} else if auth == "" {
				auth = "unset"
			}
			fmt.Fprintf(out, "%-16s %-10s %-36s (%s)\n", n, p.Type, p.BaseURL, auth)
		}
		return nil

	case "set":
		provBaseURL := fs.String("base-url", "", "Upstream provider base URL")
		provType := fs.String("type", "openai", "Provider type (openai|anthropic|openrouter|gemini|ollama)")
		keyless := fs.Bool("keyless", false, "Keyless upstream (no API key)")
		apiKey := fs.String("api-key", "", "API key or ${ENV_VAR} reference")
		prioHdr := fs.String("priority-header", "", "Priority header name")
		if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"keyless": true})); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: waygate provider set <name> --base-url <url> [--type openai] [--keyless | --api-key KEY]")
		}
		name := fs.Arg(0)
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		payload := config.ProviderConfig{
			Type:           *provType,
			BaseURL:        strings.TrimSpace(*provBaseURL),
			Keyless:        *keyless,
			APIKey:         strings.TrimSpace(*apiKey),
			PriorityHeader: strings.TrimSpace(*prioHdr),
		}
		if _, err := c.do(http.MethodPut, "/api/v1/admin/providers/"+url.PathEscape(name), payload); err != nil {
			return err
		}
		fmt.Fprintf(out, "Provider %q (%s) saved\n", name, payload.Type)
		return nil

	case "remove":
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: waygate provider remove <name>")
		}
		name := fs.Arg(0)
		c, err := newAdminClient(*baseURL, *token)
		if err != nil {
			return err
		}
		if _, err := c.do(http.MethodDelete, "/api/v1/admin/providers/"+url.PathEscape(name), nil); err != nil {
			return err
		}
		fmt.Fprintf(out, "Provider %q removed\n", name)
		return nil

	default:
		return fmt.Errorf("unknown provider subcommand %q (expected list|set|remove)", sub)
	}
}

func parseParamValue(v string) any {
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}
	if i, err := strconv.ParseInt(v, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
		var parsed any
		if json.Unmarshal([]byte(v), &parsed) == nil {
			return parsed
		}
	}
	return v
}
