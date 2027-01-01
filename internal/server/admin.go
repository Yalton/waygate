package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
)

const adminSessionCookieName = "waygate_admin_session"

func adminCookieValue(adminToken string) string {
	mac := hmac.New(sha256.New, []byte(adminToken))
	mac.Write([]byte("waygate-admin-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) adminToken() string {
	cfg := s.router.Config()
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.Auth.AdminToken)
}

func (s *Server) isAdminAuthenticated(r *http.Request) bool {
	adminTok := s.adminToken()
	if adminTok == "" {
		return false
	}
	if tok := extractAdminToken(r); tok != "" {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(adminTok)) == 1 {
			return true
		}
	}
	if c, err := r.Cookie(adminSessionCookieName); err == nil && c.Value != "" {
		expected := adminCookieValue(adminTok)
		if subtle.ConstantTimeCompare([]byte(c.Value), []byte(expected)) == 1 {
			return true
		}
	}
	return false
}

func extractAdminToken(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get("X-Admin-Token")); h != "" {
		return h
	}
	return extractToken(r)
}

func (s *Server) isClientVirtualKey(token string) bool {
	if token == "" {
		return false
	}
	cfg := s.router.Config()
	if cfg == nil {
		return false
	}
	tb := []byte(token)
	for _, vk := range cfg.Auth.VirtualKeys {
		if subtle.ConstantTimeCompare(tb, []byte(vk.Key)) == 1 {
			return true
		}
	}
	return false
}

// requireAdmin enforces WAYGATE_ADMIN_TOKEN on all /api/v1/admin/* endpoints.
// Client virtual keys receive 403 Forbidden; missing/invalid credentials receive 401.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	adminTok := s.adminToken()
	if adminTok == "" {
		writeOpenAIError(w, http.StatusServiceUnavailable, "admin_disabled", "admin API disabled: set WAYGATE_ADMIN_TOKEN")
		return false
	}
	if s.isAdminAuthenticated(r) {
		return true
	}
	if tok := extractAdminToken(r); s.isClientVirtualKey(tok) {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", "client virtual keys cannot access admin API")
		return false
	}
	writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "valid WAYGATE_ADMIN_TOKEN required")
	return false
}

func (s *Server) registerAdminRoutes() {
	s.mux.HandleFunc("POST /ui/login", s.handleUILogin)
	s.mux.HandleFunc("POST /ui/logout", s.handleUILogout)

	s.mux.HandleFunc("GET /api/v1/admin/mcp", s.handleAdminListMCP)
	s.mux.HandleFunc("GET /api/v1/admin/mcp/{namespace}", s.handleAdminGetMCP)
	s.mux.HandleFunc("PUT /api/v1/admin/mcp/{namespace}", s.handleAdminPutMCP)
	s.mux.HandleFunc("DELETE /api/v1/admin/mcp/{namespace}", s.handleAdminDeleteMCP)
	s.mux.HandleFunc("POST /api/v1/admin/mcp/{namespace}/test", s.handleAdminTestMCP)

	s.mux.HandleFunc("GET /api/v1/admin/roles", s.handleAdminListRoles)
	s.mux.HandleFunc("GET /api/v1/admin/roles/{role}", s.handleAdminGetRole)
	s.mux.HandleFunc("PUT /api/v1/admin/roles/{role}", s.handleAdminPutRole)
	s.mux.HandleFunc("DELETE /api/v1/admin/roles/{role}", s.handleAdminDeleteRole)

	s.mux.HandleFunc("GET /api/v1/admin/providers", s.handleAdminListProviders)
	s.mux.HandleFunc("GET /api/v1/admin/providers/{provider}", s.handleAdminGetProvider)
	s.mux.HandleFunc("PUT /api/v1/admin/providers/{provider}", s.handleAdminPutProvider)
	s.mux.HandleFunc("DELETE /api/v1/admin/providers/{provider}", s.handleAdminDeleteProvider)

	s.registerAdminKeyRoutes()
	s.registerBudgetAdminRoutes()
}

func (s *Server) registerBudgetAdminRoutes() {
	s.mux.HandleFunc("GET /api/v1/admin/budget/scopes", s.handleAdminListBudgetScopes)
	s.mux.HandleFunc("GET /api/v1/admin/budget/scopes/{scope}", s.handleAdminGetBudgetScope)
	s.mux.HandleFunc("PUT /api/v1/admin/budget/scopes/{scope}", s.handleAdminPutBudgetScope)
	s.mux.HandleFunc("DELETE /api/v1/admin/budget/scopes/{scope}", s.handleAdminDeleteBudgetScope)
	s.mux.HandleFunc("GET /api/v1/admin/budget/entries", s.handleAdminListBudgetEntries)
	s.mux.HandleFunc("GET /api/v1/admin/budget/entries/{id}", s.handleAdminGetBudgetEntry)
	s.mux.HandleFunc("POST /api/v1/admin/budget/entries/{id}/resolve", s.handleAdminResolveBudgetEntry)
	s.mux.HandleFunc("GET /api/v1/admin/budget/holds", s.handleAdminBudgetHolds)
	s.mux.HandleFunc("GET /api/v1/admin/budget/denials", s.handleAdminBudgetDenials)
}

