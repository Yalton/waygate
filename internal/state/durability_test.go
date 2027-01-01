package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func TestWriteAtomicJSONSyncsParentDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	var synced []string
	syncParentDir = func(d string) error {
		synced = append(synced, d)
		return orig(d)
	}

	if err := writeAtomicJSON(path, map[string]string{"status": "ok"}); err != nil {
		t.Fatalf("writeAtomicJSON: %v", err)
	}
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("synced dirs=%v, want [%s]", synced, dir)
	}
}

func TestWriteAtomicJSONReturnsErrorWhenDirSyncFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	syncParentDir = func(string) error { return errors.New("state dir sync boom") }

	err := writeAtomicJSON(path, map[string]string{"status": "fail"})
	if err == nil || !strings.Contains(err.Error(), "sync state dir") {
		t.Fatalf("writeAtomicJSON error=%v, want parent dir sync failure", err)
	}
	matches, globErr := filepath.Glob(filepath.Join(dir, ".waygate-state-*.tmp"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover temp files=%v", matches)
	}
}

func TestWriteAtomicJSONCleansTempFileWhenRenameFails(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "state.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	err := writeAtomicJSON(path, map[string]string{"status": "rename-fail"})
	if err == nil || !strings.Contains(err.Error(), "rename state file") {
		t.Fatalf("writeAtomicJSON error=%v, want rename failure", err)
	}
	matches, globErr := filepath.Glob(filepath.Join(parent, ".waygate-state-*.tmp"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover temp files=%v", matches)
	}
}

func TestStorePersistSyncsStateDirectory(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	seed := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:8000", Keyless: true},
		},
		Roles: map[string]config.RoleConfig{
			"fast": {Provider: "local", Model: "m-fast"},
		},
	}
	seed.ApplyDefaults()
	st, err := NewStoreWithKey(seed, statePath, testStateKey)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	orig := syncParentDir
	t.Cleanup(func() { syncParentDir = orig })
	var synced []string
	syncParentDir = func(d string) error {
		synced = append(synced, d)
		return orig(d)
	}

	if _, err := st.PutRole("fast", config.RoleConfig{Provider: "local", Model: "m-fast-2"}); err != nil {
		t.Fatalf("PutRole: %v", err)
	}
	if len(synced) == 0 {
		t.Fatal("store persist did not sync parent directory")
	}
	for _, got := range synced {
		if got != dir {
			t.Fatalf("synced dir=%q, want %q", got, dir)
		}
	}
}
