package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func fakeCreateAPI(t *testing.T, got *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/keys" {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"key":{"name":"tester","allowed_roles":["none"],"allowed_namespaces":["vapula"],"allowed_tools":["vapula__list_beads"],"overridden":[],"source":"runtime"},"secret":"wg-tester-abc"}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestKeyCreateWritesSecretFile(t *testing.T) {
	var got map[string]any
	srv := fakeCreateAPI(t, &got)
	path := filepath.Join(t.TempDir(), "waygate.key")
	var out bytes.Buffer
	err := RunKeyCommand([]string{"create", "tester", "--url", srv.URL, "--admin-token", "a",
		"--roles", "none", "--namespaces", "vapula", "--tools", "vapula__list_beads", "--secret-file", path}, nil, &out)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got["name"] != "tester" || got["allowed_tools"] == nil {
		t.Fatalf("request = %v", got)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "wg-tester-abc\n" {
		t.Fatalf("secret file = %q, %v", b, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %v", info.Mode().Perm())
	}
	if strings.Contains(out.String(), "wg-tester-abc") {
		t.Fatalf("secret printed although --secret-file was given: %s", out.String())
	}

	// An existing file is never overwritten, and no key is created.
	got = nil
	err = RunKeyCommand([]string{"create", "tester2", "--url", srv.URL, "--admin-token", "a",
		"--roles", "none", "--namespaces", "vapula", "--secret-file", path}, nil, &out)
	if err == nil || got != nil {
		t.Fatalf("create over an existing file: err=%v request=%v", err, got)
	}
}

func TestKeySetToolArgRepeatedMerges(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = nil
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"key":{"name":"supervisor","allowed_roles":[],"allowed_namespaces":["vapula"],"allowed_tools":["vapula__add_label"],"allowed_tool_args":{"vapula__add_label":{"label":["agent:hands-on","goal:0"]}},"overridden":["allowed_tool_args"],"source":"waygate.yaml"}}`)
	}))
	defer srv.Close()
	var out bytes.Buffer
	// Two --tool-arg flags for the same argument must keep both values; the
	// last one must not silently drop the first (CIT-1009). Repeating an
	// identical value does not duplicate it.
	err := RunKeyCommand([]string{"set", "supervisor", "--url", srv.URL, "--admin-token", "a",
		"--tool-arg", "vapula__add_label.label=agent:hands-on",
		"--tool-arg", "vapula__add_label.label=goal:0",
		"--tool-arg", "vapula__add_label.label=agent:hands-on"}, nil, &out)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	if string(raw) != `{"allowed_tool_args":{"vapula__add_label":{"label":["agent:hands-on","goal:0"]}}}` {
		t.Fatalf("request = %s", raw)
	}
	if !strings.Contains(out.String(), "limit:      vapula__add_label.label = agent:hands-on, goal:0") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestKeyHash(t *testing.T) {
	var out bytes.Buffer
	if err := RunKeyCommand([]string{"hash"}, strings.NewReader("s3cret\n"), &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != config.HashKey("s3cret") {
		t.Fatalf("hash = %q", out.String())
	}
	if err := RunKeyCommand([]string{"hash"}, strings.NewReader(" \n"), &out); err == nil {
		t.Fatal("hash of an empty secret should fail")
	}
}

func TestKeySetToolArg(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = nil
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"key":{"name":"supervisor","allowed_roles":[],"allowed_namespaces":["vapula"],"allowed_tools":["vapula__add_label"],"allowed_tool_args":{"vapula__add_label":{"label":["agent:hands-on"]}},"overridden":["allowed_tool_args"],"source":"waygate.yaml"}}`)
	}))
	defer srv.Close()
	var out bytes.Buffer
	if err := RunKeyCommand([]string{"set", "supervisor", "--url", srv.URL, "--admin-token", "a",
		"--tool-arg", "vapula__add_label.label=agent:hands-on"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	if string(raw) != `{"allowed_tool_args":{"vapula__add_label":{"label":["agent:hands-on"]}}}` {
		t.Fatalf("request = %s", raw)
	}
	if !strings.Contains(out.String(), "limit:      vapula__add_label.label = agent:hands-on") {
		t.Fatalf("output = %s", out.String())
	}
	if err := RunKeyCommand([]string{"set", "supervisor", "--url", srv.URL, "--admin-token", "a", "--tool-arg", "none"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(body); string(raw) != `{"allowed_tool_args":{}}` {
		t.Fatalf("clear request = %s", raw)
	}
	for _, bad := range []string{"vapula__add_label=agent", "vapula__add_label.label=", ".label=x"} {
		if err := RunKeyCommand([]string{"set", "s", "--url", srv.URL, "--admin-token", "a", "--tool-arg", bad}, nil, &out); err == nil {
			t.Errorf("--tool-arg %q accepted", bad)
		}
	}
}