func (s *Server) handleUILogin(w http.ResponseWriter, r *http.Request) {
	adminTok := s.adminToken()
	if adminTok == "" {
		writeOpenAIError(w, http.StatusServiceUnavailable, "admin_disabled", "WAYGATE_ADMIN_TOKEN is not configured")
		return
	}

	var token string
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json")
			return
		}
		token = strings.TrimSpace(body.Token)
	} else {
		_ = r.ParseForm()
		token = strings.TrimSpace(r.FormValue("token"))
	}

	if subtle.ConstantTimeCompare([]byte(token), []byte(adminTok)) != 1 {
		if s.isClientVirtualKey(token) {
			writeOpenAIError(w, http.StatusForbidden, "permission_error", "client virtual keys cannot sign into admin UI")
			return
		}
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid admin token")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    adminCookieValue(adminTok),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   86400 * 7,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUILogout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- MCP Admin CRUD ---

func (s *Server) handleAdminListMCP(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	cfg := s.effectiveConfig()
	names := make([]string, 0, len(cfg.MCP.Servers))
	for ns := range cfg.MCP.Servers {
		names = append(names, ns)
	}
	sort.Strings(names)

	out := make(map[string]config.MCPServerConfig, len(names))
	for _, ns := range names {
		out[ns] = config.RedactMCPServer(cfg.MCP.Servers[ns])
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out})
}

func (s *Server) handleAdminGetMCP(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	ns := r.PathValue("namespace")
	cfg := s.effectiveConfig()
	srv, ok := cfg.MCP.Servers[ns]
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("mcp server %q not found", ns))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"namespace": ns,
		"server":    config.RedactMCPServer(srv),
	})
}

func (s *Server) handleAdminPutMCP(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	ns := r.PathValue("namespace")
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var srv config.MCPServerConfig
	if err := json.Unmarshal(body, &srv); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
		return
	}

	eff, err := s.store.PutMCPServer(ns, srv)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	effectiveSrv := eff.MCP.Servers[ns]
	var refreshErr string
	if s.switchboard != nil {
		if err := s.switchboard.UpsertServer(r.Context(), ns, effectiveSrv); err != nil {
			refreshErr = err.Error()
		}
	}
	if s.health != nil {
		if effectiveSrv.IsEnabled() {
			s.health.Register("mcp", ns, effectiveSrv.HealthURL)
		} else {
			s.health.Unregister("mcp", ns)
		}
	}

	resp := map[string]any{
		"namespace": ns,
		"server":    config.RedactMCPServer(effectiveSrv),
	}
	if refreshErr != "" {
		resp["warning"] = refreshErr
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminDeleteMCP(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	ns := r.PathValue("namespace")
	if _, err := s.store.DeleteMCPServer(ns); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	if s.switchboard != nil {
		s.switchboard.RemoveServer(ns)
	}
	if s.health != nil {
		s.health.Unregister("mcp", ns)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": ns})
}

func (s *Server) handleAdminTestMCP(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	ns := r.PathValue("namespace")
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	var target config.MCPServerConfig
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &target); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
			return
		}
		// If testing an existing server with redacted secret headers, resolve from effective config.
		if existing, ok := s.effectiveConfig().MCP.Servers[ns]; ok {
			for k, v := range target.Headers {
				if v == config.RedactedSecret {
					if prev, has := existing.Headers[k]; has {
						target.Headers[k] = prev
					}
				}
			}
			for k, v := range target.Env {
				if v == config.RedactedSecret {
					if prev, has := existing.Env[k]; has {
						target.Env[k] = prev
					}
				}
			}
		}
	} else {
		existing, ok := s.effectiveConfig().MCP.Servers[ns]
		if !ok {
			writeOpenAIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("mcp server %q not found", ns))
			return
		}
		target = existing
	}

	tools, err := mcp.TestServer(r.Context(), ns, target)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         false,
			"namespace":  ns,
			"tool_count": 0,
			"tools":      []string{},
			"error":      err.Error(),
		})
		return
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, mcp.PrefixName(ns, t.Name))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"namespace":  ns,
		"tool_count": len(names),
		"tools":      names,
	})
}

// --- Roles Admin CRUD ---

func (s *Server) handleAdminListRoles(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	cfg := s.effectiveConfig()
	writeJSON(w, http.StatusOK, map[string]any{"roles": cfg.Roles})
}

func (s *Server) handleAdminGetRole(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	name := r.PathValue("role")
	role, ok := s.effectiveConfig().Roles[name]
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("role %q not found", name))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name,
		"role": role,
	})
}

func (s *Server) handleAdminPutRole(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := r.PathValue("role")
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var role config.RoleConfig
	if err := json.Unmarshal(body, &role); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
		return
	}

	eff, err := s.store.PutRole(name, role)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name,
		"role": eff.Roles[name],
	})
}

func (s *Server) handleAdminDeleteRole(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := r.PathValue("role")
	eff, err := s.store.DeleteRole(name)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

// --- Providers Admin CRUD ---

func (s *Server) handleAdminListProviders(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	cfg := s.effectiveConfig()
	out := make(map[string]config.ProviderConfig, len(cfg.Providers))
	for name, p := range cfg.Providers {
		out[name] = config.RedactProvider(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func (s *Server) handleAdminGetProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	name := r.PathValue("provider")
	p, ok := s.effectiveConfig().Providers[name]
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("provider %q not found", name))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":     name,
		"provider": config.RedactProvider(p),
	})
}

func (s *Server) handleAdminPutProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := r.PathValue("provider")
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var p config.ProviderConfig
	if err := json.Unmarshal(body, &p); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
		return
	}

	eff, err := s.store.PutProvider(name, p)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	effectiveP := eff.Providers[name]
	if s.health != nil {
		s.health.Register("provider", name, effectiveP.HealthURL)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":     name,
		"provider": config.RedactProvider(effectiveP),
	})
}

func (s *Server) handleAdminDeleteProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := r.PathValue("provider")
	eff, err := s.store.DeleteProvider(name)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	if s.health != nil {
		s.health.Unregister("provider", name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

func (s *Server) effectiveConfig() *config.Config {
	if s.store != nil {
		return s.store.EffectiveConfig()
	}
	return s.router.Config()
}
