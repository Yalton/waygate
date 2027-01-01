package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/budget"
	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
)

func budgetBoolPtr(v bool) *bool { return &v }

func budgetPrice() config.BudgetPriceConfig {
	return config.BudgetPriceConfig{
		InputUSDPerMillionTokens:       20,
		CachedInputUSDPerMillionTokens: 1,
		CacheWriteUSDPerMillionTokens:  budgetFloatPtr(5),
		OutputUSDPerMillionTokens:      30,
	}
}

func budgetFloatPtr(v float64) *float64 { return &v }

const budgetTestBody = `{"model":"frontier","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`

type budgetEnv struct {
	t      *testing.T
	up     *httptest.Server
	srv    *httptest.Server
	ledger *budget.Ledger
	cfg    *config.Config
	hits   *atomic.Int32
	mu     sync.Mutex
	bodies []map[string]any
}

func newBudgetEnv(t *testing.T, handler http.HandlerFunc, capUSD float64, price config.BudgetPriceConfig, maxRetries int) *budgetEnv {
	t.Helper()
	hits := &atomic.Int32{}
	env := &budgetEnv{t: t, hits: hits}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		env.mu.Lock()
		env.bodies = append(env.bodies, parsed)
		env.mu.Unlock()
		handler(w, r)
	}))
	env.up = up
	t.Cleanup(up.Close)
	path := filepath.Join(t.TempDir(), "budget-ledger.json")
	ledger, err := budget.Open(path)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	env.ledger = ledger
	cfg := &config.Config{
		Auth: config.AuthConfig{
			AdminToken: "budget-admin-secret",
			VirtualKeys: []config.VirtualKey{
				{Name: "studio-paid", Key: "wg-studio-paid", AllowedRoles: []string{"frontier"}},
				{Name: "normal-key", Key: "wg-normal", AllowedRoles: []string{"frontier"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"deepseek": {Type: "openai", BaseURL: up.URL, APIKey: "provider-key", MaxRetries: maxRetries},
		},
		Roles: map[string]config.RoleConfig{
			"frontier": {
				Provider:        "deepseek",
				Model:           "deepseek-flash",
				AllowFallback:   budgetBoolPtr(false),
				MaxOutputTokens: 100,
			},
		},
		Budget: config.BudgetConfig{
			Scopes: map[string]config.BudgetScopeConfig{
				"studio-paid": {
					CapUSD:          capUSD,
					Keys:            []string{"studio-paid"},
					Roles:           []string{"frontier"},
					MaxInputTokens:  1000000,
					MaxOutputTokens: 100,
					ImageTokens:     4096,
					Prices:          map[string]config.BudgetPriceConfig{"deepseek/deepseek-flash": price},
				},
			},
		},
	}
	cfg.ApplyDefaults()
	env.cfg = cfg
	r, err := router.New(context.Background(), cfg, router.WithBudgetLedger(ledger))
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	t.Cleanup(r.Shutdown)
	st, err := state.NewStoreWithKey(cfg, filepath.Join(t.TempDir(), "state.json"), "test-state-key")
	if err != nil {
		t.Fatalf("state.NewStore: %v", err)
	}
	env.srv = httptest.NewServer(New(r, WithStateStore(st)).Handler())
	t.Cleanup(env.srv.Close)
	return env
}

func (e *budgetEnv) post(token, requestID, body string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func (e *budgetEnv) admin(method, path, body string) (*http.Response, string) {
	e.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rdr)
	if err != nil {
		e.t.Fatalf("admin request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer budget-admin-secret")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("admin %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func writeUsageResponse(w http.ResponseWriter, id string, prompt, completion, cached, write int) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": 1700000000,
		"model":   "deepseek-flash",
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": "ok"},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":     prompt,
			"completion_tokens": completion,
			"total_tokens":      prompt + completion,
			"prompt_tokens_details": map[string]any{
				"cached_tokens":      cached,
				"cache_write_tokens": write,
			},
		},
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func receiptFromHeader(t *testing.T, env *budgetEnv, resp *http.Response, token string) budget.Entry {
	t.Helper()
	id := resp.Header.Get("X-Waygate-Budget-Receipt-Id")
	if id == "" {
		t.Fatalf("missing X-Waygate-Budget-Receipt-Id header")
	}
	req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/v1/budget/receipts/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET receipt: %v", err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(r.Body)
		t.Fatalf("GET receipt status=%d body=%s", r.StatusCode, raw)
	}
	var out struct {
		Receipt budget.Entry `json:"receipt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	return out.Receipt
}

func TestBudgetLastUnaffordableRequestDeniedWithZeroProviderHits(t *testing.T) {
	scope := config.BudgetScopeConfig{
		MaxOutputTokens: 100,
		ImageTokens:     4096,
		Prices:          map[string]config.BudgetPriceConfig{"deepseek/deepseek-flash": budgetPrice()},
	}
	inputTokens, _ := budget.EstimateInputTokens([]byte(budgetTestBody), "chat", scope.ImageTokens)
	bound := budget.EffectiveOutputBound(100, 100, 100)
	reserve := budget.ReserveUSD(budgetPrice(), inputTokens, bound, 1)
	// Each actual response prices 3/4 of its reservation; cap funds two, not three.
	completion := 50
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageResponse(w, "chatcmpl-last", inputTokens, completion, 0, 0)
	}, reserve*2.1, budgetPrice(), 0)

	for i := 0; i < 4; i++ {
		resp, body := env.post("wg-studio-paid", fmt.Sprintf("loop-%d", i), budgetTestBody)
		if i < 2 {
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("request %d status=%d body=%s", i, resp.StatusCode, body)
			}
			rec := receiptFromHeader(t, env, resp, "wg-studio-paid")
			if rec.Status != budget.StatusSettled || rec.RequestID != fmt.Sprintf("loop-%d", i) {
				t.Fatalf("request %d receipt=%+v", i, rec)
			}
			continue
		}
		if resp.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("request %d expected 402 denial, got %d body=%s", i, resp.StatusCode, body)
		}
		if !strings.Contains(body, `"code":"insufficient_budget"`) || !strings.Contains(body, `"type":"budget_error"`) {
			t.Fatalf("request %d denial body=%s", i, body)
		}
		if resp.Header.Get("X-Waygate-Budget-Denial-Id") == "" {
			t.Fatalf("request %d missing denial id header", i)
		}
	}
	if got := env.hits.Load(); got != 2 {
		t.Fatalf("provider hits=%d, want exactly 2 (denied requests must not reach provider)", got)
	}
	entries := env.ledger.Entries("studio-paid", "", 0)
	if len(entries) != 2 {
		t.Fatalf("ledger entries=%d, want 2", len(entries))
	}
	if len(env.ledger.Denials("studio-paid", 0)) != 2 {
		t.Fatalf("denials=%d, want 2", len(env.ledger.Denials("studio-paid", 0)))
	}
	sum := env.ledger.Summary("studio-paid", env.cfg.Budget.Scopes["studio-paid"])
	if sum.SettledUSD > sum.CapUSD+1e-9 || sum.SettledUSD <= 0 {
		t.Fatalf("summary=%+v", sum)
	}
}

func TestBudgetConcurrentRequestsNeverOverspend(t *testing.T) {
	scope := config.BudgetScopeConfig{
		MaxOutputTokens: 100,
		ImageTokens:     4096,
		Prices:          map[string]config.BudgetPriceConfig{"deepseek/deepseek-flash": budgetPrice()},
	}
	inputTokens, _ := budget.EstimateInputTokens([]byte(budgetTestBody), "chat", scope.ImageTokens)
	reserve := budget.ReserveUSD(budgetPrice(), inputTokens, 100, 1)
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		writeUsageResponse(w, "chatcmpl-conc", inputTokens, 50, 0, 0)
	}, reserve*2.1, budgetPrice(), 0)

	const total = 10
	var wg sync.WaitGroup
	statuses := make(chan int, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, _ := env.post("wg-studio-paid", fmt.Sprintf("conc-%d", i), budgetTestBody)
			statuses <- resp.StatusCode
		}(i)
	}
	wg.Wait()
	close(statuses)
	okCount, denied := 0, 0
	for st := range statuses {
		switch st {
		case http.StatusOK:
			okCount++
		case http.StatusPaymentRequired:
			denied++
		default:
			t.Fatalf("unexpected status %d", st)
		}
	}
	if okCount < 1 || denied == 0 {
		t.Fatalf("ok=%d denied=%d, want some admitted and denied", okCount, denied)
	}
	if got := env.hits.Load(); int(got) != okCount {
		t.Fatalf("provider hits=%d, admitted=%d (denied must not reach provider)", got, okCount)
	}
	sum := env.ledger.Summary("studio-paid", env.cfg.Budget.Scopes["studio-paid"])
	if sum.SettledUSD+sum.ReservedUSD+sum.HeldUSD > sum.CapUSD+1e-9 {
		t.Fatalf("overspent: summary=%+v", sum)
	}
	if okCount > 2 {
		t.Fatalf("admitted=%d, want <=2 for cap %.8f and reserve %.8f", okCount, sum.CapUSD, reserve)
	}
}

func TestBudgetCacheTokensCountedOnceAndReceiptFields(t *testing.T) {
	price := config.BudgetPriceConfig{
		InputUSDPerMillionTokens:       10,
		CachedInputUSDPerMillionTokens: 1,
		CacheWriteUSDPerMillionTokens:  budgetFloatPtr(5),
		OutputUSDPerMillionTokens:      20,
	}
	body := `{"model":"frontier","max_tokens":20,"messages":[{"role":"user","content":"` + strings.Repeat("x", 160) + `"}]}`
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageResponse(w, "chatcmpl-cache", 100, 20, 40, 10)
	}, 1.0, price, 0)
	resp, raw := env.post("wg-studio-paid", "cache-req-1", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	rec := receiptFromHeader(t, env, resp, "wg-studio-paid")
	if rec.Status != budget.StatusSettled || rec.OverReserved {
		t.Fatalf("receipt=%+v", rec)
	}
	wantUsage := budget.Usage{InputTokens: 100, OutputTokens: 20, CachedTokens: 40, CacheWriteTokens: 10}
	if rec.Usage != wantUsage {
		t.Fatalf("usage=%+v, want %+v", rec.Usage, wantUsage)
	}
	wantCost, _ := budget.CostUSD(price, wantUsage)
	if math.Abs(rec.SettledUSD-wantCost) > 1e-12 || math.Abs(rec.ActualUSD-wantCost) > 1e-12 {
		t.Fatalf("settled=%v actual=%v want=%v", rec.SettledUSD, rec.ActualUSD, wantCost)
	}
	if rec.RequestID != "cache-req-1" || rec.Scope != "studio-paid" || rec.Role != "frontier" ||
		rec.KeyName != "studio-paid" || rec.ExpectedProvider != "deepseek" || rec.ExpectedModel != "deepseek-flash" {
		t.Fatalf("receipt identity fields=%+v", rec)
	}
	if rec.ActualProvider != "deepseek" || rec.ActualModel != "deepseek-flash" || rec.Fallback {
		t.Fatalf("route evidence actual=%s/%s fallback=%v", rec.ActualProvider, rec.ActualModel, rec.Fallback)
	}
	if rec.ProviderResponseID != "chatcmpl-cache" {
		t.Fatalf("provider response id=%q", rec.ProviderResponseID)
	}
	if rec.ReservedUSD <= 0 || rec.HeldUSD != 0 {
		t.Fatalf("reserved/held=%v/%v", rec.ReservedUSD, rec.HeldUSD)
	}
	// A different virtual key cannot read this receipt.
	req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/v1/budget/receipts/"+rec.ID, nil)
	req.Header.Set("Authorization", "Bearer wg-normal")
	other, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("other key receipt GET: %v", err)
	}
	other.Body.Close()
	if other.StatusCode != http.StatusNotFound {
		t.Fatalf("other key receipt status=%d, want 404", other.StatusCode)
	}
}

func TestBudgetStreamAndNonStreamEnforceOutputBound(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprint(w, `data: {"id":"chatcmpl-stream","object":"chat.completion.chunk","created":1,"model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`+"\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}
				writeUsageResponse(w, "chatcmpl-nonstream", 10, 5, 0, 0)
			}, 1.0, budgetPrice(), 0)
			body := `{"model":"frontier","stream":` + fmt.Sprintf("%v", stream) + `,"max_tokens":9999,"messages":[{"role":"user","content":"hi"}]}`
			resp, raw := env.post("wg-studio-paid", fmt.Sprintf("stream-%v", stream), body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
			rec := receiptFromHeader(t, env, resp, "wg-studio-paid")
			if rec.Status != budget.StatusSettled || rec.Stream != stream {
				t.Fatalf("receipt=%+v", rec)
			}
			if rec.Usage.InputTokens != 10 || rec.Usage.OutputTokens != 5 {
				t.Fatalf("usage=%+v", rec.Usage)
			}
			if rec.OutputTokensReserved != 100 {
				t.Fatalf("output bound reserved=%d, want 100", rec.OutputTokensReserved)
			}
			env.mu.Lock()
			bodies := append([]map[string]any(nil), env.bodies...)
			env.mu.Unlock()
			if len(bodies) != 1 {
				t.Fatalf("upstream bodies=%d", len(bodies))
			}
			var sent int
			for _, key := range []string{"max_tokens", "max_completion_tokens"} {
				if v, ok := bodies[0][key].(float64); ok && v > 0 {
					sent = int(v)
				}
			}
			if sent == 0 || sent > 100 {
				t.Fatalf("upstream output bound=%d, want 1..100; body=%+v", sent, bodies[0])
			}
		})
	}
}

