package router

import (
	"context"
	"errors"
	"sync"

	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/budget"
	"github.com/waygate-ai/waygate/internal/config"
)

type budgetCallerCtxKey struct{}
type budgetSinkCtxKey struct{}

// WithBudgetCaller attaches the authenticated virtual key name to ctx so the
// router can match key/role budget scopes.
func WithBudgetCaller(ctx context.Context, keyName string) context.Context {
	return context.WithValue(ctx, budgetCallerCtxKey{}, keyName)
}

func budgetCallerFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	name, _ := ctx.Value(budgetCallerCtxKey{}).(string)
	return name
}

// WithBudgetSink attaches a per-request sink that receives the admitted
// receipt id (or denial id) so the HTTP layer can return it in headers.
func WithBudgetSink(ctx context.Context, sink *BudgetSink) context.Context {
	return context.WithValue(ctx, budgetSinkCtxKey{}, sink)
}

func budgetSinkFromContext(ctx context.Context) *BudgetSink {
	if ctx == nil {
		return nil
	}
	sink, _ := ctx.Value(budgetSinkCtxKey{}).(*BudgetSink)
	return sink
}

// BudgetReceiptInfo is the header-facing admission state for one request.
type BudgetReceiptInfo struct {
	EntryID      string
	Scope        string
	ReservedUSD  float64
	DenialID     string
	DenialCode   string
	DenialReason string
}

// BudgetSink captures the budget receipt/denial id for one HTTP request.
type BudgetSink struct {
	mu   sync.Mutex
	info BudgetReceiptInfo
}

// NewBudgetSink returns an empty sink.
func NewBudgetSink() *BudgetSink {
	return &BudgetSink{}
}

func (s *BudgetSink) setEntry(e *budget.Entry) {
	if s == nil || e == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.EntryID = e.ID
	s.info.Scope = e.Scope
	s.info.ReservedUSD = e.ReservedUSD
}

func (s *BudgetSink) setDenial(d *budget.DenialError) {
	if s == nil || d == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.DenialID = d.DenialID
	s.info.DenialCode = d.Code
	s.info.DenialReason = d.Message
	s.info.Scope = d.Scope
}

