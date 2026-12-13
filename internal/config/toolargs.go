package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ToolArgLimits narrows what a key may pass to single MCP tools. It maps a
// tool, named as clients see it ("<namespace>__<tool>"), to argument names,
// each with the string values the key may send. A call to a listed tool must
// carry every listed argument as one of its allowed strings; anything else is
// refused before it reaches the upstream. Tools not listed are not limited
// beyond allowed_namespaces and allowed_tools.
type ToolArgLimits map[string]map[string][]string

var limitedToolName = regexp.MustCompile(`^[A-Za-z0-9_-]+__[A-Za-z0-9_.-]+$`)

// Clone returns a deep copy of l, keeping nil as nil.
func (l ToolArgLimits) Clone() ToolArgLimits {
	if l == nil {
		return nil
	}
	out := make(ToolArgLimits, len(l))
	for tool, args := range l {
		a := make(map[string][]string, len(args))
		for name, vals := range args {
			a[name] = append([]string(nil), vals...)
		}
		out[tool] = a
	}
	return out
}

// Validate rejects wildcard or malformed tool names, tools with no limited
// argument, and arguments with no allowed value.
func (l ToolArgLimits) Validate() error {
	var errs []error
	for _, tool := range l.Tools() {
		args := l[tool]
		if !limitedToolName.MatchString(tool) || strings.Contains(tool, "*") {
			errs = append(errs, fmt.Errorf(`allowed_tool_args: %q must name one tool as "<namespace>__<tool>"`, tool))
		}
		if len(args) == 0 {
			errs = append(errs, fmt.Errorf("allowed_tool_args: %q limits no argument", tool))
		}
		for name, vals := range args {
			if strings.TrimSpace(name) == "" {
				errs = append(errs, fmt.Errorf("allowed_tool_args: %q has a blank argument name", tool))
			}
			if len(vals) == 0 {
				errs = append(errs, fmt.Errorf("allowed_tool_args: %s.%s allows no value", tool, name))
			}
		}
	}
	return errors.Join(errs...)
}

// Tools returns the limited tool names, sorted.
func (l ToolArgLimits) Tools() []string {
	out := make([]string, 0, len(l))
	for t := range l {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// For returns the argument limits of one tool, given as namespace and the
// upstream tool name; nil when the tool is not limited.
func (l ToolArgLimits) For(namespace, localName string) map[string][]string {
	if len(l) == 0 {
		return nil
	}
	return l[namespace+"__"+strings.ReplaceAll(localName, ".", "_")]
}

// CheckToolArgs returns an error when arguments break the key's limits for
// the tool. arguments is the JSON object of the tools/call request.
func (k VirtualKey) CheckToolArgs(namespace, localName string, arguments json.RawMessage) error {
	limits := k.AllowedToolArgs.For(namespace, localName)
	if limits == nil {
		return nil
	}
	var args map[string]json.RawMessage
	if len(arguments) > 0 {
		if err := json.Unmarshal(arguments, &args); err != nil {
			return errors.New("arguments must be a JSON object")
		}
	}
	names := make([]string, 0, len(limits))
	for n := range limits {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		allowed := limits[name]
		raw, ok := args[name]
		var got string
		if !ok || json.Unmarshal(raw, &got) != nil || !contains(allowed, got) {
			return fmt.Errorf("argument %q must be one of %s for this virtual key", name, strings.Join(quoteAll(allowed), ", "))
		}
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func quoteAll(list []string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}
