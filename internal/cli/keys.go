package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

const keyUsage = `usage: waygate key <list|show|grant|revoke|set|reset> [flags]
  list                                   every key with its roles, namespaces and tools
  show   <name>                          one key
  grant  <name> <namespace>...           add MCP namespaces to the key (spaces or commas)
  revoke <name> <namespace>...           remove MCP namespaces from the key
  set    <name> [--namespaces a,b] [--tools ns__tool,...]   replace the lists ("*" for all)
  reset  <name>                          drop runtime changes; waygate.yaml applies again
flags: --url, --admin-token, --json`

// RunKeyCommand executes `waygate key ...` against a live Waygate. It changes
// only a key's allowed_namespaces and allowed_tools; keys and their secrets
// are defined in waygate.yaml.
func RunKeyCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(keyUsage)
	}
	sub, rest := args[0], args[1:]

	fs := flag.NewFlagSet("key "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	baseURL := fs.String("url", "", "Waygate base URL")
	token := fs.String("admin-token", "", "Waygate admin token")
	asJSON := fs.Bool("json", false, "Print JSON")
	namespaces := fs.String("namespaces", "", "Comma-separated namespaces (set)")
	tools := fs.String("tools", "", "Comma-separated tools (set)")
	if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"json": true})); err != nil {
		return err
	}
	pos := fs.Args()
	needName := sub != "list"
	if needName && len(pos) < 1 {
		return errors.New(keyUsage)
	}
	c, err := newAdminClient(*baseURL, *token)
	if err != nil {
		return err
	}

	switch sub {
	case "list":
		raw, err := c.do(http.MethodGet, "/api/v1/admin/keys", nil)
		if err != nil {
			return err
		}
		var resp struct {
			Keys []config.KeyView `json:"keys"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return err
		}
		if *asJSON {
			return writeJSONOut(out, resp)
		}
		for _, k := range resp.Keys {
			printKey(out, k)
		}
		return nil

	case "show":
		k, err := getKey(c, pos[0])
		if err != nil {
			return err
		}
		return emitKey(out, k, *asJSON)

	case "grant", "revoke":
		if len(pos) < 2 {
			return errors.New(keyUsage)
		}
		k, err := getKey(c, pos[0])
		if err != nil {
			return err
		}
		names := namespaceArgs(pos[1:])
		if len(names) == 0 {
			return errors.New(keyUsage)
		}
		next, err := editNamespaces(k.AllowedNamespaces, names, sub == "grant")
		if err != nil {
			return fmt.Errorf("key %q: %w", k.Name, err)
		}
		if next == nil {
			// Nothing to change; say so and show the key.
			return emitKey(out, k, *asJSON)
		}
		return putKey(c, out, pos[0], config.KeyScope{AllowedNamespaces: next}, *asJSON)

	case "set":
		var patch config.KeyScope
		if *namespaces != "" {
			patch.AllowedNamespaces = splitList(*namespaces)
		}
		if *tools != "" {
			patch.AllowedTools = splitList(*tools)
		}
		if patch.IsZero() {
			return errors.New("set needs --namespaces and/or --tools")
		}
		return putKey(c, out, pos[0], patch, *asJSON)

	case "reset":
		raw, err := c.do(http.MethodDelete, "/api/v1/admin/keys/"+url.PathEscape(pos[0])+"/override", nil)
		if err != nil {
			return err
		}
		return emitKeyResponse(out, raw, *asJSON)

	default:
		return fmt.Errorf("unknown key subcommand %q\n%s", sub, keyUsage)
	}
}

// editNamespaces returns the new namespace list, or nil when nothing changes.
// An empty list means "every namespace", so grant on such a key is a no-op
// and revoke on it, or revoking the last namespace, is refused.
func editNamespaces(current, names []string, grant bool) ([]string, error) {
	allowAll := len(current) == 0
	for _, ns := range current {
		if ns == "*" {
			allowAll = true
		}
	}
	if grant {
		if allowAll {
			return nil, nil
		}
		next := append([]string(nil), current...)
		changed := false
		for _, ns := range names {
			if !contains(next, ns) {
				next = append(next, ns)
				changed = true
			}
		}
		if !changed {
			return nil, nil
		}
		return next, nil
	}
	if allowAll {
		return nil, errors.New(`it reaches every namespace ("*" or no list); use "set --namespaces" to give it an explicit list`)
	}
	next := make([]string, 0, len(current))
	for _, ns := range current {
		if !contains(names, ns) {
			next = append(next, ns)
		}
	}
	if len(next) == len(current) {
		return nil, nil
	}
	if len(next) == 0 {
		return nil, errors.New("cannot revoke its last namespace: an empty list would allow every namespace")
	}
	return next, nil
}

func getKey(c *AdminClient, name string) (config.KeyView, error) {
	raw, err := c.do(http.MethodGet, "/api/v1/admin/keys/"+url.PathEscape(name), nil)
	if err != nil {
		return config.KeyView{}, err
	}
	var resp struct {
		Key config.KeyView `json:"key"`
	}
	err = json.Unmarshal(raw, &resp)
	return resp.Key, err
}

func putKey(c *AdminClient, out io.Writer, name string, patch config.KeyScope, asJSON bool) error {
	raw, err := c.do(http.MethodPut, "/api/v1/admin/keys/"+url.PathEscape(name), patch)
	if err != nil {
		return err
	}
	return emitKeyResponse(out, raw, asJSON)
}

func emitKeyResponse(out io.Writer, raw []byte, asJSON bool) error {
	var resp struct {
		Key config.KeyView `json:"key"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	return emitKey(out, resp.Key, asJSON)
}

func emitKey(out io.Writer, k config.KeyView, asJSON bool) error {
	if asJSON {
		return writeJSONOut(out, map[string]any{"key": k})
	}
	printKey(out, k)
	return nil
}

func printKey(out io.Writer, k config.KeyView) {
	mark := ""
	if len(k.Overridden) > 0 {
		mark = "  (runtime: " + strings.Join(k.Overridden, ", ") + ")"
	}
	fmt.Fprintf(out, "%s%s\n  roles:      %s\n  namespaces: %s\n  tools:      %s\n",
		k.Name, mark, listOrAll(k.AllowedRoles), listOrAll(k.AllowedNamespaces), listOrAll(k.AllowedTools))
}

func listOrAll(s []string) string {
	if len(s) == 0 {
		return "(all)"
	}
	return strings.Join(s, ", ")
}

func writeJSONOut(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// namespaceArgs accepts namespaces as separate arguments, comma-separated,
// or both: "grant k a,b c" names a, b and c.
func namespaceArgs(args []string) []string {
	var out []string
	for _, a := range args {
		out = append(out, splitList(a)...)
	}
	return out
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
