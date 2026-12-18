package state

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

// StateKeyEnv names the environment variable that holds the key used to
// encrypt secrets added at runtime (MCP server headers and env, provider API
// keys and headers) before they are written to the state file. Any non-empty
// string works; `openssl rand -base64 32` makes a good one.
const StateKeyEnv = "WAYGATE_STATE_KEY"

// sealedPrefix marks a secret value stored encrypted in the state file.
const sealedPrefix = "enc:v1:"

// ErrPlainSecret is returned when a runtime change would write a secret value
// to the state file in plain text and no state key is set.
var ErrPlainSecret = errors.New("plain-text secret refused")

// sealer encrypts and decrypts state-file secrets with AES-256-GCM. The
// secret's field path is the additional data, so a sealed value cannot be
// moved to another field. A nil sealer has no key.
type sealer struct {
	aead cipher.AEAD
}

func newSealer(key string) (*sealer, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	sum := sha256.Sum256([]byte("waygate-state-key-v1:" + key))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sealer{aead: aead}, nil
}

func (s *sealer) seal(path, plain string) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("seal %s: %w", path, err)
	}
	out := s.aead.Seal(nonce, nonce, []byte(plain), []byte(path))
	return sealedPrefix + base64.RawStdEncoding.EncodeToString(out), nil
}

func (s *sealer) open(path, sealed string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("%s is encrypted and %s is not set", path, StateKeyEnv)
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
	if err != nil || len(raw) < s.aead.NonceSize() {
		return "", fmt.Errorf("%s: malformed encrypted value", path)
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], []byte(path))
	if err != nil {
		return "", fmt.Errorf("%s: cannot decrypt with %s (wrong key?)", path, StateKeyEnv)
	}
	return string(plain), nil
}

func isSealed(v string) bool { return strings.HasPrefix(v, sealedPrefix) }

// isPlainStateSecret reports whether v is a secret held in plain text: not
// empty, not a ${VAR} reference, not already encrypted, and not the redaction
// placeholder.
func isPlainStateSecret(v string) bool {
	t := strings.TrimSpace(v)
	return t != "" && !isSealed(t) && !strings.Contains(t, "${") && t != config.RedactedSecret
}

// rewriteSecrets calls fn on every secret field of ov (the fields
// config.PlainSecretFields checks, as stored in the state file) and stores
// what fn returns. Maps it edits are copied first, because Overlay.clone
// shares them with the previous overlay. It returns the first error fn gives.
func rewriteSecrets(ov *Overlay, fn func(path, v string) (string, error)) error {
	var firstErr error
	visit := func(path, v string) string {
		out, err := fn(path, v)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return v
		}
		return out
	}
	visitMap := func(m map[string]string, onlySensitive bool, prefix string) map[string]string {
		if len(m) == 0 {
			return m
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			if onlySensitive && !config.IsSensitiveHeader(k) {
				out[k] = v
				continue
			}
			out[k] = visit(prefix+"."+k, v)
		}
		return out
	}
	for _, name := range sortedKeys(ov.Providers) {
		p := ov.Providers[name]
		base := "providers." + name
		p.APIKey = visit(base+".api_key", p.APIKey)
		p.PriorityKeys = visitMap(p.PriorityKeys, false, base+".priority_keys")
		p.ExtraHeaders = visitMap(p.ExtraHeaders, true, base+".extra_headers")
		ov.Providers[name] = p
	}
	for _, ns := range sortedKeys(ov.MCPServers) {
		srv := ov.MCPServers[ns]
		base := "mcp.servers." + ns
		srv.Headers = visitMap(srv.Headers, true, base+".headers")
		srv.Env = visitMap(srv.Env, true, base+".env")
		ov.MCPServers[ns] = srv
	}
	return firstErr
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sealOverlay encrypts every plain secret in next. With no key, a plain
// secret is kept only when it is the value the field already held (prev
// returns it), so a state file written before encryption existed keeps
// loading and editing; a new plain secret is refused.
func sealOverlay(next *Overlay, sl *sealer, prev func(path string) (string, bool)) error {
	return rewriteSecrets(next, func(path, v string) (string, error) {
		if !isPlainStateSecret(v) {
			return v, nil
		}
		if sl != nil {
			return sl.seal(path, v)
		}
		if old, ok := prev(path); ok && old == v {
			return v, nil
		}
		return v, fmt.Errorf("%w: %s holds a secret value; use a ${VAR} reference to an environment variable, or set %s so Waygate encrypts it in the state file",
			ErrPlainSecret, path, StateKeyEnv)
	})
}

// openOverlay returns a copy of ov with sealed secrets decrypted. A value
// that cannot be decrypted becomes empty and its path is returned, so one bad
// field never stops startup.
func openOverlay(ov Overlay, sl *sealer) (Overlay, []string) {
	out := ov.clone()
	var bad []string
	_ = rewriteSecrets(&out, func(path, v string) (string, error) {
		if !isSealed(strings.TrimSpace(v)) {
			return v, nil
		}
		plain, err := sl.open(path, strings.TrimSpace(v))
		if err != nil {
			bad = append(bad, err.Error())
			return "", nil
		}
		return plain, nil
	})
	return out, bad
}

// plainSecretPaths lists the fields of ov that hold a plain-text secret.
func plainSecretPaths(ov Overlay) []string {
	cp := ov.clone()
	var out []string
	_ = rewriteSecrets(&cp, func(path, v string) (string, error) {
		if isPlainStateSecret(v) {
			out = append(out, path)
		}
		return v, nil
	})
	return out
}

// secretAt returns the stored value of the secret field path in ov.
func secretAt(ov Overlay, path string) (string, bool) {
	cp := ov.clone()
	var val string
	var found bool
	_ = rewriteSecrets(&cp, func(p, v string) (string, error) {
		if p == path {
			val, found = v, true
		}
		return v, nil
	})
	return val, found
}
