package server

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/router"
)

// shuttingDown reports whether ctx was cancelled by a Waygate shutdown.
func shuttingDown(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), router.ErrShuttingDown)
}

// writeShutdownError answers a non-streaming request cut short by shutdown.
func writeShutdownError(w http.ResponseWriter, isAnthropic bool) {
	if isAnthropic {
		writeAnthropicError(w, http.StatusServiceUnavailable, "api_error", router.ErrShuttingDown.Error())
		return
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "server_shutdown", router.ErrShuttingDown.Error())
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

// cutShort reports whether a stream must end with the shutdown event: the
// shutdown cancelled it before the model sent its finish reason. A stream that
// already finished keeps its normal end.
func cutShort(ctx context.Context, finished bool) bool {
	return !finished && shuttingDown(ctx)
}

// hasFinish reports whether a stream chunk carries a finish reason.
func hasFinish(resp *schemas.BifrostChatResponse) bool {
	if resp == nil {
		return false
	}
	for _, c := range resp.Choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			return true
		}
	}
	return false
}
