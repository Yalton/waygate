package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
	"github.com/waygate-ai/waygate/internal/ui"
)

const maxRequestBodyBytes = 16 << 20 // 16 MiB

// Option customizes a Server instance.
type Option func(*Server)

// WithSwitchboard attaches a unified MCP Switchboard to the Server.
func WithSwitchboard(sb *mcp.Switchboard) Option {
	return func(s *Server) {
		s.switchboard = sb
	}
}

// WithHealthTracker attaches an upstream health Tracker to the Server.
func WithHealthTracker(t *health.Tracker) Option {
	return func(s *Server) {
		s.health = t
	}
}

// WithStateStore attaches a persistent State Store for live admin mutations.
func WithStateStore(st *state.Store) Option {
	return func(s *Server) {
		s.store = st
	}
}

// Server exposes Waygate's HTTP endpoints (/healthz, /readyz, /v1/*, /mcp, /api/v1/catalog, /api/v1/admin/*, /ui).
type Server struct {
	router      *router.Router
	switchboard *mcp.Switchboard
	health      *health.Tracker
	store       *state.Store
	mux         *http.ServeMux
}

// New constructs a Server backed by r and optional components.
func New(r *router.Router, opts ...Option) *Server {
	s := &Server{
		router: r,
		mux:    http.NewServeMux(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	s.registerRoutes()
	return s
}

// Handler returns the root http.Handler for the server.
func (s *Server) Handler() http.Handler {
	return withRequestID(s.mux)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.Handle("GET /favicon.ico", ui.StaticHandler("favicon.ico"))
	s.mux.Handle("GET /ui/logo.png", ui.StaticHandler("logo.png"))
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("POST /v1/messages", s.handleMessages)
	s.mux.HandleFunc("POST /v1/embeddings", s.handleEmbeddings)
	s.mux.HandleFunc("GET /v1/budget/receipts", s.handleBudgetReceipts)
	s.mux.HandleFunc("GET /v1/budget/receipts/{id}", s.handleBudgetReceipt)
	s.mux.HandleFunc("POST /mcp", s.handleMCP)
	s.mux.HandleFunc("DELETE /mcp", s.handleMCPDelete)
	s.mux.HandleFunc("GET /api/v1/catalog", s.handleCatalog)
	s.mux.HandleFunc("POST /api/v1/catalog/refresh", s.handleCatalogRefresh)
	s.registerAdminRoutes()
	dp := ui.DataProvider{
		ConfigFunc:   s.effectiveConfig,
		Switchboard:  s.switchboard,
		Health:       s.health,
		AdminEnabled: func() bool { return s.adminToken() != "" },
		IsAdmin:      s.isAdminAuthenticated,
	}
	if s.store != nil {
		dp.Keys = s.store.KeyViews
	}
	s.mux.Handle("GET /ui", ui.Handler(dp))
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.router == nil || !s.router.Ready() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready",
		})
		return
	}
	cfg := s.router.Config()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ready",
		"providers": len(cfg.Providers),
		"roles":     len(cfg.Roles),
	})
}

func (s *Server) authenticate(r *http.Request) (*config.VirtualKey, bool) {
	keys := s.router.Config().Auth.VirtualKeys
	if len(keys) == 0 {
		return nil, true
	}
	token := extractToken(r)
	if token == "" {
		return nil, false
	}
	tokenBytes := []byte(token)
	for i := range keys {
		if keys[i].Matches(tokenBytes) {
			return &keys[i], true
		}
	}
	return nil, false
}

func extractToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	if apiKey := r.Header.Get("x-api-key"); apiKey != "" {
		return strings.TrimSpace(apiKey)
	}
	return ""
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	if vk != nil && vk.ListOnly {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", fmt.Sprintf("virtual key %q is list-only and may not use models", vk.Name))
		return
	}
	var allowFn func(string) bool
	if vk != nil {
		allowFn = vk.AllowsRole
	}
	writeJSON(w, http.StatusOK, s.router.ListModels(allowFn))
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	model, stream, err := peekModelAndStream(body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if vk != nil && !vk.AllowsRole(model) {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", fmt.Sprintf("virtual key %q is not allowed to use role %q", vk.Name, model))
		return
	}
	ctx, sink := withBudgetRequest(r, vk)

	if stream {
		ch, bErr, err := s.router.ChatCompletionStream(ctx, body, r.Header)
		applyBudgetHeaders(w, sink, s.router.Budget())
		if err != nil {
			writeRouterErr(w, err, false)
			return
		}
		if bErr != nil {
			writeBifrostErr(ctx, w, bErr, false)
			return
		}
		streamOpenAIChat(ctx, w, ch)
		return
	}

	resp, bErr, err := s.router.ChatCompletion(ctx, body, r.Header)
	applyBudgetHeaders(w, sink, s.router.Budget())
	if err != nil {
		writeRouterErr(w, err, false)
		return
	}
	if bErr != nil {
		writeBifrostErr(ctx, w, bErr, false)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing api key")
		return
	}
	body, err := readLimitedBody(r)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	model, stream, err := peekModelAndStream(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if vk != nil && !vk.AllowsRole(model) {
		writeAnthropicError(w, http.StatusForbidden, "permission_error", fmt.Sprintf("virtual key %q is not allowed to use role %q", vk.Name, model))
		return
	}
	ctx, sink := withBudgetRequest(r, vk)

	if stream {
		ch, bErr, err := s.router.MessagesStream(ctx, body, r.Header)
		applyBudgetHeaders(w, sink, s.router.Budget())
		if err != nil {
			writeRouterErr(w, err, true)
			return
		}
		if bErr != nil {
			writeBifrostErr(ctx, w, bErr, true)
			return
		}
		streamAnthropicMessages(ctx, w, ch)
		return
	}

	resp, bErr, err := s.router.Messages(ctx, body, r.Header)
	applyBudgetHeaders(w, sink, s.router.Budget())
	if err != nil {
		writeRouterErr(w, err, true)
		return
	}
	if bErr != nil {
		writeBifrostErr(ctx, w, bErr, true)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	model, _, err := peekModelAndStream(body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if vk != nil && !vk.AllowsRole(model) {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", fmt.Sprintf("virtual key %q is not allowed to use role %q", vk.Name, model))
		return
	}

	ctx, sink := withBudgetRequest(r, vk)
	resp, bErr, err := s.router.Embeddings(ctx, body, r.Header)
	applyBudgetHeaders(w, sink, s.router.Budget())
	if err != nil {
		writeRouterErr(w, err, false)
		return
	}
	if bErr != nil {
		writeBifrostErr(ctx, w, bErr, false)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	if s.switchboard == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "mcp switchboard is not configured")
		return
	}
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	respBytes, isNotif := s.switchboard.HandleJSONRPC(r.Context(), body, vk)
	if isNotif {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func (s *Server) handleMCPDelete(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	refresh := r.URL.Query().Get("refresh") == "true" || r.URL.Query().Get("refresh") == "1"
	s.writeCatalogResponse(w, r, vk, refresh)
}

func (s *Server) handleCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	s.writeCatalogResponse(w, r, vk, true)
}

func (s *Server) writeCatalogResponse(w http.ResponseWriter, r *http.Request, vk *config.VirtualKey, refresh bool) {
	var allowRole func(string) bool
	if vk != nil {
		allowRole = vk.AllowsRole
	}
	models := s.router.ListModels(allowRole)
	var mcpCatalog []mcp.NamespaceCatalog
	if s.switchboard != nil {
		mcpCatalog = s.switchboard.Catalog(r.Context(), vk, refresh)
	} else {
		mcpCatalog = []mcp.NamespaceCatalog{}
	}
	healthSnap := []health.UpstreamStatus{}
	if s.health != nil {
		providers := reachableProviders(s.router.Config(), vk)
		for _, st := range s.health.Snapshot() {
			// A key sees health only for the MCP namespaces it may call and
			// the providers its roles may route to.
			if vk != nil && st.Kind == "mcp" && !vk.AllowsNamespace(st.Name) {
				continue
			}
			if providers != nil && st.Kind == "provider" && !providers[st.Name] {
				continue
			}
			healthSnap = append(healthSnap, st)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models":         models.Data,
		"mcp_namespaces": mcpCatalog,
		"health":         healthSnap,
	})
}

func streamOpenAIChat(ctx context.Context, w http.ResponseWriter, ch chan *schemas.BifrostStreamChunk) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	finished := false
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			if cutShort(ctx, finished) {
				break
			}
			errPayload, _ := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": chunk.BifrostError.GetErrorString(),
					"type":    "upstream_error",
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", errPayload)
			if flusher != nil {
				flusher.Flush()
			}
			break
		}
		if chunk.BifrostChatResponse != nil {
			finished = finished || hasFinish(chunk.BifrostChatResponse)
			b, err := json.Marshal(chunk.BifrostChatResponse)
			if err == nil {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}
	if cutShort(ctx, finished) {
		// Not a normal end: tell the client to retry rather than sending
		// [DONE] after a cut-short answer.
		writeStreamEvent(w, openAIShutdownEvent)
		return
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func streamAnthropicMessages(ctx context.Context, w http.ResponseWriter, ch chan *schemas.BifrostStreamChunk) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	finished := false
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			if cutShort(ctx, finished) {
				break
			}
			_, _ = io.WriteString(w, anthropic.ToAnthropicChatStreamError(chunk.BifrostError))
			if flusher != nil {
				flusher.Flush()
			}
			break
		}
		if chunk.BifrostChatResponse != nil {
			finished = finished || hasFinish(chunk.BifrostChatResponse)
			if sse := anthropic.ToAnthropicChatStreamResponse(chunk.BifrostChatResponse); sse != "" {
				_, _ = io.WriteString(w, sse)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}
	if cutShort(ctx, finished) {
		writeStreamEvent(w, anthropicShutdownEvent)
	}
}

func readLimitedBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("empty request body")
	}
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if len(data) > maxRequestBodyBytes {
		return nil, errors.New("request body exceeds limit")
	}
	return data, nil
}

func peekModelAndStream(body []byte) (string, bool, error) {
	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &peek); err != nil {
		return "", false, fmt.Errorf("invalid json: %w", err)
	}
	if strings.TrimSpace(peek.Model) == "" {
		return "", false, errors.New("model field is required")
	}
	return peek.Model, peek.Stream, nil
}

