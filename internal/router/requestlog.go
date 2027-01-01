package router

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// ErrShuttingDown is the cancel cause Waygate gives every in-flight request
// when it stops. The process cancels the http.Server's BaseContext with it
// (context.WithCancelCause) so handlers and the request log can tell a
// shutdown from a client that went away.
var ErrShuttingDown = errors.New("waygate is shutting down; retry the request")

// Model call end reasons, as logged in the "end" field.
const (
	EndDone          = "done"
	EndClientCancel  = "client_cancel"
	EndShutdown      = "shutdown"
	EndDeadline      = "deadline"
	EndUpstreamError = "upstream_error"
)

type requestIDCtxKey struct{}

// WithRequestID attaches the per-request ID that the server assigned (and
// returned in X-Request-Id) so the router can put it on its log line.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDCtxKey{}, id)
}

// RequestIDFromContext returns the request ID set by WithRequestID, or "".
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDCtxKey{}).(string)
	return id
}

// requestLogger receives one line per model call. A variable so tests can
// capture it.
var requestLogger = slog.New(slog.NewTextHandler(os.Stderr, nil))

// SetRequestLogger replaces the model-call logger and returns the previous
// one, so callers (and tests in other packages) can redirect the log.
func SetRequestLogger(l *slog.Logger) *slog.Logger {
	prev := requestLogger
	requestLogger = l
	return prev
}

// callLog records one model call from start to end and writes its log line.
type callLog struct {
	requestID string
	endpoint  string
	role      string
	provider  string
	model     string
	stream    bool
	start     time.Time

	mu         sync.Mutex
	firstChunk time.Time
	usage      *schemas.BifrostLLMUsage
	done       bool
	// errEnd is the end reason taken when the first error chunk arrived,
	// before the handler reacted to it. Once the handler returns, net/http
	// cancels the client context, which would otherwise make an upstream
	// error look like a client disconnect.
	errEnd string
	// fallback is set when Bifrost reports that a fallback target, not the
	// role's primary, served the call; provider and model then name it.
	fallback bool
	// routed is set once Bifrost reports actual routing evidence (provider and
	// model) for the call.
	routed bool
	// responseID is the provider response id seen on the stream.
	responseID string
	// finished is set once a chunk carried a finish_reason: the model
	// completed its answer.
	finished bool
}

func startCall(ctx context.Context, endpoint, role string, provider schemas.ModelProvider, model string, stream bool) *callLog {
	return &callLog{
		requestID: RequestIDFromContext(ctx),
		endpoint:  endpoint,
		role:      role,
		provider:  string(provider),
		model:     model,
		stream:    stream,
		start:     time.Now(),
	}
}

// route records which provider and model actually served the call, as
// Bifrost reports it. Must be called with l.mu held.
func (l *callLog) route(ri schemas.RoutingInfo) {
	if ri.Provider == "" {
		return
	}
	l.provider = string(ri.Provider)
	if ri.Model != "" {
		l.model = ri.Model
	}
	l.fallback = ri.IsFallback
	l.routed = ri.Model != ""
}

// served records the routing of a non-streaming response.
func (l *callLog) served(ri schemas.RoutingInfo) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.route(ri)
}

// chunk records a streamed chunk: the first one sets time to first token and
// the last one carrying usage sets the token counts.
func (l *callLog) chunk(clientCtx, callCtx context.Context, c *schemas.BifrostStreamChunk) {
	if l == nil || c == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.BifrostError != nil {
		l.route(c.BifrostError.ExtraFields.RoutingInfo)
		if l.errEnd == "" {
			l.errEnd = endReason(clientCtx, callCtx, c.BifrostError)
		}
	}
	if c.BifrostChatResponse != nil {
		l.route(c.BifrostChatResponse.ExtraFields.RoutingInfo)
		if c.BifrostChatResponse.ID != "" {
			l.responseID = c.BifrostChatResponse.ID
		}
		for _, ch := range c.BifrostChatResponse.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				l.finished = true
			}
		}
	}
	if l.firstChunk.IsZero() && c.BifrostError == nil {
		l.firstChunk = time.Now()
	}
	if c.BifrostChatResponse != nil && c.BifrostChatResponse.Usage != nil {
		l.usage = c.BifrostChatResponse.Usage
	}
}

