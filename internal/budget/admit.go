package budget

import (
	"fmt"
	"sort"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

// Admit atomically reserves the conservative worst-case cost for one billable
// model call. It returns (nil, 0, nil) when no scope matches the caller/role.
// A non-nil DenialError means the caller must refuse the request before any
// provider call. OutputBound is the enforced per-completion max output tokens.
func (l *Ledger) Admit(scopes map[string]config.BudgetScopeConfig, req AdmitRequest) (*Entry, int, *DenialError) {
	if l == nil {
		return nil, 0, nil
	}
	scopeName, scope, denial := matchScope(scopes, req)
	if denial != nil {
		return nil, 0, l.recordDenial(denial.scope, req, denial.code, denial.message, 0, 0, 0)
	}
	if scopeName == "" {
		return nil, 0, nil
	}
	if persistErr := l.persistenceError(); persistErr != nil {
		return nil, 0, l.persistenceDenial(scopeName, scope, req, persistErr)
	}
	if err := scope.Validate(); err != nil {
		return nil, 0, l.recordDenial(scopeName, req, "budget_scope_invalid", err.Error(), 0, scope.CapUSD, 0)
	}
	if req.RoleHasFallback {
		return nil, 0, l.recordDenial(scopeName, req, "fallback_not_allowed",
			"role has fallback targets; a budgeted route must pin one provider/model with allow_fallback:false and fallbacks:[]",
			0, scope.CapUSD, 0)
	}
	price, priceKey, ok := lookupPrice(scope, req.Provider, req.Model)
	if !ok {
		return nil, 0, l.recordDenial(scopeName, req, "pricing_missing",
			fmt.Sprintf("no budget price configured for %s/%s", req.Provider, req.Model),
			0, scope.CapUSD, 0)
	}
	inputTokens, _ := EstimateInputTokens(req.Body, req.Endpoint, scope.ImageTokens)
	if scope.MaxInputTokens > 0 && inputTokens > scope.MaxInputTokens {
		return nil, 0, l.recordDenial(scopeName, req, "input_exceeds_limit",
			fmt.Sprintf("request input worst-case estimate %d tokens exceeds scope max_input_tokens %d",
				inputTokens, scope.MaxInputTokens),
			0, scope.CapUSD, 0)
	}
	desiredMax, n, ok := RequestOutputTokens(req.Body, req.Endpoint)
	if !ok {
		return nil, 0, l.recordDenial(scopeName, req, "invalid_request",
			"request body is not a JSON object", 0, scope.CapUSD, 0)
	}
	outputBound := 0
	outputReserved := 0
	if req.Endpoint != "embeddings" {
		outputBound = EffectiveOutputBound(desiredMax, req.RoleMaxOutputTokens, scope.MaxOutputTokens)
		if outputBound <= 0 {
			return nil, 0, l.recordDenial(scopeName, req, "output_unbounded",
				"no bounded output token ceiling: set max_output_tokens on the scope or role, or max_tokens on the request",
				0, scope.CapUSD, 0)
		}
		outputReserved = outputBound * n
	}
	attempts := scope.MaxAttempts
	if attempts <= 0 {
		attempts = 1 + req.ProviderMaxRetries
		if attempts < 1 {
			attempts = 1
		}
	}
	reserve := ReserveUSD(price, inputTokens, outputReserved, attempts)
	if reserve <= 0 {
		return nil, 0, l.recordDenial(scopeName, req, "pricing_invalid",
			"reserved amount is not positive", 0, scope.CapUSD, 0)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	summary := l.summarizeScopeLocked(scopeName, scope)
	if summary.Blocked && summary.BlockedReason == "accounting_unknown" {
		msg := "scope has an unresolved held reservation from a lost reply, disconnect, timeout, missing usage or restart; " +
			"refusing new admissions until authoritative accounting resolves it"
		return nil, 0, l.denyLocked(scopeName, req, "accounting_unknown", msg, reserve, scope.CapUSD, summary.RemainingUSD)
	}
	if summary.Blocked && summary.BlockedReason == "over_reserved" {
		msg := "a prior request settled above its reservation; refusing new admissions until resolved"
		return nil, 0, l.denyLocked(scopeName, req, "over_reserved", msg, reserve, scope.CapUSD, summary.RemainingUSD)
	}
	if moneyGT(reserve, summary.RemainingUSD) {
		msg := fmt.Sprintf("remaining budget %s cannot cover worst-case reservation %s", formatUSD(summary.RemainingUSD), formatUSD(reserve))
		return nil, 0, l.denyLocked(scopeName, req, "insufficient_budget", msg, reserve, scope.CapUSD, summary.RemainingUSD)
	}
	now := l.now()
	entry := &Entry{
		ID:                   newID("bgt"),
		RequestID:            req.RequestID,
		Scope:                scopeName,
		KeyName:              req.KeyName,
		Role:                 req.Role,
		Endpoint:             req.Endpoint,
		Stream:               req.Stream,
		ReservedUSD:          reserve,
		HeldUSD:              reserve,
		Status:               StatusReserved,
		ExpectedProvider:     req.Provider,
		ExpectedModel:        req.Model,
		Fallback:             false,
		InputTokensReserved:  inputTokens,
		OutputTokensReserved: outputReserved,
		MaxAttempts:          attempts,
		Price:                price.Clone(),
		PriceKey:             priceKey,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	l.state.Entries[entry.ID] = entry
	if err := l.persistLocked(); err != nil {
		delete(l.state.Entries, entry.ID)
		return nil, 0, l.denyLocked(scopeName, req, "ledger_error",
			"could not persist admission reservation: "+err.Error(), reserve, scope.CapUSD, summary.RemainingUSD)
	}
	return cloneEntry(entry), outputBound, nil
}

type scopeDenial struct {
	scope, code, message string
}

func matchScope(scopes map[string]config.BudgetScopeConfig, req AdmitRequest) (string, config.BudgetScopeConfig, *scopeDenial) {
	names := make([]string, 0, len(scopes))
	for name := range scopes {
		names = append(names, name)
	}
	sort.Strings(names)
	var matched []string
	for _, name := range names {
		s := scopes[name]
		if s.Matches(req.KeyName, req.Role) {
			matched = append(matched, name)
		}
	}
	if len(matched) == 0 {
		return "", config.BudgetScopeConfig{}, nil
	}
	if len(matched) > 1 {
		return "", config.BudgetScopeConfig{}, &scopeDenial{
			scope:   matched[0],
			code:    "budget_scope_ambiguous",
			message: fmt.Sprintf("request matches multiple budget scopes: %s", strings.Join(matched, ", ")),
		}
	}
	return matched[0], scopes[matched[0]], nil
}

func lookupPrice(scope config.BudgetScopeConfig, provider, model string) (config.BudgetPriceConfig, string, bool) {
	if scope.Prices == nil {
		return config.BudgetPriceConfig{}, "", false
	}
	for _, key := range []string{provider + "/" + model, model, "*"} {
		if p, ok := scope.Prices[key]; ok {
			return p, key, true
		}
	}
	return config.BudgetPriceConfig{}, "", false
}

func (l *Ledger) recordDenial(scope string, req AdmitRequest, code, message string, requested, capUSD, remaining float64) *DenialError {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.denyLocked(scope, req, code, message, requested, capUSD, remaining)
}

func (l *Ledger) denyLocked(scope string, req AdmitRequest, code, message string, requested, capUSD, remaining float64) *DenialError {
	denial := Denial{
		ID:           newID("bgd"),
		RequestID:    req.RequestID,
		Scope:        scope,
		KeyName:      req.KeyName,
		Role:         req.Role,
		Endpoint:     req.Endpoint,
		Stream:       req.Stream,
		Code:         code,
		Message:      message,
		RequestedUSD: requested,
		CapUSD:       capUSD,
		RemainingUSD: remaining,
		CreatedAt:    l.now(),
	}
	before := len(l.state.Denials)
	l.state.Denials = append(l.state.Denials, denial)
	if err := l.persistLocked(); err != nil {
		l.state.Denials = l.state.Denials[:before]
		message += " (denial audit persist failed: " + err.Error() + ")"
	}
	return &DenialError{
		DenialID:     denial.ID,
		Code:         code,
		Message:      message,
		Scope:        scope,
		KeyName:      req.KeyName,
		Role:         req.Role,
		RequestedUSD: requested,
		CapUSD:       capUSD,
		RemainingUSD: remaining,
	}
}

func (l *Ledger) persistenceError() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.persistErr
}

func (l *Ledger) persistenceDenial(scopeName string, scope config.BudgetScopeConfig, req AdmitRequest, err error) *DenialError {
	l.mu.Lock()
	defer l.mu.Unlock()
	summary := l.summarizeScopeLocked(scopeName, scope)
	return &DenialError{
		DenialID:     newID("bgd"),
		Code:         "ledger_error",
		Message:      "budget ledger persistence failed; admissions are blocked until restart: " + err.Error(),
		Scope:        scopeName,
		KeyName:      req.KeyName,
		Role:         req.Role,
		CapUSD:       scope.CapUSD,
		RemainingUSD: summary.RemainingUSD,
	}
}
