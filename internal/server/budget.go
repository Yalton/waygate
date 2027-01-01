package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/waygate-ai/waygate/internal/budget"
	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/router"
)

func withBudgetRequest(r *http.Request, vk *config.VirtualKey) (context.Context, *router.BudgetSink) {
	ctx := r.Context()
	if vk != nil {
		ctx = router.WithBudgetCaller(ctx, vk.Name)
	}
	sink := router.NewBudgetSink()
	ctx = router.WithBudgetSink(ctx, sink)
	return ctx, sink
}

func applyBudgetHeaders(w http.ResponseWriter, sink *router.BudgetSink, l *budget.Ledger) {
	info := sink.Info()
	if info.EntryID != "" {
		w.Header().Set("X-Waygate-Budget-Receipt-Id", info.EntryID)
		w.Header().Set("X-Waygate-Budget-Scope", info.Scope)
		w.Header().Set("X-Waygate-Budget-Reserved-USD", fmt.Sprintf("%.8f", info.ReservedUSD))
		if l != nil {
			if entry, ok := l.Entry(info.EntryID); ok {
				w.Header().Set("X-Waygate-Budget-Status", entry.Status)
				w.Header().Set("X-Waygate-Budget-Settled-USD", fmt.Sprintf("%.8f", entry.SettledUSD))
				if entry.OverReserved {
					w.Header().Set("X-Waygate-Budget-Over-Reserved", "true")
				}
			}
		}
	}
	if info.DenialID != "" {
		w.Header().Set("X-Waygate-Budget-Denial-Id", info.DenialID)
		if info.DenialCode != "" {
			w.Header().Set("X-Waygate-Budget-Denial-Code", info.DenialCode)
		}
	}
}

func writeBudgetDenial(w http.ResponseWriter, d *budget.DenialError, isAnthropic bool) {
	if d == nil {
		return
	}
	payload := map[string]any{
		"type":          "budget_error",
		"code":          d.Code,
		"message":       d.Message,
		"scope":         d.Scope,
		"denial_id":     d.DenialID,
		"requested_usd": d.RequestedUSD,
		"cap_usd":       d.CapUSD,
		"remaining_usd": d.RemainingUSD,
	}
	if isAnthropic {
		writeJSON(w, http.StatusPaymentRequired, map[string]any{"type": "error", "error": payload})
		return
	}
	writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": payload})
}

// --- Client receipt routes (virtual key auth) ---

func (s *Server) handleBudgetReceipts(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeJSON(w, http.StatusOK, map[string]any{"receipts": []budget.Entry{}})
		return
	}
	limit := queryLimit(r, 50)
	entries := l.Entries(r.URL.Query().Get("scope"), r.URL.Query().Get("status"), 0)
	if vk != nil {
		filtered := make([]budget.Entry, 0, len(entries))
		for _, e := range entries {
			if e.KeyName == vk.Name {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"receipts": entries})
}

func (s *Server) handleBudgetReceipt(w http.ResponseWriter, r *http.Request) {
	vk, ok := s.authenticate(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing bearer token")
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "budget ledger is not configured")
		return
	}
	entry, found := l.Entry(r.PathValue("id"))
	if !found || (vk != nil && entry.KeyName != vk.Name) {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "budget receipt not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"receipt": entry})
}

// --- Admin budget routes ---

func (s *Server) budgetScopes() map[string]config.BudgetScopeConfig {
	cfg := s.router.Config()
	if cfg == nil {
		return nil
	}
	return cfg.Budget.Scopes
}

func (s *Server) handleAdminListBudgetScopes(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scopes": l.Summaries(s.budgetScopes())})
}

func (s *Server) handleAdminGetBudgetScope(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	name := r.PathValue("scope")
	scopes := s.budgetScopes()
	scope, ok := scopes[name]
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("budget scope %q not found", name))
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scope": l.Summary(name, scope)})
}

func (s *Server) handleAdminPutBudgetScope(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := strings.TrimSpace(r.PathValue("scope"))
	if name == "" {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", "scope name is required")
		return
	}
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var scope config.BudgetScopeConfig
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&scope); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
		return
	}
	if err := scope.Validate(); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	eff, err := s.store.PutBudgetScope(name, scope)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scope": l.Summary(name, eff.Budget.Scopes[name])})
}

func (s *Server) handleAdminDeleteBudgetScope(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := strings.TrimSpace(r.PathValue("scope"))
	eff, err := s.store.DeleteBudgetScope(name)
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

func (s *Server) handleAdminListBudgetEntries(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	q := r.URL.Query()
	limit := queryLimit(r, 0)
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": l.Entries(q.Get("scope"), q.Get("status"), limit),
	})
}

func (s *Server) handleAdminGetBudgetEntry(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	entry, ok := l.Entry(r.PathValue("id"))
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "budget entry not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"receipt": entry})
}

func (s *Server) handleAdminBudgetHolds(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"holds": l.Holds(r.URL.Query().Get("scope"))})
}

func (s *Server) handleAdminBudgetDenials(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	q := r.URL.Query()
	writeJSON(w, http.StatusOK, map[string]any{
		"denials": l.Denials(q.Get("scope"), queryLimit(r, 0)),
	})
}

func (s *Server) handleAdminResolveBudgetEntry(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	l := s.router.Budget()
	if l == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "budget ledger is not configured")
		return
	}
	id := r.PathValue("id")
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var in budget.ResolveInput
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
		return
	}
	entry, err := l.Resolve(id, in)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			writeOpenAIError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		if errors.Is(err, errNotFound) {
			writeOpenAIError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"receipt": entry})
}

var errNotFound = errors.New("not found")

func queryLimit(r *http.Request, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return def
	}
	return n
}
