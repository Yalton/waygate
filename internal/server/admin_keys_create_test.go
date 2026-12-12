package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
)

// waygate-snm: an admin creates a key at runtime. Its secret is returned
// once and works at once; only its SHA-256 is stored; it survives a restart;
// deleting it locks it out. A waygate.yaml key given as key_sha256 works too.
func TestAdminCreateKeyThroughHTTP(t *testing.T) {
	vapula := fakeMCPUpstream(t, "submit_job", "list_beads")
	agora := fakeMCPUpstream(t, "post")
	hashed := "wg-hashed-secret"
	seedYAML := `
auth:
  admin_token: admin-secret
  virtual_keys:
    - name: paperclip
      key: wg-paperclip-secret
      allowed_roles: [disabled]
      allowed_namespaces: [vapula]
    - name: hashed
      key_sha256: ` + config.HashKey(hashed) + `
      allowed_roles: [disabled]
      allowed_namespaces: [agora]
providers: {up: {type: openai, base_url: "http://127.0.0.1:1/v1", keyless: true}}
roles: {fast: {provider: up, model: m}}
mcp:
  servers:
    vapula: {transport: http, url: "` + vapula.URL + `"}
    agora: {transport: http, url: "` + agora.URL + `"}
`
	seed, err := config.Parse([]byte(seedYAML), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")

	serve := func() *httptest.Server {
		t.Helper()
		st, err := state.NewStore(seed, statePath)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		eff := st.EffectiveConfig()
		r, err := router.New(context.Background(), eff)
		if err != nil {
			t.Fatalf("router.New: %v", err)
		}
		t.Cleanup(r.Shutdown)
		sb := mcp.NewSwitchboard(eff.MCP)
		t.Cleanup(func() { _ = sb.Close() })
		srv := httptest.NewServer(New(r, WithSwitchboard(sb), WithStateStore(st)).Handler())
		t.Cleanup(srv.Close)
		return srv
	}
	srv := serve()
	do := func(method, path, token, body string) (int, string) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	tools := func(token string) (int, string) {
		return do(http.MethodPost, "/mcp", token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	}

	// The waygate.yaml key stored as a hash authenticates.
	if code, out := tools(hashed); code != http.StatusOK || !strings.Contains(out, "agora__post") || strings.Contains(out, "vapula__") {
		t.Fatalf("key_sha256 seed key tools/list = %d %s", code, out)
	}

	// Bad creates are refused.
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"name":"x","allowed_roles":["none"]}`, http.StatusBadRequest},                                        // no namespaces
		{`{"name":"x","allowed_namespaces":["vapula"]}`, http.StatusBadRequest},                                 // no roles
		{`{"name":"Bad Name","allowed_roles":["none"],"allowed_namespaces":["vapula"]}`, http.StatusBadRequest}, // name
		{`{"name":"x","allowed_roles":["none"],"allowed_namespaces":["vaplua"]}`, http.StatusBadRequest},        // typo
		{`{"name":"x","key":"mine","allowed_roles":["none"],"allowed_namespaces":["vapula"]}`, http.StatusBadRequest},
		{`{"name":"paperclip","allowed_roles":["none"],"allowed_namespaces":["vapula"]}`, http.StatusConflict},
	} {
		if code, out := do(http.MethodPost, "/api/v1/admin/keys", "admin-secret", tc.body); code != tc.want {
			t.Fatalf("POST %s = %d (%s), want %d", tc.body, code, out, tc.want)
		}
	}
	if code, _ := do(http.MethodPost, "/api/v1/admin/keys", "wg-paperclip-secret",
		`{"name":"x","allowed_roles":["none"],"allowed_namespaces":["vapula"]}`); code != http.StatusForbidden {
		t.Fatalf("client key POST = %d, want 403", code)
	}

	code, out := do(http.MethodPost, "/api/v1/admin/keys", "admin-secret",
		`{"name":"tester","allowed_roles":["none"],"allowed_namespaces":["vapula"],"allowed_tools":["vapula__list_beads"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, out)
	}
	var created struct {
		Key    config.KeyView `json:"key"`
		Secret string         `json:"secret"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil || !strings.HasPrefix(created.Secret, "wg-tester-") {
		t.Fatalf("create response = %s", out)
	}
	if created.Key.Source != config.KeySourceRuntime {
		t.Errorf("source = %q, want runtime", created.Key.Source)
	}
	secret := created.Secret

	// The new key works at once, with only its tools and no model access.
	if code, out := tools(secret); code != http.StatusOK || !strings.Contains(out, "vapula__list_beads") || strings.Contains(out, "submit_job") || strings.Contains(out, "agora__") {
		t.Fatalf("new key tools/list = %d %s", code, out)
	}
	if code, _ := do(http.MethodPost, "/v1/chat/completions", secret, `{"model":"fast","messages":[{"role":"user","content":"hi"}]}`); code != http.StatusForbidden {
		t.Fatalf("new key chat = %d, want 403", code)
	}

	// Only the hash is stored, and no other response carries the secret.
	raw, _ := os.ReadFile(statePath)
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), config.HashKey(secret)) {
		t.Fatalf("state file should hold the hash, not the secret: %s", raw)
	}
	if _, out := do(http.MethodGet, "/api/v1/admin/keys", "admin-secret", ""); strings.Contains(out, secret) || strings.Contains(out, config.HashKey(secret)) {
		t.Fatalf("key list leaks the secret or its hash: %s", out)
	}

	// It survives a restart.
	srv = serve()
	if code, out := tools(secret); code != http.StatusOK || !strings.Contains(out, "vapula__list_beads") {
		t.Fatalf("after restart tools/list = %d %s", code, out)
	}

	// waygate.yaml keys cannot be deleted here; runtime keys can.
	if code, out := do(http.MethodDelete, "/api/v1/admin/keys/paperclip", "admin-secret", ""); code != http.StatusConflict {
		t.Fatalf("delete seed key = %d %s, want 409", code, out)
	}
	if code, out := do(http.MethodDelete, "/api/v1/admin/keys/tester", "admin-secret", ""); code != http.StatusOK {
		t.Fatalf("delete = %d %s", code, out)
	}
	if code, _ := tools(secret); code != http.StatusUnauthorized {
		t.Fatalf("deleted key tools/list = %d, want 401", code)
	}
	if code, _ := do(http.MethodDelete, "/api/v1/admin/keys/tester", "admin-secret", ""); code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", code)
	}
}
