package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func boolPtr(v bool) *bool { return &v }

func TestRouterChatCompletionsParamsAndPriorityHeaders(t *testing.T) {
	var capturedAuth string
	var capturedBody map[string]any

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		capturedAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &capturedBody)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "upstream-fast",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "hello from upstream",
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     5,
				"completion_tokens": 3,
				"total_tokens":      8,
			},
		})
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local-gpu": {
				Type:           "openai",
				BaseURL:        upstream.URL,
				APIKey:         "default-secret",
				PriorityHeader: "X-Priority",
				PriorityKeys: map[string]string{
					"foreground": "fg-secret",
					"background": "bg-secret",
				},
				TimeoutSeconds: 10,
			},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {
				Provider:      "local-gpu",
				Model:         "upstream-fast",
				AllowFallback: boolPtr(false),
				Params: map[string]any{
					"temperature":      0.2,
					"reasoning_effort": "low",
					"chat_template_kwargs": map[string]any{
						"enable_thinking": false,
						"keep_default":    true,
					},
				},
			},
		},
	}

	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	// Call with foreground priority header and a partial override of chat_template_kwargs.
	reqBody := []byte(`{
		"model": "local-fast",
		"messages": [{"role": "user", "content": "hi"}],
		"chat_template_kwargs": {"enable_thinking": true}
	}`)
	headers := http.Header{}
	headers.Set("X-Priority", "foreground")

	resp, bErr, err := r.ChatCompletion(context.Background(), reqBody, headers)
	if err != nil {
		t.Fatalf("ChatCompletion err: %v", err)
	}
	if bErr != nil {
		t.Fatalf("ChatCompletion bifrost err: %s", bErr.String())
	}
	if resp == nil || len(resp.Choices) != 1 || resp.Choices[0].Message == nil || resp.Choices[0].Message.Content == nil || resp.Choices[0].Message.Content.ContentStr == nil {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if got := *resp.Choices[0].Message.Content.ContentStr; got != "hello from upstream" {
		t.Fatalf("unexpected assistant content: %q", got)
	}
	if capturedAuth != "Bearer fg-secret" {
		t.Fatalf("expected Bearer fg-secret, got %q", capturedAuth)
	}
	if capturedBody["model"] != "upstream-fast" {
		t.Fatalf("expected rewritten model upstream-fast, got %v", capturedBody["model"])
	}
	if capturedBody["temperature"] != 0.2 {
		t.Fatalf("expected default temperature 0.2, got %v", capturedBody["temperature"])
	}
	if capturedBody["reasoning_effort"] != "low" {
		t.Fatalf("expected reasoning_effort=low, got %v", capturedBody["reasoning_effort"])
	}
	ctk, ok := capturedBody["chat_template_kwargs"].(map[string]any)
	if !ok {
		t.Fatalf("expected chat_template_kwargs map in upstream body, got %#v", capturedBody["chat_template_kwargs"])
	}
	if ctk["enable_thinking"] != true {
		t.Fatalf("expected caller override enable_thinking=true, got %v", ctk["enable_thinking"])
	}
	if ctk["keep_default"] != true {
		t.Fatalf("expected deep-merged default keep_default=true, got %v", ctk["keep_default"])
	}

	// Second call with background priority header should use bg-secret.
	headers.Set("X-Priority", "background")
	_, bErr, err = r.ChatCompletion(context.Background(), reqBody, headers)
	if err != nil || bErr != nil {
		t.Fatalf("second ChatCompletion failed: err=%v bErr=%v", err, bErr)
	}
	if capturedAuth != "Bearer bg-secret" {
		t.Fatalf("expected Bearer bg-secret, got %q", capturedAuth)
	}
}

