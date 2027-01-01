package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

func TestTrackerDeduplicatedFiringAndResolvedWebhooks(t *testing.T) {
	var mu sync.Mutex
	var receivedGeneric []map[string]any
	var receivedNtfy []map[string]any
	var receivedOpmodel []map[string]any

	genericSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		receivedGeneric = append(receivedGeneric, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer genericSink.Close()

	ntfySink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		receivedNtfy = append(receivedNtfy, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfySink.Close()

	opmodelSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		receivedOpmodel = append(receivedOpmodel, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer opmodelSink.Close()

	cfg := config.HealthConfig{
		WindowSize:       5,
		FailureThreshold: 3,
		Webhooks: []config.WebhookConfig{
			{Name: "gen", URL: genericSink.URL, Format: "generic", TimeoutSeconds: 5},
			{Name: "ntfy", URL: ntfySink.URL, Format: "ntfy", Topic: "alerts", TimeoutSeconds: 5},
			{Name: "opm", URL: opmodelSink.URL, Format: "opmodel", TimeoutSeconds: 5},
		},
	}

	tr := NewTracker(cfg, NewWebhookEmitter(cfg.Webhooks))
	tr.Register("mcp", "docs", "")

	// 2 failures -> degraded, no webhook yet.
	if ev := tr.Record("mcp", "docs", errors.New("timeout 1")); ev != nil {
		t.Fatalf("unexpected event on failure 1: %+v", ev)
	}
	if ev := tr.Record("mcp", "docs", errors.New("timeout 2")); ev != nil {
		t.Fatalf("unexpected event on failure 2: %+v", ev)
	}

	// 3rd failure -> FIRING emitted once.
	ev := tr.Record("mcp", "docs", errors.New("timeout 3"))
	if ev == nil || ev.Status != EventFiring {
		t.Fatalf("expected FIRING on 3rd failure, got %+v", ev)
	}

	// 4th and 5th failures -> deduplicated, NO additional FIRING webhook.
	if ev := tr.Record("mcp", "docs", errors.New("timeout 4")); ev != nil {
		t.Fatalf("expected deduplicated nil event on 4th failure, got %+v", ev)
	}
	if ev := tr.Record("mcp", "docs", errors.New("timeout 5")); ev != nil {
		t.Fatalf("expected deduplicated nil event on 5th failure, got %+v", ev)
	}

	// Recovery -> RESOLVED emitted once.
	ev = tr.Record("mcp", "docs", nil)
	if ev == nil || ev.Status != EventResolved {
		t.Fatalf("expected RESOLVED on recovery, got %+v", ev)
	}

	// Subsequent successes -> no duplicate RESOLVED.
	for range 2 {
		if ev := tr.Record("mcp", "docs", nil); ev != nil {
			t.Fatalf("expected nil on steady healthy call, got %+v", ev)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(receivedGeneric) != 2 || receivedGeneric[0]["event"] != "FIRING" || receivedGeneric[1]["event"] != "RESOLVED" {
		t.Fatalf("unexpected generic webhooks: %+v", receivedGeneric)
	}
	if len(receivedNtfy) != 2 || receivedNtfy[0]["topic"] != "alerts" {
		t.Fatalf("unexpected ntfy webhooks: %+v", receivedNtfy)
	}
	if len(receivedOpmodel) != 2 || receivedOpmodel[0]["tool"] != "report_incident" || receivedOpmodel[0]["component"] != "mcp:docs" {
		t.Fatalf("unexpected opmodel webhooks: %+v", receivedOpmodel)
	}

	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].State != StateHealthy || snap[0].WindowTotal != 5 || snap[0].WindowFailures != 2 {
		t.Fatalf("unexpected rolling window snapshot: %+v", snap)
	}
}

func TestTrackerProbeOnce(t *testing.T) {
	statusCode := http.StatusServiceUnavailable
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(statusCode)
	}))
	defer probeSrv.Close()

	tr := NewTracker(config.HealthConfig{
		WindowSize:       10,
		FailureThreshold: 2,
		ProbeTimeout:     2 * time.Second,
	}, nil)
	tr.Register("provider", "local-llm", probeSrv.URL)

	tr.ProbeOnce(context.Background())
	tr.ProbeOnce(context.Background())

	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].State != StateFiring {
		t.Fatalf("expected firing after 2 failed probes, got %+v", snap)
	}

	statusCode = http.StatusOK
	tr.ProbeOnce(context.Background())
	snap = tr.Snapshot()
	if snap[0].State != StateHealthy {
		t.Fatalf("expected healthy after probe recovery, got %+v", snap)
	}
}

func TestTrackerUnregisterDropsUpstream(t *testing.T) {
	tr := NewTracker(config.HealthConfig{WindowSize: 5, FailureThreshold: 2}, nil)
	tr.Register("mcp", "docs", "")
	tr.Register("mcp", "keep", "")
	tr.Record("mcp", "docs", errors.New("down"))

	tr.Unregister("mcp", "docs")
	tr.Unregister("mcp", "never-registered") // no-op

	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].Name != "keep" {
		t.Fatalf("expected only %q after Unregister, got %+v", "keep", snap)
	}
}
