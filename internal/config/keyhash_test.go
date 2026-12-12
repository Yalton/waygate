package config

import (
	"strings"
	"testing"
)

func TestKeySHA256Matches(t *testing.T) {
	k := VirtualKey{Name: "h", KeySHA256: HashKey("s3cret")}
	if !k.Matches([]byte("s3cret")) || k.Matches([]byte("s3cret ")) || k.Matches(nil) {
		t.Fatal("hash key matched wrongly")
	}
	plain := VirtualKey{Name: "p", Key: "s3cret"}
	if !plain.Matches([]byte("s3cret")) || plain.Matches([]byte("other")) {
		t.Fatal("plain key matched wrongly")
	}
	if (VirtualKey{Name: "empty"}).Matches([]byte("")) {
		t.Fatal("a key with no secret matched the empty token")
	}
}

func TestValidateKeySHA256(t *testing.T) {
	base := func(keys ...VirtualKey) *Config {
		c := &Config{
			Auth:      AuthConfig{VirtualKeys: keys},
			Providers: map[string]ProviderConfig{"p": {Type: "openai", BaseURL: "http://127.0.0.1:1", Keyless: true}},
			Roles:     map[string]RoleConfig{"r": {Provider: "p", Model: "m"}},
		}
		c.ApplyDefaults()
		return c
	}
	h := HashKey("s3cret")
	for _, tc := range []struct {
		name string
		keys []VirtualKey
		want string
	}{
		{"hash ok", []VirtualKey{{Name: "a", KeySHA256: h}}, ""},
		{"neither", []VirtualKey{{Name: "a"}}, "key or key_sha256 is required"},
		{"both", []VirtualKey{{Name: "a", Key: "s3cret", KeySHA256: h}}, "not both"},
		{"bad hex", []VirtualKey{{Name: "a", KeySHA256: strings.ToUpper(h)}}, "64 lowercase hex"},
		{"short", []VirtualKey{{Name: "a", KeySHA256: "abc"}}, "64 lowercase hex"},
		{"same secret twice", []VirtualKey{{Name: "a", Key: "s3cret"}, {Name: "b", KeySHA256: h}}, "duplicate key"},
	} {
		err := base(tc.keys...).Validate()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}
