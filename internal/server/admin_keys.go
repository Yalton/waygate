package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/state"
)

// --- Virtual key admin ---
//
// Keys come from waygate.yaml or are created here at runtime. These routes
// change a key's allowed_namespaces and allowed_tools, and create or delete
// runtime keys. Changes persist in the state file and take effect without a
// restart. A runtime key is stored as the SHA-256 of its secret; the create
// response is the only one that carries a secret.

func (s *Server) registerAdminKeyRoutes() {
	s.mux.HandleFunc("GET /api/v1/admin/keys", s.handleAdminListKeys)
	s.mux.HandleFunc("GET /api/v1/admin/keys/{name}", s.handleAdminGetKey)
	s.mux.HandleFunc("PUT /api/v1/admin/keys/{name}", s.handleAdminPutKey)
	s.mux.HandleFunc("DELETE /api/v1/admin/keys/{name}/override", s.handleAdminResetKey)
	s.mux.HandleFunc("POST /api/v1/admin/keys", s.handleAdminCreateKey)
	s.mux.HandleFunc("DELETE /api/v1/admin/keys/{name}", s.handleAdminDeleteKey)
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
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json (only allowed_namespaces, allowed_tools and allowed_tool_args may change): "+err.Error())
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

// handleAdminCreateKey creates a virtual key and returns its secret once.
// Waygate keeps only the secret's SHA-256, so the secret cannot be read back.
func (s *Server) handleAdminCreateKey(w http.ResponseWriter, r *http.Request) {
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
	var nk state.NewKey
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&nk); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid json (fields: name, allowed_roles, allowed_namespaces, allowed_tools; Waygate makes the secret): "+err.Error())
		return
	}
	eff, secret, err := s.store.CreateKey(nk)
	if err != nil {
		if errors.Is(err, state.ErrKeyExists) {
			writeOpenAIError(w, http.StatusConflict, "conflict", err.Error())
			return
		}
		s.writeKeyStoreError(w, err)
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	v, err := s.store.KeyView(nk.Name)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"key":    v,
		"secret": secret,
		"note":   "Shown once: Waygate stores only its SHA-256.",
	})
}

// handleAdminDeleteKey deletes a key created at runtime.
func (s *Server) handleAdminDeleteKey(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.store == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "state store not configured")
		return
	}
	name := r.PathValue("name")
	eff, err := s.store.DeleteKey(name)
	if err != nil {
		if errors.Is(err, state.ErrSeedKey) {
			writeOpenAIError(w, http.StatusConflict, "conflict", err.Error())
			return
		}
		s.writeKeyStoreError(w, err)
		return
	}
	if err := s.router.Reload(r.Context(), eff); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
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
