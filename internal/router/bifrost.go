package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/budget"
	"github.com/waygate-ai/waygate/internal/config"
)

type reqHeadersCtxKey struct{}

// WithRequestHeaders attaches incoming HTTP headers to ctx so the Bifrost
// Account implementation can select priority-specific upstream bearer tokens.
func WithRequestHeaders(ctx context.Context, h http.Header) context.Context {
	return context.WithValue(ctx, reqHeadersCtxKey{}, h)
}

func requestHeadersFromContext(ctx context.Context) http.Header {
	if ctx == nil {
		return nil
	}
	if h, ok := ctx.Value(reqHeadersCtxKey{}).(http.Header); ok {
		return h
	}
	return nil
}

// ErrUnknownRole is returned when a requested model/role is not registered.
var ErrUnknownRole = errors.New("unknown model role")

type routerState struct {
	cfg    *config.Config
	client *bifrost.Bifrost
	wg     sync.WaitGroup
}

// Router wraps a maximhq/bifrost core instance and translates Waygate role
// aliases, fail-fast policies, default request parameters, and priority-header
// bearer keys into Bifrost requests. It supports zero-downtime Reload without
// interrupting in-flight requests or SSE streams.
type Router struct {
	mu       sync.RWMutex
	state    *routerState
	started  time.Time
	ready    atomic.Bool
	observer func(provider string, err error)
	budget   *budget.Ledger
}

// SetObserver registers an optional callback invoked after each upstream model
// provider call (used for rolling health tracking and webhooks).
func (r *Router) SetObserver(fn func(provider string, err error)) {
	r.mu.Lock()
	r.observer = fn
	r.mu.Unlock()
}

func (r *Router) observe(ctx context.Context, provider string, bErr *schemas.BifrostError) {
	r.mu.RLock()
	fn := r.observer
	r.mu.RUnlock()
	if fn == nil {
		return
	}
	if bErr != nil {
		// A call the client (or a Waygate shutdown) cancelled says nothing
		// about the provider's health; recording it would count every
		// deploy's interrupted calls as provider failures.
		if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		fn(provider, errors.New(bErr.GetErrorString()))
		return
	}
	fn(provider, nil)
}

