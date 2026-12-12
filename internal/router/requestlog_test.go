package router

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/config"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureRequestLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	saved := requestLogger
	requestLogger = slog.New(slog.NewTextHandler(buf, nil))
	t.Cleanup(func() { requestLogger = saved })
	return buf
}

func waitForLog(t *testing.T, buf *syncBuffer, want ...string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out := buf.String()
		ok := true
		for _, w := range want {
			if !strings.Contains(out, w) {
				ok = false
				break
			}
		}
		if ok {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("log missing %q; got:\n%s", want, buf.String())
	return ""
}

func logRouter(t *testing.T, upstreamURL string, role config.RoleConfig) *Router {
	t.Helper()
	role.Provider = "local"
	role.Model = "m"
	r, err := New(context.Background(), &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: upstreamURL, Keyless: true}},
		Roles:     map[string]config.RoleConfig{"deep": role},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	t.Cleanup(r.Shutdown)
	return r
}

func TestRequestLogDoneWithUsageAndTTFT(t *testing.T) {
	buf := captureRequestLog(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	r := logRouter(t, upstream.URL, config.RoleConfig{})

	ctx := WithRequestID(context.Background(), "req-abc")
	ch, bErr, err := r.ChatCompletionStream(ctx, []byte(`{"model":"deep","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream: err=%v bErr=%v", err, bErr)
	}
	for range ch {
	}
	out := waitForLog(t, buf, "request_id=req-abc", "role=deep", "end=done", "stream=true", "ttft_ms=", "prompt_tokens=7", "completion_tokens=3")
	if n := strings.Count(out, "model call"); n != 1 {
		t.Fatalf("want exactly one log line, got %d:\n%s", n, out)
	}
}

// Waygate itself sets no deadline on model calls (waygate-8ht), but a caller
// context that carries one must still be logged as "deadline".
func TestEndReasonClassification(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	base, stop := context.WithCancelCause(context.Background())
	stop(ErrShuttingDown)
	shutdown, cancelShutdown := context.WithCancel(base) // a request under the server's base context
	defer cancelShutdown()
	bErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "boom"}}
	cases := []struct {
		name         string
		client, call context.Context
		err          *schemas.BifrostError
		want         string
	}{
		{"done", context.Background(), context.Background(), nil, EndDone},
		{"client cancel wins over error", cancelled, cancelled, bErr, EndClientCancel},
		{"deadline", expired, expired, bErr, EndDeadline},
		{"shutdown is not the client's cancel", shutdown, shutdown, bErr, EndShutdown},
		{"upstream error", context.Background(), context.Background(), bErr, EndUpstreamError},
	}
	for _, c := range cases {
		if got := endReason(c.client, c.call, c.err); got != c.want {
			t.Errorf("%s: endReason = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRequestLogClientCancel(t *testing.T) {
	buf := captureRequestLog(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-time.After(50 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer upstream.Close()
	r := logRouter(t, upstream.URL, config.RoleConfig{})

	ctx, cancel := context.WithCancel(context.Background())
	ch, bErr, err := r.ChatCompletionStream(ctx, []byte(`{"model":"deep","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream: err=%v bErr=%v", err, bErr)
	}
	<-ch
	cancel()
	go func() {
		for range ch {
		}
	}()
	waitForLog(t, buf, "end=client_cancel")
}

func TestRequestLogUpstreamError(t *testing.T) {
	buf := captureRequestLog(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom","type":"server_error"}}`))
	}))
	defer upstream.Close()
	r := logRouter(t, upstream.URL, config.RoleConfig{})

	_, _, _ = r.ChatCompletion(context.Background(), []byte(`{"model":"deep","messages":[{"role":"user","content":"hi"}]}`), nil)
	waitForLog(t, buf, "end=upstream_error", "level=WARN", "error=")
}

// A dial or upstream timeout inside the Bifrost error is the upstream's
// failure: Waygate sets no deadline, so only a caller deadline is "deadline".
func TestEndReasonUpstreamTimeoutIsUpstreamError(t *testing.T) {
	bErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "dial timeout", Error: context.DeadlineExceeded}}
	if got := endReason(context.Background(), context.Background(), bErr); got != EndUpstreamError {
		t.Fatalf("endReason = %q, want %q", got, EndUpstreamError)
	}
}

// A stream that sent its finish_reason and closed cleanly is "done" even if
// the client goes away before the relay notices the end.
func TestCleanStreamEndIsDoneAfterLateCancel(t *testing.T) {
	buf := captureRequestLog(t)
	r := &Router{}
	clientCtx, cancel := context.WithCancel(context.Background())
	in := make(chan *schemas.BifrostStreamChunk)
	lg := startCall(WithRequestID(clientCtx, "late-1"), "chat", "deep", "local", "m", true)
	out := r.observeStream(clientCtx, nil, lg, "local", in, func() {}, func() {})
	stop := "stop"
	in <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{FinishReason: &stop}},
	}}
	<-out
	cancel()
	close(in)
	for range out {
	}
	waitForLog(t, buf, "request_id=late-1", "end=done")
}

// When the primary fails and a fallback answers, the log names the provider
// and model that actually served the call.
func TestRequestLogNamesFallbackProvider(t *testing.T) {
	buf := captureRequestLog(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"down","type":"server_error"}}`))
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","created":1,"model":"m2","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer good.Close()
	r, err := New(context.Background(), &config.Config{
		Providers: map[string]config.ProviderConfig{
			"primary": {Type: "openai", BaseURL: bad.URL, Keyless: true},
			"backup":  {Type: "openai", BaseURL: good.URL, Keyless: true},
		},
		Roles: map[string]config.RoleConfig{"deep": {
			Provider: "primary", Model: "m1",
			Fallbacks: []config.FallbackTarget{{Provider: "backup", Model: "m2"}},
		}},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	t.Cleanup(r.Shutdown)
	_, bErr, err := r.ChatCompletion(context.Background(), []byte(`{"model":"deep","messages":[{"role":"user","content":"hi"}]}`), nil)
	if err != nil || bErr != nil {
		t.Fatalf("call: err=%v bErr=%v", err, bErr)
	}
	waitForLog(t, buf, "provider=backup", "model=m2", "fallback=true", "end=done")
}

// A stream that closes without a finish_reason after the client left was cut
// short by the client, not completed.
func TestStreamClosedWithoutFinishAfterCancelIsClientCancel(t *testing.T) {
	buf := captureRequestLog(t)
	r := &Router{}
	clientCtx, cancel := context.WithCancel(context.Background())
	in := make(chan *schemas.BifrostStreamChunk)
	lg := startCall(WithRequestID(clientCtx, "cut-1"), "chat", "deep", "local", "m", true)
	out := r.observeStream(clientCtx, nil, lg, "local", in, func() {}, func() {})
	in <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{}}
	<-out
	cancel()
	close(in)
	for range out {
	}
	waitForLog(t, buf, "request_id=cut-1", "end=client_cancel")
}
