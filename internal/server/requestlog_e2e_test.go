package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/router"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// An upstream that drops the connection mid-stream must be logged as
// upstream_error through the real handler, even though net/http cancels the
// request context as soon as the handler returns after the error chunk.
func TestStreamUpstreamDropLoggedAsUpstreamError(t *testing.T) {
	buf := &lockedBuf{}
	prev := router.SetRequestLogger(slog.New(slog.NewTextHandler(buf, nil)))
	defer router.SetRequestLogger(prev)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n")
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer upstream.Close()

	r, err := router.New(context.Background(), &config.Config{
		Auth:      config.AuthConfig{VirtualKeys: []config.VirtualKey{{Name: "t", Key: "wg-t", AllowedRoles: []string{"*"}}}},
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: upstream.URL, Keyless: true}},
		Roles:     map[string]config.RoleConfig{"deep": {Provider: "local", Model: "m"}},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()
	srv := httptest.NewServer(New(r).Handler())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deep","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer wg-t")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "drop-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out := buf.String()
		if strings.Contains(out, "request_id=drop-1") {
			if !strings.Contains(out, "end=upstream_error") {
				t.Fatalf("upstream drop logged with wrong end reason:\n%s", out)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no log line for request drop-1:\n%s", buf.String())
}