func TestBudgetLostReplyHoldsBlocksUntilResolved(t *testing.T) {
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}, 1.0, budgetPrice(), 0)
	// Drop the upstream connection: no reply/usage -> held reservation.
	resp, _ := env.post("wg-studio-paid", "lost-1", budgetTestBody)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("lost reply status=%d, want 502", resp.StatusCode)
	}
	entries := env.ledger.Entries("studio-paid", "", 0)
	if len(entries) != 1 || entries[0].Status != budget.StatusHeld || entries[0].HeldUSD != entries[0].ReservedUSD {
		t.Fatalf("lost reply entries=%+v", entries)
	}
	// Next request is denied before any provider hit.
	before := env.hits.Load()
	resp, raw := env.post("wg-studio-paid", "lost-2", budgetTestBody)
	if resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(raw, `"code":"accounting_unknown"`) {
		t.Fatalf("blocked request status=%d body=%s", resp.StatusCode, raw)
	}
	if env.hits.Load() != before {
		t.Fatalf("blocked request reached provider: hits %d -> %d", before, env.hits.Load())
	}
	// Admin sees the hold and resolves it with authoritative accounting.
	hresp, hbody := env.admin(http.MethodGet, "/api/v1/admin/budget/holds", "")
	if hresp.StatusCode != http.StatusOK || !strings.Contains(hbody, entries[0].ID) {
		t.Fatalf("admin holds status=%d body=%s", hresp.StatusCode, hbody)
	}
	rresp, rbody := env.admin(http.MethodPost, "/api/v1/admin/budget/entries/"+entries[0].ID+"/resolve",
		`{"settled_usd":0,"actual_provider":"deepseek","actual_model":"deepseek-flash","note":"authoritative no-charge"}`)
	if rresp.StatusCode != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", rresp.StatusCode, rbody)
	}
	// Now a new request is admitted and reaches the provider.
	before = env.hits.Load()
	resp, _ = env.post("wg-studio-paid", "lost-3", budgetTestBody)
	if env.hits.Load() != before+1 {
		t.Fatalf("request after resolve did not reach provider: hits %d -> %d", before, env.hits.Load())
	}
}

