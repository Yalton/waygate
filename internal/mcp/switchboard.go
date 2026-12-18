package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// JSONRPCRequest is a standard JSON-RPC 2.0 request or notification.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCResponse is a standard JSON-RPC 2.0 response.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// JSONRPCError represents a JSON-RPC 2.0 error object.
type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Tool represents an MCP tool definition.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Resource represents an MCP resource definition.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// Prompt represents an MCP prompt definition.
type Prompt struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Arguments   json.RawMessage `json:"arguments,omitempty"`
}

// Upstream abstracts an HTTP or stdio MCP server.
type Upstream interface {
	Namespace() string
	Transport() string
	Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error)
	Close() error
}

type cachedTools struct {
	tools     []Tool
	fetchedAt time.Time
	lastErr   string
}

type upstreamEntry struct {
	cfg      config.MCPServerConfig
	upstream Upstream
}

// Switchboard aggregates multiple upstream MCP servers behind a single
// Streamable HTTP MCP endpoint with namespace routing, TTL tool caching, and
// per-virtual-key namespace allowlists. It supports live UpsertServer and
// RemoveServer mutations without restarting the daemon.
type Switchboard struct {
	ttl time.Duration

	mu       sync.RWMutex
	entries  map[string]upstreamEntry
	order    []string
	observer func(namespace string, err error)

	cacheMu  sync.RWMutex
	cache    map[string]cachedTools
	cacheGen map[string]uint64
}

type toolsChangedNotifier interface {
	setToolsChangedHandler(fn func())
}

func newUpstream(ns string, srvCfg config.MCPServerConfig) Upstream {
	if srvCfg.Transport == "stdio" {
		return NewStdioUpstream(ns, srvCfg)
	}
	return NewHTTPUpstream(ns, srvCfg)
}

func (s *Switchboard) makeUpstream(ns string, srvCfg config.MCPServerConfig) Upstream {
	up := newUpstream(ns, srvCfg)
	if n, ok := up.(toolsChangedNotifier); ok {
		n.setToolsChangedHandler(func() {
			s.invalidateNamespace(ns)
		})
	}
	return up
}

// NewSwitchboard constructs a Switchboard from cfg.
func NewSwitchboard(cfg config.MCPConfig) *Switchboard {
	ttl := cfg.ToolCacheTTL
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	s := &Switchboard{
		ttl:      ttl,
		entries:  make(map[string]upstreamEntry, len(cfg.Servers)),
		order:    make([]string, 0, len(cfg.Servers)),
		cache:    make(map[string]cachedTools, len(cfg.Servers)),
		cacheGen: make(map[string]uint64, len(cfg.Servers)),
	}
	for ns, srvCfg := range cfg.Servers {
		if !srvCfg.IsEnabled() {
			continue
		}
		s.entries[ns] = upstreamEntry{cfg: srvCfg, upstream: s.makeUpstream(ns, srvCfg)}
		s.order = append(s.order, ns)
	}
	sort.Strings(s.order)
	return s
}

// SetObserver registers an optional callback notified on every upstream call
// (used by health tracking and webhooks).
func (s *Switchboard) SetObserver(fn func(namespace string, err error)) {
	s.mu.Lock()
	s.observer = fn
	s.mu.Unlock()
}

// UpsertServer adds or replaces a live MCP upstream server at runtime and
// refreshes its tool cache immediately.
func (s *Switchboard) UpsertServer(ctx context.Context, ns string, srvCfg config.MCPServerConfig) error {
	if !srvCfg.IsEnabled() {
		s.RemoveServer(ns)
		return nil
	}
	up := s.makeUpstream(ns, srvCfg)

	s.mu.Lock()
	var old Upstream
	if prev, ok := s.entries[ns]; ok {
		old = prev.upstream
	} else {
		s.order = append(s.order, ns)
		sort.Strings(s.order)
	}
	s.entries[ns] = upstreamEntry{cfg: srvCfg, upstream: up}
	s.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}

	s.invalidateNamespace(ns)

	_, err := s.fetchToolsForNamespace(ctx, ns, true)
	return err
}

