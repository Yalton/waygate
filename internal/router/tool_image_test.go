package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// waygate-9yt: an image a tool returns (an image_url part inside a role=tool
// message, the shape Hermes sends for mlbox view_image) must reach the model.
// Bifrost sends tool messages as text only, so Waygate moves the image into a
// user message right after the tool results.

const toolImageData = "/9j/4AAQSkZJRgABAQ=="
const toolImageURL = "data:image/jpeg;base64," + toolImageData

const toolImageMessages = `"tools":[{"type":"function","function":{"name":"view","parameters":{"type":"object","properties":{}}}}],
"messages":[
 {"role":"user","content":"look at the frame"},
 {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"view","arguments":"{}"}}]},
 {"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"frame 1"},{"type":"image_url","image_url":{"url":"` + toolImageURL + `"}}]}
]`

const okChatResponse = `{"id":"c","object":"chat.completion","created":1700000000,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

type sentMessage struct {
	Role       string          `json:"role"`
	ToolCallID string          `json:"tool_call_id"`
	Content    json.RawMessage `json:"content"`
}

type sentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// captureUpstream answers like an OpenAI-compatible server and hands over each
// request body it receives.
func captureUpstream(t *testing.T) (*httptest.Server, <-chan []byte) {
	t.Helper()
	got := make(chan []byte, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- b
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeChunk(w, "ok", true)
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatResponse)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func parts(t *testing.T, raw json.RawMessage) []sentPart {
	t.Helper()
	var ps []sentPart
	if err := json.Unmarshal(raw, &ps); err == nil {
		return ps
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("content is neither a part list nor a string: %s", raw)
	}
	return []sentPart{{Type: "text", Text: s}}
}

// assertImageAfterToolResult checks the upstream body: the tool message keeps
// its text and says where the image went, with no "not shown" placeholder,
// and the very next message is a user message carrying the image.
func assertImageAfterToolResult(t *testing.T, body []byte, wantToolText string) {
	t.Helper()
	var sent struct {
		Messages []sentMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("upstream body: %v\n%s", err, body)
	}
	toolAt := -1
	for i, m := range sent.Messages {
		if m.Role == "tool" {
			toolAt = i
		}
	}
	if toolAt < 0 {
		t.Fatalf("no tool message reached the upstream:\n%s", body)
	}
	tool := sent.Messages[toolAt]
	if tool.ToolCallID != "call_1" {
		t.Errorf("tool_call_id = %q, want call_1", tool.ToolCallID)
	}
	toolText := ""
	for _, p := range parts(t, tool.Content) {
		toolText += p.Text + "\n"
	}
	if !strings.Contains(toolText, wantToolText) || !strings.Contains(toolText, "image 1 of this result: shown in the next message") {
		t.Errorf("tool message text = %q, want its own text and the pointer to image 1", toolText)
	}
	if strings.Contains(toolText, "not shown") {
		t.Errorf("tool message still carries Bifrost's placeholder: %q", toolText)
	}
	if toolAt+1 >= len(sent.Messages) {
		t.Fatalf("nothing follows the tool message; the image was dropped:\n%s", body)
	}
	next := sent.Messages[toolAt+1]
	if next.Role != "user" {
		t.Fatalf("message after the tool result is %q, want user:\n%s", next.Role, body)
	}
	var image, label bool
	for _, p := range parts(t, next.Content) {
		image = image || (p.Type == "image_url" && p.ImageURL != nil && p.ImageURL.URL == toolImageURL)
		label = label || strings.Contains(p.Text, "Image 1, returned by the tool call call_1")
	}
	if !image || !label {
		t.Fatalf("user message after the tool result lacks the image or its label (image=%v label=%v): %s", image, label, next.Content)
	}
}

func TestToolMessageImageReachesUpstream(t *testing.T) {
	upstream, got := captureUpstream(t)
	r := streamRouter(t, upstream.URL)
	body := `{"model":"deep",` + toolImageMessages + `}`
	if _, bErr, err := r.ChatCompletion(context.Background(), []byte(body), nil); err != nil || bErr != nil {
		t.Fatalf("ChatCompletion: err=%v bifrost=%+v", err, bErr)
	}
	assertImageAfterToolResult(t, <-got, "frame 1")
}

func TestToolMessageImageReachesUpstreamStreaming(t *testing.T) {
	upstream, got := captureUpstream(t)
	r := streamRouter(t, upstream.URL)
	body := `{"model":"deep","stream":true,` + toolImageMessages + `}`
	ch, bErr, err := r.ChatCompletionStream(context.Background(), []byte(body), nil)
	if err != nil || bErr != nil {
		t.Fatalf("ChatCompletionStream: err=%v bifrost=%+v", err, bErr)
	}
	if finished, _, streamErr := collect(ch); !finished || streamErr != nil {
		t.Fatalf("stream did not finish cleanly: finished=%v err=%+v", finished, streamErr)
	}
	assertImageAfterToolResult(t, <-got, "frame 1")
}

func TestAnthropicToolResultImageReachesUpstream(t *testing.T) {
	upstream, got := captureUpstream(t)
	r := streamRouter(t, upstream.URL)
	body := `{"model":"deep","max_tokens":64,
"tools":[{"name":"view","input_schema":{"type":"object","properties":{}}}],
"messages":[
 {"role":"user","content":"look at the frame"},
 {"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"view","input":{}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"frame 1"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + toolImageData + `"}}]}]}
]}`
	if _, bErr, err := r.Messages(context.Background(), []byte(body), nil); err != nil || bErr != nil {
		t.Fatalf("Messages: err=%v bifrost=%+v", err, bErr)
	}
	assertImageAfterToolResult(t, <-got, "frame 1")
}

func TestRequestWithoutToolImagesUnchanged(t *testing.T) {
	upstream, got := captureUpstream(t)
	r := streamRouter(t, upstream.URL)
	body := `{"model":"deep","messages":[{"role":"user","content":"hi"},
 {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"view","arguments":"{}"}}]},
 {"role":"tool","tool_call_id":"call_1","content":"plain result"}]}`
	if _, bErr, err := r.ChatCompletion(context.Background(), []byte(body), nil); err != nil || bErr != nil {
		t.Fatalf("ChatCompletion: err=%v bifrost=%+v", err, bErr)
	}
	var sent struct {
		Messages []sentMessage `json:"messages"`
	}
	if err := json.Unmarshal(<-got, &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Messages) != 3 || sent.Messages[2].Role != "tool" {
		t.Fatalf("messages changed without a tool image: %+v", sent.Messages)
	}
}

func TestHoistIsStableAcrossResends(t *testing.T) {
	upstream, got := captureUpstream(t)
	r := streamRouter(t, upstream.URL)
	body := []byte(`{"model":"deep",` + toolImageMessages + `}`)
	var first []byte
	for i := 0; i < 2; i++ {
		if _, bErr, err := r.ChatCompletion(context.Background(), body, nil); err != nil || bErr != nil {
			t.Fatalf("ChatCompletion: err=%v bifrost=%+v", err, bErr)
		}
		var sent struct {
			Messages json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(<-got, &sent); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = sent.Messages
		} else if string(first) != string(sent.Messages) {
			t.Fatalf("same request sent different messages:\n%s\n%s", first, sent.Messages)
		}
	}
}
