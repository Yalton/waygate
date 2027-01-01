package config

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// BudgetConfig configures durable per-request budget admission ledgers. Each
// scope bounds a set of virtual keys and roles, pins pricing and output token
// ceilings, and keeps its own atomic admission ledger in LedgerFile.
type BudgetConfig struct {
	// LedgerFile is the durable JSON ledger path. When empty and a state file
	// is configured, Waygate derives <state_file>.budget.json.
	LedgerFile string                       `yaml:"ledger_file,omitempty" json:"ledger_file,omitempty"`
	Scopes     map[string]BudgetScopeConfig `yaml:"scopes,omitempty" json:"scopes,omitempty"`
}

// BudgetScopeConfig is one budget scope. A request is budgeted when its
// virtual key name (Keys) and role name (Roles) match all non-empty lists;
// "*" matches any value. At least one of Keys and Roles must be set.
type BudgetScopeConfig struct {
	CapUSD          float64  `yaml:"cap_usd" json:"cap_usd"`
	Keys            []string `yaml:"keys,omitempty" json:"keys,omitempty"`
	Roles           []string `yaml:"roles,omitempty" json:"roles,omitempty"`
	MaxInputTokens  int      `yaml:"max_input_tokens,omitempty" json:"max_input_tokens,omitempty"`
	MaxOutputTokens int      `yaml:"max_output_tokens" json:"max_output_tokens"`
	// ImageTokens is the worst-case token charge added for each image block
	// (image_url / image / input_image) in the request. Defaults to 4096.
	ImageTokens int `yaml:"image_tokens,omitempty" json:"image_tokens,omitempty"`
	// MaxAttempts multiplies the per-attempt reservation for provider retries.
	// Zero means one plus the role provider's configured max_retries.
	MaxAttempts int                          `yaml:"max_attempts,omitempty" json:"max_attempts,omitempty"`
	Prices      map[string]BudgetPriceConfig `yaml:"prices" json:"prices"`
}

// BudgetPriceConfig holds USD prices per million tokens for one provider/model
// route. CacheWrite defaults to the uncached input price when omitted.
type BudgetPriceConfig struct {
	InputUSDPerMillionTokens       float64  `yaml:"input_usd_per_million_tokens" json:"input_usd_per_million_tokens"`
	CachedInputUSDPerMillionTokens float64  `yaml:"cached_input_usd_per_million_tokens" json:"cached_input_usd_per_million_tokens"`
	CacheWriteUSDPerMillionTokens  *float64 `yaml:"cache_write_usd_per_million_tokens,omitempty" json:"cache_write_usd_per_million_tokens,omitempty"`
	OutputUSDPerMillionTokens      float64  `yaml:"output_usd_per_million_tokens" json:"output_usd_per_million_tokens"`
}

// CacheWriteRate returns the configured cache-write rate, or the input rate.
func (p BudgetPriceConfig) CacheWriteRate() float64 {
	if p.CacheWriteUSDPerMillionTokens == nil {
		return p.InputUSDPerMillionTokens
	}
	return *p.CacheWriteUSDPerMillionTokens
}

// Clone returns a deep copy.
func (p BudgetPriceConfig) Clone() BudgetPriceConfig {
	cp := p
	if p.CacheWriteUSDPerMillionTokens != nil {
		v := *p.CacheWriteUSDPerMillionTokens
		cp.CacheWriteUSDPerMillionTokens = &v
	}
	return cp
}

// Clone returns a deep copy.
func (s BudgetScopeConfig) Clone() BudgetScopeConfig {
	cp := s
	if s.Keys != nil {
		cp.Keys = append([]string(nil), s.Keys...)
	}
	if s.Roles != nil {
		cp.Roles = append([]string(nil), s.Roles...)
	}
	if s.Prices != nil {
		cp.Prices = make(map[string]BudgetPriceConfig, len(s.Prices))
		for k, v := range s.Prices {
			cp.Prices[k] = v.Clone()
		}
	}
	return cp
}

