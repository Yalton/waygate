package health

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// EventStatus is the state-transition status emitted on webhooks.
type EventStatus string

const (
	EventFiring   EventStatus = "FIRING"
	EventResolved EventStatus = "RESOLVED"
)

// Event describes a deduplicated upstream health state transition.
type Event struct {
	Status              EventStatus `json:"status"`
	Kind                string      `json:"kind"` // "provider" or "mcp"
	Upstream            string      `json:"upstream"`
	ConsecutiveFailures int         `json:"consecutive_failures"`
	Error               string      `json:"error,omitempty"`
	Summary             string      `json:"summary"`
	Timestamp           time.Time   `json:"timestamp"`
}

// Emitter receives health state-transition events.
type Emitter interface {
	Emit(ctx context.Context, ev Event) error
}

// WebhookEmitter dispatches state-transition events to one or more HTTP
// webhook endpoints in generic, ntfy, or opmodel-mcp compatible JSON formats.
type WebhookEmitter struct {
	webhooks []config.WebhookConfig
	client   *http.Client
}

// NewWebhookEmitter builds a WebhookEmitter for the configured sinks.
func NewWebhookEmitter(webhooks []config.WebhookConfig) *WebhookEmitter {
	return &WebhookEmitter{
		webhooks: webhooks,
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

// Emit sends ev to every configured webhook endpoint.
func (w *WebhookEmitter) Emit(ctx context.Context, ev Event) error {
	if len(w.webhooks) == 0 {
		return nil
	}
	var firstErr error
	for _, wh := range w.webhooks {
		if strings.TrimSpace(wh.URL) == "" {
			continue
		}
		if err := w.sendOne(ctx, wh, ev); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (w *WebhookEmitter) sendOne(ctx context.Context, wh config.WebhookConfig, ev Event) error {
	payload, err := BuildWebhookPayload(wh, ev)
	if err != nil {
		return err
	}

	timeout := time.Duration(wh.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, wh.URL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("webhook %q request: %w", wh.Name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range wh.Headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook %q post: %w", wh.Name, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webhook %q returned status %d", wh.Name, resp.StatusCode)
	}
	return nil
}

// BuildWebhookPayload formats ev according to wh.Format ("generic", "ntfy",
// or "opmodel").
func BuildWebhookPayload(wh config.WebhookConfig, ev Event) ([]byte, error) {
	format := strings.ToLower(strings.TrimSpace(wh.Format))
	switch format {
	case "ntfy":
		priority := 4
		tags := []string{"warning"}
		if ev.Status == EventResolved {
			priority = 3
			tags = []string{"white_check_mark"}
		}
		body := map[string]any{
			"title":    fmt.Sprintf("[%s] waygate %s/%s", ev.Status, ev.Kind, ev.Upstream),
			"message":  ev.Summary,
			"priority": priority,
			"tags":     tags,
		}
		if wh.Topic != "" {
			body["topic"] = wh.Topic
		}
		return json.Marshal(body)

	case "opmodel":
		severity := "high"
		if ev.Status == EventResolved {
			severity = "info"
		}
		body := map[string]any{
			"tool":                 "report_incident",
			"status":               string(ev.Status),
			"severity":             severity,
			"component":            fmt.Sprintf("%s:%s", ev.Kind, ev.Upstream),
			"service":              "waygate",
			"summary":              ev.Summary,
			"error":                ev.Error,
			"consecutive_failures": ev.ConsecutiveFailures,
			"timestamp":            ev.Timestamp.UTC().Format(time.RFC3339),
		}
		return json.Marshal(body)

	default: // "generic"
		body := map[string]any{
			"event":                string(ev.Status),
			"service":              "waygate",
			"kind":                 ev.Kind,
			"upstream":             ev.Upstream,
			"consecutive_failures": ev.ConsecutiveFailures,
			"error":                ev.Error,
			"summary":              ev.Summary,
			"timestamp":            ev.Timestamp.UTC().Format(time.RFC3339),
		}
		return json.Marshal(body)
	}
}