// RemoveServer removes a live MCP upstream server and closes its transport.
func (s *Switchboard) RemoveServer(ns string) {
	s.mu.Lock()
	prev, ok := s.entries[ns]
	if ok {
		delete(s.entries, ns)
		filtered := make([]string, 0, len(s.order)-1)
		for _, n := range s.order {
			if n != ns {
				filtered = append(filtered, n)
			}
		}
		s.order = filtered
	}
	s.mu.Unlock()

	if ok && prev.upstream != nil {
		_ = prev.upstream.Close()
	}

	s.invalidateNamespace(ns)
}

// TestServer runs a live tools/list connectivity check against srvCfg using an
// ephemeral upstream client (without mutating the active Switchboard).
func TestServer(ctx context.Context, ns string, srvCfg config.MCPServerConfig) ([]Tool, error) {
	expanded := config.ExpandMCPServerEnv(srvCfg, nil)
	if expanded.Transport == "" {
		if expanded.Command != "" {
			expanded.Transport = "stdio"
		} else {
			expanded.Transport = "http"
		}
	}
	if expanded.TimeoutSeconds <= 0 {
		expanded.TimeoutSeconds = 15
	}
	up := newUpstream(ns, expanded)
	defer up.Close()

	raw, err := up.Call(ctx, "tools/list", json.RawMessage(`{}`))
	if err != nil {
		return nil, err
	}
	var listResp struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		return nil, fmt.Errorf("decode tools/list from %q: %w", ns, err)
	}
	return listResp.Tools, nil
}

// Close shuts down all upstream transports and subprocesses.
func (s *Switchboard) Close() error {
	s.mu.Lock()
	entries := make([]Upstream, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e.upstream)
	}
	s.mu.Unlock()
	for _, u := range entries {
		_ = u.Close()
	}
	return nil
}

// Namespaces returns the sorted list of configured MCP namespaces.
func (s *Switchboard) Namespaces() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.order))
	copy(out, s.order)
	return out
}

func (s *Switchboard) getEntry(ns string) (upstreamEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[ns]
	return e, ok
}

func (s *Switchboard) callUpstream(ctx context.Context, ns, method string, params json.RawMessage) (json.RawMessage, error) {
	s.mu.RLock()
	entry, ok := s.entries[ns]
	obs := s.observer
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown mcp namespace %q", ns)
	}
	res, err := entry.upstream.Call(ctx, method, params)
	// A call the client (or a Waygate shutdown) cancelled says nothing about
	// the upstream's health.
	if obs != nil && (err == nil || !errors.Is(ctx.Err(), context.Canceled)) {
		obs(ns, err)
	}
	return res, err
}

// Refresh invalidates cached tools/list entries and re-fetches from all
// enabled upstreams.
func (s *Switchboard) Refresh(ctx context.Context) map[string]error {
	namespaces := s.Namespaces()
	s.cacheMu.Lock()
	s.cache = make(map[string]cachedTools, len(namespaces))
	for _, ns := range namespaces {
		s.cacheGen[ns]++
	}
	s.cacheMu.Unlock()

	errs := make(map[string]error)
	for _, ns := range namespaces {
		if _, err := s.fetchToolsForNamespace(ctx, ns, true); err != nil {
			errs[ns] = err
		}
	}
	return errs
}

func (s *Switchboard) fetchToolsForNamespace(ctx context.Context, ns string, force bool) ([]Tool, error) {
	s.cacheMu.RLock()
	c, ok := s.cache[ns]
	gen := s.cacheGen[ns]
	s.cacheMu.RUnlock()
	if !force && ok && time.Since(c.fetchedAt) < s.ttl && c.lastErr == "" {
		return c.tools, nil
	}

	raw, err := s.callUpstream(ctx, ns, "tools/list", json.RawMessage(`{}`))
	if err != nil {
		s.cacheMu.Lock()
		if s.cacheGen[ns] == gen {
			prev := s.cache[ns]
			prev.lastErr = err.Error()
			prev.fetchedAt = time.Now()
			s.cache[ns] = prev
		}
		s.cacheMu.Unlock()
		return nil, err
	}

	var listResp struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		return nil, fmt.Errorf("decode tools/list from %q: %w", ns, err)
	}

	s.cacheMu.Lock()
	if s.cacheGen[ns] == gen {
		s.cache[ns] = cachedTools{
			tools:     listResp.Tools,
			fetchedAt: time.Now(),
		}
	}
	s.cacheMu.Unlock()
	return listResp.Tools, nil
}

