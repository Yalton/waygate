package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

const keyUsage = `usage: waygate key <list|show|grant|revoke|set|reset|create|delete|hash> [flags]
  list                                   every key with its roles, namespaces and tools
  show   <name>                          one key
  grant  <name> <namespace>...           add MCP namespaces to the key (spaces or commas)
  revoke <name> <namespace>...           remove MCP namespaces from the key
  set    <name> [--namespaces a,b] [--tools ns__tool,...]   replace the lists ("*" for all)
         [--tool-arg ns__tool.arg=v1,v2 ...]   replace argument limits (commas list values for one
                                               argument; repeats of the same tool.argument merge their values; "none" clears them all;
                                               "v*" is a prefix, "arg[]" limits each element of an array,
                                               "arg!=" forbids the argument)
  reset  <name>                          drop runtime scope changes
  create <name> --roles a,b --namespaces a,b [--tools ns__tool,...] [--secret-file PATH]
                                         new key; its secret is shown once (or written to PATH, mode 0600)
  delete <name>                          delete a key made with create
  hash                                   read a secret on stdin, print its key_sha256 for waygate.yaml
flags: --url, --admin-token, --json`

// RunKeyCommand executes `waygate key ...` against a live Waygate: it
// changes a key's allowed_namespaces and allowed_tools, and creates or
// deletes runtime keys. `hash` runs locally, reading the secret from in.
func RunKeyCommand(args []string, in io.Reader, out io.Writer) error {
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
	tools := fs.String("tools", "", "Comma-separated tools (set, create)")
	roles := fs.String("roles", "", "Comma-separated model roles (create)")
	secretFile := fs.String("secret-file", "", "Write the new key's secret to this file, mode 0600 (create)")
	var toolArgs toolArgFlag
	fs.Var(&toolArgs, "tool-arg", `Limit a tool argument: ns__tool.arg=v1,v2 (set; repeat; "none" clears)`)
	if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"json": true})); err != nil {
		return err
	}
	pos := fs.Args()
	if sub == "hash" {
		return hashSecret(in, out)
	}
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
		if toolArgs.set {
			patch.AllowedToolArgs = toolArgs.limits
		}
		if patch.IsZero() {
			return errors.New("set needs --namespaces, --tools and/or --tool-arg")
		}
		return putKey(c, out, pos[0], patch, *asJSON)

	case "reset":
		raw, err := c.do(http.MethodDelete, "/api/v1/admin/keys/"+url.PathEscape(pos[0])+"/override", nil)
		if err != nil {
			return err
		}
		return emitKeyResponse(out, raw, *asJSON)

	case "create":
		nk := map[string]any{"name": pos[0], "allowed_roles": splitList(*roles), "allowed_namespaces": splitList(*namespaces)}
		if *tools != "" {
			nk["allowed_tools"] = splitList(*tools)
		}
		return createKey(c, out, nk, *secretFile, *asJSON)

	case "delete":
		raw, err := c.do(http.MethodDelete, "/api/v1/admin/keys/"+url.PathEscape(pos[0]), nil)
		if err != nil {
			return err
		}
		if *asJSON {
			_, err := out.Write(raw)
			return err
		}
		fmt.Fprintf(out, "deleted %s\n", pos[0])
		return nil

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
	if k.Source == config.KeySourceRuntime {
		mark = "  (created at runtime)"
	}
	if len(k.Overridden) > 0 {
		mark += "  (runtime: " + strings.Join(k.Overridden, ", ") + ")"
	}
	fmt.Fprintf(out, "%s%s\n  roles:      %s\n  namespaces: %s\n  tools:      %s\n",
		k.Name, mark, listOrAll(k.AllowedRoles), listOrAll(k.AllowedNamespaces), listOrAll(k.AllowedTools))
	for _, tool := range k.AllowedToolArgs.Tools() {
		args := k.AllowedToolArgs[tool]
		names := make([]string, 0, len(args))
		for n := range args {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(out, "  limit:      %s.%s = %s\n", tool, n, strings.Join(args[n], ", "))
		}
	}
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