func TestRouterFallbackAndFailFastPolicy(t *testing.T) {
	var primaryHits atomic.Int32
	var fallbackHits atomic.Int32

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"primary down","type":"server_error"}}`))
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-fb",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "fb-model",
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "from fallback"},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer fallback.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"p-primary":  {Type: "openai", BaseURL: primary.URL, APIKey: "k1", TimeoutSeconds: 5},
			"p-fallback": {Type: "openai", BaseURL: fallback.URL, APIKey: "k2", TimeoutSeconds: 5},
		},
		Roles: map[string]config.RoleConfig{
			"fail-fast": {
				Provider:      "p-primary",
				Model:         "m1",
				AllowFallback: boolPtr(false),
				Fallbacks:     []config.FallbackTarget{{Provider: "p-fallback", Model: "fb-model"}},
			},
			"resilient": {
				Provider:      "p-primary",
				Model:         "m1",
				AllowFallback: boolPtr(true),
				Fallbacks:     []config.FallbackTarget{{Provider: "p-fallback", Model: "fb-model"}},
			},
		},
	}

	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	// 1. Fail-fast role must NOT call fallback.
	_, bErr, err := r.ChatCompletion(context.Background(), []byte(`{"model":"fail-fast","messages":[{"role":"user","content":"ping"}]}`), nil)
	if err != nil {
		t.Fatalf("unexpected local err: %v", err)
	}
	if bErr == nil {
		t.Fatal("expected bifrost error for fail-fast role")
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("expected 0 fallback hits for allow_fallback=false, got %d", fallbackHits.Load())
	}

	// 2. Resilient role MUST fall back to p-fallback.
	resp, bErr, err := r.ChatCompletion(context.Background(), []byte(`{"model":"resilient","messages":[{"role":"user","content":"ping"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("expected fallback success, got err=%v bErr=%v", err, bErr)
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("expected 1 fallback hit, got %d", fallbackHits.Load())
	}
	if got := *resp.Choices[0].Message.Content.ContentStr; got != "from fallback" {
		t.Fatalf("unexpected fallback content: %q", got)
	}
}

func TestRouterAnthropicMessagesAndEmbeddings(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-ant",
				"object":  "chat.completion",
				"created": 1700000000,
				"model":   "upstream-chat",
				"choices": []map[string]any{
					{
						"index":         0,
						"message":       map[string]any{"role": "assistant", "content": "anthropic bridged"},
						"finish_reason": "stop",
					},
				},
			})
		case "/v1/embeddings":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"model":  "upstream-embed",
				"data": []map[string]any{
					{"object": "embedding", "index": 0, "embedding": []float64{0.1, 0.2, 0.3}},
				},
				"usage": map[string]any{"prompt_tokens": 2, "total_tokens": 2},
			})
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: upstream.URL, APIKey: "k", TimeoutSeconds: 5},
		},
		Roles: map[string]config.RoleConfig{
			"frontier": {Provider: "local", Model: "upstream-chat"},
			"embed":    {Provider: "local", Model: "upstream-embed"},
		},
	}

	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	// Anthropic /v1/messages bridged to OpenAI-compatible upstream
	antResp, bErr, err := r.Messages(context.Background(), []byte(`{
		"model": "frontier",
		"max_tokens": 64,
		"messages": [{"role": "user", "content": "hello"}]
	}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("Messages failed: err=%v bErr=%v", err, bErr)
	}
	if antResp == nil || len(antResp.Content) == 0 || antResp.Content[0].Text == nil || !strings.Contains(*antResp.Content[0].Text, "anthropic bridged") {
		t.Fatalf("unexpected anthropic response: %+v", antResp)
	}

	// OpenAI /v1/embeddings
	embResp, bErr, err := r.Embeddings(context.Background(), []byte(`{
		"model": "embed",
		"input": "hello world"
	}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("Embeddings failed: err=%v bErr=%v", err, bErr)
	}
	if embResp == nil || len(embResp.Data) != 1 {
		t.Fatalf("unexpected embedding response: %+v", embResp)
	}
}