func TestBudgetRestartRecoversHoldAndBlocksHTTP(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	hits := &atomic.Int32{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		writeUsageResponse(w, "chatcmpl-blocked", 5, 5, 0, 0)
	}))
	defer up.Close()
	path := filepath.Join(t.TempDir(), "budget-ledger.json")
	ledger1, err := budget.Open(path)
	if err != nil {
		t.Fatalf("open ledger1: %v", err)
	}
	cfg := &config.Config{
		Auth: config.AuthConfig{
			AdminToken: "budget-admin-secret",
			VirtualKeys: []config.VirtualKey{
				{Name: "studio-paid", Key: "wg-studio-paid", AllowedRoles: []string{"frontier"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"deepseek": {Type: "openai", BaseURL: up.URL, APIKey: "provider-key"},
		},
		Roles: map[string]config.RoleConfig{
			"frontier": {Provider: "deepseek", Model: "deepseek-flash", AllowFallback: budgetBoolPtr(false), MaxOutputTokens: 100},
		},
		Budget: config.BudgetConfig{
			Scopes: map[string]config.BudgetScopeConfig{
				"studio-paid": {
					CapUSD: 1.0, Keys: []string{"studio-paid"}, Roles: []string{"frontier"},
					MaxInputTokens: 1000000, MaxOutputTokens: 100, ImageTokens: 4096,
					Prices: map[string]config.BudgetPriceConfig{"deepseek/deepseek-flash": budgetPrice()},
				},
			},
		},
	}
	cfg.ApplyDefaults()
	r1, err := router.New(context.Background(), cfg, router.WithBudgetLedger(ledger1))
	if err != nil {
		t.Fatalf("router1: %v", err)
	}
	srv1 := httptest.NewServer(New(r1).Handler())
	defer srv1.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv1.URL+"/v1/chat/completions", strings.NewReader(budgetTestBody))
		req.Header.Set("Authorization", "Bearer wg-studio-paid")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received in-flight request")
	}
	// The reservation is durable on disk while the request is in flight.
	ledger2, err := budget.Open(path)
	if err != nil {
		t.Fatalf("open ledger2 (restart): %v", err)
	}
	entries := ledger2.Entries("studio-paid", "", 0)
	if len(entries) != 1 || entries[0].Status != budget.StatusHeld || entries[0].Reason != "restart_recovered" {
		t.Fatalf("restart entries=%+v", entries)
	}
	r2, err := router.New(context.Background(), cfg, router.WithBudgetLedger(ledger2))
	if err != nil {
		t.Fatalf("router2: %v", err)
	}
	defer r2.Shutdown()
	srv2 := httptest.NewServer(New(r2).Handler())
	defer srv2.Close()
	before := hits.Load()
	req, _ := http.NewRequest(http.MethodPost, srv2.URL+"/v1/chat/completions", strings.NewReader(budgetTestBody))
	req.Header.Set("Authorization", "Bearer wg-studio-paid")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post restart: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(string(raw), `"code":"accounting_unknown"`) {
		t.Fatalf("post restart status=%d body=%s", resp.StatusCode, raw)
	}
	if hits.Load() != before {
		t.Fatalf("denied post-restart request reached provider")
	}
	// Unblock the old in-flight request and let cleanup finish.
	close(release)
	cancel()
	<-done
	r1.Shutdown()
}

