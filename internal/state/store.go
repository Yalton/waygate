package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/waygate-ai/waygate/internal/config"
)

// Overlay stores live additions, updates, and deletions layered on top of the
// seed waygate.yaml configuration.
type Overlay struct {
	Providers        map[string]config.ProviderConfig  `json:"providers,omitempty"`
	DeletedProviders map[string]bool                   `json:"deleted_providers,omitempty"`
	Roles            map[string]config.RoleConfig      `json:"roles,omitempty"`
	DeletedRoles     map[string]bool                   `json:"deleted_roles,omitempty"`
	MCPServers       map[string]config.MCPServerConfig `json:"mcp_servers,omitempty"`
	DeletedMCPs      map[string]bool                   `json:"deleted_mcps,omitempty"`
	// KeyScopes overrides the namespace and tool scope of virtual keys named
	// in the seed config. Key secrets stay in waygate.yaml and the environment.
	KeyScopes map[string]config.KeyScope `json:"key_scopes,omitempty"`
	// AddedKeys are virtual keys created at runtime, by name. They hold the
	// SHA-256 of the secret, never the secret.
	AddedKeys map[string]AddedKey `json:"added_keys,omitempty"`
	// BudgetScopes override or add budget admission scope definitions.
	BudgetScopes        map[string]config.BudgetScopeConfig `json:"budget_scopes,omitempty"`
	DeletedBudgetScopes map[string]bool                     `json:"deleted_budget_scopes,omitempty"`
}

func (o *Overlay) initMaps() {
	if o.Providers == nil {
		o.Providers = make(map[string]config.ProviderConfig)
	}
	if o.DeletedProviders == nil {
		o.DeletedProviders = make(map[string]bool)
	}
	if o.Roles == nil {
		o.Roles = make(map[string]config.RoleConfig)
	}
	if o.DeletedRoles == nil {
		o.DeletedRoles = make(map[string]bool)
	}
	if o.MCPServers == nil {
		o.MCPServers = make(map[string]config.MCPServerConfig)
	}
	if o.DeletedMCPs == nil {
		o.DeletedMCPs = make(map[string]bool)
	}
	if o.KeyScopes == nil {
		o.KeyScopes = make(map[string]config.KeyScope)
	}
	if o.AddedKeys == nil {
		o.AddedKeys = make(map[string]AddedKey)
	}
	if o.BudgetScopes == nil {
		o.BudgetScopes = make(map[string]config.BudgetScopeConfig)
	}
	if o.DeletedBudgetScopes == nil {
		o.DeletedBudgetScopes = make(map[string]bool)
	}
}

func (o Overlay) clone() Overlay {
	out := Overlay{
		Providers:           make(map[string]config.ProviderConfig, len(o.Providers)),
		DeletedProviders:    make(map[string]bool, len(o.DeletedProviders)),
		Roles:               make(map[string]config.RoleConfig, len(o.Roles)),
		DeletedRoles:        make(map[string]bool, len(o.DeletedRoles)),
		MCPServers:          make(map[string]config.MCPServerConfig, len(o.MCPServers)),
		DeletedMCPs:         make(map[string]bool, len(o.DeletedMCPs)),
		KeyScopes:           make(map[string]config.KeyScope, len(o.KeyScopes)),
		AddedKeys:           make(map[string]AddedKey, len(o.AddedKeys)),
		BudgetScopes:        make(map[string]config.BudgetScopeConfig, len(o.BudgetScopes)),
		DeletedBudgetScopes: make(map[string]bool, len(o.DeletedBudgetScopes)),
	}
	for k, v := range o.Providers {
		out.Providers[k] = v
	}
	for k, v := range o.DeletedProviders {
		out.DeletedProviders[k] = v
	}
	for k, v := range o.Roles {
		out.Roles[k] = v
	}
	for k, v := range o.DeletedRoles {
		out.DeletedRoles[k] = v
	}
	for k, v := range o.MCPServers {
		out.MCPServers[k] = v
	}
	for k, v := range o.DeletedMCPs {
		out.DeletedMCPs[k] = v
	}
	for k, v := range o.KeyScopes {
		out.KeyScopes[k] = v.Clone()
	}
	for k, v := range o.AddedKeys {
		out.AddedKeys[k] = v.clone()
	}
	for k, v := range o.BudgetScopes {
		out.BudgetScopes[k] = v.Clone()
	}
	for k, v := range o.DeletedBudgetScopes {
		out.DeletedBudgetScopes[k] = v
	}
	return out
}

