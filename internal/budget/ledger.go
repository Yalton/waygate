package budget

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const ledgerVersion = 1

// LedgerState is the durable JSON document written to LedgerFile.
type LedgerState struct {
	Version int               `json:"version"`
	Entries map[string]*Entry `json:"entries"`
	Denials []Denial          `json:"denials,omitempty"`
}

// Ledger is Waygate's durable per-scope budget admission and cost ledger.
type Ledger struct {
	mu    sync.Mutex
	path  string
	state LedgerState
	now   func() time.Time
}

// Open loads the ledger from path, or creates an empty ledger when path is
// empty (memory only). Reservations left active by a previous process are
// recovered as ambiguous holds, retaining their full amount and blocking new
// admissions in that scope until resolved.
func Open(path string) (*Ledger, error) {
	l := &Ledger{
		path: strings.TrimSpace(path),
		now:  func() time.Time { return time.Now().UTC() },
		state: LedgerState{
			Version: ledgerVersion,
			Entries: make(map[string]*Entry),
		},
	}
	if l.path == "" {
		return l, nil
	}
	data, err := os.ReadFile(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return l, nil
		}
		return nil, fmt.Errorf("read budget ledger %q: %w", l.path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return l, nil
	}
	if err := json.Unmarshal(data, &l.state); err != nil {
		return nil, fmt.Errorf("parse budget ledger %q: %w", l.path, err)
	}
	if l.state.Entries == nil {
		l.state.Entries = make(map[string]*Entry)
	}
	if l.state.Version == 0 {
		l.state.Version = ledgerVersion
	}
	changed := l.recoverRestartLocked()
	if changed {
		if err := l.persistLocked(); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// recoverRestartLocked turns any reservation left in-flight by a previous
// process into an ambiguous held entry. Its full reserved amount stays held
// and blocks new admissions until authoritative accounting resolves it.
func (l *Ledger) recoverRestartLocked() bool {
	changed := false
	now := l.now()
	for _, e := range l.state.Entries {
		if e == nil || e.Status != StatusReserved {
			continue
		}
		e.Status = StatusHeld
		e.HeldUSD = e.ReservedUSD
		e.SettledUSD = 0
		e.ActualUSD = 0
		e.Reason = "restart_recovered"
		e.EndReason = "restart"
		e.Error = "process restarted while request was in flight; reservation held pending authoritative accounting"
		e.UpdatedAt = now
		changed = true
	}
	return changed
}

// Path returns the durable ledger file path (empty when memory only).
func (l *Ledger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func (l *Ledger) persistLocked() error {
	if l.path == "" {
		return nil
	}
	l.state.Version = ledgerVersion
	dir := filepath.Dir(l.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create budget ledger dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(l.state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal budget ledger: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".waygate-budget-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp budget ledger: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod budget ledger: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write budget ledger: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync budget ledger: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close budget ledger: %w", err)
	}
	if err := os.Rename(tmpName, l.path); err != nil {
		return fmt.Errorf("rename budget ledger: %w", err)
	}
	cleanup = false
	return nil
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

func cloneEntry(e *Entry) *Entry {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Price = e.Price.Clone()
	if e.SettledAt != nil {
		t := *e.SettledAt
		cp.SettledAt = &t
	}
	return &cp
}

// Entry returns a copy of one receipt entry.
func (l *Ledger) Entry(id string) (*Entry, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.state.Entries[id]
	return cloneEntry(e), ok
}

// Entries returns copies of ledger entries, optionally filtered by scope and
// status, sorted oldest first. limit > 0 keeps only the newest limit entries.
func (l *Ledger) Entries(scope, status string, limit int) []Entry {
	if l == nil {
		return []Entry{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Entry, 0, len(l.state.Entries))
	for _, e := range l.state.Entries {
		if e == nil {
			continue
		}
		if scope != "" && e.Scope != scope {
			continue
		}
		if status != "" && e.Status != status {
			continue
		}
		out = append(out, *cloneEntry(e))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Holds returns active reservations and ambiguous held entries (outstanding
// holds) optionally filtered by scope.
func (l *Ledger) Holds(scope string) []Entry {
	if l == nil {
		return []Entry{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Entry, 0)
	for _, e := range l.state.Entries {
		if e == nil || (e.Status != StatusReserved && e.Status != StatusHeld) {
			continue
		}
		if scope != "" && e.Scope != scope {
			continue
		}
		out = append(out, *cloneEntry(e))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// Denials returns copies of denial audit records, optionally filtered by
// scope, oldest first. limit > 0 keeps only the newest limit records.
func (l *Ledger) Denials(scope string, limit int) []Denial {
	if l == nil {
		return []Denial{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Denial, 0, len(l.state.Denials))
	for _, d := range l.state.Denials {
		if scope == "" || d.Scope == scope {
			out = append(out, d)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}