// Matches reports whether this scope applies to the given virtual key name and
// role. An empty Keys or Roles list does not restrict that dimension.
func (s BudgetScopeConfig) Matches(keyName, role string) bool {
	if len(s.Keys) == 0 && len(s.Roles) == 0 {
		return false
	}
	return listMatches(s.Keys, keyName) && listMatches(s.Roles, role)
}

func listMatches(list []string, value string) bool {
	if len(list) == 0 {
		return true
	}
	for _, item := range list {
		if item == "*" || item == value {
			return true
		}
	}
	return false
}

// PriceFor resolves the price for provider/model: exact "provider/model",
// then "model", then "*".
func (s BudgetScopeConfig) PriceFor(provider, model string) (BudgetPriceConfig, bool) {
	if s.Prices == nil {
		return BudgetPriceConfig{}, false
	}
	for _, key := range []string{provider + "/" + model, model, "*"} {
		if p, ok := s.Prices[key]; ok {
			return p, true
		}
	}
	return BudgetPriceConfig{}, false
}

// Validate checks all budget scopes.
func (b BudgetConfig) Validate() error {
	var errs []error
	names := make([]string, 0, len(b.Scopes))
	for name := range b.Scopes {
		names = append(names, name)
	}
	// deterministic error order
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			errs = append(errs, errors.New("budget.scopes: scope name must not be empty"))
			continue
		}
		if err := b.Scopes[name].Validate(); err != nil {
			errs = append(errs, fmt.Errorf("budget.scopes.%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// Validate checks one scope.
func (s BudgetScopeConfig) Validate() error {
	var errs []error
	if !isFinitePositive(s.CapUSD) {
		errs = append(errs, errors.New("cap_usd must be a positive finite number"))
	}
	if len(s.Keys) == 0 && len(s.Roles) == 0 {
		errs = append(errs, errors.New("at least one of keys or roles is required"))
	}
	for _, k := range s.Keys {
		if strings.TrimSpace(k) == "" {
			errs = append(errs, errors.New("keys entries must not be blank"))
		}
	}
	for _, r := range s.Roles {
		if strings.TrimSpace(r) == "" {
			errs = append(errs, errors.New("roles entries must not be blank"))
		}
	}
	if s.MaxInputTokens < 0 {
		errs = append(errs, errors.New("max_input_tokens must be non-negative"))
	}
	if s.MaxOutputTokens <= 0 {
		errs = append(errs, errors.New("max_output_tokens must be a positive integer"))
	}
	if s.ImageTokens < 0 {
		errs = append(errs, errors.New("image_tokens must be non-negative"))
	}
	if s.MaxAttempts < 0 {
		errs = append(errs, errors.New("max_attempts must be non-negative"))
	}
	if len(s.Prices) == 0 {
		errs = append(errs, errors.New("prices must define at least one provider/model entry"))
	}
	for key, p := range s.Prices {
		if strings.TrimSpace(key) == "" {
			errs = append(errs, errors.New("prices keys must not be blank"))
		}
		if err := p.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prices.%s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// Validate checks one price entry.
func (p BudgetPriceConfig) Validate() error {
	var errs []error
	if !isFinitePositive(p.InputUSDPerMillionTokens) {
		errs = append(errs, errors.New("input_usd_per_million_tokens must be positive and finite"))
	}
	if !isFinitePositive(p.OutputUSDPerMillionTokens) {
		errs = append(errs, errors.New("output_usd_per_million_tokens must be positive and finite"))
	}
	if !isFiniteNonNegative(p.CachedInputUSDPerMillionTokens) {
		errs = append(errs, errors.New("cached_input_usd_per_million_tokens must be non-negative and finite"))
	}
	if p.CachedInputUSDPerMillionTokens > p.InputUSDPerMillionTokens {
		errs = append(errs, errors.New("cached_input_usd_per_million_tokens must not exceed input_usd_per_million_tokens"))
	}
	if p.CacheWriteUSDPerMillionTokens != nil {
		if !isFiniteNonNegative(*p.CacheWriteUSDPerMillionTokens) {
			errs = append(errs, errors.New("cache_write_usd_per_million_tokens must be non-negative and finite"))
		}
	}
	return errors.Join(errs...)
}

func isFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func isFiniteNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}
