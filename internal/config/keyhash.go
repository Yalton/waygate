package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"regexp"
)

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// HashKey is the key_sha256 value for a virtual-key secret: its SHA-256 as
// lowercase hex.
func HashKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Matches reports whether token is this key's secret. A key stored as
// key_sha256 is compared by hash; one stored as key, by value. Both compare
// in constant time.
func (k VirtualKey) Matches(token []byte) bool {
	if k.KeySHA256 != "" {
		sum := sha256.Sum256(token)
		want, err := hex.DecodeString(k.KeySHA256)
		return err == nil && subtle.ConstantTimeCompare(sum[:], want) == 1
	}
	return k.Key != "" && subtle.ConstantTimeCompare(token, []byte(k.Key)) == 1
}

// identity is the value that tells two keys apart for the duplicate check:
// the hash of the secret, however the key stores it.
func (k VirtualKey) identity() string {
	if k.KeySHA256 != "" {
		return k.KeySHA256
	}
	return HashKey(k.Key)
}