func TestBudgetOverReservationFlaggedAndBlocks(t *testing.T) {
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageResponse(w, "chatcmpl-over", 50000, 50000, 0, 0)
	}, 10.0, budgetPrice(), 0)
	resp, raw := env.post("wg-studio-paid", "over-1", budgetTestBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	rec := receiptFromHeader(t, env, resp, "wg-studio-paid")
	if !rec.OverReserved || rec.Status != budget.StatusSettled || rec.ActualUSD <= rec.ReservedUSD {
		t.Fatalf("over-reserved receipt=%+v", rec)
	}
	before := env.hits.Load()
	resp, raw = env.post("wg-studio-paid", "over-2", budgetTestBody)
	if resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(raw, `"code":"over_reserved"`) {
		t.Fatalf("over-reserved block status=%d body=%s", resp.StatusCode, raw)
	}
	if env.hits.Load() != before {
		t.Fatalf("over-reserved blocked request reached provider")
	}
	actual := rec.ActualUSD
	rresp, rbody := env.admin(http.MethodPost, "/api/v1/admin/budget/entries/"+rec.ID+"/resolve",
		fmt.Sprintf(`{"settled_usd":%v,"note":"reviewed actual cost"}`, actual))
	if rresp.StatusCode != http.StatusOK {
		t.Fatalf("resolve over-reserved status=%d body=%s", rresp.StatusCode, rbody)
	}
	// After resolution the scope is unblocked; remaining funds still allow a request.
	resp, raw = env.post("wg-studio-paid", "over-3", budgetTestBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after resolve status=%d body=%s", resp.StatusCode, raw)
	}
}

