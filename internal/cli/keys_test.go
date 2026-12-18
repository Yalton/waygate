package cli

import (
	"strings"
	"testing"
)

func TestEditNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current []string
		args    []string
		grant   bool
		want    string // "" means no change; "ERR" means refused
	}{
		{"grant adds", []string{"a"}, []string{"b", "a"}, true, "a,b"},
		{"grant existing is no-op", []string{"a"}, []string{"a"}, true, ""},
		{"grant on all is no-op", nil, []string{"b"}, true, ""},
		{"grant on star is no-op", []string{"*"}, []string{"b"}, true, ""},
		{"revoke removes", []string{"a", "b"}, []string{"a"}, false, "b"},
		{"revoke missing is no-op", []string{"a"}, []string{"z"}, false, ""},
		{"revoke last refused", []string{"a"}, []string{"a"}, false, "ERR"},
		{"revoke on all refused", nil, []string{"a"}, false, "ERR"},
	} {
		got, err := editNamespaces(tc.current, tc.args, tc.grant)
		switch {
		case tc.want == "ERR":
			if err == nil {
				t.Errorf("%s: want error, got %v", tc.name, got)
			}
		case err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case strings.Join(got, ",") != tc.want:
			t.Errorf("%s: got %v, want %q", tc.name, got, tc.want)
		}
	}
}

func TestNamespaceArgsSplitsCommas(t *testing.T) {
	got := namespaceArgs([]string{"agora,forgejo_write", " github ", "a,,b,"})
	want := []string{"agora", "forgejo_write", "github", "a", "b"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("namespaceArgs = %q, want %q", got, want)
	}
	if len(namespaceArgs([]string{",", " "})) != 0 {
		t.Fatalf("blank arguments should give no namespaces")
	}
}

func TestToolArgFlagArrayForm(t *testing.T) {
	var f toolArgFlag
	if err := f.Set("vapula__create_bead.labels[]=order:*,needs:owner"); err != nil {
		t.Fatal(err)
	}
	got := f.limits["vapula__create_bead"]["labels[]"]
	if len(got) != 2 || got[0] != "order:*" || got[1] != "needs:owner" {
		t.Fatalf("limits = %v", f.limits)
	}
	if err := f.limits.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestToolArgFlagForbiddenForm(t *testing.T) {
	var f toolArgFlag
	if err := f.Set("vapula__create_bead.parent!="); err != nil {
		t.Fatal(err)
	}
	if v, ok := f.limits["vapula__create_bead"]["parent!"]; !ok || len(v) != 0 {
		t.Fatalf("limits = %v", f.limits)
	}
	if err := f.Set("vapula__create_bead.parent!=x"); err == nil {
		t.Fatal("values on a forbidden argument must be refused")
	}
}