// Store manages the seed config plus persistent JSON overlay file (mode 0600).
type Store struct {
	mu        sync.RWMutex
	seed      *config.Config
	statePath string
	lookupEnv func(string) (string, bool)
	overlay   Overlay
	// sealer encrypts runtime-added secrets in the state file; nil when
	// WAYGATE_STATE_KEY is not set.
	sealer *sealer
	// unreadable lists encrypted fields that could not be decrypted at load.
	unreadable []string
}

// NewStore creates a Store backed by seed and an optional statePath. If
// statePath exists on disk, its overlay is loaded and validated against seed.
// Secrets added at runtime are encrypted with the key in WAYGATE_STATE_KEY;
// see NewStoreWithKey.
func NewStore(seed *config.Config, statePath string) (*Store, error) {
	return NewStoreWithKey(seed, statePath, os.Getenv(StateKeyEnv))
}

// NewStoreWithKey is NewStore with the state key given directly. With a key,
// secret values (MCP server headers and env, provider API keys and headers)
// are written to the state file encrypted, and plain-text secrets already in
// the file are encrypted at load. Without one, a change that would write a
// new plain-text secret is refused; ${VAR} references always work.
func NewStoreWithKey(seed *config.Config, statePath, stateKey string) (*Store, error) {
	if seed == nil {
		return nil, errors.New("seed config is required")
	}
	sl, err := newSealer(stateKey)
	if err != nil {
		return nil, fmt.Errorf("state key: %w", err)
	}
	s := &Store{
		seed:      seed.Clone(),
		statePath: strings.TrimSpace(statePath),
		// nil makes the config.Expand* helpers fall back to the process environment.
		lookupEnv: nil,
		sealer:    sl,
	}
	s.overlay.initMaps()

	if s.statePath != "" {
		data, err := os.ReadFile(s.statePath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read state file %q: %w", s.statePath, err)
			}
		} else if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &s.overlay); err != nil {
				return nil, fmt.Errorf("parse state file %q: %w", s.statePath, err)
			}
			s.overlay.initMaps()
		}
	}

	_, s.unreadable = openOverlay(s.overlay, s.sealer)
	eff := s.buildEffectiveLocked(s.overlay)
	if err := eff.Validate(); err != nil {
		return nil, fmt.Errorf("effective config invalid: %w", err)
	}
	// With a key, encrypt plain-text secrets a state file written before
	// encryption existed still holds.
	if s.sealer != nil && len(plainSecretPaths(s.overlay)) > 0 {
		if _, err := s.commitLocked(s.overlay.clone()); err != nil {
			return nil, fmt.Errorf("encrypt state file secrets: %w", err)
		}
	}
	return s, nil
}

// PlainSecretFields lists the state-file fields that still hold a secret in
// plain text (paths only, never values). Setting WAYGATE_STATE_KEY encrypts
// them at the next start.
func (s *Store) PlainSecretFields() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return plainSecretPaths(s.overlay)
}

// UnreadableSecretFields describes encrypted state-file fields that could not
// be decrypted at load (missing or wrong WAYGATE_STATE_KEY). Those fields are
// empty in the effective config. The descriptions hold no secret values.
func (s *Store) UnreadableSecretFields() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.unreadable...)
}

// StatePath returns the configured state file path (may be empty in memory-only mode).
func (s *Store) StatePath() string {
	return s.statePath
}

// EffectiveConfig returns a validated deep copy of seed + overlay with env vars expanded.
func (s *Store) EffectiveConfig() *config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buildEffectiveLocked(s.overlay)
}

