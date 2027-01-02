package config

import (
	"errors"
	"fmt"
)

// KeyScope is the part of a virtual key that can change at runtime: which MCP
// namespaces and tools it may reach. It never carries the key secret, so it
// is safe to persist in the state file and return from the admin API.
//
// A nil field means "not overridden": the value from waygate.yaml applies.
// An override is never an empty list, because an empty allowlist means
// "allow everything"; a key meant to reach everything says ["*"].
type KeyScope struct {
	AllowedNamespaces []string `json:"allowed_namespaces,omitempty" yaml:"allowed_namespaces,omitempty"`
	AllowedTools      []string `json:"allowed_tools,omitempty" yaml:"allowed_tools,omitempty"`
	// AllowedToolArgs replaces the key's argument limits; an empty map
	// removes them.
	AllowedToolArgs ToolArgLimits `json:"allowed_tool_args" yaml:"allowed_tool_args,omitempty"`
}

// IsZero reports whether the scope overrides nothing.
func (s KeyScope) IsZero() bool {
	return s.AllowedNamespaces == nil && s.AllowedTools == nil && s.AllowedToolArgs == nil
}

// Clone returns a deep copy of s.
func (s KeyScope) Clone() KeyScope {
	var out KeyScope
	if s.AllowedNamespaces != nil {
		out.AllowedNamespaces = append([]string(nil), s.AllowedNamespaces...)
	}
	if s.AllowedTools != nil {
		out.AllowedTools = append([]string(nil), s.AllowedTools...)
	}
	out.AllowedToolArgs = s.AllowedToolArgs.Clone()
	return out
}

// Validate rejects empty overrides and malformed allowed_tools entries.
func (s KeyScope) Validate() error {
	var errs []error
	if s.AllowedNamespaces != nil && len(s.AllowedNamespaces) == 0 {
		errs = append(errs, errors.New(`allowed_namespaces must not be empty; use ["*"] to allow every namespace`))
	}
	if s.AllowedTools != nil && len(s.AllowedTools) == 0 {
		errs = append(errs, errors.New(`allowed_tools must not be empty; use ["*"] to remove the tool limit`))
	}
	for _, ns := range s.AllowedNamespaces {
		if ns == "" {
			errs = append(errs, errors.New("allowed_namespaces entries must not be blank"))
		}
	}
	for _, entry := range s.AllowedTools {
		if !validAllowedTool(entry) {
			errs = append(errs, fmt.Errorf(`allowed_tools entry %q must be "*", "<namespace>__*" or "<namespace>__<tool>"`, entry))
		}
	}
	if err := s.AllowedToolArgs.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ApplyTo returns vk with the overridden fields of s applied.
func (s KeyScope) ApplyTo(vk VirtualKey) VirtualKey {
	if s.AllowedNamespaces != nil {
		vk.AllowedNamespaces = append([]string(nil), s.AllowedNamespaces...)
	}
	if s.AllowedTools != nil {
		vk.AllowedTools = append([]string(nil), s.AllowedTools...)
	}
	if s.AllowedToolArgs != nil {
		vk.AllowedToolArgs = s.AllowedToolArgs.Clone()
	}
	return vk
}

// KeyView is the secret-free view of a virtual key returned by the admin API.
type KeyView struct {
	Name              string   `json:"name"`
	AllowedRoles      []string `json:"allowed_roles"`
	AllowedNamespaces []string `json:"allowed_namespaces"`
	AllowedTools      []string `json:"allowed_tools"`
	// AllowedToolArgs lists per-tool argument limits; empty when none.
	AllowedToolArgs ToolArgLimits `json:"allowed_tool_args"`
	ListOnly        bool          `json:"list_only,omitempty"`
	// Overridden lists the fields changed at runtime (state file) rather
	// than taken from waygate.yaml.
	Overridden []string `json:"overridden"`
	// Source says where the key is defined: KeySourceConfig (waygate.yaml)
	// or KeySourceRuntime (created through the admin API; can be deleted).
	Source string `json:"source"`
}

// Where a virtual key is defined.
const (
	KeySourceConfig  = "waygate.yaml"
	KeySourceRuntime = "runtime"
)

// ViewKey builds the secret-free view of vk. override is the runtime scope
// applied to it, if any.
func ViewKey(vk VirtualKey, override KeyScope) KeyView {
	v := KeyView{
		Name:              vk.Name,
		AllowedRoles:      nonNil(vk.AllowedRoles),
		AllowedNamespaces: nonNil(vk.AllowedNamespaces),
		AllowedTools:      nonNil(vk.AllowedTools),
		AllowedToolArgs:   vk.AllowedToolArgs.Clone(),
		ListOnly:          vk.ListOnly,
		Overridden:        []string{},
		Source:            KeySourceConfig,
	}
	if override.AllowedNamespaces != nil {
		v.Overridden = append(v.Overridden, "allowed_namespaces")
	}
	if override.AllowedTools != nil {
		v.Overridden = append(v.Overridden, "allowed_tools")
	}
	if override.AllowedToolArgs != nil {
		v.Overridden = append(v.Overridden, "allowed_tool_args")
	}
	if v.AllowedToolArgs == nil {
		v.AllowedToolArgs = ToolArgLimits{}
	}
	return v
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return append([]string(nil), s...)
}