// HandleJSONRPC processes one JSON-RPC 2.0 request for /mcp.
// If isNotification is true, no JSON-RPC response body should be written.
func (s *Switchboard) HandleJSONRPC(ctx context.Context, raw []byte, vk *config.VirtualKey) (respBytes []byte, isNotification bool) {
	var req JSONRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return marshalRPCError(nil, -32700, "parse error: "+err.Error()), false
	}

	// JSON-RPC notifications omit "id".
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil, true
	}

	handler, ok := rpcMethods[req.Method]
	if !ok {
		return marshalRPCError(req.ID, -32601, "method not found: "+req.Method), false
	}
	return handler(s, ctx, req, vk), false
}

// rpcMethods maps each supported MCP JSON-RPC method to its handler.
var rpcMethods = map[string]func(*Switchboard, context.Context, JSONRPCRequest, *config.VirtualKey) []byte{
	"initialize":     (*Switchboard).rpcInitialize,
	"ping":           (*Switchboard).rpcPing,
	"tools/list":     (*Switchboard).rpcToolsList,
	"tools/call":     (*Switchboard).rpcToolsCall,
	"resources/list": (*Switchboard).rpcResourcesList,
	"resources/read": (*Switchboard).rpcResourcesRead,
	"prompts/list":   (*Switchboard).rpcPromptsList,
	"prompts/get":    (*Switchboard).rpcPromptsGet,
}

// invalidateNamespace drops one namespace's cached tools/list entry and bumps
// its generation so any in-flight fetch started earlier cannot write stale
// schemas back into the cache.
func (s *Switchboard) invalidateNamespace(ns string) {
	s.cacheMu.Lock()
	delete(s.cache, ns)
	s.cacheGen[ns]++
	s.cacheMu.Unlock()
}

// invalidateToolCacheFor drops cached tools/list results for every namespace
// that vk is permitted to access, without disturbing namespaces outside vk's
// scope (waygate-9rq).
func (s *Switchboard) invalidateToolCacheFor(vk *config.VirtualKey) {
	namespaces := s.Namespaces()
	s.cacheMu.Lock()
	for _, ns := range namespaces {
		if NamespaceAllowed(vk, ns) {
			delete(s.cache, ns)
			s.cacheGen[ns]++
		}
	}
	s.cacheMu.Unlock()
}

// rpcInitialize handles the MCP initialize method. A client initializing on /mcp
// is starting a new session, so cached tool lists for namespaces this key may
// access are dropped first: without this, a session that starts while the cache
// is warm would be served another session's cached tools/list and could
// advertise an upstream schema that changed since it was fetched (up to
// tool_cache_ttl stale). Waygate does not push listChanged notifications to
// clients (no server-to-client stream on /mcp), so invalidating on initialize,
// upstream list_changed/session-reset signals, and TTL expiry keeps schemas
// fresh across sessions and restarts.
func (s *Switchboard) rpcInitialize(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	s.invalidateToolCacheFor(vk)
	return marshalRPCResult(req.ID, map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities": map[string]any{
			"tools":     map[string]any{"listChanged": false},
			"resources": map[string]any{"listChanged": false},
			"prompts":   map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":    "waygate",
			"version": "0.1.0",
		},
	})
}

// rpcPing handles the MCP ping method.
func (s *Switchboard) rpcPing(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	return marshalRPCResult(req.ID, map[string]any{})
}

