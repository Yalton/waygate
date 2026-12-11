package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// TestLongQuietStreamRealScale reproduces the agentbox failure at real
// scale: 150 s with no chunk (past Bifrost's 120 s default idle cut), then a
// 30 s trickle. Role and provider use their defaults. It takes three minutes,
// so it runs only with WAYGATE_LONG_STREAM_TEST=1.
func TestLongQuietStreamRealScale(t *testing.T) {
	if os.Getenv("WAYGATE_LONG_STREAM_TEST") != "1" {
		t.Skip("set WAYGATE_LONG_STREAM_TEST=1 to run the 3-minute real-scale stream test")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		flush()
		select {
		case <-time.After(150 * time.Second):
		case <-r.Context().Done():
			return
		}
		for i := 0; i < 10; i++ {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n")
			flush()
			time.Sleep(3 * time.Second)
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flush()
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: upstream.URL, Keyless: true}},
		Roles:     map[string]config.RoleConfig{"deep": {Provider: "local", Model: "m"}},
	}
	cfg.ApplyDefaults()
	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()

	start := time.Now()
	ch, bErr, err := r.ChatCompletionStream(context.Background(), []byte(`{"model":"deep","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream start: err=%v bErr=%v", err, bErr)
	}
	finished := false
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			t.Fatalf("stream cut after %v: %s", time.Since(start).Round(time.Second), chunk.BifrostError.GetErrorString())
		}
		if resp := chunk.BifrostChatResponse; resp != nil {
			for _, c := range resp.Choices {
				if c.FinishReason != nil && *c.FinishReason == "stop" {
					finished = true
				}
			}
		}
	}
	if !finished {
		t.Fatalf("stream ended after %v without finish_reason", time.Since(start).Round(time.Second))
	}
	t.Logf("stream reached finish_reason after %v", time.Since(start).Round(time.Second))
}