func (s *Store) buildEffectiveLocked(ov Overlay) *config.Config {
	ov, _ = openOverlay(ov, s.sealer)
	eff := s.seed.Clone()
	applyOverlay(eff, ov, func(p config.ProviderConfig) config.ProviderConfig {
		return config.ExpandProviderEnv(p, s.lookupEnv)
	}, func(srv config.MCPServerConfig) config.MCPServerConfig {
		return config.ExpandMCPServerEnv(srv, s.lookupEnv)
	})
	eff.ApplyDefaults()
	return eff
}

// applyOverlay layers ov onto cfg in place. expandProvider and expandMCP run
// on each overlay entry before it is stored (env expansion for the live
// config, identity for an export). Keys created at runtime follow the
// waygate.yaml keys, in name order. Key scopes for key names that are not in
// cfg are skipped, so removing a key from waygate.yaml never stops startup.
func applyOverlay(cfg *config.Config, ov Overlay,
	expandProvider func(config.ProviderConfig) config.ProviderConfig,
	expandMCP func(config.MCPServerConfig) config.MCPServerConfig,
) {
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]config.ProviderConfig)
	}
	if cfg.Roles == nil {
		cfg.Roles = make(map[string]config.RoleConfig)
	}
	if cfg.MCP.Servers == nil {
		cfg.MCP.Servers = make(map[string]config.MCPServerConfig)
	}
	for name := range ov.DeletedProviders {
		delete(cfg.Providers, name)
	}
	for name, p := range ov.Providers {
		cfg.Providers[name] = expandProvider(p)
	}
	for name := range ov.DeletedRoles {
		delete(cfg.Roles, name)
	}
	for name, r := range ov.Roles {
		cfg.Roles[name] = r
	}
	for ns := range ov.DeletedMCPs {
		delete(cfg.MCP.Servers, ns)
	}
	for ns, srv := range ov.MCPServers {
		cfg.MCP.Servers[ns] = expandMCP(srv)
	}
	// A runtime key whose name is also in waygate.yaml (for example after the
	// export was adopted as the new waygate.yaml) is skipped: waygate.yaml wins.
	defined := make(map[string]bool, len(cfg.Auth.VirtualKeys))
	for _, vk := range cfg.Auth.VirtualKeys {
		defined[vk.Name] = true
	}
	for _, name := range addedKeyNames(ov) {
		if !defined[name] {
			cfg.Auth.VirtualKeys = append(cfg.Auth.VirtualKeys, ov.AddedKeys[name].virtualKey(name))
		}
	}
	for i, vk := range cfg.Auth.VirtualKeys {
		if scope, ok := ov.KeyScopes[vk.Name]; ok {
			cfg.Auth.VirtualKeys[i] = scope.ApplyTo(vk)
		}
	}
	if cfg.Budget.Scopes == nil {
		cfg.Budget.Scopes = make(map[string]config.BudgetScopeConfig)
	}
	for name := range ov.DeletedBudgetScopes {
		delete(cfg.Budget.Scopes, name)
	}
	for name, scope := range ov.BudgetScopes {
		cfg.Budget.Scopes[name] = scope.Clone()
	}
}

func (s *Store) currentRawProviderLocked(name string) (config.ProviderConfig, bool) {
	if p, ok := s.overlay.Providers[name]; ok {
		return p, true
	}
	if s.overlay.DeletedProviders[name] {
		return config.ProviderConfig{}, false
	}
	p, ok := s.seed.Providers[name]
	return p, ok
}

func (s *Store) currentRawMCPServerLocked(ns string) (config.MCPServerConfig, bool) {
	if srv, ok := s.overlay.MCPServers[ns]; ok {
		return srv, true
	}
	if s.overlay.DeletedMCPs[ns] {
		return config.MCPServerConfig{}, false
	}
	srv, ok := s.seed.MCP.Servers[ns]
	return srv, ok
}