func writeRouterErr(w http.ResponseWriter, err error, isAnthropic bool) {
	if d, ok := router.IsBudgetDenial(err); ok {
		writeBudgetDenial(w, d, isAnthropic)
		return
	}
	status := http.StatusBadRequest
	errType := "invalid_request_error"
	if errors.Is(err, router.ErrUnknownRole) {
		status = http.StatusNotFound
		errType = "not_found_error"
	}
	if isAnthropic {
		writeAnthropicError(w, status, errType, err.Error())
		return
	}
	writeOpenAIError(w, status, errType, err.Error())
}

func writeBifrostErr(ctx context.Context, w http.ResponseWriter, bErr *schemas.BifrostError, isAnthropic bool) {
	if shuttingDown(ctx) {
		writeShutdownError(w, isAnthropic)
		return
	}
	status := http.StatusBadGateway
	if bErr.StatusCode != nil && *bErr.StatusCode >= 400 && *bErr.StatusCode < 600 {
		status = *bErr.StatusCode
	}
	msg := bErr.GetErrorString()
	if msg == "" {
		msg = "upstream provider error"
	}
	if isAnthropic {
		writeAnthropicError(w, status, "api_error", msg)
		return
	}
	writeOpenAIError(w, status, "upstream_error", msg)
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": msg,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// reachableProviders returns the providers that a role the key may use can
// route to, as primary or as an enabled fallback. It returns nil, meaning
// every provider, when there is no key or the key may use every role.
func reachableProviders(cfg *config.Config, vk *config.VirtualKey) map[string]bool {
	if vk == nil || len(vk.AllowedRoles) == 0 {
		return nil
	}
	for _, r := range vk.AllowedRoles {
		if r == "*" {
			return nil
		}
	}
	out := map[string]bool{}
	if cfg == nil {
		return out
	}
	for name, role := range cfg.Roles {
		if !vk.AllowsRole(name) {
			continue
		}
		out[role.Provider] = true
		if role.AllowFallbackEnabled() {
			for _, fb := range role.Fallbacks {
				out[fb.Provider] = true
			}
		}
	}
	return out
}
