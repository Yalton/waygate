package budget

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

const (
	usdScale = 1e8
	usdEps   = 1e-9
)

// Usage is one provider response's token accounting. InputTokens is total
// prompt tokens; CachedTokens and CacheWriteTokens are subsets of it, counted
// once each when pricing.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// Valid reports whether the usage buckets are non-negative and possible.
func (u Usage) Valid() bool {
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CachedTokens < 0 || u.CacheWriteTokens < 0 {
		return false
	}
	return u.CachedTokens+u.CacheWriteTokens <= u.InputTokens
}

// EstimateInputTokens returns a conservative upper bound on input prompt
// tokens. It counts every byte of the JSON request body (all messages, system
// text, tool schemas, tool results and any non-image prompt text), minus raw
// image payload strings (base64 data or image URLs), plus ImageTokens for each
// image block. One token cannot carry less than one UTF-8 byte, and the
// configured per-image token bound covers every image/vision prompt token, so
// the estimate includes all text, tool and vision input categories without
// counting a large base64 image byte-for-byte as text tokens.
func EstimateInputTokens(body []byte, endpoint string, imageTokens int) (tokens, images int) {
	images, imageBytes := scanImages(body)
	tokens = len(body) - imageBytes + images*imageTokens
	if tokens < 1 {
		tokens = 1
	}
	return tokens, images
}

func scanImages(body []byte) (count, imageBytes int) {
	var root any
	if err := json.Unmarshal(body, &root); err != nil {
		return 0, 0
	}
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			isImage := false
			if t, ok := node["type"].(string); ok {
				switch strings.ToLower(t) {
				case "image_url", "image", "input_image":
					isImage = true
				}
			}
			if _, ok := node["image_url"]; ok {
				isImage = true
			}
			if isImage {
				count++
				imageBytes += imagePayloadBytes(node)
				for k, child := range node {
					switch k {
					case "image_url", "source", "data", "url":
						continue
					}
					walk(child)
				}
				return
			}
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(root)
	return count, imageBytes
}

func imagePayloadBytes(node map[string]any) int {
	total := 0
	addString := func(s string) { total += len(s) }
	if raw, ok := node["image_url"]; ok {
		switch v := raw.(type) {
		case string:
			addString(v)
		case map[string]any:
			if u, ok := v["url"].(string); ok {
				addString(u)
			}
		}
	}
	if data, ok := node["data"].(string); ok {
		addString(data)
	}
	if url, ok := node["url"].(string); ok {
		addString(url)
	}
	if src, ok := node["source"].(map[string]any); ok {
		if data, ok := src["data"].(string); ok {
			addString(data)
		}
		if url, ok := src["url"].(string); ok {
			addString(url)
		}
	}
	return total
}

// RequestOutputTokens extracts the caller's requested completion token bound
// and completion count (n) from a chat/messages body.
func RequestOutputTokens(body []byte, endpoint string) (maxTokens, n int, ok bool) {
	if endpoint == "embeddings" {
		return 0, 1, true
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return 0, 1, false
	}
	maxTokens = positiveJSONInt(root["max_completion_tokens"])
	if maxTokens == 0 {
		maxTokens = positiveJSONInt(root["max_tokens"])
	}
	n = positiveJSONInt(root["n"])
	if n == 0 {
		n = 1
	}
	return maxTokens, n, true
}

func positiveJSONInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err != nil {
		return 0
	}
	if v, err := num.Int64(); err == nil && v > 0 {
		return int(v)
	}
	if f, err := num.Float64(); err == nil && f > 0 {
		return int(f)
	}
	return 0
}

// EffectiveOutputBound picks the bounded per-completion output token ceiling:
// the caller's requested max_tokens when lower, otherwise the configured role
// and scope ceilings. Zero means no ceiling could be established.
func EffectiveOutputBound(requested, roleMax, scopeMax int) int {
	cap := 0
	for _, v := range []int{roleMax, scopeMax} {
		if v > 0 && (cap == 0 || v < cap) {
			cap = v
		}
	}
	if requested > 0 && (cap == 0 || requested < cap) {
		return requested
	}
	return cap
}

// MaxInputRate is the highest input-side rate across uncached, cached-read and
// cache-write tokens, used for conservative reservation.
func MaxInputRate(p config.BudgetPriceConfig) float64 {
	write := p.CacheWriteRate()
	return math.Max(p.InputUSDPerMillionTokens, math.Max(p.CachedInputUSDPerMillionTokens, write))
}

// ReserveUSD returns the conservative worst-case USD for one admission. It is
// rounded up to 8 decimal places so rounding never under-reserves.
func ReserveUSD(price config.BudgetPriceConfig, inputTokens, outputTokens, maxAttempts int) float64 {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	inputCost := float64(inputTokens) * MaxInputRate(price) / 1e6
	outputCost := float64(outputTokens) * price.OutputUSDPerMillionTokens / 1e6
	return moneyCeil((inputCost + outputCost) * float64(maxAttempts))
}

// CostUSD prices actual usage, counting uncached, cached-read, cache-write and
// output tokens once each.
func CostUSD(price config.BudgetPriceConfig, u Usage) (float64, error) {
	if !u.Valid() {
		return 0, errors.New("usage token buckets are negative or cache tokens exceed total input tokens")
	}
	uncached := u.InputTokens - u.CachedTokens - u.CacheWriteTokens
	cost := (float64(uncached)*price.InputUSDPerMillionTokens +
		float64(u.CachedTokens)*price.CachedInputUSDPerMillionTokens +
		float64(u.CacheWriteTokens)*price.CacheWriteRate() +
		float64(u.OutputTokens)*price.OutputUSDPerMillionTokens) / 1e6
	return moneyRound(cost), nil
}

// moneyRound rounds to 8 decimal USD.
func moneyRound(v float64) float64 {
	return math.Round(v*usdScale) / usdScale
}

// moneyCeil rounds up to 8 decimal USD, with a tiny tolerance so an exact
// value at the 8-decimal boundary does not gain a spurious cent.
func moneyCeil(v float64) float64 {
	return math.Ceil(v*usdScale-1e-7) / usdScale
}

func moneyGT(a, b float64) bool {
	return a > b+usdEps
}

func formatUSD(v float64) string {
	return fmt.Sprintf("$%.8f", v)
}
