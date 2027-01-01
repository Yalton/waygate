package budget

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func TestPersistSyncsParentDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ledger-dir")
	path := filepath.Join(dir, "ledger.json")

	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	var synced []string
	syncParentDir = func(d string) error {
		synced = append(synced, d)
		return orig(d)
	}

	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	synced = nil

	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"durable"}]}`)
	scope := testScope(5)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if denial != nil || entry == nil {
		t.Fatalf("Admit: entry=%+v denial=%+v", entry, denial)
	}
	if len(synced) == 0 {
		t.Fatal("persist did not sync the parent directory")
	}
	for _, got := range synced {
		if got != dir {
			t.Fatalf("synced dir=%q, want %q", got, dir)
		}
	}
}

func TestPersistReturnsErrorWhenParentDirSyncFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	syncParentDir = func(string) error { return errors.New("dir sync boom") }

	l.mu.Lock()
	err = l.persistLocked()
	l.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "sync budget ledger dir") {
		t.Fatalf("persistLocked error=%v, want parent dir sync failure", err)
	}
}

func TestPersistCleansTempFileWhenRenameFails(t *testing.T) {
	parent := t.TempDir()
	targetDir := filepath.Join(parent, "ledger.json")
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	l := &Ledger{
		path: targetDir,
		state: LedgerState{
			Version: ledgerVersion,
			Entries: make(map[string]*Entry),
		},
	}
	if err := l.persistLocked(); err == nil || !strings.Contains(err.Error(), "rename budget ledger") {
		t.Fatalf("persistLocked error=%v, want rename failure", err)
	}
	matches, err := filepath.Glob(filepath.Join(parent, ".waygate-budget-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover temp files=%v", matches)
	}
}

func TestOpenMissingCreatesEmptyLedgerAndMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open missing: %v", err)
	}
	if l.FileExisted() {
		t.Fatal("FileExisted=true for missing ledger")
	}
	if l.UnexpectedMissing() {
		t.Fatal("UnexpectedMissing=true on first run")
	}
	if entries := l.Entries("", "", 0); len(entries) != 0 {
		t.Fatalf("entries=%d, want empty", len(entries))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("initial empty ledger not created: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("initial ledger mode=%o, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(initializedMarkerPath(path)); err != nil {
		t.Fatalf("initialization marker not created: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if !reopened.FileExisted() {
		t.Fatal("FileExisted=false after initial ledger was created")
	}
	if reopened.UnexpectedMissing() {
		t.Fatal("UnexpectedMissing=true for existing ledger")
	}
}

func TestOpenMissingAfterInitializedFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	first, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"keep"}]}`)
	scope := testScope(5)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := first.Admit(scopes, testAdmitReq(body))
	if denial != nil || entry == nil {
		t.Fatalf("Admit: entry=%+v denial=%+v", entry, denial)
	}
	// Simulate the incident: the ledger file disappears while its marker stays.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	lost, err := Open(path)
	if err == nil {
		t.Fatalf("Open after loss returned ledger %+v, want fail-closed error", lost)
	}
	if !errors.Is(err, ErrLedgerMissing) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("Open after loss error=%v, want ErrLedgerMissing", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("replacement ledger file should not be created after loss: err=%v", statErr)
	}
	if _, statErr := os.Stat(initializedMarkerPath(path)); statErr != nil {
		t.Fatalf("initialization marker should remain: %v", statErr)
	}
}

func TestOpenCorruptLedgerReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "parse budget ledger") {
		t.Fatalf("Open corrupt ledger error=%v, want parse error", err)
	}
}

func TestOpenUnreadableLedgerReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger-as-dir")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "read budget ledger") {
		t.Fatalf("Open unreadable ledger error=%v, want read error", err)
	}
}

func TestPersistFailureBlocksAdmissionFailClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	syncParentDir = func(string) error { return errors.New("disk full") }

	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"fail closed"}]}`)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": testScope(5)}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if entry != nil || denial == nil || denial.Code != "ledger_error" {
		t.Fatalf("Admit on persist failure entry=%+v denial=%+v, want ledger_error denial", entry, denial)
	}
	if entries := l.Entries("studio-paid", "", 0); len(entries) != 0 {
		t.Fatalf("entries=%d after failed persist, want 0", len(entries))
	}

	// Even after the disk recovers, this process stays fail-closed.
	syncParentDir = orig
	entry, _, denial = l.Admit(scopes, testAdmitReq(body))
	if entry != nil || denial == nil || denial.Code != "ledger_error" {
		t.Fatalf("Admit after earlier persist failure entry=%+v denial=%+v, want ledger_error", entry, denial)
	}
}

func TestSettlePersistFailureRollsBackAndBlocksAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"settle"}]}`)
	scope := testScope(5)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if denial != nil || entry == nil {
		t.Fatalf("Admit: entry=%+v denial=%+v", entry, denial)
	}

	origRename := renameFile
	t.Cleanup(func() { renameFile = origRename })
	renameFile = func(string, string) error { return errors.New("rename failed") }
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	if _, err := l.Settle(entry.ID, SettleInput{
		UsagePresent:   true,
		Usage:          Usage{InputTokens: inputTokens, OutputTokens: 10},
		ActualProvider: "deepseek",
		ActualModel:    "deepseek-flash",
		RouteEvidence:  true,
	}); err == nil {
		t.Fatal("Settle succeeded despite persist failure")
	}
	got, ok := l.Entry(entry.ID)
	if !ok || got.Status != StatusReserved {
		t.Fatalf("entry after failed settle=%+v ok=%v, want rolled back reserved", got, ok)
	}
	if _, _, denial := l.Admit(scopes, testAdmitReq(body)); denial == nil || denial.Code != "ledger_error" {
		t.Fatalf("Admit after settle persist failure denial=%+v, want ledger_error", denial)
	}

	// With persistence fixed, restart recovers the reserved entry as held and
	// keeps blocking admissions.
	renameFile = origRename
	restarted, err := Open(path)
	if err != nil {
		t.Fatalf("restart Open: %v", err)
	}
	recovered, _ := restarted.Entry(entry.ID)
	if recovered.Status != StatusHeld || recovered.Reason != "restart_recovered" {
		t.Fatalf("recovered entry=%+v, want held restart_recovered", recovered)
	}
	if _, _, denial := restarted.Admit(scopes, testAdmitReq(body)); denial == nil || denial.Code != "accounting_unknown" {
		t.Fatalf("Admit after restart denial=%+v, want accounting_unknown", denial)
	}
}

func TestHoldReleaseResolvePersistFailuresFailClosed(t *testing.T) {
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"ops"}]}`)
	scope := testScope(5)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })

	for _, op := range []string{"hold", "release", "resolve"} {
		t.Run(op, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.json")
			l, err := Open(path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			entry, _, denial := l.Admit(scopes, testAdmitReq(body))
			if denial != nil || entry == nil {
				t.Fatalf("Admit: entry=%+v denial=%+v", entry, denial)
			}
			if op == "resolve" {
				if _, err := l.Hold(entry.ID, "usage_missing", SettleInput{}); err != nil {
					t.Fatalf("prepare Hold: %v", err)
				}
			}
			syncParentDir = func(string) error { return errors.New("disk full") }
			var opErr error
			switch op {
			case "hold":
				_, opErr = l.Hold(entry.ID, "usage_missing", SettleInput{})
			case "release":
				_, opErr = l.Release(entry.ID, "no_call")
			case "resolve":
				zero := 0.0
				_, opErr = l.Resolve(entry.ID, ResolveInput{SettledUSD: &zero, Note: "test"})
			}
			if opErr == nil {
				t.Fatalf("%s succeeded despite persist failure", op)
			}
			if _, _, denial := l.Admit(scopes, testAdmitReq(body)); denial == nil || denial.Code != "ledger_error" {
				t.Fatalf("Admit after %s persist failure denial=%+v, want ledger_error", op, denial)
			}
			syncParentDir = orig
		})
	}
}

func TestDenialAuditPersistFailureStillDeniesAndBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	syncParentDir = func(string) error { return errors.New("disk full") }

	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"deny"}]}`)
	scope := testScope(0.000001)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if entry != nil || denial == nil {
		t.Fatalf("Admit on denial persist failure entry=%+v denial=%+v, want denial", entry, denial)
	}
	if !strings.Contains(denial.Message, "persist failed") {
		t.Fatalf("denial message=%q, want persist failure note", denial.Message)
	}
	if denials := l.Denials("studio-paid", 0); len(denials) != 0 {
		t.Fatalf("denials=%d after failed audit persist, want 0", len(denials))
	}

	syncParentDir = orig
	if _, _, denial := l.Admit(scopes, testAdmitReq(body)); denial == nil || denial.Code != "ledger_error" {
		t.Fatalf("Admit after denial persist failure denial=%+v, want ledger_error", denial)
	}
}

func TestRestartRetainsEntriesAndDenialsWithDirSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"restart"}]}`)
	scope := testScope(5)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	reserve := ReserveUSD(testPrice(), inputTokens, 10, 1)
	scope.CapUSD = reserve + reserve/2
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if denial != nil || entry == nil {
		t.Fatalf("Admit: entry=%+v denial=%+v", entry, denial)
	}
	if _, err := l.Settle(entry.ID, SettleInput{
		UsagePresent:       true,
		Usage:              Usage{InputTokens: inputTokens, OutputTokens: 10},
		ActualProvider:     "deepseek",
		ActualModel:        "deepseek-flash",
		RouteEvidence:      true,
		ProviderResponseID: "chatcmpl-restart",
	}); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if _, _, denied := l.Admit(scopes, testAdmitReq(body)); denied == nil {
		t.Fatal("second Admit should be denied by remaining budget")
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, ok := reopened.Entry(entry.ID)
	if !ok || got.Status != StatusSettled || got.SettledUSD != reserve {
		t.Fatalf("reopened entry=%+v ok=%v", got, ok)
	}
	if denials := reopened.Denials("studio-paid", 0); len(denials) != 1 {
		t.Fatalf("denials=%d, want 1 after restart", len(denials))
	}
}
