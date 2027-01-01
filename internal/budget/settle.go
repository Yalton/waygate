package budget

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// Settle accountably settles a reservation from a completed provider response.
// Route evidence must match the pinned expected provider/model with
// fallback=false; missing usage, invalid usage or route drift retains the full
// reservation as an ambiguous hold and blocks the scope until resolved.
func (l *Ledger) Settle(id string, in SettleInput) (*Entry, error) {
	if l == nil {
		return nil, errors.New("budget ledger is not configured")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.persistErr != nil {
		return nil, fmt.Errorf("budget ledger persistence unavailable: %w", l.persistErr)
	}
	e, ok := l.state.Entries[id]
	if !ok || e == nil {
		return nil, fmt.Errorf("budget entry %q not found", id)
	}
	if e.Status != StatusReserved {
		return cloneEntry(e), nil
	}
	orig := cloneEntry(e)
	if !in.RouteEvidence || in.Fallback ||
		strings.TrimSpace(in.ActualProvider) == "" || strings.TrimSpace(in.ActualModel) == "" ||
		in.ActualProvider != e.ExpectedProvider || in.ActualModel != e.ExpectedModel {
		reason := "route_mismatch"
		if !in.RouteEvidence || strings.TrimSpace(in.ActualProvider) == "" || strings.TrimSpace(in.ActualModel) == "" {
			reason = "route_evidence_missing"
		}
		return l.holdLocked(e, reason, in)
	}
	if !in.UsagePresent {
		return l.holdLocked(e, "usage_missing", in)
	}
	cost, err := CostUSD(e.Price, in.Usage)
	if err != nil {
		return l.holdLocked(e, "usage_invalid", in)
	}
	now := l.now()
	applySettleFields(e, in)
	e.Status = StatusSettled
	e.HeldUSD = 0
	e.SettledUSD = cost
	e.ActualUSD = cost
	e.EndReason = "done"
	e.Error = ""
	e.Reason = ""
	e.SettledAt = &now
	e.UpdatedAt = now
	markOverReserved(e, cost)
	if err := l.persistLocked(); err != nil {
		*e = *orig
		return nil, err
	}
	return cloneEntry(e), nil
}

// Hold turns an active reservation into an ambiguous held reservation. The
// full reserved amount stays committed and blocks new admissions in the scope.
func (l *Ledger) Hold(id, reason string, in SettleInput) (*Entry, error) {
	if l == nil {
		return nil, errors.New("budget ledger is not configured")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.persistErr != nil {
		return nil, fmt.Errorf("budget ledger persistence unavailable: %w", l.persistErr)
	}
	e, ok := l.state.Entries[id]
	if !ok || e == nil {
		return nil, fmt.Errorf("budget entry %q not found", id)
	}
	if e.Status != StatusReserved {
		return cloneEntry(e), nil
	}
	return l.holdLocked(e, reason, in)
}

func (l *Ledger) holdLocked(e *Entry, reason string, in SettleInput) (*Entry, error) {
	orig := cloneEntry(e)
	now := l.now()
	if in.UsagePresent && in.Usage.Valid() {
		e.Usage = in.Usage
	}
	if in.ActualProvider != "" {
		e.ActualProvider = in.ActualProvider
	}
	if in.ActualModel != "" {
		e.ActualModel = in.ActualModel
	}
	if in.RouteEvidence {
		e.Fallback = in.Fallback
	}
	if in.ProviderResponseID != "" {
		e.ProviderResponseID = in.ProviderResponseID
	}
	if in.BillingReceiptID != "" {
		e.BillingReceiptID = in.BillingReceiptID
	}
	e.Status = StatusHeld
	e.HeldUSD = e.ReservedUSD
	e.SettledUSD = 0
	e.ActualUSD = 0
	e.Reason = reason
	e.EndReason = reason
	e.Error = "reservation held pending authoritative accounting: " + reason
	e.UpdatedAt = now
	e.SettledAt = nil
	if err := l.persistLocked(); err != nil {
		*e = *orig
		return nil, err
	}
	return cloneEntry(e), nil
}

// Release releases an active reservation at $0 because no provider call was
// made (for example local request preparation failed before forwarding).
func (l *Ledger) Release(id, reason string) (*Entry, error) {
	if l == nil {
		return nil, errors.New("budget ledger is not configured")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.persistErr != nil {
		return nil, fmt.Errorf("budget ledger persistence unavailable: %w", l.persistErr)
	}
	e, ok := l.state.Entries[id]
	if !ok || e == nil {
		return nil, fmt.Errorf("budget entry %q not found", id)
	}
	if e.Status != StatusReserved {
		return cloneEntry(e), nil
	}
	orig := cloneEntry(e)
	now := l.now()
	e.Status = StatusReleased
	e.HeldUSD = 0
	e.SettledUSD = 0
	e.ActualUSD = 0
	e.Reason = reason
	e.EndReason = "no_provider_call"
	e.SettledAt = &now
	e.UpdatedAt = now
	if err := l.persistLocked(); err != nil {
		*e = *orig
		return nil, err
	}
	return cloneEntry(e), nil
}

// Resolve closes a held or over-reserved entry with authoritative accounting,
// releasing its held amount and clearing the scope block. The final actual
// charge is preserved even when it exceeds the original reservation.
func (l *Ledger) Resolve(id string, in ResolveInput) (*Entry, error) {
	if l == nil {
		return nil, errors.New("budget ledger is not configured")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.persistErr != nil {
		return nil, fmt.Errorf("budget ledger persistence unavailable: %w", l.persistErr)
	}
	e, ok := l.state.Entries[id]
	if !ok || e == nil {
		return nil, fmt.Errorf("budget entry %q not found", id)
	}
	if e.Status == StatusReserved {
		return nil, errors.New("entry is still an active in-flight reservation; wait for it to settle or hold")
	}
	orig := cloneEntry(e)
	usageProvided := in.InputTokens != nil || in.OutputTokens != nil ||
		in.CachedTokens != nil || in.CacheWriteTokens != nil
	usage := e.Usage
	if in.InputTokens != nil {
		usage.InputTokens = *in.InputTokens
	}
	if in.OutputTokens != nil {
		usage.OutputTokens = *in.OutputTokens
	}
	if in.CachedTokens != nil {
		usage.CachedTokens = *in.CachedTokens
	}
	if in.CacheWriteTokens != nil {
		usage.CacheWriteTokens = *in.CacheWriteTokens
	}
	var finalUSD float64
	if in.SettledUSD != nil {
		v := *in.SettledUSD
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return nil, errors.New("settled_usd must be a non-negative finite number")
		}
		finalUSD = moneyRound(v)
	} else if usageProvided {
		cost, err := CostUSD(e.Price, usage)
		if err != nil {
			return nil, err
		}
		finalUSD = cost
	} else {
		return nil, errors.New("resolve needs settled_usd or usage token fields")
	}
	now := l.now()
	if usageProvided {
		e.Usage = usage
	}
	if in.ActualProvider != "" {
		e.ActualProvider = in.ActualProvider
	}
	if in.ActualModel != "" {
		e.ActualModel = in.ActualModel
	}
	if in.Fallback != nil {
		e.Fallback = *in.Fallback
	}
	if in.ProviderResponseID != "" {
		e.ProviderResponseID = in.ProviderResponseID
	}
	if in.BillingReceiptID != "" {
		e.BillingReceiptID = in.BillingReceiptID
	}
	e.Status = StatusSettled
	e.HeldUSD = 0
	e.SettledUSD = finalUSD
	e.ActualUSD = finalUSD
	e.Resolved = true
	e.Resolution = strings.TrimSpace(in.Note)
	e.SettledAt = &now
	e.UpdatedAt = now
	e.Error = ""
	e.OverReserved = false
	e.OverReservedReason = ""
	markOverReserved(e, finalUSD)
	if err := l.persistLocked(); err != nil {
		*e = *orig
		return nil, err
	}
	return cloneEntry(e), nil
}

func applySettleFields(e *Entry, in SettleInput) {
	e.Usage = in.Usage
	e.ActualProvider = in.ActualProvider
	e.ActualModel = in.ActualModel
	e.Fallback = in.Fallback
	if in.ProviderResponseID != "" {
		e.ProviderResponseID = in.ProviderResponseID
	}
	if in.BillingReceiptID != "" {
		e.BillingReceiptID = in.BillingReceiptID
	}
}

func markOverReserved(e *Entry, cost float64) {
	reasons := make([]string, 0, 3)
	if moneyGT(cost, e.ReservedUSD) {
		reasons = append(reasons, fmt.Sprintf("actual_cost %s exceeds reserved %s", formatUSD(cost), formatUSD(e.ReservedUSD)))
	}
	if e.Usage.InputTokens > e.InputTokensReserved {
		reasons = append(reasons, fmt.Sprintf("input_tokens %d exceeds reserved %d", e.Usage.InputTokens, e.InputTokensReserved))
	}
	if e.Usage.OutputTokens > e.OutputTokensReserved {
		reasons = append(reasons, fmt.Sprintf("output_tokens %d exceeds reserved %d", e.Usage.OutputTokens, e.OutputTokensReserved))
	}
	if len(reasons) == 0 {
		e.OverReserved = false
		e.OverReservedReason = ""
		return
	}
	e.OverReserved = true
	e.OverReservedReason = strings.Join(reasons, "; ")
}
