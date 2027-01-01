package budget

import (
	"sort"

	"github.com/waygate-ai/waygate/internal/config"
)

// Summaries returns the durable ledger summary for every configured scope in
// name order.
func (l *Ledger) Summaries(scopes map[string]config.BudgetScopeConfig) []ScopeSummary {
	if l == nil {
		return []ScopeSummary{}
	}
	names := make([]string, 0, len(scopes))
	for name := range scopes {
		names = append(names, name)
	}
	sort.Strings(names)
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ScopeSummary, 0, len(names))
	for _, name := range names {
		out = append(out, l.summarizeScopeLocked(name, scopes[name]))
	}
	return out
}

// Summary returns one scope summary.
func (l *Ledger) Summary(name string, scope config.BudgetScopeConfig) ScopeSummary {
	if l == nil {
		return ScopeSummary{Scope: name, CapUSD: scope.CapUSD}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.summarizeScopeLocked(name, scope)
}

func (l *Ledger) summarizeScopeLocked(name string, scope config.BudgetScopeConfig) ScopeSummary {
	out := ScopeSummary{Scope: name, CapUSD: moneyRound(scope.CapUSD)}
	var reserved, held, settled float64
	for _, e := range l.state.Entries {
		if e == nil || e.Scope != name {
			continue
		}
		out.EntryCount++
		switch e.Status {
		case StatusReserved:
			reserved += e.HeldUSD
			out.ActiveReservations++
		case StatusHeld:
			held += e.HeldUSD
			out.UnknownCount++
		case StatusSettled:
			settled += e.SettledUSD
		}
		if e.OverReserved && !e.Resolved {
			out.OverReservedCount++
		}
	}
	out.ReservedUSD = moneyRound(reserved)
	out.HeldUSD = moneyRound(held)
	out.SettledUSD = moneyRound(settled)
	out.CommittedUSD = moneyRound(reserved + held)
	remaining := scope.CapUSD - settled - reserved - held
	if remaining < 0 {
		remaining = 0
	}
	out.RemainingUSD = moneyRound(remaining)
	switch {
	case out.UnknownCount > 0:
		out.Blocked = true
		out.BlockedReason = "accounting_unknown"
	case out.OverReservedCount > 0:
		out.Blocked = true
		out.BlockedReason = "over_reserved"
	case out.RemainingUSD <= usdEps:
		out.Blocked = true
		out.BlockedReason = "budget_exhausted"
	}
	return out
}
