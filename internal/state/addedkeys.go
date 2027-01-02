package state

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

// ErrKeyExists reports a key name that is already taken.
var ErrKeyExists = errors.New("virtual key already exists")

// ErrSeedKey reports an attempt to delete a key that waygate.yaml defines.
var ErrSeedKey = errors.New("virtual key is defined in waygate.yaml")

// AddedKey is a virtual key created at runtime. Only the SHA-256 of its
// secret is kept: the secret is shown once, when the key is created.
type AddedKey struct {
	KeySHA256         string   `json:"key_sha256"`
	AllowedRoles      []string `json:"allowed_roles"`
	AllowedNamespaces []string `json:"allowed_namespaces"`
	AllowedTools      []string `json:"allowed_tools,omitempty"`
	ListOnly          bool     `json:"list_only,omitempty"`
}

func (k AddedKey) virtualKey(name string) config.VirtualKey {
	return config.VirtualKey{
		Name:              name,
		KeySHA256:         k.KeySHA256,
		AllowedRoles:      append([]string(nil), k.AllowedRoles...),
		AllowedNamespaces: append([]string(nil), k.AllowedNamespaces...),
		AllowedTools:      cloneList(k.AllowedTools),
		ListOnly:          k.ListOnly,
	}
}

func (k AddedKey) clone() AddedKey {
	k.AllowedRoles = append([]string(nil), k.AllowedRoles...)
	k.AllowedNamespaces = append([]string(nil), k.AllowedNamespaces...)
	k.AllowedTools = cloneList(k.AllowedTools)
	return k
}

func cloneList(s []string) []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s...)
}

// NewKey is what a caller gives to create a key: its name and full scope.
type NewKey struct {
	Name              string   `json:"name"`
	AllowedRoles      []string `json:"allowed_roles"`
	AllowedNamespaces []string `json:"allowed_namespaces"`
	AllowedTools      []string `json:"allowed_tools,omitempty"`
	ListOnly          bool     `json:"list_only,omitempty"`
}

var keyNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// CreateKey adds a virtual key at runtime and returns the new effective
// config and the key's secret. Only the secret's hash is stored, so the
// secret cannot be shown again. allowed_roles and allowed_namespaces are
// both required, because an empty list would allow everything; a role name
// that does not exist (for example "none") gives a key no model access.
func (s *Store) CreateKey(nk NewKey) (*config.Config, string, error) {
	name := strings.TrimSpace(nk.Name)
	if !keyNamePattern.MatchString(name) {
		return nil, "", fmt.Errorf("key name %q must be 1-63 characters of a-z, 0-9, '-' or '_', starting with a letter or digit", nk.Name)
	}
	if (len(nk.AllowedRoles) == 0 && !nk.ListOnly) || len(nk.AllowedNamespaces) == 0 {
		return nil, "", errors.New("allowed_roles and allowed_namespaces are required: an empty list would allow everything")
	}
	if err := (config.KeyScope{AllowedNamespaces: nk.AllowedNamespaces, AllowedTools: nk.AllowedTools}).Validate(); err != nil {
		return nil, "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.keyLocked(name); ok {
		return nil, "", fmt.Errorf("%w: %q", ErrKeyExists, name)
	}
	eff := s.buildEffectiveLocked(s.overlay)
	if err := newNamespacesExist(nil, nk.AllowedNamespaces, eff.MCP.Servers); err != nil {
		return nil, "", err
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", fmt.Errorf("generate key secret: %w", err)
	}
	secret := "wg-" + name + "-" + hex.EncodeToString(raw)

	next := s.overlay.clone()
	next.AddedKeys[name] = AddedKey{
		KeySHA256:         config.HashKey(secret),
		AllowedRoles:      append([]string(nil), nk.AllowedRoles...),
		AllowedNamespaces: append([]string(nil), nk.AllowedNamespaces...),
		AllowedTools:      cloneList(nk.AllowedTools),
		ListOnly:          nk.ListOnly,
	}
	out, err := s.commitLocked(next)
	if err != nil {
		return nil, "", err
	}
	return out, secret, nil
}

// DeleteKey removes a key created at runtime, and any scope change made to
// it. A key defined in waygate.yaml is removed there instead.
func (s *Store) DeleteKey(name string) (*config.Config, error) {
	name = strings.TrimSpace(name)
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, inSeed := s.seedKeyLocked(name); inSeed {
		return nil, fmt.Errorf("%w: %q; remove it from waygate.yaml", ErrSeedKey, name)
	}
	if _, ok := s.overlay.AddedKeys[name]; !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownKey, name)
	}
	next := s.overlay.clone()
	delete(next.AddedKeys, name)
	delete(next.KeyScopes, name)
	return s.commitLocked(next)
}

// keyLocked finds a key by name in waygate.yaml or among runtime keys, as it
// was defined (before any scope change).
func (s *Store) keyLocked(name string) (config.VirtualKey, bool) {
	if vk, ok := s.seedKeyLocked(name); ok {
		return vk, true
	}
	if k, ok := s.overlay.AddedKeys[name]; ok {
		return k.virtualKey(name), true
	}
	return config.VirtualKey{}, false
}

// addedKeyNames returns the names of runtime keys in a stable order.
func addedKeyNames(ov Overlay) []string {
	names := make([]string, 0, len(ov.AddedKeys))
	for n := range ov.AddedKeys {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
