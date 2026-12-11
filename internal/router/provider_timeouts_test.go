package router

import (
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

// Bifrost turns a zero timeout into 300 s (request) and 120 s (stream idle),
// so Waygate must hand it values no real call reaches.
func TestProviderConfigHasNoReachableTimeouts(t *testing.T) {
	const day = 24 * 60 * 60
	a := &waygateAccount{cfg: &config.Config{Providers: map[string]config.ProviderConfig{
		"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", Keyless: true},
	}}}
	pc, err := a.GetConfigForProvider("local")
	if err != nil {
		t.Fatalf("GetConfigForProvider: %v", err)
	}
	if got := pc.NetworkConfig.DefaultRequestTimeoutInSeconds; got < day {
		t.Errorf("DefaultRequestTimeoutInSeconds = %d; want at least a day", got)
	}
	if got := pc.NetworkConfig.StreamIdleTimeoutInSeconds; got < day {
		t.Errorf("StreamIdleTimeoutInSeconds = %d; want at least a day", got)
	}
}