// New initializes a Bifrost core client backed by cfg.
func New(ctx context.Context, cfg *config.Config, opts ...Option) (*Router, error) {
	if cfg == nil {
		return nil, errors.New("config is required")
	}
	st, err := buildRouterState(ctx, cfg)
	if err != nil {
		return nil, err
	}
	r := &Router{
		state:   st,
		started: time.Now(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	r.ready.Store(len(cfg.Roles) > 0 && len(cfg.Providers) > 0)
	return r, nil
}

func buildRouterState(ctx context.Context, cfg *config.Config) (*routerState, error) {
	cloned := cfg.Clone()
	acc := &waygateAccount{cfg: cloned}
	client, err := bifrost.Init(ctx, schemas.BifrostConfig{
		Account: acc,
	})
	if err != nil {
		return nil, fmt.Errorf("init bifrost: %w", err)
	}
	return &routerState{
		cfg:    cloned,
		client: client,
	}, nil
}

// Reload atomically swaps the active Bifrost client and role table to newCfg.
// Any in-flight requests or SSE streams finish cleanly on the previous client
// before it is shut down.
func (r *Router) Reload(ctx context.Context, newCfg *config.Config) error {
	if newCfg == nil {
		return errors.New("config is required")
	}
	next, err := buildRouterState(ctx, newCfg)
	if err != nil {
		return err
	}

	r.mu.Lock()
	old := r.state
	r.state = next
	r.mu.Unlock()

	r.ready.Store(len(newCfg.Roles) > 0 && len(newCfg.Providers) > 0)

	if old != nil && old.client != nil {
		go func(prev *routerState) {
			prev.wg.Wait()
			prev.client.Shutdown()
		}(old)
	}
	return nil
}

func (r *Router) acquireState() (*routerState, func()) {
	r.mu.RLock()
	st := r.state
	if st != nil {
		st.wg.Add(1)
	}
	r.mu.RUnlock()
	return st, func() {
		if st != nil {
			st.wg.Done()
		}
	}
}

// Shutdown stops the router and shuts down the underlying Bifrost engine once
// every in-flight call has released it. It waits without limit; use
// ShutdownContext to bound the wait.
func (r *Router) Shutdown() {
	_ = r.ShutdownContext(context.Background())
}

// ShutdownContext stops the router, waits for in-flight calls to release it
// and then shuts down the Bifrost engine. If ctx ends first it returns
// ctx.Err() and leaves the rest running in the background, since the process
// is about to exit anyway. Bifrost closes a provider's socket when the call's
// context ends, so cancelled calls normally release at once; the bound keeps a
// worker that is still stuck from holding Bifrost's own Shutdown, which waits
// for its workers, past the caller's deadline. Later calls return nil at once.
func (r *Router) ShutdownContext(ctx context.Context) error {
	r.ready.Store(false)
	r.mu.Lock()
	st := r.state
	r.state = nil
	r.mu.Unlock()
	if st == nil || st.client == nil {
		return nil
	}
	stopped := make(chan struct{})
	go func() {
		st.wg.Wait()
		st.client.Shutdown()
		close(stopped)
	}()
	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Ready reports whether the router is ready to serve traffic.
func (r *Router) Ready() bool {
	return r.ready.Load()
}

// Config returns the active configuration snapshot (read-only).
func (r *Router) Config() *config.Config {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.state == nil {
		return nil
	}
	return r.state.cfg
}

// ModelInfo matches an entry in OpenAI's GET /v1/models response.
type ModelInfo struct {
	ID              string `json:"id"`
	Object          string `json:"object"`
	Created         int64  `json:"created"`
	OwnedBy         string `json:"owned_by"`
	Description     string `json:"description,omitempty"`
	ContextLength   int    `json:"context_length,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
}

// ModelList matches OpenAI's GET /v1/models response envelope.
type ModelList struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

// ListModels returns the registered role aliases sorted by ID, optionally
// filtered by allowFn.
func (r *Router) ListModels(allowFn func(role string) bool) ModelList {
	cfg := r.Config()
	if cfg == nil {
		return ModelList{Object: "list", Data: []ModelInfo{}}
	}
	names := make([]string, 0, len(cfg.Roles))
	for name := range cfg.Roles {
		if allowFn == nil || allowFn(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	created := r.started.Unix()
	data := make([]ModelInfo, 0, len(names))
	for _, name := range names {
		role := cfg.Roles[name]
		data = append(data, ModelInfo{
			ID:              name,
			Object:          "model",
			Created:         created,
			OwnedBy:         role.Provider,
			Description:     role.Description,
			ContextLength:   role.ContextLength,
			MaxOutputTokens: role.MaxOutputTokens,
		})
	}
	return ModelList{
		Object: "list",
		Data:   data,
	}
}

// ResolveRole looks up a configured role by name.
func (r *Router) ResolveRole(name string) (config.RoleConfig, bool) {
	cfg := r.Config()
	if cfg == nil {
		return config.RoleConfig{}, false
	}
	role, ok := cfg.Roles[name]
	return role, ok
}

// buildFallbacks returns the Bifrost fallback slice for role, or nil when
// allow_fallback is false (fail-fast policy).
func buildFallbacks(role config.RoleConfig) []schemas.Fallback {
	if !role.AllowFallbackEnabled() || len(role.Fallbacks) == 0 {
		return nil
	}
	fbs := make([]schemas.Fallback, 0, len(role.Fallbacks))
	for _, fb := range role.Fallbacks {
		fbs = append(fbs, schemas.Fallback{
			Provider: schemas.ModelProvider(fb.Provider),
			Model:    fb.Model,
		})
	}
	return fbs
}

// MergeRoleParams merges role default parameters into an incoming JSON object.
// Caller-supplied keys take precedence over role defaults; nested JSON objects
// (such as chat_template_kwargs) are deep-merged.
func MergeRoleParams(rawBody []byte, defaults map[string]any) ([]byte, error) {
	if len(defaults) == 0 {
		return rawBody, nil
	}
	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return nil, fmt.Errorf("invalid json request body: %w", err)
	}
	if payload == nil {
		payload = make(map[string]any)
	}
	merged := deepMergeDefaults(payload, defaults)
	return json.Marshal(merged)
}

// ApplyRoleParams merges role default parameters (caller wins), then applies
// per-key value translations (ParamMap), then applies forced overrides
// (ParamOverrides). When none of those fields are configured, rawBody is
// returned unchanged.
func ApplyRoleParams(rawBody []byte, role config.RoleConfig) ([]byte, error) {
	merged, err := MergeRoleParams(rawBody, role.Params)
	if err != nil {
		return nil, err
	}
	if len(role.ParamMap) == 0 && len(role.ParamOverrides) == 0 {
		return merged, nil
	}
	var payload map[string]any
	if err := json.Unmarshal(merged, &payload); err != nil {
		return nil, fmt.Errorf("invalid json request body: %w", err)
	}
	if payload == nil {
		payload = make(map[string]any)
	}
	for k, translations := range role.ParamMap {
		if len(translations) == 0 {
			continue
		}
		cur, exists := payload[k]
		if !exists {
			continue
		}
		if curStr, ok := cur.(string); ok {
			if replacement, matched := translations[curStr]; matched {
				payload[k] = cloneValue(replacement)
			}
		}
	}
	if len(role.ParamOverrides) > 0 {
		payload = deepMergeDefaults(role.ParamOverrides, payload)
	}
	return json.Marshal(payload)
}

func deepMergeDefaults(dst map[string]any, defaults map[string]any) map[string]any {
	out := make(map[string]any, len(dst)+len(defaults))
	for k, v := range defaults {
		out[k] = cloneValue(v)
	}
	for k, v := range dst {
		if existing, ok := out[k]; ok {
			existingMap, existingIsMap := toStringMap(existing)
			incomingMap, incomingIsMap := toStringMap(v)
			if existingIsMap && incomingIsMap {
				out[k] = deepMergeDefaults(incomingMap, existingMap)
				continue
			}
		}
		out[k] = cloneValue(v)
	}
	return out
}

func toStringMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	default:
		return nil, false
	}
}

func cloneValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(tv))
		for k, val := range tv {
			cp[k] = cloneValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, val := range tv {
			cp[i] = cloneValue(val)
		}
		return cp
	default:
		return v
	}
}

// extractModel peeks the "model" field from a raw JSON request body.
func extractModel(rawBody []byte) (string, error) {
	var peek struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(rawBody, &peek); err != nil {
		return "", fmt.Errorf("invalid json request body: %w", err)
	}
	if strings.TrimSpace(peek.Model) == "" {
		return "", errors.New("model field is required")
	}
	return peek.Model, nil
}

// newBifrostContext derives the upstream call context from the client's
// request context. It carries no deadline of its own: Waygate never ends a
// model call by itself. The call ends when the upstream finishes or fails, or
// when the client disconnects (the request context is cancelled), or when the
// returned cancel func runs after the response has been relayed.
func newBifrostContext(ctx context.Context, headers http.Header) (*schemas.BifrostContext, context.CancelFunc) {
	reqCtx, cancel := context.WithCancel(WithRequestHeaders(ctx, headers))
	bctx := schemas.NewBifrostContext(reqCtx, schemas.NoDeadline)
	bctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	return bctx, cancel
}

// observeStream relays upstream chunks to the caller, records the stream's
// outcome for health tracking and writes its call log line. When the caller
// stops reading (client disconnect, or the handler returned early), clientCtx
// is cancelled: the relay stops forwarding, cancels the upstream call and
// drains what is left so Bifrost's producer is never blocked.
func (r *Router) observeStream(clientCtx context.Context, bctx *schemas.BifrostContext, lg *callLog, provider string, in chan *schemas.BifrostStreamChunk, cancel context.CancelFunc, release func(), entries ...*budget.Entry) chan *schemas.BifrostStreamChunk {
	var entry *budget.Entry
	if len(entries) > 0 {
		entry = entries[0]
	}
	if in == nil {
		lg.finish(clientCtx, bctx, nil, nil)
		r.holdNonStream(entry, "missing_response", schemas.RoutingInfo{}, nil)
		cancel()
		release()
		return nil
	}
	out := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(out)
		defer release()
		defer cancel()
		var streamErr *schemas.BifrostError
		for chunk := range in {
			if chunk != nil && chunk.BifrostError != nil && streamErr == nil {
				streamErr = chunk.BifrostError
			}
			lg.chunk(clientCtx, bctx, chunk)
			select {
			case out <- chunk:
			case <-clientCtx.Done():
				// The client is gone: end the upstream call and drain.
				lg.finish(clientCtx, bctx, streamErr, nil)
				r.settleStream(clientCtx, entry, lg, clientCtx, bctx, streamErr)
				cancel()
				for range in {
				}
				return
			}
		}
		if streamErr == nil {
			lg.finishStream(clientCtx, bctx)
		} else {
			lg.finish(clientCtx, bctx, streamErr, nil)
		}
		r.settleStream(clientCtx, entry, lg, clientCtx, bctx, streamErr)
		r.observe(clientCtx, provider, streamErr)
	}()
	return out
}

func chatUsage(resp *schemas.BifrostChatResponse) *schemas.BifrostLLMUsage {
	if resp == nil {
		return nil
	}
	return resp.Usage
}

// ChatCompletion executes a non-streaming OpenAI /v1/chat/completions request
// through Bifrost for the requested role alias.
func (r *Router) ChatCompletion(ctx context.Context, rawBody []byte, headers http.Header) (*schemas.BifrostChatResponse, *schemas.BifrostError, error) {
	st, release := r.acquireState()
	defer release()
	if st == nil {
		return nil, nil, errors.New("router is shut down")
	}
	req, roleName, role, merged, err := prepareOpenAIChatRequest(ctx, st.cfg, rawBody)
	if err != nil {
		return nil, nil, err
	}
	entry, bound, err := r.admitBudget(ctx, st.cfg, "chat", false, roleName, role, merged)
	if err != nil {
		return nil, nil, err
	}
	if entry != nil {
		enforceOutputBound(req, bound)
	}
	bctx, cancel := newBifrostContext(ctx, headers)
	defer cancel()
	lg := startCall(ctx, "chat", roleName, req.Provider, req.Model, false)
	resp, bErr := st.client.ChatCompletionRequest(bctx, req)
	if resp != nil {
		lg.served(resp.ExtraFields.RoutingInfo)
	}
	lg.finish(ctx, bctx, bErr, chatUsage(resp))
	if bErr != nil {
		reason := endReason(ctx, bctx, bErr)
		r.holdNonStream(entry, reason, bErr.ExtraFields.RoutingInfo, bErr)
	} else if resp == nil {
		r.holdNonStream(entry, "missing_response", schemas.RoutingInfo{}, nil)
	} else {
		r.settleNonStream(ctx, entry, resp.ExtraFields.RoutingInfo, resp.Usage, resp.ID)
	}
	r.observe(ctx, string(req.Provider), bErr)
	if bErr != nil {
		return nil, bErr, nil
	}
	if resp != nil && resp.Model == "" {
		resp.Model = roleName
	}
	return resp, nil, nil
}

// ChatCompletionStream executes a streaming OpenAI /v1/chat/completions request
// through Bifrost for the requested role alias.
func (r *Router) ChatCompletionStream(ctx context.Context, rawBody []byte, headers http.Header) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError, error) {
	st, release := r.acquireState()
	if st == nil {
		release()
		return nil, nil, errors.New("router is shut down")
	}
	req, roleName, role, merged, err := prepareOpenAIChatRequest(ctx, st.cfg, rawBody)
	if err != nil {
		release()
		return nil, nil, err
	}
	entry, bound, err := r.admitBudget(ctx, st.cfg, "chat", true, roleName, role, merged)
	if err != nil {
		release()
		return nil, nil, err
	}
	if entry != nil {
		enforceOutputBound(req, bound)
	}
	bctx, cancel := newBifrostContext(ctx, headers)
	lg := startCall(ctx, "chat", roleName, req.Provider, req.Model, true)
	ch, bErr := st.client.ChatCompletionStreamRequest(bctx, req)
	if bErr != nil {
		lg.finish(ctx, bctx, bErr, nil)
		r.holdNonStream(entry, endReason(ctx, bctx, bErr), bErr.ExtraFields.RoutingInfo, bErr)
		cancel()
		release()
		r.observe(ctx, string(req.Provider), bErr)
		return nil, bErr, nil
	}
	return r.observeStream(ctx, bctx, lg, string(req.Provider), ch, cancel, release, entry), nil, nil
}

func prepareOpenAIChatRequest(ctx context.Context, cfg *config.Config, rawBody []byte) (*schemas.BifrostChatRequest, string, config.RoleConfig, []byte, error) {
	roleName, err := extractModel(rawBody)
	if err != nil {
		return nil, "", config.RoleConfig{}, nil, err
	}
	role, ok := cfg.Roles[roleName]
	if !ok {
		return nil, "", config.RoleConfig{}, nil, fmt.Errorf("%w: %q", ErrUnknownRole, roleName)
	}

	merged, err := ApplyRoleParams(rawBody, role)
	if err != nil {
		return nil, "", config.RoleConfig{}, nil, err
	}

	var oaiReq openai.OpenAIChatRequest
	if err := json.Unmarshal(merged, &oaiReq); err != nil {
		return nil, "", config.RoleConfig{}, nil, fmt.Errorf("parse chat completion request: %w", err)
	}

	bctx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	bifrostReq := oaiReq.ToBifrostChatRequest(bctx)
	if bifrostReq == nil {
		return nil, "", config.RoleConfig{}, nil, errors.New("failed to convert chat request")
	}
	bifrostReq.Provider = schemas.ModelProvider(role.Provider)
	bifrostReq.Model = role.Model
	bifrostReq.Fallbacks = buildFallbacks(role)
	bifrostReq.Input = hoistToolResultImages(bifrostReq.Input)

	// Ensure any non-standard role params (e.g. chat_template_kwargs,
	// reasoning_effort) survive conversion into ExtraParams.
	applyExtraParamsFromMerged(merged, role, bifrostReq)

	return bifrostReq, roleName, role, merged, nil
}

// applyExtraParamsFromMerged ensures custom role params (from Params, ParamMap,
// or ParamOverrides) that aren't standard typed ChatParameters fields are
// populated in bifrostReq.Params.ExtraParams.
func applyExtraParamsFromMerged(merged []byte, role config.RoleConfig, bifrostReq *schemas.BifrostChatRequest) {
	if len(role.Params) == 0 && len(role.ParamMap) == 0 && len(role.ParamOverrides) == 0 {
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(merged, &payload); err != nil {
		return
	}
	if bifrostReq.Params == nil {
		bifrostReq.Params = &schemas.ChatParameters{}
	}
	if bifrostReq.Params.ExtraParams == nil {
		bifrostReq.Params.ExtraParams = make(map[string]any)
	}
	copyKey := func(k string) {
		if isStandardOpenAIChatField(k) {
			return
		}
		if v, ok := payload[k]; ok {
			bifrostReq.Params.ExtraParams[k] = v
		}
	}
	for k := range role.Params {
		copyKey(k)
	}
	for k := range role.ParamMap {
		copyKey(k)
	}
	for k := range role.ParamOverrides {
		copyKey(k)
	}
}

func isStandardOpenAIChatField(k string) bool {
	switch k {
	case "model", "messages", "stream", "stream_options", "temperature", "top_p",
		"n", "stop", "max_tokens", "max_completion_tokens", "presence_penalty",
		"frequency_penalty", "logit_bias", "user", "seed", "tools", "tool_choice",
		"parallel_tool_calls", "response_format", "logprobs", "top_logprobs",
		"metadata", "modalities", "audio", "prediction", "store", "service_tier",
		"verbosity", "web_search_options", "reasoning", "fallbacks":
		return true
	default:
		return false
	}
}

// Messages executes a non-streaming Anthropic /v1/messages request through
// Bifrost for the requested role alias.
func (r *Router) Messages(ctx context.Context, rawBody []byte, headers http.Header) (*anthropic.AnthropicMessageResponse, *schemas.BifrostError, error) {
	st, release := r.acquireState()
	defer release()
	if st == nil {
		return nil, nil, errors.New("router is shut down")
	}
	req, roleName, role, merged, err := prepareAnthropicRequest(ctx, st.cfg, rawBody)
	if err != nil {
		return nil, nil, err
	}
	entry, bound, err := r.admitBudget(ctx, st.cfg, "messages", false, roleName, role, merged)
	if err != nil {
		return nil, nil, err
	}
	if entry != nil {
		enforceOutputBound(req, bound)
	}
	bctx, cancel := newBifrostContext(ctx, headers)
	defer cancel()
	lg := startCall(ctx, "messages", roleName, req.Provider, req.Model, false)
	resp, bErr := st.client.ChatCompletionRequest(bctx, req)
	if resp != nil {
		lg.served(resp.ExtraFields.RoutingInfo)
	}
	lg.finish(ctx, bctx, bErr, chatUsage(resp))
	if bErr != nil {
		r.holdNonStream(entry, endReason(ctx, bctx, bErr), bErr.ExtraFields.RoutingInfo, bErr)
	} else if resp == nil {
		r.holdNonStream(entry, "missing_response", schemas.RoutingInfo{}, nil)
	} else {
		r.settleNonStream(ctx, entry, resp.ExtraFields.RoutingInfo, resp.Usage, resp.ID)
	}
	r.observe(ctx, string(req.Provider), bErr)
	if bErr != nil {
		return nil, bErr, nil
	}
	antResp := anthropic.ToAnthropicChatResponse(resp)
	if antResp != nil && antResp.Model == "" {
		antResp.Model = roleName
	}
	return antResp, nil, nil
}

// MessagesStream executes a streaming Anthropic /v1/messages request through
// Bifrost for the requested role alias.
func (r *Router) MessagesStream(ctx context.Context, rawBody []byte, headers http.Header) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError, error) {
	st, release := r.acquireState()
	if st == nil {
		release()
		return nil, nil, errors.New("router is shut down")
	}
	req, roleName, role, merged, err := prepareAnthropicRequest(ctx, st.cfg, rawBody)
	if err != nil {
		release()
		return nil, nil, err
	}
	entry, bound, err := r.admitBudget(ctx, st.cfg, "messages", true, roleName, role, merged)
	if err != nil {
		release()
		return nil, nil, err
	}
	if entry != nil {
		enforceOutputBound(req, bound)
	}
	bctx, cancel := newBifrostContext(ctx, headers)
	lg := startCall(ctx, "messages", roleName, req.Provider, req.Model, true)
	ch, bErr := st.client.ChatCompletionStreamRequest(bctx, req)
	if bErr != nil {
		lg.finish(ctx, bctx, bErr, nil)
		r.holdNonStream(entry, endReason(ctx, bctx, bErr), bErr.ExtraFields.RoutingInfo, bErr)
		cancel()
		release()
		r.observe(ctx, string(req.Provider), bErr)
		return nil, bErr, nil
	}
	return r.observeStream(ctx, bctx, lg, string(req.Provider), ch, cancel, release, entry), nil, nil
}

func prepareAnthropicRequest(ctx context.Context, cfg *config.Config, rawBody []byte) (*schemas.BifrostChatRequest, string, config.RoleConfig, []byte, error) {
	roleName, err := extractModel(rawBody)
	if err != nil {
		return nil, "", config.RoleConfig{}, nil, err
	}
	role, ok := cfg.Roles[roleName]
	if !ok {
		return nil, "", config.RoleConfig{}, nil, fmt.Errorf("%w: %q", ErrUnknownRole, roleName)
	}

	merged, err := ApplyRoleParams(rawBody, role)
	if err != nil {
		return nil, "", config.RoleConfig{}, nil, err
	}

	var antReq anthropic.AnthropicMessageRequest
	if err := json.Unmarshal(merged, &antReq); err != nil {
		return nil, "", config.RoleConfig{}, nil, fmt.Errorf("parse anthropic messages request: %w", err)
	}

	bctx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	respReq := antReq.ToBifrostResponsesRequest(bctx)
	if respReq == nil {
		return nil, "", config.RoleConfig{}, nil, errors.New("failed to convert anthropic request")
	}
	bifrostReq := respReq.ToChatRequest()
	if bifrostReq == nil {
		return nil, "", config.RoleConfig{}, nil, errors.New("failed to convert responses request to chat request")
	}
	bifrostReq.Provider = schemas.ModelProvider(role.Provider)
	bifrostReq.Model = role.Model
	bifrostReq.Fallbacks = buildFallbacks(role)
	bifrostReq.Input = hoistToolResultImages(bifrostReq.Input)

	applyExtraParamsFromMerged(merged, role, bifrostReq)

	return bifrostReq, roleName, role, merged, nil
}

// Embeddings executes an OpenAI /v1/embeddings request through Bifrost for the
// requested role alias.
func (r *Router) Embeddings(ctx context.Context, rawBody []byte, headers http.Header) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError, error) {
	st, release := r.acquireState()
	defer release()
	if st == nil {
		return nil, nil, errors.New("router is shut down")
	}
	roleName, err := extractModel(rawBody)
	if err != nil {
		return nil, nil, err
	}
	role, ok := st.cfg.Roles[roleName]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %q", ErrUnknownRole, roleName)
	}

	merged, err := ApplyRoleParams(rawBody, role)
	if err != nil {
		return nil, nil, err
	}
	entry, _, err := r.admitBudget(ctx, st.cfg, "embeddings", false, roleName, role, merged)
	if err != nil {
		return nil, nil, err
	}

	var embReq openai.OpenAIEmbeddingRequest
	if err := json.Unmarshal(merged, &embReq); err != nil {
		r.releaseNoCall(entry, "prepare_error")
		return nil, nil, fmt.Errorf("parse embedding request: %w", err)
	}

	bctx, cancel := newBifrostContext(ctx, headers)
	defer cancel()
	bifrostReq := embReq.ToBifrostEmbeddingRequest(bctx)
	if bifrostReq == nil {
		r.releaseNoCall(entry, "prepare_error")
		return nil, nil, errors.New("failed to convert embedding request")
	}
	bifrostReq.Provider = schemas.ModelProvider(role.Provider)
	bifrostReq.Model = role.Model
	bifrostReq.Fallbacks = buildFallbacks(role)

	lg := startCall(ctx, "embeddings", roleName, bifrostReq.Provider, bifrostReq.Model, false)
	resp, bErr := st.client.EmbeddingRequest(bctx, bifrostReq)
	var embUsage *schemas.BifrostLLMUsage
	if resp != nil {
		embUsage = resp.Usage
		lg.served(resp.ExtraFields.RoutingInfo)
	}
	lg.finish(ctx, bctx, bErr, embUsage)
	if bErr != nil {
		r.holdNonStream(entry, endReason(ctx, bctx, bErr), bErr.ExtraFields.RoutingInfo, bErr)
	} else if resp == nil {
		r.holdNonStream(entry, "missing_response", schemas.RoutingInfo{}, nil)
	} else {
		r.settleNonStream(ctx, entry, resp.ExtraFields.RoutingInfo, resp.Usage, "")
	}
	r.observe(ctx, string(bifrostReq.Provider), bErr)
	if bErr != nil {
		return nil, bErr, nil
	}
	if resp != nil && resp.Model == "" {
		resp.Model = roleName
	}
	return resp, nil, nil
}

// waygateAccount implements schemas.Account for Bifrost.
type waygateAccount struct {
	cfg *config.Config
}

func (a *waygateAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	providers := make([]schemas.ModelProvider, 0, len(a.cfg.Providers))
	for name := range a.cfg.Providers {
		providers = append(providers, schemas.ModelProvider(name))
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i] < providers[j] })
	return providers, nil
}

func (a *waygateAccount) GetKeysForProvider(ctx context.Context, providerKey schemas.ModelProvider) ([]schemas.Key, error) {
	p, ok := a.cfg.Providers[string(providerKey)]
	if !ok {
		return nil, fmt.Errorf("provider %q not configured", providerKey)
	}

	var headerVal string
	if p.PriorityHeader != "" {
		if h := requestHeadersFromContext(ctx); h != nil {
			headerVal = h.Get(p.PriorityHeader)
		}
	}

	apiKey := p.ResolveAPIKey(headerVal)
	if apiKey == "" && p.Keyless {
		// Keyless custom providers still work cleanly when no key is returned
		// or an empty key is provided; return empty slice for keyless custom
		// providers, or a placeholder for standard providers that expect a key.
		if !isStandardProvider(providerKey) {
			return nil, nil
		}
		apiKey = "keyless"
	}

	return []schemas.Key{
		{
			ID:     string(providerKey) + "-key",
			Name:   string(providerKey),
			Value:  *schemas.NewSecretVar(apiKey),
			Models: schemas.WhiteList{"*"},
			Weight: 1.0,
		},
	}, nil
}

// providerUnlimitedSeconds is about ten years: large enough that no model
// call reaches it, small enough that Bifrost's seconds-to-Duration
// conversion cannot overflow.
const providerUnlimitedSeconds = 10 * 365 * 24 * 60 * 60

// streamIdleTimeoutSeconds is how long Bifrost lets a stream go without a
// chunk before closing it. A variable only so tests can shorten it.
var streamIdleTimeoutSeconds = providerUnlimitedSeconds

func (a *waygateAccount) GetConfigForProvider(providerKey schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	p, ok := a.cfg.Providers[string(providerKey)]
	if !ok {
		return nil, fmt.Errorf("provider %q not configured", providerKey)
	}

	baseType := schemas.ModelProvider(strings.ToLower(strings.TrimSpace(p.Type)))
	if baseType == "" {
		baseType = schemas.OpenAI
	}

	netCfg := schemas.DefaultNetworkConfig
	if p.BaseURL != "" {
		netCfg.BaseURL = normalizeProviderBaseURL(p.BaseURL, providerKey, baseType)
	}
	if len(p.ExtraHeaders) > 0 {
		// Literal values: Waygate has already expanded ${VAR} references, and
		// schemas.NewSecretVar would re-read an "env." or "vault." prefix.
		netCfg.ExtraHeaders = make(map[string]schemas.SecretVar, len(p.ExtraHeaders))
		for k, v := range p.ExtraHeaders {
			netCfg.ExtraHeaders[k] = schemas.SecretVar{Val: v}
		}
	}
	// Waygate never ends a model call on its own (only the client or the
	// upstream may). Bifrost treats 0 as "use the default" for both of these,
	// so they are set to a value no real call reaches. The request timeout
	// also bounds Bifrost's dial and DNS resolution; a dead host is still
	// bounded by the operating system's TCP connect timeout.
	netCfg.DefaultRequestTimeoutInSeconds = providerUnlimitedSeconds
	netCfg.StreamIdleTimeoutInSeconds = streamIdleTimeoutSeconds
	netCfg.MaxRetries = p.MaxRetries
	netCfg.AllowPrivateNetwork = p.AllowPrivateNetworkEnabled()

	pc := &schemas.ProviderConfig{
		NetworkConfig:            netCfg,
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
	}

	if !isStandardProvider(providerKey) {
		pc.CustomProviderConfig = &schemas.CustomProviderConfig{
			BaseProviderType: baseType,
			IsKeyLess:        p.Keyless,
		}
	}

	return pc, nil
}

// normalizeProviderBaseURL strips trailing slashes and, for OpenAI-compatible
// providers, removes a trailing "/v1" suffix so Bifrost's own "/v1/..." path
// appending does not double to "/v1/v1/...".
func normalizeProviderBaseURL(raw string, providerKey, baseType schemas.ModelProvider) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if providerKey == schemas.OpenAI || baseType == schemas.OpenAI {
		if len(u) >= 3 && strings.EqualFold(u[len(u)-3:], "/v1") {
			u = strings.TrimRight(u[:len(u)-3], "/")
		}
	}
	return u
}

func isStandardProvider(p schemas.ModelProvider) bool {
	return slices.Contains(schemas.StandardProviders, p)
}