// Info returns a copy of the sink state.
func (s *BudgetSink) Info() BudgetReceiptInfo {
	if s == nil {
		return BudgetReceiptInfo{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// Option configures a Router.
type Option func(*Router)

// WithBudgetLedger attaches the durable budget admission ledger.
func WithBudgetLedger(l *budget.Ledger) Option {
	return func(r *Router) { r.budget = l }
}

// Budget returns the attached budget ledger, if any.
func (r *Router) Budget() *budget.Ledger {
	if r == nil {
		return nil
	}
	return r.budget
}

// admitBudget performs atomic admission for one prepared model request. It
// returns (nil, 0, nil) when no budget scope matches.
func (r *Router) admitBudget(ctx context.Context, cfg *config.Config, endpoint string, stream bool,
	roleName string, role config.RoleConfig, body []byte) (*budget.Entry, int, error) {
	if r == nil || r.budget == nil {
		return nil, 0, nil
	}
	retries := 0
	if p, ok := cfg.Providers[role.Provider]; ok {
		retries = p.MaxRetries
	}
	entry, bound, denial := r.budget.Admit(cfg.Budget.Scopes, budget.AdmitRequest{
		RequestID:           RequestIDFromContext(ctx),
		KeyName:             budgetCallerFromContext(ctx),
		Role:                roleName,
		Endpoint:            endpoint,
		Provider:            role.Provider,
		Model:               role.Model,
		Stream:              stream,
		Body:                body,
		RoleMaxOutputTokens: role.MaxOutputTokens,
		ProviderMaxRetries:  retries,
		RoleHasFallback:     role.AllowFallbackEnabled() && len(role.Fallbacks) > 0,
	})
	if denial != nil {
		budgetSinkFromContext(ctx).setDenial(denial)
		return nil, 0, denial
	}
	if entry != nil {
		budgetSinkFromContext(ctx).setEntry(entry)
	}
	return entry, bound, nil
}

func enforceOutputBound(req *schemas.BifrostChatRequest, bound int) {
	if req == nil {
		return
	}
	req.Fallbacks = nil
	if bound <= 0 {
		return
	}
	if req.Params == nil {
		req.Params = &schemas.ChatParameters{}
	}
	v := bound
	req.Params.MaxCompletionTokens = &v
}

func usageFromBifrost(u *schemas.BifrostLLMUsage) budget.Usage {
	if u == nil {
		return budget.Usage{}
	}
	out := budget.Usage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
	}
	if u.PromptTokensDetails != nil {
		out.CachedTokens = u.PromptTokensDetails.CachedReadTokens
		out.CacheWriteTokens = u.PromptTokensDetails.CachedWriteTokens
	}
	return out
}

func routeSettleInput(ri schemas.RoutingInfo, expectedProvider, expectedModel string,
	u *schemas.BifrostLLMUsage, responseID string) budget.SettleInput {
	in := budget.SettleInput{
		ActualProvider:     string(ri.Provider),
		ActualModel:        ri.Model,
		Fallback:           ri.IsFallback,
		RouteEvidence:      ri.Provider != "" && ri.Model != "",
		ProviderResponseID: responseID,
	}
	if in.ActualProvider == "" {
		in.ActualProvider = expectedProvider
	}
	if in.ActualModel == "" {
		in.ActualModel = expectedModel
	}
	if u != nil {
		in.UsagePresent = true
		in.Usage = usageFromBifrost(u)
	}
	return in
}

func (r *Router) settleNonStream(ctx context.Context, entry *budget.Entry, ri schemas.RoutingInfo,
	u *schemas.BifrostLLMUsage, responseID string) {
	if r == nil || r.budget == nil || entry == nil {
		return
	}
	in := routeSettleInput(ri, entry.ExpectedProvider, entry.ExpectedModel, u, responseID)
	if _, err := r.budget.Settle(entry.ID, in); err != nil {
		// If settlement cannot persist, fail closed by keeping the reservation.
		_, _ = r.budget.Hold(entry.ID, "settlement_error", in)
	}
}

func (r *Router) holdNonStream(entry *budget.Entry, reason string, ri schemas.RoutingInfo, bErr *schemas.BifrostError) {
	if r == nil || r.budget == nil || entry == nil {
		return
	}
	in := routeSettleInput(ri, entry.ExpectedProvider, entry.ExpectedModel, nil, "")
	if bErr != nil {
		in.ProviderResponseID = ""
		if bErr.ExtraFields.BilledUsage != nil {
			in.UsagePresent = true
			in.Usage = usageFromBifrost(bErr.ExtraFields.BilledUsage)
		}
	}
	if _, err := r.budget.Hold(entry.ID, reason, in); err != nil {
		_ = err
	}
}

func (r *Router) releaseNoCall(entry *budget.Entry, reason string) {
	if r == nil || r.budget == nil || entry == nil {
		return
	}
	_, _ = r.budget.Release(entry.ID, reason)
}

func (r *Router) settleStream(ctx context.Context, entry *budget.Entry, lg *callLog,
	clientCtx, callCtx context.Context, streamErr *schemas.BifrostError) {
	if r == nil || r.budget == nil || entry == nil || lg == nil {
		return
	}
	out := lg.settlement(clientCtx, callCtx, streamErr)
	if out.end != EndDone {
		in := routeSettleInput(out.routing, entry.ExpectedProvider, entry.ExpectedModel, out.billedUsage, out.responseID)
		if _, err := r.budget.Hold(entry.ID, out.end, in); err != nil {
			_ = err
		}
		return
	}
	if out.usage == nil {
		in := routeSettleInput(out.routing, entry.ExpectedProvider, entry.ExpectedModel, nil, out.responseID)
		_, _ = r.budget.Hold(entry.ID, "usage_missing", in)
		return
	}
	in := routeSettleInput(out.routing, entry.ExpectedProvider, entry.ExpectedModel, out.usage, out.responseID)
	if _, err := r.budget.Settle(entry.ID, in); err != nil {
		_, _ = r.budget.Hold(entry.ID, "settlement_error", in)
	}
}

// IsBudgetDenial reports whether err is a budget denial and returns it.
func IsBudgetDenial(err error) (*budget.DenialError, bool) {
	var d *budget.DenialError
	if errors.As(err, &d) {
		return d, true
	}
	return nil, false
}
