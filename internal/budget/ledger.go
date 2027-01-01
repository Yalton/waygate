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

// ledgerDocument decodes an existing ledger while distinguishing absent or
// null required fields from their zero values. The durable format requires an
// explicit supported version and a non-null entries map.
type ledgerDocument struct {
	Version *int               `json:"version"`
	Entries *map[string]*Entry `json:"entries"`
	Denials []Denial           `json:"denials,omitempty"`
}

// ErrLedgerMissing reports that a budget ledger file disappeared after it had
// been initialized. Startup must fail closed rather than serve paid traffic
// against an empty ledger.
var ErrLedgerMissing = errors.New("budget ledger missing after initialization")

// Ledger is Waygate's durable per-scope budget admission and cost ledger.
type Ledger struct {
	mu                sync.Mutex
	path              string
	state             LedgerState
	now               func() time.Time
	fileExisted       bool
	unexpectedMissing bool
	// persistErr latches the first durable write failure so admissions and
	// ledger mutations fail closed until the process is restarted.
	persistErr error
}

// syncParentDir makes the rename of a temp file durable. It is a package
// variable so tests can observe calls and inject failures.
var syncParentDir = syncDir

// renameFile is a test seam for failures before the new file replaces the old.
var renameFile = os.Rename

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func initializedMarkerPath(path string) string {
	return path + ".initialized"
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
			marker := initializedMarkerPath(l.path)
			if _, statErr := os.Stat(marker); statErr == nil {
				l.unexpectedMissing = true
				return nil, fmt.Errorf("%w: %q is gone but initialization marker %q exists; refusing to start with an empty ledger — restore the ledger from backup, or delete both the ledger and marker if intentionally resetting history", ErrLedgerMissing, l.path, marker)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, fmt.Errorf("stat budget ledger marker %q: %w", marker, statErr)
			}
			// Create an empty durable ledger and marker on first run so a
			// later missing file can be told apart from a fresh start.
			if err := l.persistLocked(); err != nil {
				return nil, err
			}
			if err := l.ensureInitializedMarker(); err != nil {
				return nil, err
			}
			return l, nil
		}
		return nil, fmt.Errorf("read budget ledger %q: %w", l.path, err)
	}
	l.fileExisted = true
	state, err := parseLedgerDocument(l.path, data)
	if err != nil {
		return nil, err
	}
	l.state = state
	changed := l.recoverRestartLocked()
	if changed {
		if err := l.persistLocked(); err != nil {
			return nil, err
		}
	}
	if err := l.ensureInitializedMarker(); err != nil {
		return nil, err
	}
	return l, nil
}

// parseLedgerDocument validates an existing ledger before any restart recovery
// or rewrite. Blank input, top-level null, absent or unsupported versions and
// absent or null entries maps are rejected so truncated or structurally empty
// history can never be mistaken for a fresh empty ledger.
func parseLedgerDocument(path string, data []byte) (LedgerState, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return LedgerState{}, fmt.Errorf("parse budget ledger %q: empty ledger document", path)
	}
	var doc *ledgerDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return LedgerState{}, fmt.Errorf("parse budget ledger %q: %w", path, err)
	}
	if doc == nil {
		return LedgerState{}, fmt.Errorf("parse budget ledger %q: ledger document is null", path)
	}
	if doc.Version == nil {
		return LedgerState{}, fmt.Errorf("parse budget ledger %q: missing required version", path)
	}
	if *doc.Version != ledgerVersion {
		return LedgerState{}, fmt.Errorf("parse budget ledger %q: unsupported version %d (supported version is %d)", path, *doc.Version, ledgerVersion)
	}
	if doc.Entries == nil || *doc.Entries == nil {
		return LedgerState{}, fmt.Errorf("parse budget ledger %q: missing or null required entries map", path)
	}
	return LedgerState{
		Version: *doc.Version,
		Entries: *doc.Entries,
		Denials: doc.Denials,
	}, nil
}

// FileExisted reports whether the ledger file was present when Open was called.
func (l *Ledger) FileExisted() bool {
	return l != nil && l.fileExisted
}

// UnexpectedMissing reports whether Open found the ledger file missing even
// though an earlier run had initialized it. The caller should alert the
// operator that budget history may have been lost.
func (l *Ledger) UnexpectedMissing() bool {
	return l != nil && l.unexpectedMissing
}

func (l *Ledger) ensureInitializedMarker() error {
	marker := initializedMarkerPath(l.path)
	if _, err := os.Stat(marker); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat budget ledger marker %q: %w", marker, err)
	}
	data := []byte(fmt.Sprintf("waygate budget ledger initialized (version=%d)\n", ledgerVersion))
	return writeAtomicFile(marker, ".waygate-budget-marker-*.tmp", "budget ledger marker", data)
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
	err := l.persistLockedOnce()
	if err != nil && l.persistErr == nil {
		l.persistErr = err
	}
	return err
}

func (l *Ledger) persistLockedOnce() error {
	if l.path == "" {
		return nil
	}
	l.state.Version = ledgerVersion
	data, err := json.MarshalIndent(l.state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal budget ledger: %w", err)
	}
	data = append(data, '\n')
	return writeAtomicFile(l.path, ".waygate-budget-*.tmp", "budget ledger", data)
}

// writeAtomicFile writes data to path via a synced temp file and rename, then
// syncs the parent directory so the rename survives a crash or host reboot.
func writeAtomicFile(path, pattern, label string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s dir %q: %w", label, dir, err)
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("create temp %s: %w", label, err)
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
		return fmt.Errorf("chmod %s: %w", label, err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", label, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", label, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", label, err)
	}
	if err := renameFile(tmpName, path); err != nil {
		return fmt.Errorf("rename %s: %w", label, err)
	}
	cleanup = false
	if err := syncParentDir(dir); err != nil {
		return fmt.Errorf("sync %s dir %q: %w", label, dir, err)
	}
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
