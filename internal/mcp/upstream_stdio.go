package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// StdioUpstream manages a local MCP subprocess communicating via
// newline-delimited JSON-RPC 2.0 over stdin/stdout.
type StdioUpstream struct {
	namespace string
	cfg       config.MCPServerConfig

	nextID atomic.Int64

	startMu        sync.Mutex
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	writeMu        sync.Mutex
	started        bool
	closed         bool
	caps           Capabilities
	onToolsChanged func()

	pendingMu sync.Mutex
	pending   map[int64]chan JSONRPCResponse
}

// NewStdioUpstream prepares a managed stdio MCP subprocess upstream.
// The subprocess is started lazily on the first Call.
func NewStdioUpstream(namespace string, cfg config.MCPServerConfig) *StdioUpstream {
	return &StdioUpstream{
		namespace: namespace,
		cfg:       cfg,
		pending:   make(map[int64]chan JSONRPCResponse),
	}
}

func (u *StdioUpstream) Namespace() string { return u.namespace }
func (u *StdioUpstream) Transport() string { return "stdio" }

func (u *StdioUpstream) setToolsChangedHandler(fn func()) {
	u.startMu.Lock()
	u.onToolsChanged = fn
	u.startMu.Unlock()
}

func (u *StdioUpstream) notifyToolsChanged() {
	u.startMu.Lock()
	fn := u.onToolsChanged
	u.startMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (u *StdioUpstream) Close() error {
	u.startMu.Lock()
	defer u.startMu.Unlock()
	u.closed = true
	if u.stdin != nil {
		_ = u.stdin.Close()
	}
	if u.cmd != nil && u.cmd.Process != nil {
		_ = u.cmd.Process.Kill()
		_, _ = u.cmd.Process.Wait()
	}
	u.failAllPending(errors.New("stdio upstream closed"))
	return nil
}

func (u *StdioUpstream) ensureStarted(ctx context.Context) error {
	u.startMu.Lock()
	if u.started {
		u.startMu.Unlock()
		return nil
	}
	if u.closed {
		u.startMu.Unlock()
		return errors.New("stdio upstream closed")
	}

	cmd := exec.Command(u.cfg.Command, u.cfg.Args...)
	cmd.Env = config.StdioProcessEnv(nil, u.cfg.Env)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		u.startMu.Unlock()
		return fmt.Errorf("mcp stdio %q stdin pipe: %w", u.namespace, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		u.startMu.Unlock()
		return fmt.Errorf("mcp stdio %q stdout pipe: %w", u.namespace, err)
	}
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		u.startMu.Unlock()
		return fmt.Errorf("mcp stdio %q start: %w", u.namespace, err)
	}

	u.cmd = cmd
	u.stdin = stdin
	u.started = true
	go u.readLoop(stdout)
	u.startMu.Unlock()

	initParams, _ := json.Marshal(map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "waygate",
			"version": "0.1.0",
		},
	})
	res, err := u.callRaw(ctx, "initialize", initParams)
	if err != nil {
		return fmt.Errorf("mcp stdio %q initialize: %w", u.namespace, err)
	}
	u.startMu.Lock()
	u.caps = parseCapabilities(res)
	u.startMu.Unlock()
	_ = u.writeLine(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
		"params":  map[string]any{},
	})
	return nil
}

// Capabilities starts the subprocess if needed and returns what it declared.
func (u *StdioUpstream) Capabilities(ctx context.Context) (Capabilities, error) {
	if err := u.ensureStarted(ctx); err != nil {
		return Capabilities{}, err
	}
	return u.KnownCapabilities(), nil
}

// KnownCapabilities returns the last declared capabilities without any I/O.
func (u *StdioUpstream) KnownCapabilities() Capabilities {
	u.startMu.Lock()
	defer u.startMu.Unlock()
	return u.caps
}

func (u *StdioUpstream) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxUpstreamMessageBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method,omitempty"`
			Result  json.RawMessage `json:"result,omitempty"`
			Error   *JSONRPCError   `json:"error,omitempty"`
		}
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if len(msg.ID) == 0 || string(msg.ID) == "null" {
			if msg.Method == "notifications/tools/list_changed" {
				u.notifyToolsChanged()
			}
			continue
		}
		var id int64
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			continue
		}
		resp := JSONRPCResponse{
			JSONRPC: msg.JSONRPC,
			ID:      msg.ID,
			Result:  msg.Result,
			Error:   msg.Error,
		}
		u.pendingMu.Lock()
		ch, ok := u.pending[id]
		if ok {
			delete(u.pending, id)
		}
		u.pendingMu.Unlock()
		if ok {
			ch <- resp
		}
	}
	u.startMu.Lock()
	u.started = false
	closed := u.closed
	fn := u.onToolsChanged
	u.startMu.Unlock()
	if !closed && fn != nil {
		fn()
	}
	u.failAllPending(errors.New("stdio subprocess exited"))
}

func (u *StdioUpstream) failAllPending(err error) {
	u.pendingMu.Lock()
	defer u.pendingMu.Unlock()
	for id, ch := range u.pending {
		ch <- JSONRPCResponse{
			JSONRPC: "2.0",
			Error:   &JSONRPCError{Code: -32000, Message: err.Error(), local: true},
		}
		delete(u.pending, id)
	}
}

func (u *StdioUpstream) writeLine(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	if u.stdin == nil {
		return errors.New("stdio stdin not open")
	}
	_, err = u.stdin.Write(b)
	return err
}

func (u *StdioUpstream) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if err := u.ensureStarted(ctx); err != nil {
		return nil, err
	}
	return u.callRaw(ctx, method, params)
}

func (u *StdioUpstream) callRaw(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	timeout := time.Duration(u.cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	id := u.nextID.Add(1)
	ch := make(chan JSONRPCResponse, 1)

	u.pendingMu.Lock()
	u.pending[id] = ch
	u.pendingMu.Unlock()

	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if len(params) > 0 {
		reqObj["params"] = json.RawMessage(params)
	}
	if err := u.writeLine(reqObj); err != nil {
		u.pendingMu.Lock()
		delete(u.pending, id)
		u.pendingMu.Unlock()
		return nil, fmt.Errorf("mcp stdio %q write: %w", u.namespace, err)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			rpcErr := &rpcError{source: fmt.Sprintf("mcp stdio %q", u.namespace), code: resp.Error.Code, message: resp.Error.Message, local: resp.Error.local}
			return nil, rpcErr
		}
		return resp.Result, nil
	case <-callCtx.Done():
		u.pendingMu.Lock()
		delete(u.pending, id)
		u.pendingMu.Unlock()
		return nil, fmt.Errorf("mcp stdio %q %s: %w", u.namespace, method, callCtx.Err())
	}
}
