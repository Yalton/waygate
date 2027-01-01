package budget

import (
	"fmt"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// Entry statuses.
const (
	// StatusReserved is an active in-flight admission holding its reservation.
	StatusReserved = "reserved"
	// StatusSettled is an accountably settled request (including over-reserved).
	StatusSettled = "settled"
	// StatusHeld is an ambiguous request whose whole reservation stays held
	// and blocks new admissions in the scope until resolved with authoritative
	// accounting.
	StatusHeld = "held"
	// StatusReleased is a reservation released with no provider call.
	StatusReleased = "released"
)

// Entry is one durable per-request budget admission and receipt.
type Entry struct {
	ID          string  `json:"id"`
	RequestID   string  `json:"request_id"`
	Scope       string  `json:"scope"`
	KeyName     string  `json:"key_name,omitempty"`
	Role        string  `json:"role"`
	Endpoint    string  `json:"endpoint"`
	Stream      bool    `json:"stream"`
	ReservedUSD float64 `json:"reserved_usd"`
	HeldUSD     float64 `json:"held_usd"`
	SettledUSD  float64 `json:"settled_usd"`
	ActualUSD   float64 `json:"actual_usd"`
	Status      string  `json:"status"`

	ExpectedProvider string `json:"expected_provider"`
	ExpectedModel    string `json:"expected_model"`
	ActualProvider   string `json:"actual_provider,omitempty"`
	ActualModel      string `json:"actual_model,omitempty"`
	Fallback         bool   `json:"fallback"`

	Usage                Usage                    `json:"usage"`
	InputTokensReserved  int                      `json:"input_tokens_reserved"`
	OutputTokensReserved int                      `json:"output_tokens_reserved"`
	MaxAttempts          int                      `json:"max_attempts"`
	Price                config.BudgetPriceConfig `json:"price_snapshot"`
	PriceKey             string                   `json:"price_key,omitempty"`

	OverReserved       bool   `json:"over_reserved"`
	OverReservedReason string `json:"over_reserved_reason,omitempty"`
	Resolved           bool   `json:"resolved,omitempty"`
	Resolution         string `json:"resolution,omitempty"`

	ProviderResponseID string `json:"provider_response_id,omitempty"`
	BillingReceiptID   string `json:"billing_receipt_id,omitempty"`
	EndReason          string `json:"end_reason,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Error              string `json:"error,omitempty"`

	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	SettledAt *time.Time `json:"settled_at,omitempty"`
}

// Denial is an append-only audit record of a request refused before any
// provider call.
type Denial struct {
	ID           string    `json:"id"`
	RequestID    string    `json:"request_id"`
	Scope        string    `json:"scope,omitempty"`
	KeyName      string    `json:"key_name,omitempty"`
	Role         string    `json:"role"`
	Endpoint     string    `json:"endpoint"`
	Stream       bool      `json:"stream"`
	Code         string    `json:"code"`
	Message      string    `json:"message"`
	RequestedUSD float64   `json:"requested_usd,omitempty"`
	CapUSD       float64   `json:"cap_usd,omitempty"`
	RemainingUSD float64   `json:"remaining_usd,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// DenialError is returned by Admit when a budgeted request is refused. No
// provider call may be made for it.
type DenialError struct {
	DenialID     string
	Code         string
	Message      string
	Scope        string
	KeyName      string
	Role         string
	RequestedUSD float64
	CapUSD       float64
	RemainingUSD float64
}

func (e *DenialError) Error() string {
	if e.Scope != "" {
		return fmt.Sprintf("budget denied scope %q (%s): %s", e.Scope, e.Code, e.Message)
	}
	return fmt.Sprintf("budget denied (%s): %s", e.Code, e.Message)
}

// AdmitRequest describes one billable model call seeking admission.
type AdmitRequest struct {
	RequestID string
	KeyName   string
	Role      string
	Endpoint  string
	Provider  string
	Model     string
	Stream    bool
	Body      []byte
	// RoleMaxOutputTokens is the role's configured max_output_tokens (0 unset).
	RoleMaxOutputTokens int
	// ProviderMaxRetries is the provider's configured max_retries.
	ProviderMaxRetries int
	// RoleHasFallback reports whether the role has any enabled fallback target.
	RoleHasFallback bool
}

// SettleInput is the provider outcome used to settle a reservation.
type SettleInput struct {
	UsagePresent       bool
	Usage              Usage
	ActualProvider     string
	ActualModel        string
	Fallback           bool
	RouteEvidence      bool
	ProviderResponseID string
	BillingReceiptID   string
}

// ResolveInput is authoritative accounting supplied by an operator for a held
// or ambiguous entry.
type ResolveInput struct {
	SettledUSD         *float64 `json:"settled_usd,omitempty"`
	InputTokens        *int     `json:"input_tokens,omitempty"`
	OutputTokens       *int     `json:"output_tokens,omitempty"`
	CachedTokens       *int     `json:"cached_tokens,omitempty"`
	CacheWriteTokens   *int     `json:"cache_write_tokens,omitempty"`
	ActualProvider     string   `json:"actual_provider,omitempty"`
	ActualModel        string   `json:"actual_model,omitempty"`
	Fallback           *bool    `json:"fallback,omitempty"`
	ProviderResponseID string   `json:"provider_response_id,omitempty"`
	BillingReceiptID   string   `json:"billing_receipt_id,omitempty"`
	Note               string   `json:"note,omitempty"`
}

// ScopeSummary is the current durable ledger state for one configured scope.
type ScopeSummary struct {
	Scope              string  `json:"scope"`
	CapUSD             float64 `json:"cap_usd"`
	ReservedUSD        float64 `json:"reserved_usd"`
	HeldUSD            float64 `json:"held_usd"`
	SettledUSD         float64 `json:"settled_usd"`
	CommittedUSD       float64 `json:"committed_usd"`
	RemainingUSD       float64 `json:"remaining_usd"`
	ActiveReservations int     `json:"active_reservations"`
	UnknownCount       int     `json:"unknown_count"`
	OverReservedCount  int     `json:"over_reserved_count"`
	EntryCount         int     `json:"entry_count"`
	Blocked            bool    `json:"blocked"`
	BlockedReason      string  `json:"blocked_reason,omitempty"`
}
