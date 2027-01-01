package budget

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

// writeInitializedSixteenEntryLedger creates a realistic initialized ledger
// fixture with 16 settled entries and its initialization marker. It returns
// the directory holding both files.
func writeInitializedSixteenEntryLedger(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open fixture: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"fixture"}]}`)
	scope := testScope(100)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	for i := 0; i < 16; i++ {
		req := testAdmitReq(body)
		req.RequestID = fmt.Sprintf("req-fixture-%02d", i)
		entry, _, denial := l.Admit(scopes, req)
		if denial != nil || entry == nil {
			t.Fatalf("Admit fixture %d: entry=%+v denial=%+v", i, entry, denial)
		}
		if _, err := l.Settle(entry.ID, SettleInput{
			UsagePresent:   true,
			Usage:          Usage{InputTokens: inputTokens, OutputTokens: 10},
			ActualProvider: "deepseek",
			ActualModel:    "deepseek-flash",
			RouteEvidence:  true,
		}); err != nil {
			t.Fatalf("Settle fixture %d: %v", i, err)
		}
	}
	if entries := l.Entries("", "", 0); len(entries) != 16 {
		t.Fatalf("fixture entries=%d, want 16", len(entries))
	}
	if _, err := os.Stat(initializedMarkerPath(path)); err != nil {
		t.Fatalf("fixture marker missing: %v", err)
	}
	return dir
}

func copyFile(t *testing.T, src, dst string) []byte {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
	return data
}

func assertNoTempLedgerFiles(t *testing.T, dir string) {
	t.Helper()
	for _, pattern := range []string{".waygate-budget-*.tmp", ".waygate-budget-marker-*.tmp"} {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			t.Fatalf("glob %s: %v", pattern, err)
		}
		if len(matches) != 0 {
			t.Fatalf("leftover temp files for %s: %v", pattern, matches)
		}
	}
}

func TestOpenRejectsInvalidExistingLedgersWithoutMutation(t *testing.T) {
	fixtureDir := writeInitializedSixteenEntryLedger(t)
	fixtureLedger := filepath.Join(fixtureDir, "ledger.json")
	fixtureMarker := initializedMarkerPath(fixtureLedger)

	cases := []struct {
		name    string
		content string
	}{
		{name: "zero bytes", content: ""},
		{name: "whitespace only", content: " \t\r\n\n"},
		{name: "empty object", content: "{}"},
		{name: "null", content: "null\n"},
		{name: "malformed object", content: "{"},
		{name: "missing version", content: `{"entries":{}}`},
		{name: "zero version", content: `{"version":0,"entries":{}}`},
		{name: "future version", content: `{"version":2,"entries":{}}`},
		{name: "missing entries", content: `{"version":1}`},
		{name: "null entries", content: `{"version":1,"entries":null}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ledger.json")
			copyFile(t, fixtureLedger, path)
			markerBytes := copyFile(t, fixtureMarker, initializedMarkerPath(path))

			contentBytes := []byte(tc.content)
			if err := os.WriteFile(path, contentBytes, 0o600); err != nil {
				t.Fatal(err)
			}

			l, err := Open(path)
			if err == nil {
				t.Fatalf("Open returned ledger with %d entries, want refusal", len(l.Entries("", "", 0)))
			}

			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read ledger after refusal: %v", readErr)
			}
			if !bytes.Equal(after, contentBytes) {
				t.Fatalf("ledger bytes mutated on refusal: got %q, want %q", after, contentBytes)
			}
			afterMarker, readErr := os.ReadFile(initializedMarkerPath(path))
			if readErr != nil {
				t.Fatalf("read marker after refusal: %v", readErr)
			}
			if !bytes.Equal(afterMarker, markerBytes) {
				t.Fatalf("marker bytes mutated on refusal: got %q, want %q", afterMarker, markerBytes)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 2 {
				names := make([]string, 0, len(entries))
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Fatalf("directory changed on refusal: entries=%v, want only ledger and marker", names)
			}
			assertNoTempLedgerFiles(t, dir)
		})
	}
}

func TestOpenInvalidBlankFileWithoutMarkerDoesNotCreateMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.json")
	if err := os.WriteFile(path, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("Open accepted whitespace-only ledger")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != "   \n" {
		t.Fatalf("ledger bytes mutated on refusal: got %q", after)
	}
	if _, err := os.Stat(initializedMarkerPath(path)); !os.IsNotExist(err) {
		t.Fatalf("marker created on refusal: err=%v", err)
	}
	assertNoTempLedgerFiles(t, dir)
}

