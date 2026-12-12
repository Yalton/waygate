package server

import (
	"context"
	"errors"
	"io"
	"net/http"
)

// ErrShuttingDown is the cancel cause Waygate gives every in-flight request
// when it stops. Cancel the http.Server's BaseContext with it
// (context.WithCancelCause) so handlers can tell a shutdown from a client
// that went away, and answer with a retryable error instead of a normal end.
var ErrShuttingDown = errors.New("waygate is shutting down; retry the request")

// shuttingDown reports whether ctx was cancelled by a Waygate shutdown.
func shuttingDown(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), ErrShuttingDown)
}

// writeShutdownError answers a non-streaming request cut short by shutdown.
func writeShutdownError(w http.ResponseWriter, isAnthropic bool) {
	if isAnthropic {
		writeAnthropicError(w, http.StatusServiceUnavailable, "api_error", ErrShuttingDown.Error())
		return
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "server_shutdown", ErrShuttingDown.Error())
}

// openAIShutdownEvent is the last event of an OpenAI stream cut short by
// shutdown, in the same shape as the stream's upstream_error event.
const openAIShutdownEvent = `data: {"error":{"message":"waygate is shutting down; retry the request","type":"server_shutdown"}}` + "\n\n"

// anthropicShutdownEvent is the last event of an Anthropic stream cut short
// by shutdown.
const anthropicShutdownEvent = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"waygate is shutting down; retry the request\"}}\n\n"

func writeStreamEvent(w http.ResponseWriter, event string) {
	_, _ = io.WriteString(w, event)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