func TestBudgetNonBudgetKeyUnaffected(t *testing.T) {
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageResponse(w, "chatcmpl-normal", 5, 5, 0, 0)
	}, 0.00001, budgetPrice(), 0)
	resp, raw := env.post("wg-normal", "normal-1", budgetTestBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("normal key status=%d body=%s", resp.StatusCode, raw)
	}
	if resp.Header.Get("X-Waygate-Budget-Receipt-Id") != "" {
		t.Fatalf("normal key unexpectedly got budget receipt header")
	}
	if len(env.ledger.Entries("", "", 0)) != 0 {
		t.Fatalf("normal key created ledger entries: %+v", env.ledger.Entries("", "", 0))
	}
	if env.hits.Load() != 1 {
		t.Fatalf("normal key hits=%d, want 1", env.hits.Load())
	}
}

func TestBudgetAdminScopeConfigAndListEndpoints(t *testing.T) {
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageResponse(w, "chatcmpl-admin", 5, 5, 0, 0)
	}, 1.0, budgetPrice(), 0)
	resp, body := env.admin(http.MethodGet, "/api/v1/admin/budget/scopes", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"studio-paid"`) {
		t.Fatalf("list scopes status=%d body=%s", resp.StatusCode, body)
	}
	putBody := `{"cap_usd":2.0,"keys":["studio-paid"],"roles":["frontier"],"max_input_tokens":1000000,"max_output_tokens":50,"image_tokens":4096,"prices":{"deepseek/deepseek-flash":{"input_usd_per_million_tokens":20,"cached_input_usd_per_million_tokens":1,"cache_write_usd_per_million_tokens":5,"output_usd_per_million_tokens":30}}}`
	resp, body = env.admin(http.MethodPut, "/api/v1/admin/budget/scopes/studio-paid", putBody)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"cap_usd":2`) {
		t.Fatalf("put scope status=%d body=%s", resp.StatusCode, body)
	}
	// New cap and output bound apply after reload.
	reqBody := bytes.NewBufferString(budgetTestBody)
	req, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/v1/chat/completions", reqBody)
	req.Header.Set("Authorization", "Bearer wg-studio-paid")
	req.Header.Set("Content-Type", "application/json")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post after put: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("post after put status=%d", r.StatusCode)
	}
	rec := receiptFromHeader(t, env, r, "wg-studio-paid")
	if rec.OutputTokensReserved != 50 {
		t.Fatalf("output bound after PUT=%d, want 50", rec.OutputTokensReserved)
	}
	resp, body = env.admin(http.MethodGet, "/api/v1/admin/budget/entries?scope=studio-paid", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, rec.ID) {
		t.Fatalf("entries status=%d body=%s", resp.StatusCode, body)
	}
	resp, body = env.admin(http.MethodGet, "/api/v1/admin/budget/denials?scope=studio-paid", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "denials") {
		t.Fatalf("denials status=%d body=%s", resp.StatusCode, body)
	}
}