func TestRouterBaseURLNormalizationAndStreamHealthObserver(t *testing.T) {
	var failNext atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if failNext.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"stream boom","type":"server_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"with-v1":    {Type: "openai", BaseURL: upstream.URL + "/v1", Keyless: true, TimeoutSeconds: 10},
			"without-v1": {Type: "openai", BaseURL: upstream.URL + "/", Keyless: true, TimeoutSeconds: 10},
		},
		Roles: map[string]config.RoleConfig{
			"r-with-v1":    {Provider: "with-v1", Model: "m", TimeoutSeconds: 15},
			"r-without-v1": {Provider: "without-v1", Model: "m"},
		},
	}

	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	var mu sync.Mutex
	type obs struct {
		provider string
		hasErr   bool
	}
	var observed []obs
	r.SetObserver(func(provider string, err error) {
		mu.Lock()
		observed = append(observed, obs{provider: provider, hasErr: err != nil})
		mu.Unlock()
	})

	// 1. Stream call against base_url ending in /v1 should NOT double to /v1/v1/...
	ch, bErr, err := r.ChatCompletionStream(context.Background(), []byte(`{"model":"r-with-v1","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream with-v1 failed: err=%v bErr=%v", err, bErr)
	}
	for range ch {
	}

	// 2. Stream call against base_url without /v1 should also hit /v1/chat/completions.
	ch, bErr, err = r.ChatCompletionStream(context.Background(), []byte(`{"model":"r-without-v1","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream without-v1 failed: err=%v bErr=%v", err, bErr)
	}
	for range ch {
	}

	// 3. Stream failure should record an error observation.
	failNext.Store(true)
	ch, bErr, err = r.ChatCompletionStream(context.Background(), []byte(`{"model":"r-with-v1","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil {
		t.Fatalf("unexpected local err: %v", err)
	}
	if ch != nil {
		for range ch {
		}
	}
	if bErr == nil && len(observed) < 3 {
		t.Fatalf("expected stream error observation")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 3 {
		t.Fatalf("expected 3 stream health observations, got %+v", observed)
	}
	if observed[0].provider != "with-v1" || observed[0].hasErr {
		t.Fatalf("unexpected obs[0]: %+v", observed[0])
	}
	if observed[1].provider != "without-v1" || observed[1].hasErr {
		t.Fatalf("unexpected obs[1]: %+v", observed[1])
	}
	if observed[2].provider != "with-v1" || !observed[2].hasErr {
		t.Fatalf("unexpected obs[2] (expected error): %+v", observed[2])
	}
}

func TestRouterParamMapAndOverrides(t *testing.T) {
	var mu sync.Mutex
	var capturedBody map[string]any

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		mu.Lock()
		capturedBody = decoded
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-params",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "upstream-deep",
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "ok"},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: upstream.URL, Keyless: true, TimeoutSeconds: 10},
		},
		Roles: map[string]config.RoleConfig{
			"mapped": {
				Provider: "local",
				Model:    "upstream-deep",
				ParamMap: map[string]map[string]any{
					"reasoning_effort": {"medium": "high"},
				},
			},
			"overridden": {
				Provider: "local",
				Model:    "upstream-deep",
				ParamOverrides: map[string]any{
					"reasoning_effort": "high",
					"temperature":      0.1,
					"chat_template_kwargs": map[string]any{
						"enable_thinking": false,
					},
				},
			},
			"plain": {
				Provider: "local",
				Model:    "upstream-deep",
			},
			"combined": {
				Provider: "local",
				Model:    "upstream-deep",
				Params: map[string]any{
					"reasoning_effort": "medium",
					"temperature":      0.5,
				},
				ParamMap: map[string]map[string]any{
					"reasoning_effort": {"medium": "high"},
				},
				ParamOverrides: map[string]any{
					"temperature": 0.2,
				},
			},
		},
	}

	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	call := func(body string) map[string]any {
		t.Helper()
		_, bErr, err := r.ChatCompletion(context.Background(), []byte(body), nil)
		if err != nil || bErr != nil {
			t.Fatalf("ChatCompletion failed: err=%v bErr=%v", err, bErr)
		}
		mu.Lock()
		defer mu.Unlock()
		return capturedBody
	}

	// 1. Caller medium + map {medium: high} forwards high.
	got := call(`{"model":"mapped","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"medium"}`)
	if got["reasoning_effort"] != "high" {
		t.Fatalf("expected mapped reasoning_effort=high, got %#v", got["reasoning_effort"])
	}

	// 2. Caller low + map {medium: high} leaves unmapped value untouched.
	got = call(`{"model":"mapped","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`)
	if got["reasoning_effort"] != "low" {
		t.Fatalf("expected unmapped reasoning_effort=low, got %#v", got["reasoning_effort"])
	}

	// 3. Caller omits reasoning_effort + map only -> key is not injected.
	got = call(`{"model":"mapped","messages":[{"role":"user","content":"hi"}]}`)
	if _, exists := got["reasoning_effort"]; exists {
		t.Fatalf("expected reasoning_effort to be absent when caller omitted it, got %#v", got["reasoning_effort"])
	}

	// 4. Caller value + override forwards the override (scalar and nested map).
	got = call(`{
		"model":"overridden",
		"messages":[{"role":"user","content":"hi"}],
		"reasoning_effort":"low",
		"temperature":0.9,
		"chat_template_kwargs":{"enable_thinking":true,"keep":"yes"}
	}`)
	if got["reasoning_effort"] != "high" {
		t.Fatalf("expected overridden reasoning_effort=high, got %#v", got["reasoning_effort"])
	}
	if got["temperature"] != 0.1 {
		t.Fatalf("expected overridden temperature=0.1, got %#v", got["temperature"])
	}
	ctk, ok := got["chat_template_kwargs"].(map[string]any)
	if !ok {
		t.Fatalf("expected chat_template_kwargs map, got %#v", got["chat_template_kwargs"])
	}
	if ctk["enable_thinking"] != false || ctk["keep"] != "yes" {
		t.Fatalf("expected overridden enable_thinking=false and preserved keep=yes, got %#v", ctk)
	}

	// 5. Caller omits key + override injects the override.
	got = call(`{"model":"overridden","messages":[{"role":"user","content":"hi"}]}`)
	if got["reasoning_effort"] != "high" {
		t.Fatalf("expected injected override reasoning_effort=high, got %#v", got["reasoning_effort"])
	}

	// 6. Combined precedence: default medium -> mapped to high; caller temperature -> overridden to 0.2.
	got = call(`{"model":"combined","messages":[{"role":"user","content":"hi"}],"temperature":0.9}`)
	if got["reasoning_effort"] != "high" {
		t.Fatalf("expected default medium mapped to high, got %#v", got["reasoning_effort"])
	}
	if got["temperature"] != 0.2 {
		t.Fatalf("expected overridden temperature=0.2, got %#v", got["temperature"])
	}

	// 7. Role with no new fields leaves body unchanged (no injected params).
	got = call(`{"model":"plain","messages":[{"role":"user","content":"hi"}],"temperature":0.7}`)
	if got["temperature"] != 0.7 {
		t.Fatalf("expected caller temperature=0.7 unchanged, got %#v", got["temperature"])
	}
	if _, exists := got["reasoning_effort"]; exists {
		t.Fatalf("expected reasoning_effort absent on plain role, got %#v", got["reasoning_effort"])
	}
}

func TestApplyRoleParamsUnchangedWhenAbsent(t *testing.T) {
	raw := []byte(`{"model":"plain","messages":[{"role":"user","content":"hi"}],"temperature":0.7}`)
	got, err := ApplyRoleParams(raw, config.RoleConfig{Provider: "local", Model: "m"})
	if err != nil {
		t.Fatalf("ApplyRoleParams error: %v", err)
	}
	if string(got) != string(raw) {
		t.Fatalf("expected raw body unchanged when no role params configured, got %s", got)
	}
}