// PutProvider upserts a provider into the overlay, validates the resulting
// effective config, persists to disk (0600), and returns the new effective config.
func (s *Store) PutProvider(name string, p config.ProviderConfig) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("provider name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.currentRawProviderLocked(name); ok {
		if p.APIKey == config.RedactedSecret {
			p.APIKey = existing.APIKey
		}
		for k, v := range p.PriorityKeys {
			if v == config.RedactedSecret {
				if prev, has := existing.PriorityKeys[k]; has {
					p.PriorityKeys[k] = prev
				} else {
					delete(p.PriorityKeys, k)
				}
			}
		}
		for k, v := range p.ExtraHeaders {
			if v == config.RedactedSecret {
				if prev, has := existing.ExtraHeaders[k]; has {
					p.ExtraHeaders[k] = prev
				} else {
					delete(p.ExtraHeaders, k)
				}
			}
		}
	}

	next := s.overlay.clone()
	delete(next.DeletedProviders, name)
	next.Providers[name] = p

	return s.commitLocked(next)
}

// DeleteProvider removes a provider from the effective config if no roles reference it.
func (s *Store) DeleteProvider(name string) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("provider name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.overlay.clone()
	delete(next.Providers, name)
	if _, inSeed := s.seed.Providers[name]; inSeed {
		next.DeletedProviders[name] = true
	}
	return s.commitLocked(next)
}

// PutRole upserts a model role into the overlay, validates, persists, and returns the effective config.
func (s *Store) PutRole(name string, r config.RoleConfig) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("role name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.overlay.clone()
	delete(next.DeletedRoles, name)
	next.Roles[name] = r
	return s.commitLocked(next)
}

// DeleteRole removes a model role from the effective config.
func (s *Store) DeleteRole(name string) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("role name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.overlay.clone()
	delete(next.Roles, name)
	if _, inSeed := s.seed.Roles[name]; inSeed {
		next.DeletedRoles[name] = true
	}
	return s.commitLocked(next)
}

// PutMCPServer upserts an MCP server into the overlay, validates, persists, and returns the effective config.
func (s *Store) PutMCPServer(ns string, srv config.MCPServerConfig) (*config.Config, error) {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return nil, errors.New("mcp namespace is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.currentRawMCPServerLocked(ns); ok {
		for k, v := range srv.Headers {
			if v == config.RedactedSecret {
				if prev, has := existing.Headers[k]; has {
					srv.Headers[k] = prev
				} else {
					delete(srv.Headers, k)
				}
			}
		}
		for k, v := range srv.Env {
			if v == config.RedactedSecret {
				if prev, has := existing.Env[k]; has {
					srv.Env[k] = prev
				} else {
					delete(srv.Env, k)
				}
			}
		}
	}

	next := s.overlay.clone()
	delete(next.DeletedMCPs, ns)
	next.MCPServers[ns] = srv
	return s.commitLocked(next)
}

// DeleteMCPServer removes an MCP server from the effective config.
func (s *Store) DeleteMCPServer(ns string) (*config.Config, error) {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return nil, errors.New("mcp namespace is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.overlay.clone()
	delete(next.MCPServers, ns)
	if _, inSeed := s.seed.MCP.Servers[ns]; inSeed {
		next.DeletedMCPs[ns] = true
	}
	return s.commitLocked(next)
}

// previousSecretLocked returns the value the secret field path holds now in
// the state file. The seed config is left out on purpose: its secrets are
// env-expanded, so a value carried over from waygate.yaml is new to the state
// file and must be encrypted or refused, never kept as plain text.
func (s *Store) previousSecretLocked(path string) (string, bool) {
	return secretAt(s.overlay, path)
}

func (s *Store) commitLocked(next Overlay) (*config.Config, error) {
	if err := sealOverlay(&next, s.sealer, s.previousSecretLocked); err != nil {
		return nil, err
	}
	eff := s.buildEffectiveLocked(next)
	if err := eff.Validate(); err != nil {
		return nil, err
	}
	if s.statePath != "" {
		if err := writeAtomicJSON(s.statePath, next); err != nil {
			return nil, err
		}
	}
	s.overlay = next
	return eff, nil
}

// syncParentDir makes the rename of a temp state file durable. It is a
// package variable so tests can observe calls and inject failures.
var syncParentDir = syncDir

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func writeAtomicJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".waygate-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}
	cleanup = false
	if err := syncParentDir(dir); err != nil {
		return fmt.Errorf("sync state dir %q: %w", dir, err)
	}
	return nil
}