// finish writes the call's log line once. clientCtx is the caller's request
// context; callCtx is the context the upstream call ran under.
func (l *callLog) finish(clientCtx, callCtx context.Context, bErr *schemas.BifrostError, usage *schemas.BifrostLLMUsage) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.done {
		l.mu.Unlock()
		return
	}
	l.done = true
	if usage != nil {
		l.usage = usage
	}
	if bErr != nil {
		l.route(bErr.ExtraFields.RoutingInfo)
	}
	end := l.errEnd
	if end == "" {
		end = endReason(clientCtx, callCtx, bErr)
	}
	attrs := []any{
		"request_id", l.requestID,
		"endpoint", l.endpoint,
		"role", l.role,
		"provider", l.provider,
		"model", l.model,
		"stream", l.stream,
		"fallback", l.fallback,
		"duration_ms", time.Since(l.start).Milliseconds(),
		"end", end,
	}
	if !l.firstChunk.IsZero() {
		attrs = append(attrs, "ttft_ms", l.firstChunk.Sub(l.start).Milliseconds())
	}
	if l.usage != nil {
		attrs = append(attrs,
			"prompt_tokens", l.usage.PromptTokens,
			"completion_tokens", l.usage.CompletionTokens,
		)
	}
	if bErr != nil && end == EndUpstreamError {
		attrs = append(attrs, "error", bErr.GetErrorString())
	}
	l.mu.Unlock()

	level := slog.LevelInfo
	if end != EndDone {
		level = slog.LevelWarn
	}
	requestLogger.Log(context.Background(), level, "model call", attrs...)
}

// finishStream writes the log line for a stream whose channel closed without
// an error chunk. If the model sent a finish_reason the call is "done",
// whatever the client context says: the client may leave between the last
// chunk and the close. Otherwise the stream was cut short, and the contexts
// say why.
func (l *callLog) finishStream(clientCtx, callCtx context.Context) {
	if l == nil {
		return
	}
	l.mu.Lock()
	finished := l.finished
	l.mu.Unlock()
	if finished {
		l.finish(nil, nil, nil, nil)
		return
	}
	l.finish(clientCtx, callCtx, nil, nil)
}

type streamOutcome struct {
	end         string
	usage       *schemas.BifrostLLMUsage
	billedUsage *schemas.BifrostLLMUsage
	routing     schemas.RoutingInfo
	responseID  string
}

// settlement returns the stream's final outcome for budget accounting. A
// stream that received a finish_reason with no error is done; any other ending
// (client cancel, shutdown, deadline, upstream error, missing finish) is
// ambiguous and keeps its reservation held.
func (l *callLog) settlement(clientCtx, callCtx context.Context, streamErr *schemas.BifrostError) streamOutcome {
	if l == nil {
		return streamOutcome{end: EndUpstreamError}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := streamOutcome{
		usage:      l.usage,
		responseID: l.responseID,
	}
	var end string
	if streamErr == nil && l.finished {
		end = EndDone
	} else {
		end = l.errEnd
		if end == "" {
			end = endReason(clientCtx, callCtx, streamErr)
		}
	}
	out.end = end
	if l.routed {
		out.routing = schemas.RoutingInfo{
			Provider:   schemas.ModelProvider(l.provider),
			Model:      l.model,
			IsFallback: l.fallback,
		}
	}
	if streamErr != nil && streamErr.ExtraFields.BilledUsage != nil {
		out.billedUsage = streamErr.ExtraFields.BilledUsage
	}
	return out
}

// endReason classifies how a model call ended. A cancelled client context
// wins over everything else: the client left, so whatever the upstream said
// afterwards is a consequence.
func endReason(clientCtx, callCtx context.Context, bErr *schemas.BifrostError) string {
	if clientCtx != nil {
		switch {
		case errors.Is(context.Cause(clientCtx), ErrShuttingDown):
			return EndShutdown
		case errors.Is(clientCtx.Err(), context.Canceled):
			return EndClientCancel
		case errors.Is(clientCtx.Err(), context.DeadlineExceeded):
			// Waygate sets no deadline of its own (waygate-8ht); this is
			// one the caller's context carried.
			return EndDeadline
		}
	}
	if bErr != nil {
		// The relay cancels the call context when the client stops reading.
		if callCtx != nil && errors.Is(callCtx.Err(), context.Canceled) &&
			bErr.Error != nil && errors.Is(bErr.Error.Error, context.Canceled) {
			return EndClientCancel
		}
		// Anything else, including a dial or upstream timeout, is the
		// upstream's failure.
		return EndUpstreamError
	}
	return EndDone
}
