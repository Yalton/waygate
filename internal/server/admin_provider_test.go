package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
)

// The provider form in /ui reads the saved provider, changes the fields it
// shows and saves the whole of it. That must leave every other setting alone,
// secrets included, although the answer masks them.
func TestProviderReadThenSaveKeepsEverySetting(t *testing.T) {
	private := false
	full := config.ProviderConfig{
		Type: "openai", BaseURL: "http://127.0.0.1:9/v1", APIKey: "main-secret",
		PriorityHeader: "X-Priority", PriorityKeys: map[string]string{"default": "main-secret", "high": "high-secret"},
		ExtraHeaders: map[string]string{"X-Team": "blue", "Authorization": "Bearer extra-secret"},
		HealthURL:    "http://127.0.0.1:9/health", MaxRetries: 4, AllowPrivateNetwork: &private,
	}
	seed := &config.Config{
		Auth:      config.AuthConfig{AdminToken: "admin"},
		Providers: map[string]config.ProviderConfig{"p1": full},
		Roles:     map[string]config.RoleConfig{"fast": {Provider: "p1", Model: "m1"}},
	}
	seed.ApplyDefaults()
	st, err := state.NewStoreWithKey(seed, filepath.Join(t.TempDir(), "state.json"), "test-state-key")
	if err != nil {
		t.Fatal(err)
	}
	r, err := router.New(context.Background(), st.EffectiveConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown()
	h := New(r, WithStateStore(st)).Handler()
	do := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/admin/providers/p1", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", method, rec.Code, rec.Body)
		}
		return rec
	}

	got := do(http.MethodGet, "")
	if strings.Contains(got.Body.String(), "-secret") {
		t.Fatalf("GET shows a secret: %s", got.Body)
	}
	var answer struct {
		Provider map[string]any `json:"provider"`
	}
	if err := json.Unmarshal(got.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	answer.Provider["base_url"] = "http://127.0.0.1:9/v2"
	body, _ := json.Marshal(answer.Provider)
	do(http.MethodPut, string(body))

	want := full
	want.BaseURL = "http://127.0.0.1:9/v2"
	if saved := st.EffectiveConfig().Providers["p1"]; !reflect.DeepEqual(saved, want) {
		t.Fatalf("saved provider differs from the one read:\n got %+v\nwant %+v", saved, want)
	}
}
