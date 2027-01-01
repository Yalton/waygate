package state

import (
	"errors"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

// PutBudgetScope creates or replaces a budget scope in the overlay, validates
// the effective config, persists it, and returns the new effective config.
func (s *Store) PutBudgetScope(name string, scope config.BudgetScopeConfig) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("budget scope name is required")
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.overlay.clone()
	delete(next.DeletedBudgetScopes, name)
	next.BudgetScopes[name] = scope.Clone()
	return s.commitLocked(next)
}

// DeleteBudgetScope removes a budget scope from the effective config. A scope
// defined in waygate.yaml is tombstoned; a runtime-only scope is dropped.
func (s *Store) DeleteBudgetScope(name string) (*config.Config, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("budget scope name is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.overlay.clone()
	delete(next.BudgetScopes, name)
	if _, inSeed := s.seed.Budget.Scopes[name]; inSeed {
		next.DeletedBudgetScopes[name] = true
	} else {
		delete(next.DeletedBudgetScopes, name)
	}
	return s.commitLocked(next)
}
