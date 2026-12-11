package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/router"
)

func TestRequestIDAssignedAndEchoed(t *testing.T) {
	r, err := router.New(context.Background(), &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", Keyless: true}},
		Roles:     map[string]config.RoleConfig{"fast": {Provider: "local", Model: "m"}},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()
	srv := httptest.NewServer(New(r).Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if id := resp.Header.Get("X-Request-Id"); len(id) != 16 {
		t.Fatalf("generated X-Request-Id = %q; want 16 hex chars", id)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/healthz", nil)
	req.Header.Set("X-Request-Id", "caller-trace-1")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if id := resp.Header.Get("X-Request-Id"); id != "caller-trace-1" {
		t.Fatalf("caller X-Request-Id not kept: %q", id)
	}

	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/healthz", nil)
	req.Header.Set("X-Request-Id", "bad id with spaces")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if id := resp.Header.Get("X-Request-Id"); id == "bad id with spaces" || id == "" {
		t.Fatalf("invalid caller id should be replaced, got %q", id)
	}
}
