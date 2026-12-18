package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckToolArgs(t *testing.T) {
	k := VirtualKey{Name: "supervisor", AllowedToolArgs: ToolArgLimits{
		"vapula__add_label": {"label": {"agent:hands-on"}},
	}}
	for _, tc := range []struct {
		tool, args string
		ok         bool
	}{
		{"add_label", `{"repo":"r","id":"x-1","label":"agent:hands-on"}`, true},
		{"add_label", `{"repo":"r","id":"x-1","label":"needs:owner"}`, false},
		{"add_label", `{"repo":"r","id":"x-1"}`, false},
		{"add_label", `{"label":["agent:hands-on"]}`, false},
		{"add_label", `{"label":"agent:hands-on "}`, false},
		{"add_label", ``, false},
		{"add_label", `[1]`, false},
		{"show_bead", `{"label":"anything"}`, true},
	} {
		err := k.CheckToolArgs("vapula", tc.tool, json.RawMessage(tc.args))
		if (err == nil) != tc.ok {
			t.Errorf("%s %s: err = %v, want ok=%v", tc.tool, tc.args, err, tc.ok)
		}
	}
	if err := k.CheckToolArgs("other", "add_label", json.RawMessage(`{"label":"x"}`)); err != nil {
		t.Errorf("a tool in another namespace must not be limited: %v", err)
	}
}

func TestToolArgLimitsValidate(t *testing.T) {
	for _, tc := range []struct {
		l    ToolArgLimits
		want string
	}{
		{ToolArgLimits{"vapula__add_label": {"label": {"agent:hands-on"}}}, ""},
		{ToolArgLimits{}, ""},
		{ToolArgLimits{"vapula__*": {"label": {"x"}}}, "must name one tool"},
		{ToolArgLimits{"add_label": {"label": {"x"}}}, "must name one tool"},
		{ToolArgLimits{"vapula__add_label": {}}, "limits no argument"},
		{ToolArgLimits{"vapula__add_label": {"label": {}}}, "allows no value"},
		{ToolArgLimits{"vapula__add_label": {" ": {"x"}}}, "blank argument name"},
	} {
		err := tc.l.Validate()
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%v: err = %v, want %q", tc.l, err, tc.want)
		}
	}
}

// waygate-l1n: an array argument limited with "labels[]" may be left out or
// empty, and every element must match an allowed value or prefix.
func TestCheckToolArgsArray(t *testing.T) {
	k := VirtualKey{Name: "supervisor", AllowedToolArgs: ToolArgLimits{
		"vapula__create_bead": {"labels[]": {"order:*", "needs:owner"}},
	}}
	for _, tc := range []struct {
		args string
		ok   bool
	}{
		{`{"repo":"r","title":"t","labels":["order:cit-1"]}`, true},
		{`{"repo":"r","title":"t","labels":["order:cit-1","needs:owner"]}`, true},
		{`{"repo":"r","title":"t"}`, true},
		{`{"repo":"r","title":"t","labels":[]}`, true},
		{`{"repo":"r","title":"t","labels":null}`, true},
		{`{"repo":"r","title":"t","labels":["fleet"]}`, false},
		{`{"repo":"r","title":"t","labels":["order:cit-1","fleet"]}`, false},
		{`{"repo":"r","title":"t","labels":["agent:vapula"]}`, false},
		{`{"repo":"r","title":"t","labels":["needs:owner2"]}`, false},
		{`{"repo":"r","title":"t","labels":["xorder:1"]}`, false},
		{`{"repo":"r","title":"t","labels":"order:cit-1"}`, false},
		{`{"repo":"r","title":"t","labels":[1]}`, false},
		{`{"repo":"r","title":"t","labels":[["order:x"]]}`, false},
	} {
		err := k.CheckToolArgs("vapula", "create_bead", json.RawMessage(tc.args))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.args, err, tc.ok)
		}
	}
}

// A prefix value also works for a string argument.
func TestCheckToolArgsStringPrefix(t *testing.T) {
	k := VirtualKey{AllowedToolArgs: ToolArgLimits{"vapula__add_label": {"label": {"goal:*", "agent:hands-on"}}}}
	for args, ok := range map[string]bool{
		`{"label":"goal:0"}`:         true,
		`{"label":"agent:hands-on"}`: true,
		`{"label":"agent:vapula"}`:   false,
		`{}`:                         false,
	} {
		if err := k.CheckToolArgs("vapula", "add_label", json.RawMessage(args)); (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok=%v", args, err, ok)
		}
	}
}

func TestToolArgLimitsValidateArray(t *testing.T) {
	for _, tc := range []struct {
		l    ToolArgLimits
		want string
	}{
		{ToolArgLimits{"vapula__create_bead": {"labels[]": {"order:*", "needs:owner"}}}, ""},
		{ToolArgLimits{"vapula__create_bead": {"[]": {"x"}}}, "blank argument name"},
		{ToolArgLimits{"vapula__create_bead": {"labels[]": {"*"}}}, "would allow every value"},
		{ToolArgLimits{"vapula__create_bead": {"labels[]": {"a"}, "labels": {"a"}}}, "both as a string and as an array"},
	} {
		err := tc.l.Validate()
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%v: err = %v, want %q", tc.l, err, tc.want)
		}
	}
}
