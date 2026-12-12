package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/state"
)

// --- Virtual key scope admin ---
//
// Keys and their secrets are defined in waygate.yaml. These routes change only
// a key's allowed_namespaces and allowed_tools at runtime; the change persists
// in the state file and takes effect without a restart. Responses never carry
// key secrets.

func (s *Server) registerAdminKeyRoutes() {
	s.mux.HandleFunc("GET /api/v1/admin/keys", s.handleAdminListKeys)
	s.mux.HandleFunc("GET /api/v1/admin/keys/{name}", s.handleAdminGetKey)
	s.mux.HandleFunc("PUT /api/v1/admin/keys/{name}", s.handleAdminPutKey)
	s.mux.HandleFunc("DELETE /api/v1/admin/keys/{name}/override", s.handleAdminResetKey)
}

func (s *Server) handleAdminListKeys(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var keys []config.KeyView
	if s.store != nil {
		keys = s.store.KeyViews()
	} else {
		for _, vk := range s.router.Config().Auth.VirtualKeys {
			keys = append(keys, config.ViewKey(vk, config.KeyScope{}))
		}
	}
	if keys == nil {
		keys = []config.KeyView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) handleAdminGetKey(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	v, err := s.store.KeyView(r.PathValue("name"))
	if err != nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": v})
}

func (s *Server) handleAdminPutKey(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	body, err := readLimitedBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var patch config.KeyScope
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&patch); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json (only allowed_namespaces and allowed_tools may change): "+err.Error())
		return
	}
	name := r.PathValue("name")
	eff, err := s.store.PutKeyScope(name, patch)
	if err != nil {
		s.writeKeyStoreError(w, err)
		return
	}
	s.applyKeyChange(w, r, eff, name)
}

func (s *Server) handleAdminResetKey(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := r.PathValue("name")
	eff, err := s.store.ResetKeyScope(name)
	if err != nil {
		s.writeKeyStoreError(w, err)
		return
	}
	s.applyKeyChange(w, r, eff, name)
}

// applyKeyChange hands the new effective config to the router, which is
// where request authentication reads virtual keys from, then returns the
// key's new view.
func (s *Server) applyKeyChange(w http.ResponseWriter, r *http.Request, eff *config.Config, name string) {
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	v, err := s.store.KeyView(name)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": v})
}

func (s *Server) writeKeyStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, state.ErrUnknownKey) {
		writeOpenAIError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeOpenAIError(w, http.StatusBadRequest, "validation_error", err.Error())
}