func TestBudgetStreamDropHoldsAndBlocks(t *testing.T) {
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `data: {"id":"chatcmpl-drop","object":"chat.completion.chunk","created":1,"model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}, 1.0, budgetPrice(), 0)
	streamBody := `{"model":"frontier","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	resp, _ := env.post("wg-studio-paid", "stream-drop", streamBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status=%d, want 200 before drop", resp.StatusCode)
	}
	entries := env.ledger.Entries("studio-paid", "", 0)
	if len(entries) != 1 || entries[0].Status != budget.StatusHeld || entries[0].HeldUSD != entries[0].ReservedUSD {
		t.Fatalf("stream drop entries=%+v", entries)
	}
	if entries[0].Reason == "" || entries[0].Reason == "done" {
		t.Fatalf("stream drop hold reason=%q", entries[0].Reason)
	}
	before := env.hits.Load()
	resp, raw := env.post("wg-studio-paid", "stream-drop-next", streamBody)
	if resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(raw, `"code":"accounting_unknown"`) {
		t.Fatalf("blocked after stream drop status=%d body=%s", resp.StatusCode, raw)
	}
	if env.hits.Load() != before {
		t.Fatalf("blocked stream request reached provider")
	}
}

func TestBudgetProviderRetryReservedAndSettledOnce(t *testing.T) {
	var calls atomic.Int32
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"transient","type":"server_error"}}`))
			return
		}
		writeUsageResponse(w, "chatcmpl-retry", 10, 5, 0, 0)
	}, 1.0, budgetPrice(), 1)
	scope := env.cfg.Budget.Scopes["studio-paid"]
	inputTokens, _ := budget.EstimateInputTokens([]byte(budgetTestBody), "chat", scope.ImageTokens)
	perAttempt := budget.ReserveUSD(budgetPrice(), inputTokens, 100, 1)
	resp, raw := env.post("wg-studio-paid", "retry-1", budgetTestBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", resp.StatusCode, raw)
	}
	rec := receiptFromHeader(t, env, resp, "wg-studio-paid")
	if rec.MaxAttempts != 2 || rec.ReservedUSD < perAttempt*2-1e-9 {
		t.Fatalf("retry receipt max_attempts=%d reserved=%v perAttempt=%v", rec.MaxAttempts, rec.ReservedUSD, perAttempt)
	}
	if rec.Status != budget.StatusSettled || rec.OverReserved {
		t.Fatalf("retry receipt=%+v", rec)
	}
	wantCost, _ := budget.CostUSD(budgetPrice(), budget.Usage{InputTokens: 10, OutputTokens: 5})
	if math.Abs(rec.ActualUSD-wantCost) > 1e-12 {
		t.Fatalf("retry settled=%v want=%v", rec.ActualUSD, wantCost)
	}
	if got := env.hits.Load(); got != 2 {
		t.Fatalf("provider hits=%d, want 2 attempts", got)
	}
}

func TestBudgetVisionAndToolPromptTokensReserved(t *testing.T) {
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageResponse(w, "chatcmpl-vision", 20, 10, 0, 0)
	}, 1.0, budgetPrice(), 0)
	body := `{"model":"frontier","max_tokens":50,"messages":[{"role":"user","content":[` +
		`{"type":"text","text":"inspect this frame"},` +
		`{"type":"image_url","image_url":{"url":"https://example.invalid/frame.png"}}]}],` +
		`"tools":[{"type":"function","function":{"name":"inspect_frame","parameters":{"type":"object"}}}]}`
	resp, raw := env.post("wg-studio-paid", "vision-1", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("vision status=%d body=%s", resp.StatusCode, raw)
	}
	rec := receiptFromHeader(t, env, resp, "wg-studio-paid")
	inputTokens, images := budget.EstimateInputTokens([]byte(body), "chat", 4096)
	if images != 1 || rec.InputTokensReserved != inputTokens {
		t.Fatalf("images=%d reserved input=%d want=%d", images, rec.InputTokensReserved, inputTokens)
	}
	if rec.InputTokensReserved < 4096 || rec.InputTokensReserved > len(body)+4096 {
		t.Fatalf("reserved input %d did not include bounded image/tool prompt worst case (body %d)", rec.InputTokensReserved, len(body))
	}
	if rec.OutputTokensReserved != 50 || rec.Status != budget.StatusSettled {
		t.Fatalf("vision receipt=%+v", rec)
	}
}

func TestBudgetClientDisconnectStreamHoldsAndAdminForbiddenForClientKey(t *testing.T) {
	started := make(chan struct{}, 1)
	env := newBudgetEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, `data: {"id":"chatcmpl-disconnect","object":"chat.completion.chunk","created":1,"model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"first"},"finish_reason":null}]}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case started <- struct{}{}:
		default:
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = fmt.Fprint(w, `data: {"id":"chatcmpl-disconnect","object":"chat.completion.chunk","created":1,"model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"more"},"finish_reason":null}]}`+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}, 1.0, budgetPrice(), 0)
	ctx, cancel := context.WithCancel(context.Background())
	streamBody := `{"model":"frontier","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, env.srv.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	req.Header.Set("Authorization", "Bearer wg-studio-paid")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("stream upstream not started")
	}
	_ = resp.Body.Close()
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	var entries []budget.Entry
	for time.Now().Before(deadline) {
		entries = env.ledger.Entries("studio-paid", "", 0)
		if len(entries) == 1 && entries[0].Status == budget.StatusHeld {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(entries) != 1 || entries[0].Status != budget.StatusHeld || entries[0].HeldUSD != entries[0].ReservedUSD {
		t.Fatalf("disconnect entries=%+v", entries)
	}
	// Client virtual keys get 403 on budget admin routes.
	rresp, _ := env.adminWithKey(http.MethodGet, "/api/v1/admin/budget/scopes", "wg-studio-paid")
	if rresp.StatusCode != http.StatusForbidden {
		t.Fatalf("client key on budget admin status=%d, want 403", rresp.StatusCode)
	}
	before := env.hits.Load()
	resp2, raw := env.post("wg-studio-paid", "after-disconnect", streamBody)
	if resp2.StatusCode != http.StatusPaymentRequired || !strings.Contains(raw, `"code":"accounting_unknown"`) {
		t.Fatalf("blocked after disconnect status=%d body=%s", resp2.StatusCode, raw)
	}
	if env.hits.Load() != before {
		t.Fatalf("blocked request after disconnect reached provider")
	}
}

func (e *budgetEnv) adminWithKey(method, path, key string) (*http.Response, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("keyed %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}