// rpcToolsList handles the MCP tools/list method.
func (s *Switchboard) rpcToolsList(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	tools := make([]Tool, 0)
	for _, ns := range s.Namespaces() {
		if !NamespaceAllowed(vk, ns) {
			continue
		}
		nsTools, err := s.fetchToolsForNamespace(ctx, ns, false)
		if err != nil {
			continue
		}
		for _, t := range nsTools {
			if !ToolAllowed(vk, ns, t.Name) {
				continue
			}
			if vk != nil {
				t.InputSchema = limitToolSchema(t.InputSchema, vk.AllowedToolArgs.For(ns, t.Name))
			}
			t.Name = PrefixName(ns, t.Name)
			tools = append(tools, t)
		}
	}
	return marshalRPCResult(req.ID, map[string]any{"tools": tools})
}

// rpcToolsCall handles the MCP tools/call method.
func (s *Switchboard) rpcToolsCall(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
		return marshalRPCError(req.ID, -32602, "invalid params: tool name is required")
	}
	ns, localName, ok := ParseNamespacedName(params.Name)
	if !ok {
		return marshalRPCError(req.ID, -32602, fmt.Sprintf("tool name %q must be prefixed with <namespace>.<tool> or <namespace>__<tool>", params.Name))
	}
	if !NamespaceAllowed(vk, ns) {
		return marshalRPCError(req.ID, -32003, fmt.Sprintf("namespace %q is not allowed for this virtual key", ns))
	}
	if _, exists := s.getEntry(ns); !exists {
		return marshalRPCError(req.ID, -32602, fmt.Sprintf("unknown mcp namespace %q", ns))
	}
	// Resolve sanitized tool names back to the exact upstream name if cached.
	// An exact upstream name wins; a sanitized name ("a_b") that two upstream
	// tools share ("a.b" and "a_b") is refused rather than guessed. Because an
	// allowed_tools entry cannot tell such tools apart, a key with a tool list
	// may call them only if it is granted the whole namespace.
	if nsTools, err := s.fetchToolsForNamespace(ctx, ns, false); err == nil {
		exact := false
		var shared []string
		for _, t := range nsTools {
			if t.Name == localName {
				exact = true
			}
			if PrefixName(ns, t.Name) == PrefixName(ns, localName) {
				shared = append(shared, t.Name)
			}
		}
		if !exact {
			switch len(shared) {
			case 0:
			case 1:
				localName = shared[0]
			default:
				return marshalRPCError(req.ID, -32602, fmt.Sprintf("tool name %q matches several upstream tools (%s); call it by its exact upstream name", params.Name, strings.Join(shared, ", ")))
			}
		}
		if len(shared) > 1 && !WholeNamespaceAllowed(vk, ns) {
			return marshalRPCError(req.ID, -32003, fmt.Sprintf("tool %q shares its name with another upstream tool, so allowed_tools cannot grant it; grant %s__* instead", PrefixName(ns, localName), ns))
		}
	}
	if !ToolAllowed(vk, ns, localName) {
		return marshalRPCError(req.ID, -32003, fmt.Sprintf("tool %q is not allowed for this virtual key", PrefixName(ns, localName)))
	}
	if vk != nil {
		if err := vk.CheckToolArgs(ns, localName, params.Arguments); err != nil {
			return marshalRPCError(req.ID, -32003, fmt.Sprintf("tool %q: %v", PrefixName(ns, localName), err))
		}
	}
	forwardParams, _ := json.Marshal(map[string]any{
		"name":      localName,
		"arguments": json.RawMessage(defaultJSONObject(params.Arguments)),
	})
	res, err := s.callUpstream(ctx, ns, "tools/call", forwardParams)
	if err != nil {
		return marshalRPCError(req.ID, -32000, err.Error())
	}
	return marshalRawRPCResult(req.ID, normalizeToolResult(res))
}

