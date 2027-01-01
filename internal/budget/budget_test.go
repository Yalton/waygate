package budget

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func f64p(v float64) *float64 { return &v }

func testPrice() config.BudgetPriceConfig {
	return config.BudgetPriceConfig{
		InputUSDPerMillionTokens:       10,
		CachedInputUSDPerMillionTokens: 1,
		CacheWriteUSDPerMillionTokens:  f64p(5),
		OutputUSDPerMillionTokens:      20,
	}
}

func testScope(capUSD float64) config.BudgetScopeConfig {
	return config.BudgetScopeConfig{
		CapUSD:          capUSD,
		Keys:            []string{"studio-paid"},
		Roles:           []string{"frontier"},
		MaxInputTokens:  100000,
		MaxOutputTokens: 100,
		ImageTokens:     4096,
		Prices: map[string]config.BudgetPriceConfig{
			"deepseek/deepseek-flash": testPrice(),
		},
	}
}

func testAdmitReq(body []byte) AdmitRequest {
	return AdmitRequest{
		RequestID:           "req-1",
		KeyName:             "studio-paid",
		Role:                "frontier",
		Endpoint:            "chat",
		Provider:            "deepseek",
		Model:               "deepseek-flash",
		Body:                body,
		RoleMaxOutputTokens: 0,
		ProviderMaxRetries:  0,
	}
}

func TestEstimateInputAndBoundedOutput(t *testing.T) {
	body := []byte(`{"model":"frontier","max_tokens":10000,"max_completion_tokens":25,` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"look"},` +
		`{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]}],` +
		`"tools":[{"type":"function","function":{"name":"probe","parameters":{"type":"object"}}}]}`)
	tokens, images := EstimateInputTokens(body, "chat", 4096)
	if images != 1 {
		t.Fatalf("images=%d, want 1", images)
	}
	urlBytes := len("https://example.invalid/a.png")
	if tokens < len(body)-urlBytes+4096 {
		t.Fatalf("tokens=%d, want >= %d", tokens, len(body)-urlBytes+4096)
	}
	// A large base64 image payload is charged at image_tokens, not as text bytes.
	base64Body := []byte(`{"model":"frontier","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 500000) + `"}}]}]}`)
	smallTokens, imgCount := EstimateInputTokens(base64Body, "chat", 4096)
	if imgCount != 1 || smallTokens > 50000 {
		t.Fatalf("base64 image estimate=%d images=%d, want bounded text + 4096", smallTokens, imgCount)
	}
	reqMax, n, ok := RequestOutputTokens(body, "chat")
	if !ok || reqMax != 25 || n != 1 {
		t.Fatalf("RequestOutputTokens = %d,%d,%v", reqMax, n, ok)
	}
	if got := EffectiveOutputBound(reqMax, 0, 100); got != 25 {
		t.Fatalf("EffectiveOutputBound caller lower = %d, want 25", got)
	}
	if got := EffectiveOutputBound(10000, 0, 100); got != 100 {
		t.Fatalf("EffectiveOutputBound cap = %d, want 100", got)
	}
	if got := EffectiveOutputBound(0, 50, 100); got != 50 {
		t.Fatalf("EffectiveOutputBound role cap = %d, want 50", got)
	}
	enBody := []byte(`{"model":"frontier","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if tokens, _ := EstimateInputTokens(enBody, "chat", 4096); tokens < len(enBody) {
		t.Fatalf("tokens=%d < body=%d", tokens, len(enBody))
	}
}