func TestOpenRejectsUnsupportedVersionBeforeRecoveryRewrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"reserved"}]}`)
	scope := testScope(5)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}
	entry, _, denial := l.Admit(scopes, testAdmitReq(body))
	if denial != nil || entry == nil {
		t.Fatalf("Admit: entry=%+v denial=%+v", entry, denial)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state LedgerState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	state.Version = ledgerVersion + 1
	invalid, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	invalid = append(invalid, '\n')
	if err := os.WriteFile(path, invalid, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil {
		t.Fatal("Open accepted unsupported ledger version")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, invalid) {
		t.Fatalf("unsupported ledger was rewritten on refusal")
	}
	var unchanged LedgerState
	if err := json.Unmarshal(after, &unchanged); err != nil {
		t.Fatal(err)
	}
	got := unchanged.Entries[entry.ID]
	if got == nil || got.Status != StatusReserved {
		t.Fatalf("entry mutated on refusal: %+v, want still reserved", got)
	}
}

func TestOpenAcceptsVersionedEmptyLedger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.json")
	content := []byte(`{"version":1,"entries":{}}` + "\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open versioned empty ledger: %v", err)
	}
	if !l.FileExisted() {
		t.Fatal("FileExisted=false for existing versioned empty ledger")
	}
	if entries := l.Entries("", "", 0); len(entries) != 0 {
		t.Fatalf("entries=%d, want 0", len(entries))
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, content) {
		t.Fatalf("valid empty ledger bytes changed: got %q, want %q", after, content)
	}
	if _, err := os.Stat(initializedMarkerPath(path)); err != nil {
		t.Fatalf("marker not ensured for valid empty ledger: %v", err)
	}
}

func TestOpenValidPopulatedRestartRecoversReservedAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body := []byte(`{"model":"frontier","max_tokens":10,"messages":[{"role":"user","content":"restart"}]}`)
	scope := testScope(100)
	inputTokens, _ := EstimateInputTokens(body, "chat", scope.ImageTokens)
	scopes := map[string]config.BudgetScopeConfig{"studio-paid": scope}

	var lastID string
	var lastReserve float64
	for i := 0; i < 16; i++ {
		req := testAdmitReq(body)
		req.RequestID = fmt.Sprintf("req-restart-%02d", i)
		entry, _, denial := l.Admit(scopes, req)
		if denial != nil || entry == nil {
			t.Fatalf("Admit %d: entry=%+v denial=%+v", i, entry, denial)
		}
		lastID = entry.ID
		lastReserve = entry.ReservedUSD
		if i == 15 {
			continue // Leave the 16th reservation in flight for restart recovery.
		}
		if _, err := l.Settle(entry.ID, SettleInput{
			UsagePresent:   true,
			Usage:          Usage{InputTokens: inputTokens, OutputTokens: 10},
			ActualProvider: "deepseek",
			ActualModel:    "deepseek-flash",
			RouteEvidence:  true,
		}); err != nil {
			t.Fatalf("Settle %d: %v", i, err)
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	restarted, err := Open(path)
	if err != nil {
		t.Fatalf("restart Open: %v", err)
	}
	if entries := restarted.Entries("", "", 0); len(entries) != 16 {
		t.Fatalf("restarted entries=%d, want 16", len(entries))
	}
	recovered, ok := restarted.Entry(lastID)
	if !ok || recovered.Status != StatusHeld || recovered.HeldUSD != lastReserve || recovered.Reason != "restart_recovered" {
		t.Fatalf("recovered entry=%+v ok=%v, want held restart_recovered", recovered, ok)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, after) {
		t.Fatal("restart recovery did not persist the recovered held entry")
	}
	var persisted LedgerState
	if err := json.Unmarshal(after, &persisted); err != nil {
		t.Fatalf("decode recovered ledger: %v", err)
	}
	got := persisted.Entries[lastID]
	if got == nil || got.Status != StatusHeld || got.Reason != "restart_recovered" || got.HeldUSD != lastReserve {
		t.Fatalf("persisted recovered entry=%+v, want held restart_recovered", got)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("second restart Open: %v", err)
	}
	if entries := reopened.Entries("", "", 0); len(entries) != 16 {
		t.Fatalf("reopened entries=%d, want 16", len(entries))
	}
	again, ok := reopened.Entry(lastID)
	if !ok || again.Status != StatusHeld || again.Reason != "restart_recovered" || again.HeldUSD != lastReserve {
		t.Fatalf("reopened recovery entry=%+v ok=%v", again, ok)
	}
}