// rpcResourcesList handles the MCP resources/list method.
func (s *Switchboard) rpcResourcesList(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	resources := make([]Resource, 0)
	for _, ns := range s.Namespaces() {
		if !WholeNamespaceAllowed(vk, ns) {
			continue
		}
		rawRes, err := s.callUpstream(ctx, ns, "resources/list", json.RawMessage(`{}`))
		if err != nil {
			continue
		}
		var lr struct {
			Resources []Resource `json:"resources"`
		}
		if err := json.Unmarshal(rawRes, &lr); err != nil {
			continue
		}
		for _, r := range lr.Resources {
			r.Name = PrefixName(ns, r.Name)
			r.URI = PrefixResourceURI(ns, r.URI)
			resources = append(resources, r)
		}
	}
	return marshalRPCResult(req.ID, map[string]any{"resources": resources})
}

// rpcResourcesRead handles the MCP resources/read method.
func (s *Switchboard) rpcResourcesRead(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.URI == "" {
		return marshalRPCError(req.ID, -32602, "invalid params: uri is required")
	}
	ns, origURI, ok := ParseResourceURI(params.URI)
	if !ok {
		return marshalRPCError(req.ID, -32602, fmt.Sprintf("resource uri %q must use waygate://<namespace>/<uri>", params.URI))
	}
	if !WholeNamespaceAllowed(vk, ns) {
		return marshalRPCError(req.ID, -32003, fmt.Sprintf("namespace %q is not allowed for this virtual key", ns))
	}
	forwardParams, _ := json.Marshal(map[string]any{"uri": origURI})
	res, err := s.callUpstream(ctx, ns, "resources/read", forwardParams)
	if err != nil {
		return marshalRPCError(req.ID, -32000, err.Error())
	}
	return marshalRawRPCResult(req.ID, res)
}

// rpcPromptsList handles the MCP prompts/list method.
func (s *Switchboard) rpcPromptsList(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	prompts := make([]Prompt, 0)
	for _, ns := range s.Namespaces() {
		if !WholeNamespaceAllowed(vk, ns) {
			continue
		}
		rawRes, err := s.callUpstream(ctx, ns, "prompts/list", json.RawMessage(`{}`))
		if err != nil {
			continue
		}
		var lp struct {
			Prompts []Prompt `json:"prompts"`
		}
		if err := json.Unmarshal(rawRes, &lp); err != nil {
			continue
		}
		for _, p := range lp.Prompts {
			p.Name = PrefixName(ns, p.Name)
			prompts = append(prompts, p)
		}
	}
	return marshalRPCResult(req.ID, map[string]any{"prompts": prompts})
}

// rpcPromptsGet handles the MCP prompts/get method.
func (s *Switchboard) rpcPromptsGet(ctx context.Context, req JSONRPCRequest, vk *config.VirtualKey) []byte {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
		return marshalRPCError(req.ID, -32602, "invalid params: prompt name is required")
	}
	ns, localName, ok := ParseNamespacedName(params.Name)
	if !ok {
		return marshalRPCError(req.ID, -32602, fmt.Sprintf("prompt name %q must be prefixed with <namespace>.<prompt> or <namespace>__<prompt>", params.Name))
	}
	if !WholeNamespaceAllowed(vk, ns) {
		return marshalRPCError(req.ID, -32003, fmt.Sprintf("namespace %q is not allowed for this virtual key", ns))
	}
	forward := map[string]any{"name": localName}
	if len(params.Arguments) > 0 {
		forward["arguments"] = json.RawMessage(params.Arguments)
	}
	forwardParams, _ := json.Marshal(forward)
	res, err := s.callUpstream(ctx, ns, "prompts/get", forwardParams)
	if err != nil {
		return marshalRPCError(req.ID, -32000, err.Error())
	}
	return marshalRawRPCResult(req.ID, res)
}

func defaultJSONObject(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
}

func marshalRPCResult(id json.RawMessage, result any) []byte {
	resBytes, err := json.Marshal(result)
	if err != nil {
		return marshalRPCError(id, -32603, "internal marshal error: "+err.Error())
	}
	return marshalRawRPCResult(id, resBytes)
}

func marshalRawRPCResult(id json.RawMessage, raw json.RawMessage) []byte {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	b, _ := json.Marshal(JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  raw,
	})
	return b
}

func marshalRPCError(id json.RawMessage, code int, message string) []byte {
	b, _ := json.Marshal(JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
		},
	})
	return b
}
