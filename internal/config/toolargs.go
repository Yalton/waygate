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
// each with the string values the key may send. A value ending in "*" allows
// every string that starts with the text before it ("order:*").
//
// A plain argument name ("label") limits a string argument: the call must
// carry it as one of the allowed values. A name ending in "[]" ("labels[]")
// limits an array argument: the argument may be left out, null or empty, but
// every element must be a string matching an allowed value. A name ending in
// "!" ("parent!") with no values forbids the argument: a call may not carry
// it (null counts as absent). Anything else is refused before it reaches the
// upstream. Tools not listed are not limited
// beyond allowed_namespaces and allowed_tools.
type ToolArgLimits map[string]map[string][]string

// ArrayArgSuffix marks an argument name in ToolArgLimits as an array
// argument whose every element is limited.
const ArrayArgSuffix = "[]"

// ArrayArg splits a limited argument name into the argument's name and
// whether it is the array form.
func ArrayArg(name string) (string, bool) {
	if base, ok := strings.CutSuffix(name, ArrayArgSuffix); ok {
		return base, true
	}
	return name, false
}

// ForbiddenArgSuffix marks an argument name in ToolArgLimits as one the key
// may not pass at all; its value list is empty.
const ForbiddenArgSuffix = "!"

// ForbiddenArg splits a limited argument name into the argument's name and
// whether it is the forbidden form.
func ForbiddenArg(name string) (string, bool) {
	if base, ok := strings.CutSuffix(name, ForbiddenArgSuffix); ok {
		return base, true
	}
	return name, false
}

// argBase returns the argument a limited name refers to.
func argBase(name string) string {
	if base, ok := ForbiddenArg(name); ok {
		return base
	}
	base, _ := ArrayArg(name)
	return base
}

// PrefixValue splits an allowed value into its text and whether it is a
// prefix ("order:*").
func PrefixValue(v string) (string, bool) {
	return strings.CutSuffix(v, "*")
}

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
		forms := map[string]int{}
		for name := range args {
			forms[argBase(name)]++
		}
		for name, vals := range args {
			base := argBase(name)
			_, forbidden := ForbiddenArg(name)
			if strings.TrimSpace(base) == "" {
				errs = append(errs, fmt.Errorf("allowed_tool_args: %q has a blank argument name", tool))
			}
			if forms[base] > 1 && name == base {
				errs = append(errs, fmt.Errorf("allowed_tool_args: %s limits %q in more than one form", tool, base))
			}
			if forbidden && len(vals) > 0 {
				errs = append(errs, fmt.Errorf("allowed_tool_args: %s.%s forbids the argument and takes no values", tool, name))
			}
			if !forbidden && len(vals) == 0 {
				errs = append(errs, fmt.Errorf("allowed_tool_args: %s.%s allows no value", tool, name))
			}
			for _, v := range vals {
				if text, prefix := PrefixValue(v); prefix && text == "" {
					errs = append(errs, fmt.Errorf(`allowed_tool_args: %s.%s: "*" alone would allow every value`, tool, name))
				}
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
		if base, forbidden := ForbiddenArg(name); forbidden {
			if raw, ok := args[base]; ok && strings.TrimSpace(string(raw)) != "null" {
				return fmt.Errorf("argument %q is not allowed for this virtual key", base)
			}
			continue
		}
		base, isArray := ArrayArg(name)
		raw, ok := args[base]
		if isArray {
			if err := checkArrayArg(base, raw, ok, allowed); err != nil {
				return err
			}
			continue
		}
		var got string
		if !ok || json.Unmarshal(raw, &got) != nil || !allows(allowed, got) {
			return fmt.Errorf("argument %q must be one of %s for this virtual key", name, strings.Join(quoteAll(allowed), ", "))
		}
	}
	return nil
}

// checkArrayArg checks an array argument whose elements are limited: absent,
// null and empty pass; otherwise it must be a list of allowed strings.
func checkArrayArg(name string, raw json.RawMessage, present bool, allowed []string) error {
	if !present || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return fmt.Errorf("argument %q must be a list for this virtual key", name)
	}
	for _, e := range elems {
		var got string
		if json.Unmarshal(e, &got) != nil || !allows(allowed, got) {
			return fmt.Errorf("argument %q may hold only %s for this virtual key", name, strings.Join(quoteAll(allowed), ", "))
		}
	}
	return nil
}

// allows reports whether v is one of allowed, or starts with the text of an
// allowed prefix value.
func allows(allowed []string, v string) bool {
	for _, a := range allowed {
		if text, prefix := PrefixValue(a); prefix {
			if strings.HasPrefix(v, text) {
				return true
			}
		} else if a == v {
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
