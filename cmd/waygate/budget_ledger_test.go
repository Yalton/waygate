package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/budget"
)

func TestBudgetLedgerStatusMessageWarnsForMissingLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json.budget.json")
	l, err := budget.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	msg := budgetLedgerStatusMessage(path, 1, l)
	for _, want := range []string{"warning:", path, "scopes=1", "empty ledger"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q missing %q", msg, want)
		}
	}
}

func TestBudgetLedgerMissingAfterInitializationRefusesStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json.budget.json")
	if _, err := budget.Open(path); err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := budget.Open(path); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("Open after loss err=%v, want fail-closed missing error", err)
	}
}

func TestBudgetLedgerInvalidExistingRefusesStartupWithoutRewrite(t *testing.T) {
	for name, content := range map[string]string{
		"blank":  "  \n",
		"empty":  "{}",
		"null":   "null",
		"trunc":  "{",
		"future": `{"version":2,"entries":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "state.json.budget.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := budget.Open(path); err == nil || !strings.Contains(err.Error(), "budget ledger") {
				t.Fatalf("Open invalid ledger err=%v, want clear budget ledger refusal", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != content {
				t.Fatalf("ledger bytes changed on refusal: got %q, want %q", after, content)
			}
			if _, err := os.Stat(path + ".initialized"); !os.IsNotExist(err) {
				t.Fatalf("marker created on refusal: err=%v", err)
			}
		})
	}
}

func TestBudgetLedgerStatusMessageReportsExistingLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json.budget.json")
	seed := `{"version":1,"entries":{"bgt-test":{"id":"bgt-test"}}}` + "\n"
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := budget.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	msg := budgetLedgerStatusMessage(path, 1, l)
	if !strings.Contains(msg, "budget ledger: "+path) || !strings.Contains(msg, "entries=1") {
		t.Fatalf("message=%q, want normal ledger status with entries=1", msg)
	}
	if strings.Contains(msg, "warning:") || strings.Contains(msg, "error:") {
		t.Fatalf("existing ledger reported warning/error: %q", msg)
	}
}