func TestReserveAndCostCacheTokensCountedOnce(t *testing.T) {
	p := testPrice()
	if got := ReserveUSD(p, 100, 20, 1); math.Abs(got-0.0014) > 1e-12 {
		t.Fatalf("ReserveUSD(1 attempt)=%v, want 0.0014", got)
	}
	if got := ReserveUSD(p, 100, 20, 2); math.Abs(got-0.0028) > 1e-12 {
		t.Fatalf("ReserveUSD(2 attempts)=%v, want 0.0028", got)
	}
	u := Usage{InputTokens: 100, OutputTokens: 20, CachedTokens: 40, CacheWriteTokens: 10}
	cost, err := CostUSD(p, u)
	if err != nil {
		t.Fatalf("CostUSD: %v", err)
	}
	// uncached 50*10 + cached 40*1 + write 10*5 + output 20*20 = 990 /1e6
	if math.Abs(cost-0.00099) > 1e-12 {
		t.Fatalf("CostUSD=%v, want 0.00099", cost)
	}
	if _, err := CostUSD(p, Usage{InputTokens: 10, CachedTokens: 8, CacheWriteTokens: 5}); err == nil {
		t.Fatal("expected invalid bucket error")
	}
}

func TestAdmitSettleDenyAuditAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	scope := testScope(100)
	body := []byte(`{"model":"frontier","max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	reserve := ReserveUSD(testPrice(), inputTokens, 100, 1)
	scope.CapUSD = reserve + reserve/2
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}

	entry, bound, denial := l.Admit(scopes, testAdmitReq(body))
	if denial != nil {
		t.Fatalf("first admit denied: %v", denial)
	}
	if bound != 100 || entry == nil || entry.ReservedUSD != reserve {
		t.Fatalf("entry=%+v bound=%d reserve=%v", entry, bound, reserve)
	}
	if entry.HeldUSD != reserve || entry.Status != StatusReserved {
		t.Fatalf("unexpected held status: %+v", entry)
	}
	// Settle at exactly the reservation cost (full input + full bounded output).
	settled, err := l.Settle(entry.ID, SettleInput{
		UsagePresent:       true,
		Usage:              Usage{InputTokens: inputTokens, OutputTokens: 100},
		ActualProvider:     "deepseek",
		ActualModel:        "deepseek-flash",
		RouteEvidence:      true,
		ProviderResponseID: "chatcmpl-1",
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if settled.Status != StatusSettled || settled.HeldUSD != 0 || settled.SettledUSD != reserve || settled.ActualUSD != reserve {
		t.Fatalf("unexpected settled entry: %+v", settled)
	}
	if settled.Fallback || settled.ProviderResponseID != "chatcmpl-1" {
		t.Fatalf("receipt missing route/id: %+v", settled)
	}
	// Remaining is reserve/2 < reserve: next admission denied before any entry.
	second, _, denial := l.Admit(scopes, testAdmitReq(body))
	if denial == nil || denial.Code != "insufficient_budget" || second != nil {
		t.Fatalf("second admit = entry %+v denial %+v, want insufficient_budget", second, denial)
	}
	denials := l.Denials("studio-paid", 0)
	if len(denials) != 1 || denials[0].ID != denial.DenialID || denials[0].Code != "insufficient_budget" {
		t.Fatalf("denials=%+v", denials)
	}
	if entries := l.Entries("studio-paid", "", 0); len(entries) != 1 {
		t.Fatalf("entries=%d, want 1 (denied request must not create a reservation)", len(entries))
	}
	// Reopen: settled entry, denial and summary survive restart.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, ok := reopened.Entry(entry.ID)
	if !ok || got.Status != StatusSettled || got.SettledUSD != reserve {
		t.Fatalf("reopened entry=%+v ok=%v", got, ok)
	}
	if len(reopened.Denials("studio-paid", 0)) != 1 {
		t.Fatalf("denials not durable")
	}
	sum := reopened.Summary("studio-paid", scope)
	if sum.SettledUSD != reserve || sum.RemainingUSD != reserve/2 {
		t.Fatalf("summary=%+v", sum)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat ledger: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger mode=%o, want 0600", info.Mode().Perm())
	}
}

func TestConcurrentAdmissionsNeverOverspend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":100,"messages":[{"role":"user","content":"concurrent"}]}`)
	scope := testScope(1)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	reserve := ReserveUSD(testPrice(), inputTokens, 100, 1)
	scope.CapUSD = reserve*3 + reserve*0.2 // room for exactly 3 reservations
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}

	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	denied := 0
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, _, d := l.Admit(scopes, testAdmitReq(body))
			mu.Lock()
			defer mu.Unlock()
			if e != nil && d == nil {
				admitted++
			} else if d != nil {
				denied++
			}
		}()
	}
	wg.Wait()
	if admitted != 3 || denied != 21 {
		t.Fatalf("admitted=%d denied=%d, want 3/21", admitted, denied)
	}
	sum := l.Summary("studio-paid", scope)
	if sum.ReservedUSD > scope.CapUSD+1e-9 || sum.ActiveReservations != 3 {
		t.Fatalf("summary=%+v cap=%v", sum, scope.CapUSD)
	}
	// Durable file decodes with three active reservations.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var st LedgerState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("decode ledger: %v", err)
	}
	if len(st.Entries) != 3 {
		t.Fatalf("persisted entries=%d, want 3", len(st.Entries))
	}
}

