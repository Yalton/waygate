package state

import (
	"errors"
	"fmt"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

// ErrUnknownKey reports a key name that waygate.yaml does not define.
var ErrUnknownKey = errors.New("unknown virtual key")

// KeyViews returns the secret-free view of every virtual key, in seed order.
func (s *Store) KeyViews() []config.KeyView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	eff := s.buildEffectiveLocked(s.overlay)
	out := make([]config.KeyView, 0, len(eff.Auth.VirtualKeys))
	for _, vk := range eff.Auth.VirtualKeys {
		out = append(out, config.ViewKey(vk, s.overlay.KeyScopes[vk.Name]))
	}
	return out
}

// KeyView returns the secret-free view of the named virtual key.
func (s *Store) KeyView(name string) (config.KeyView, error) {
	for _, v := range s.KeyViews() {
		if v.Name == name {
			return v, nil
		}
	}
	return config.KeyView{}, fmt.Errorf("%w %q", ErrUnknownKey, name)
}

// PutKeyScope changes the namespace and tool scope of a virtual key defined
// in waygate.yaml. Fields left nil in patch keep their current value. A
// namespace added to allowed_namespaces must be a configured MCP server, to
// catch typos. The change is validated, persisted and returned as the new
// effective config.
func (s *Store) PutKeyScope(name string, patch config.KeyScope) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if patch.IsZero() {
		return nil, errors.New("nothing to change: set allowed_namespaces or allowed_tools")
	}
	if err := patch.Validate(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	current, ok := s.seedKeyLocked(name)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownKey, name)
	}
	eff := s.buildEffectiveLocked(s.overlay)
	current = s.overlay.KeyScopes[name].ApplyTo(current)
	if err := newNamespacesExist(current.AllowedNamespaces, patch.AllowedNamespaces, eff.MCP.Servers); err != nil {
		return nil, err
	}

	next := s.overlay.clone()
	scope := next.KeyScopes[name]
	if patch.AllowedNamespaces != nil {
		scope.AllowedNamespaces = append([]string(nil), patch.AllowedNamespaces...)
	}
	if patch.AllowedTools != nil {
		scope.AllowedTools = append([]string(nil), patch.AllowedTools...)
	}
	next.KeyScopes[name] = scope
	return s.commitLocked(next)
}

// ResetKeyScope drops the runtime override of a key, so the scope in
// waygate.yaml applies again.
func (s *Store) ResetKeyScope(name string) (*config.Config, error) {
	name = strings.TrimSpace(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seedKeyLocked(name); !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownKey, name)
	}
	next := s.overlay.clone()
	delete(next.KeyScopes, name)
	return s.commitLocked(next)
}

func (s *Store) seedKeyLocked(name string) (config.VirtualKey, bool) {
	for _, vk := range s.seed.Auth.VirtualKeys {
		if vk.Name == name {
			return vk, true
		}
	}
	return config.VirtualKey{}, false
}

func newNamespacesExist(current, next []string, servers map[string]config.MCPServerConfig) error {
	had := make(map[string]bool, len(current))
	for _, ns := range current {
		had[ns] = true
	}
	var unknown []string
	for _, ns := range next {
		if ns == "*" || had[ns] {
			continue
		}
		if _, ok := servers[ns]; !ok {
			unknown = append(unknown, ns)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("unknown MCP namespace(s): %s", strings.Join(unknown, ", "))
	}
	return nil
}
