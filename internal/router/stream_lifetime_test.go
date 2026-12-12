package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/config"
)

// These tests cover waygate-8ht: Waygate never ends a model stream on its
// own. Only the client (by disconnecting) or the upstream (by finishing or
// failing) may end it.

const chunkFmt = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":%s}]}\n\n"

func writeChunk(w http.ResponseWriter, content string, finish bool) {
	fr := "null"
	if finish {
		fr = `"stop"`
	}
	_, _ = fmt.Fprintf(w, chunkFmt, content, fr)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func streamRouter(t *testing.T, upstreamURL string) *Router {
	t.Helper()
	// Role and provider use their defaults: no timeout of any kind is set.
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: upstreamURL, Keyless: true},
		},
		Roles: map[string]config.RoleConfig{
			"deep": {Provider: "local", Model: "m"},
		},
	}
	r, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	t.Cleanup(r.Shutdown)
	return r
}

const streamBody = `{"model":"deep","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// collect drains a stream and reports whether a finish_reason arrived and the
// first error seen.
func collect(ch chan *schemas.BifrostStreamChunk) (finished bool, content string, streamErr *schemas.BifrostError) {
	var sb strings.Builder
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil && streamErr == nil {
			streamErr = chunk.BifrostError
		}
		if resp := chunk.BifrostChatResponse; resp != nil {
			for _, c := range resp.Choices {
				if c.FinishReason != nil && *c.FinishReason != "" {
					finished = true
				}
				if c.ChatStreamResponseChoice != nil && c.ChatStreamResponseChoice.Delta != nil && c.ChatStreamResponseChoice.Delta.Content != nil {
					sb.WriteString(*c.ChatStreamResponseChoice.Delta.Content)
				}
			}
		}
	}
	return finished, sb.String(), streamErr
}

// TestStreamIdleTimeoutIsWaygates proves Bifrost takes its per-chunk idle
// timeout from Waygate's provider config on the openai path, so the
// production value (streamIdleTimeoutSeconds) is the one in force.
func TestStreamIdleTimeoutIsWaygates(t *testing.T) {
	if streamIdleTimeoutSeconds < 24*60*60 {
		t.Fatalf("production stream idle timeout is %ds; Waygate must not end quiet streams", streamIdleTimeoutSeconds)
	}
	saved := streamIdleTimeoutSeconds
	streamIdleTimeoutSeconds = 1
	t.Cleanup(func() { streamIdleTimeoutSeconds = saved })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeChunk(w, "a", false)
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
			return
		}
		writeChunk(w, "b", true)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	r := streamRouter(t, upstream.URL)
	start := time.Now()
	ch, bErr, err := r.ChatCompletionStream(context.Background(), []byte(streamBody), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream start: err=%v bErr=%v", err, bErr)
	}
	finished, _, _ := collect(ch)
	if finished {
		t.Fatalf("stream finished; expected the 1s test idle timeout to cut it")
	}
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("stream ended after %v; idle timeout from provider config was not applied", d)
	}
}

// TestQuietThenSlowStreamReachesFinish runs a scaled-down version of a slow
// agentbox turn: a quiet stretch with no chunks, then a slow trickle. With
// default role and provider config the stream must reach finish_reason.
func TestQuietThenSlowStreamReachesFinish(t *testing.T) {
	quiet, trickle := 2*time.Second, 3*time.Second
	runQuietThenSlow(t, quiet, trickle)
}

func runQuietThenSlow(t *testing.T, quiet, trickle time.Duration) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-time.After(quiet):
		case <-r.Context().Done():
			return
		}
		step := trickle / 10
		for i := 0; i < 10; i++ {
			writeChunk(w, "x", false)
			select {
			case <-time.After(step):
			case <-r.Context().Done():
				return
			}
		}
		writeChunk(w, "!", true)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	r := streamRouter(t, upstream.URL)
	ch, bErr, err := r.ChatCompletionStream(context.Background(), []byte(streamBody), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream start: err=%v bErr=%v", err, bErr)
	}
	finished, content, streamErr := collect(ch)
	if streamErr != nil {
		t.Fatalf("stream error: %s", streamErr.GetErrorString())
	}
	if !finished || content != "xxxxxxxxxx!" {
		t.Fatalf("stream did not complete: finished=%v content=%q", finished, content)
	}
}

// TestClientDisconnectCancelsUpstream covers both a disconnect mid-stream and
// one before the upstream has sent anything: in each case the upstream
// request must be cancelled and the relay channel must close.
func TestClientDisconnectCancelsUpstream(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstChunk  bool
		cancelAfter time.Duration
	}{
		{"mid-stream", true, 0},
		{"before-first-byte", false, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstreamGone := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(upstreamGone)
				if tc.firstChunk {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					for {
						writeChunk(w, "x", false)
						select {
						case <-time.After(100 * time.Millisecond):
						case <-r.Context().Done():
							return
						}
					}
				}
				// net/http notices a closed client connection only after the
				// handler has read the request body.
				_, _ = io.Copy(io.Discard, r.Body)
				// Hold the response headers, as a model does while it reads a
				// long prompt. The client's cancel must close the upstream
				// socket while it waits (waygate-4ax), not at the first read.
				select {
				case <-time.After(30 * time.Second):
				case <-r.Context().Done():
				}
			}))
			defer upstream.Close()

			r := streamRouter(t, upstream.URL)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			type started struct {
				ch   chan *schemas.BifrostStreamChunk
				bErr *schemas.BifrostError
				err  error
			}
			startc := make(chan started, 1)
			go func() {
				ch, bErr, err := r.ChatCompletionStream(ctx, []byte(streamBody), nil)
				startc <- started{ch, bErr, err}
			}()

			var ch chan *schemas.BifrostStreamChunk
			if tc.firstChunk {
				s := <-startc
				if s.err != nil || s.bErr != nil {
					t.Fatalf("stream start: err=%v bErr=%v", s.err, s.bErr)
				}
				ch = s.ch
				<-ch // one chunk arrived; now the client goes away
				cancel()
			} else {
				time.Sleep(tc.cancelAfter)
				cancel()
				s := <-startc
				ch = s.ch
			}

			select {
			case <-upstreamGone:
			case <-time.After(2 * time.Second):
				t.Fatalf("upstream request was not cancelled within 2 s of the client disconnecting")
			}
			if ch != nil {
				done := make(chan struct{})
				go func() {
					for range ch {
					}
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatalf("relay channel did not close after the client disconnected")
				}
			}
		})
	}
}

// TestRelayStopsWhenCallerStopsReading covers a handler that stops reading
// early (for example after writing an error chunk): once its request context
// ends, the relay goroutine must not stay blocked on its send.
func TestRelayStopsWhenCallerStopsReading(t *testing.T) {
	upstreamGone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamGone)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for {
			writeChunk(w, "x", false)
			select {
			case <-time.After(50 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer upstream.Close()

	r := streamRouter(t, upstream.URL)
	ctx, cancel := context.WithCancel(context.Background())
	ch, bErr, err := r.ChatCompletionStream(ctx, []byte(streamBody), nil)
	if err != nil || bErr != nil {
		t.Fatalf("stream start: err=%v bErr=%v", err, bErr)
	}
	<-ch
	cancel() // stop reading without draining ch

	select {
	case <-upstreamGone:
	case <-time.After(5 * time.Second):
		t.Fatalf("upstream not cancelled after the caller stopped reading")
	}
	// Shutdown waits for in-flight requests to release the router state; it
	// hangs if the relay goroutine is stuck on its send.
	done := make(chan struct{})
	go func() { r.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("router shutdown blocked: relay goroutine still holds its state")
	}
}

// A call the client cancels is not the provider's failure: the health
// observer must not record it, or every deploy's interrupted calls would count
// toward a provider alert (waygate-6w3).
func TestCancelledCallNotRecordedAsProviderFailure(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
	}))
	defer upstream.Close()
	defer close(release)

	r := streamRouter(t, upstream.URL)
	var mu sync.Mutex
	var failures []error
	r.SetObserver(func(_ string, err error) {
		if err != nil {
			mu.Lock()
			failures = append(failures, err)
			mu.Unlock()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = r.ChatCompletion(ctx, []byte(`{"model":"deep","messages":[{"role":"user","content":"hi"}]}`), nil)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("cancelled call did not return")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(failures) != 0 {
		t.Fatalf("cancelled call recorded as provider failure: %v", failures)
	}
}

// A non-streaming call whose client disconnects must cancel the upstream
// request too, not leave it running until the upstream answers (waygate-4ax).
func TestNonStreamingClientDisconnectCancelsUpstream(t *testing.T) {
	upstreamGone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamGone)
		_, _ = io.Copy(io.Discard, r.Body) // lets net/http notice the client closing
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	r := streamRouter(t, upstream.URL)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, _, _ = r.ChatCompletion(ctx, []byte(`{"model":"deep","messages":[{"role":"user","content":"hi"}]}`), nil)
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-upstreamGone:
	case <-time.After(3 * time.Second):
		t.Fatalf("upstream request still running 3 s after the client disconnected")
	}
}
