package mcp

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// A tool result carrying a long song inline (about 19 MB of base64) must come through.
func TestReadSSEResponseLargeEvent(t *testing.T) {
	audio := base64.StdEncoding.EncodeToString(make([]byte, 15<<20))
	msg, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"result": map[string]any{"content": []map[string]any{
			{"type": "audio", "data": audio, "mimeType": "audio/wav"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n" +
		"event: message\ndata: " + string(msg) + "\n\n"
	resp, err := readSSEResponse(strings.NewReader(stream), 7)
	if err != nil {
		t.Fatalf("readSSEResponse: %v", err)
	}
	if len(resp.Result) < len(audio) {
		t.Fatalf("result has %d bytes, want at least %d", len(resp.Result), len(audio))
	}
}
