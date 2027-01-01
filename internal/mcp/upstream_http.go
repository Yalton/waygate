package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

const mcpProtocolVersion = "2025-03-26"

// HTTPUpstream connects to an upstream Streamable HTTP MCP server over a
// persistent HTTP keep-alive connection pool.
type HTTPUpstream struct {
	namespace string
	cfg       config.MCPServerConfig
	client    *http.Client
	transport *http.Transport

	nextID atomic.Int64
	// caps is read without mu, which is held during a slow initialize.
	caps atomic.Pointer[Capabilities]

	mu             sync.Mutex
	sessionID      string
	inited         bool
	capsAt         time.Time
	onToolsChanged func()
}

// NewHTTPUpstream constructs a pooled Streamable HTTP MCP upstream client.
func NewHTTPUpstream(namespace string, cfg config.MCPServerConfig) *HTTPUpstream {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &HTTPUpstream{
		namespace: namespace,
		cfg:       cfg,
		transport: transport,
		client: &http.Client{
			Transport: transport,
			Timeout:   timeout,
		},
	}
}

func (u *HTTPUpstream) Namespace() string { return u.namespace }
func (u *HTTPUpstream) Transport() string { return "http" }

func (u *HTTPUpstream) Close() error {
	u.transport.CloseIdleConnections()
	return nil
}

func (u *HTTPUpstream) setToolsChangedHandler(fn func()) {
	u.mu.Lock()
	u.onToolsChanged = fn
	u.mu.Unlock()
}

func (u *HTTPUpstream) notifyToolsChanged(holdsLock bool) {
	var fn func()
	if holdsLock {
		fn = u.onToolsChanged
	} else {
		u.mu.Lock()
		fn = u.onToolsChanged
		u.mu.Unlock()
	}
	if fn != nil {
		fn()
	}
}

// Call executes a JSON-RPC method against the upstream Streamable HTTP server,
// performing lazy MCP session initialization on first use.
func (u *HTTPUpstream) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if err := u.ensureInitialized(ctx); err != nil {
		return nil, err
	}

	res, status, err := u.sendRPC(ctx, method, params, true)
	if err != nil && status == http.StatusNotFound {
		// Upstream session expired (e.g., upstream server restarted); reset,
		// drop any cached tool list, and re-initialize once.
		u.resetSession()
		if method != "tools/list" {
			u.notifyToolsChanged(false)
		}
		if initErr := u.ensureInitialized(ctx); initErr != nil {
			return nil, initErr
		}
		res, _, err = u.sendRPC(ctx, method, params, true)
	}
	return res, err
}

// capabilityTTL is how long a sessionless upstream's declared capabilities are
// trusted. Such a server gives no sign when it restarts with new features; one
// with sessions answers 404 and is initialized again.
const capabilityTTL = 10 * time.Minute

// Capabilities initializes the upstream if needed and returns what it declared.
func (u *HTTPUpstream) Capabilities(ctx context.Context) (Capabilities, error) {
	u.mu.Lock()
	if u.inited && u.sessionID == "" && time.Since(u.capsAt) > capabilityTTL {
		u.inited = false
	}
	u.mu.Unlock()
	if err := u.ensureInitialized(ctx); err != nil {
		return Capabilities{}, err
	}
	return u.KnownCapabilities(), nil
}

// KnownCapabilities returns the last declared capabilities without any I/O.
func (u *HTTPUpstream) KnownCapabilities() Capabilities {
	if caps := u.caps.Load(); caps != nil {
		return *caps
	}
	return Capabilities{}
}

func (u *HTTPUpstream) resetSession() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sessionID = ""
	u.inited = false
}

func (u *HTTPUpstream) ensureInitialized(ctx context.Context) error {
	u.mu.Lock()
	if u.inited {
		u.mu.Unlock()
		return nil
	}
	u.mu.Unlock()

	initParams, _ := json.Marshal(map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "waygate",
			"version": "0.1.0",
		},
	})

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.inited {
		return nil
	}

	res, _, err := u.sendRPCLocked(ctx, "initialize", initParams, true)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	caps := parseCapabilities(res)
	u.caps.Store(&caps)
	u.capsAt = time.Now()
	// Best-effort notifications/initialized (some servers return 202/204).
	_, _, _ = u.sendRPCLocked(ctx, "notifications/initialized", json.RawMessage(`{}`), false)
	u.inited = true
	return nil
}