func TestRestartRecoversInFlightAsHeldAndBlocksUntilResolved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":100,"messages":[{"role":"user","content":"lost"}]}`)
	scope := testScope(1)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	reserve := ReserveUSD(testPrice(), inputTokens, 100, 1)
	scope.CapUSD = reserve * 5
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if denial != nil || entry == nil {
		t.Fatalf("admit: %+v %+v", entry, denial)
	}

	// Simulate crash/restart with an in-flight reservation still on disk.
	restarted, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, _ := restarted.Entry(entry.ID)
	if got.Status != StatusHeld || got.HeldUSD != reserve || got.SettledUSD != 0 || got.Reason != "restart_recovered" {
		t.Fatalf("recovered entry=%+v", got)
	}
	sum := restarted.Summary("studio-paid", scope)
	if !sum.Blocked || sum.BlockedReason != "accounting_unknown" || sum.HeldUSD != reserve {
		t.Fatalf("summary after restart=%+v", sum)
	}
	next, _, d := restarted.Admit(scopes, testAdmitReq(body))
	if d == nil || d.Code != "accounting_unknown" || next != nil {
		t.Fatalf("admit after restart=%+v denial=%+v, want accounting_unknown", next, d)
	}
	// Authoritative resolution releases the hold and admits again.
	usd := reserve / 2
	resolved, err := restarted.Resolve(entry.ID, ResolveInput{
		SettledUSD:     &usd,
		ActualProvider: "deepseek",
		ActualModel:    "deepseek-flash",
		Note:           "billing export",
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Status != StatusSettled || resolved.HeldUSD != 0 || resolved.SettledUSD != usd || !resolved.Resolved {
		t.Fatalf("resolved=%+v", resolved)
	}
	next, _, d = restarted.Admit(scopes, testAdmitReq(body))
	if d != nil || next == nil {
		t.Fatalf("admit after resolve=%+v denial=%+v", next, d)
	}
}

func TestMissingUsageRouteDriftAndOverReservation(t *testing.T) {
	l, err := Open(filepath.Join(t.TempDir(), "ledger.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":20,"messages":[{"role":"user","content":"small"}]}`)
	scope := testScope(1)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	reserve := ReserveUSD(testPrice(), inputTokens, 20, 1)
	scope.CapUSD = reserve * 10
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}

	// Missing usage -> held, blocks next admission.
	e1, _, d := l.Admit(scopes, testAdmitReq(body))
	if d != nil {
		t.Fatalf("admit: %v", d)
	}
	h1, err := l.Settle(e1.ID, SettleInput{
		UsagePresent:   false,
		ActualProvider: "deepseek",
		ActualModel:    "deepseek-flash",
		RouteEvidence:  true,
	})
	if err != nil || h1.Status != StatusHeld || h1.Reason != "usage_missing" {
		t.Fatalf("missing usage settle=%+v err=%v", h1, err)
	}
	if _, _, d := l.Admit(scopes, testAdmitReq(body)); d == nil || d.Code != "accounting_unknown" {
		t.Fatalf("waiting admit denial=%+v, want accounting_unknown", d)
	}
	zero := 0.0
	if _, err := l.Resolve(e1.ID, ResolveInput{SettledUSD: &zero, Note: "provider says no charge"}); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	// Route drift/fallback -> held, blocks until resolved.
	e2, _, d := l.Admit(scopes, testAdmitReq(body))
	if d != nil {
		t.Fatalf("admit 2: %v", d)
	}
	h2, err := l.Settle(e2.ID, SettleInput{
		UsagePresent:   true,
		Usage:          Usage{InputTokens: 5, OutputTokens: 5},
		ActualProvider: "other",
		ActualModel:    "other-model",
		Fallback:       true,
		RouteEvidence:  true,
	})
	if err != nil || h2.Status != StatusHeld || h2.Reason != "route_mismatch" || !h2.Fallback {
		t.Fatalf("route drift=%+v err=%v", h2, err)
	}
	if _, err := l.Resolve(e2.ID, ResolveInput{SettledUSD: &zero, Note: "route drift acknowledged"}); err != nil {
		t.Fatalf("resolve route drift: %v", err)
	}

	// Over-reservation settlement keeps actual cost, flags, blocks others, then resolve clears.
	e3, _, d := l.Admit(scopes, testAdmitReq(body))
	if d != nil {
		t.Fatalf("admit 3: %v", d)
	}
	bigUsage := Usage{InputTokens: inputTokens + 500, OutputTokens: 20}
	bigCost, _ := CostUSD(testPrice(), bigUsage)
	if bigCost <= reserve {
		t.Fatalf("test setup: bigCost %v <= reserve %v", bigCost, reserve)
	}
	settled, err := l.Settle(e3.ID, SettleInput{
		UsagePresent:   true,
		Usage:          bigUsage,
		ActualProvider: "deepseek",
		ActualModel:    "deepseek-flash",
		RouteEvidence:  true,
	})
	if err != nil {
		t.Fatalf("settle over reserve: %v", err)
	}
	if settled.Status != StatusSettled || !settled.OverReserved || settled.SettledUSD != bigCost || settled.ActualUSD != bigCost {
		t.Fatalf("over-reserved settlement=%+v want cost %v", settled, bigCost)
	}
	if _, _, d := l.Admit(scopes, testAdmitReq(body)); d == nil || d.Code != "over_reserved" {
		t.Fatalf("admit after over-reserve denial=%+v, want over_reserved", d)
	}
	if _, err := l.Resolve(e3.ID, ResolveInput{SettledUSD: &bigCost, Note: "operator reviewed over-reservation"}); err != nil {
		t.Fatalf("resolve over-reserved: %v", err)
	}
	if _, _, d := l.Admit(scopes, testAdmitReq(body)); d != nil {
		t.Fatalf("admit after over-reserve resolve denied: %+v", d)
	}
}

func TestRetriesReserveMultipleAttempts(t *testing.T) {
	l, err := Open("")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":50,"messages":[{"role":"user","content":"retry"}]}`)
	scope := testScope(1)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	perAttempt := ReserveUSD(testPrice(), inputTokens, 50, 1)
	scope.CapUSD = perAttempt * 2.5
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	req := testAdmitReq(body)
	req.ProviderMaxRetries = 2 // up to 3 provider attempts
	if _, _, d := l.Admit(scopes, req); d == nil || d.Code != "insufficient_budget" {
		t.Fatalf("retry admission with room for only 2.5 attempts: denial=%+v, want insufficient_budget", d)
	}
	scope.CapUSD = perAttempt * 3.5
	scopes["studio-paid"] = scope
	entry, _, d := l.Admit(scopes, req)
	if d != nil {
		t.Fatalf("admit: %v", d)
	}
	if entry.MaxAttempts != 3 {
		t.Fatalf("MaxAttempts=%d, want 3", entry.MaxAttempts)
	}
	want := ReserveUSD(testPrice(), inputTokens, 50, 3)
	if entry.ReservedUSD != want {
		t.Fatalf("ReservedUSD=%v, want %v", entry.ReservedUSD, want)
	}
	if entry.ReservedUSD <= perAttempt*2 {
		t.Fatalf("retry reservation %v did not cover multiple attempts (per attempt %v)", entry.ReservedUSD, perAttempt)
	}
}
