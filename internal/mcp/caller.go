package mcp

import (
	"context"

	"github.com/waygate-ai/waygate/internal/config"
)

type callerKey struct{}

// onBehalfOfCaller lists the methods that do something for one caller. The
// others set up a session or fill a cache that all callers share, so they
// carry no caller name.
var onBehalfOfCaller = map[string]bool{"tools/call": true, "resources/read": true, "prompts/get": true}

// withCaller records which virtual key a request came in with.
func withCaller(ctx context.Context, vk *config.VirtualKey) context.Context {
	if vk == nil {
		return ctx
	}
	return context.WithValue(ctx, callerKey{}, vk.Name)
}

// callerFrom returns the calling key's name, or "" when Waygate has no keys.
func callerFrom(ctx context.Context) string {
	name, _ := ctx.Value(callerKey{}).(string)
	return name
}