// createKey creates a runtime key. The secret goes to secretFile when one is
// given (created new, mode 0600), else to out: it is never shown again.
func createKey(c *AdminClient, out io.Writer, nk map[string]any, secretFile string, asJSON bool) error {
	var f *os.File
	if secretFile != "" {
		// Create the file first, so a bad path fails before the key exists.
		var err error
		f, err = os.OpenFile(secretFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("secret file: %w", err)
		}
		defer f.Close()
	}
	raw, err := c.do(http.MethodPost, "/api/v1/admin/keys", nk)
	if err != nil {
		if f != nil {
			_ = f.Close()
			_ = os.Remove(secretFile)
		}
		return err
	}
	var resp struct {
		Key    config.KeyView `json:"key"`
		Secret string         `json:"secret"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if f != nil {
		if _, err := f.WriteString(resp.Secret + "\n"); err != nil {
			return fmt.Errorf("key %q was created but its secret could not be written to %s (delete the key and create it again): %w", resp.Key.Name, secretFile, err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("key %q was created but %s could not be closed: %w", resp.Key.Name, secretFile, err)
		}
	}
	if asJSON {
		v := map[string]any{"key": resp.Key}
		if f != nil {
			v["secret_file"] = secretFile
		} else {
			v["secret"] = resp.Secret
		}
		return writeJSONOut(out, v)
	}
	printKey(out, resp.Key)
	if f != nil {
		fmt.Fprintf(out, "secret written to %s (shown nowhere else; Waygate keeps only its SHA-256)\n", secretFile)
	} else {
		fmt.Fprintf(out, "secret (shown once; Waygate keeps only its SHA-256):\n%s\n", resp.Secret)
	}
	return nil
}

// hashSecret prints the key_sha256 of the secret read from in, for moving a
// waygate.yaml key from key: ${VAR} to key_sha256.
func hashSecret(in io.Reader, out io.Writer) error {
	b, err := io.ReadAll(io.LimitReader(in, 4096))
	if err != nil {
		return err
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return errors.New("hash: no secret on stdin")
	}
	_, err = fmt.Fprintln(out, config.HashKey(secret))
	return err
}

// toolArgFlag collects repeated --tool-arg ns__tool.arg=v1,v2 values into
// argument limits: comma-separated values list several allowed strings for one
// argument, and repeating the flag for the same tool.argument merges the
// values instead of replacing them. "none" yields an empty map, which clears
// the limits.
type toolArgFlag struct {
	limits config.ToolArgLimits
	set    bool
}

func (f *toolArgFlag) String() string { return "" }

func (f *toolArgFlag) Set(v string) error {
	if f.limits == nil {
		f.limits = config.ToolArgLimits{}
	}
	f.set = true
	if strings.TrimSpace(v) == "none" {
		return nil
	}
	spec, values, ok := strings.Cut(v, "=")
	dot := strings.LastIndex(spec, ".")
	if !ok || dot <= 0 || dot == len(spec)-1 {
		return fmt.Errorf("--tool-arg %q must look like ns__tool.arg=v1,v2", v)
	}
	tool, arg := strings.TrimSpace(spec[:dot]), strings.TrimSpace(spec[dot+1:])
	vals := splitList(values)
	if _, forbidden := config.ForbiddenArg(arg); forbidden {
		if len(vals) > 0 {
			return fmt.Errorf("--tool-arg %q forbids the argument; give no values (ns__tool.arg!=)", v)
		}
		vals = []string{}
	} else if len(vals) == 0 {
		return fmt.Errorf("--tool-arg %q allows no value", v)
	}
	if f.limits[tool] == nil {
		f.limits[tool] = map[string][]string{}
	}
	// Repeating --tool-arg for the same tool.argument merges the values, so a
	// later flag never silently drops an earlier one. Values keep their order
	// and duplicates are removed.
	prev := f.limits[tool][arg]
	for _, v := range vals {
		if !contains(prev, v) {
			prev = append(prev, v)
		}
	}
	f.limits[tool][arg] = prev
	return nil
}
