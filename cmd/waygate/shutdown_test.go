package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/server"
)

const (
	testGrace = 300 * time.Millisecond
	testLimit = 1500 * time.Millisecond
)

// startGateway serves a router whose only provider is upstreamURL through a
// real http.Server wired the way serve wires it.
func startGateway(t *testing.T, upstreamURL string) (string, *http.Server, context.CancelCauseFunc, *router.Router) {
	t.Helper()
	r, err := router.New(context.Background(), &config.Config{
		Auth:      config.AuthConfig{VirtualKeys: []config.VirtualKey{{Name: "t", Key: "wg-t", AllowedRoles: []string{"*"}}}},
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: upstreamURL, Keyless: true}},
		Roles:     map[string]config.RoleConfig{"deep": {Provider: "local", Model: "m"}},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	requestCtx, cancelRequests := context.WithCancelCause(context.Background())
	hs := &http.Server{
		Handler:     server.New(r).Handler(),
		BaseContext: func(net.Listener) context.Context { return requestCtx },
	}
	go func() { _ = hs.Serve(ln) }()
	return "http://" + ln.Addr().String(), hs, cancelRequests, r
}

type apiCase struct {
	name string
	path string
	body string // %t is the stream flag
}

var apis = []apiCase{
	{"openai", "/v1/chat/completions", `{"model":"deep","stream":%t,"messages":[{"role":"user","content":"hi"}]}`},
	{"anthropic", "/v1/messages", `{"model":"deep","max_tokens":64,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`},
}

type gatewayResult struct {
	status int
	body   string
}

// callGateway posts a model call and returns its status and full body.
func callGateway(base string, api apiCase, stream bool) <-chan gatewayResult {
	out := make(chan gatewayResult, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, base+api.path, strings.NewReader(fmt.Sprintf(api.body, stream)))
		req.Header.Set("Authorization", "Bearer wg-t")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- gatewayResult{body: "transport error: " + err.Error()}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		out <- gatewayResult{status: resp.StatusCode, body: string(b)}
	}()
	return out
}

func timedShutdown(t *testing.T, hs *http.Server, cancel context.CancelCauseFunc, r *router.Router) time.Duration {
	t.Helper()
	start := time.Now()
	done := make(chan struct{})
	go func() {
		_ = gracefulShutdown(hs, cancel, r, testGrace, testLimit)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testLimit + 3*time.Second):
		t.Fatalf("gracefulShutdown did not return within its %s limit", testLimit)
	}
	return time.Since(start)
}

// A long stream in flight must not hold shutdown: it is cancelled after the
// grace period, the upstream call ends, and the client gets a retryable
// shutdown error instead of [DONE] (waygate-6w3).
func TestShutdownCutsLongStream(t *testing.T) {
	for _, api := range apis {
		t.Run(api.name, func(t *testing.T) {
			upstreamGone := make(chan struct{})
			started := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(upstreamGone)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				close(started)
				for {
					_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-time.After(50 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
				}
			}))
			defer upstream.Close()

			base, hs, cancel, r := startGateway(t, upstream.URL)
			got := callGateway(base, api, true)
			<-started

			took := timedShutdown(t, hs, cancel, r)
			if took < testGrace {
				t.Errorf("shutdown took %s; in-flight requests should get the %s grace period", took, testGrace)
			}
			select {
			case <-upstreamGone:
			case <-time.After(3 * time.Second):
				t.Fatalf("upstream stream not cancelled by shutdown")
			}
			res := <-got
			if !strings.Contains(res.body, "waygate is shutting down") {
				t.Errorf("stream did not end with the shutdown error; tail: %q", tail(res.body))
			}
			if strings.Contains(res.body, "[DONE]") || strings.Contains(res.body, "message_stop") {
				t.Errorf("cut-short stream ended normally; tail: %q", tail(res.body))
			}
		})
	}
}

// A call Bifrost cannot cancel (upstream holds its headers; waygate-4ax) must
// not hold the process past the shutdown limit, and the client still gets the
// shutdown error.
func TestShutdownBoundedWhenUpstreamHoldsHeaders(t *testing.T) {
	for _, api := range apis {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", api.name, stream), func(t *testing.T) {
				release := make(chan struct{})
				started := make(chan struct{}, 1)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					started <- struct{}{}
					<-release
				}))
				defer upstream.Close()
				defer close(release)

				base, hs, cancel, r := startGateway(t, upstream.URL)
				got := callGateway(base, api, stream)
				<-started

				took := timedShutdown(t, hs, cancel, r)
				if took > testLimit+time.Second {
					t.Errorf("shutdown took %s, limit %s", took, testLimit)
				}
				select {
				case res := <-got:
					if !strings.Contains(res.body, "waygate is shutting down") {
						t.Errorf("client did not get the shutdown error: %q", tail(res.body))
					}
					if res.status != http.StatusServiceUnavailable {
						t.Errorf("status %d, want 503", res.status)
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("client got no answer")
				}
			})
		}
	}
}

// A stream whose finish reason already went out keeps its normal end even if
// the shutdown cancel lands before the handler returns.
func TestShutdownKeepsFinishedStreamEnd(t *testing.T) {
	sent := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n")
		w.(http.Flusher).Flush()
		close(sent)
		<-r.Context().Done() // never sends [DONE]; only the cancel ends it
	}))
	defer upstream.Close()

	base, hs, cancel, r := startGateway(t, upstream.URL)
	got := callGateway(base, apis[0], true)
	<-sent
	timedShutdown(t, hs, cancel, r)
	res := <-got
	if strings.Contains(res.body, "server_shutdown") {
		t.Errorf("finished stream got the shutdown error; tail: %q", tail(res.body))
	}
}

func tail(s string) string {
	if len(s) > 300 {
		return s[len(s)-300:]
	}
	return s
}