func (u *HTTPUpstream) sendRPC(ctx context.Context, method string, params json.RawMessage, expectResponse bool) (json.RawMessage, int, error) {
	u.mu.Lock()
	sid := u.sessionID
	u.mu.Unlock()
	return u.doHTTP(ctx, sid, method, params, expectResponse, false)
}

func (u *HTTPUpstream) sendRPCLocked(ctx context.Context, method string, params json.RawMessage, expectResponse bool) (json.RawMessage, int, error) {
	return u.doHTTP(ctx, u.sessionID, method, params, expectResponse, true)
}

func (u *HTTPUpstream) doHTTP(ctx context.Context, sid, method string, params json.RawMessage, expectResponse, holdsLock bool) (json.RawMessage, int, error) {
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	var idVal int64
	if expectResponse {
		idVal = u.nextID.Add(1)
		reqObj["id"] = idVal
	}
	if len(params) > 0 {
		reqObj["params"] = json.RawMessage(params)
	}
	payload, err := json.Marshal(reqObj)
	if err != nil {
		return nil, 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.cfg.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		httpReq.Header.Set("Mcp-Session-Id", sid)
	}
	for k, v := range u.cfg.Headers {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}
	if h := u.cfg.CallerHeader; h != "" && onBehalfOfCaller[method] {
		if name := callerFrom(ctx); name != "" {
			httpReq.Header.Set(h, name)
		}
	}

	resp, err := u.client.Do(httpReq)
	if err != nil {
		return nil, 0, fmt.Errorf("mcp upstream %q post: %w", u.namespace, err)
	}
	defer resp.Body.Close()

	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		if holdsLock {
			u.sessionID = newSID
		} else {
			u.mu.Lock()
			u.sessionID = newSID
			u.mu.Unlock()
		}
	}

	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, resp.StatusCode, nil
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, resp.StatusCode, &httpStatusError{namespace: u.namespace, status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	if !expectResponse {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, resp.StatusCode, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var rpcResp JSONRPCResponse
	if strings.Contains(ct, "text/event-stream") {
		var toolsChanged bool
		parsed, err := readSSEResponseWithNotify(resp.Body, idVal, func(m string) {
			if m == "notifications/tools/list_changed" {
				toolsChanged = true
			}
		})
		if toolsChanged {
			u.notifyToolsChanged(holdsLock)
		}
		if err != nil {
			return nil, resp.StatusCode, fmt.Errorf("mcp upstream %q sse parse: %w", u.namespace, err)
		}
		rpcResp = *parsed
	} else {
		if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
			return nil, resp.StatusCode, fmt.Errorf("mcp upstream %q decode response: %w", u.namespace, err)
		}
	}

	if rpcResp.Error != nil {
		return nil, resp.StatusCode, &rpcError{source: fmt.Sprintf("mcp upstream %q", u.namespace), code: rpcResp.Error.Code, message: rpcResp.Error.Message}
	}
	return rpcResp.Result, resp.StatusCode, nil
}

// maxUpstreamMessageBytes caps one JSON-RPC message (one SSE data line or one stdio
// line) read from an upstream. mlbox returns generated audio inline: a 300 s song is
// about 19 MB of base64, so 4 MiB was too small.
const maxUpstreamMessageBytes = 64 << 20

func readSSEResponse(r io.Reader, wantID int64) (*JSONRPCResponse, error) {
	return readSSEResponseWithNotify(r, wantID, nil)
}

func readSSEResponseWithNotify(r io.Reader, wantID int64, onNotify func(method string)) (*JSONRPCResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxUpstreamMessageBytes)
	var last *JSONRPCResponse
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method,omitempty"`
			Result  json.RawMessage `json:"result,omitempty"`
			Error   *JSONRPCError   `json:"error,omitempty"`
		}
		if err := json.Unmarshal([]byte(data), &msg); err != nil {
			continue
		}
		if len(msg.ID) == 0 || string(msg.ID) == "null" {
			if msg.Method != "" && onNotify != nil {
				onNotify(msg.Method)
			}
			continue
		}
		rpcMsg := JSONRPCResponse{
			JSONRPC: msg.JSONRPC,
			ID:      msg.ID,
			Result:  msg.Result,
			Error:   msg.Error,
		}
		var gotID int64
		if err := json.Unmarshal(msg.ID, &gotID); err == nil && gotID == wantID {
			return &rpcMsg, nil
		}
		last = &rpcMsg
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if last != nil {
		return last, nil
	}
	return nil, errors.New("no json-rpc response found in event stream")
}
