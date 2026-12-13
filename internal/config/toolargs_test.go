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
