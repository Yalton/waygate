package health

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// State represents the current health state of an upstream.
type State string

const (
	StateUnknown  State = "unknown"
	StateHealthy  State = "healthy"
	StateDegraded State = "degraded"
	StateFiring   State = "firing"
)

// UpstreamStatus is a point-in-time health snapshot of one model provider or
// MCP upstream.
type UpstreamStatus struct {
	Kind                string    `json:"kind"`
	Name                string    `json:"name"`
	State               State     `json:"state"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	WindowTotal         int       `json:"window_total"`
	WindowFailures      int       `json:"window_failures"`
	TotalCalls          int64     `json:"total_calls"`
	TotalFailures       int64     `json:"total_failures"`
	LastError           string    `json:"last_error,omitempty"`
	LastSuccessAt       time.Time `json:"last_success_at,omitempty"`
	LastFailureAt       time.Time `json:"last_failure_at,omitempty"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
}

type upstreamRecord struct {
	kind      string
	name      string
	healthURL string

	state               State
	consecutiveFailures int
	window              []bool // true = success, false = failure
	windowPos           int
	windowFilled        bool
	totalCalls          int64
	totalFailures       int64
	lastError           string
	lastSuccessAt       time.Time
	lastFailureAt       time.Time
	updatedAt           time.Time
}

// Tracker tracks rolling success/failure windows per upstream and emits
// deduplicated FIRING/RESOLVED transition events.
type Tracker struct {
	windowSize       int
	failureThreshold int
	probeInterval    time.Duration
	probeTimeout     time.Duration
	emitter          Emitter
	probeClient      *http.Client

	mu      sync.Mutex
	records map[string]*upstreamRecord
}

// NewTracker creates a Tracker from cfg and an optional Emitter.
func NewTracker(cfg config.HealthConfig, emitter Emitter) *Tracker {
	ws := cfg.WindowSize
	if ws <= 0 {
		ws = 50
	}
	ft := cfg.FailureThreshold
	if ft <= 0 {
		ft = 3
	}
	pt := cfg.ProbeTimeout
	if pt <= 0 {
		pt = 5 * time.Second
	}
	return &Tracker{
		windowSize:       ws,
		failureThreshold: ft,
		probeInterval:    cfg.ProbeInterval,
		probeTimeout:     pt,
		emitter:          emitter,
		probeClient:      &http.Client{Timeout: pt},
		records:          make(map[string]*upstreamRecord),
	}
}

func recordKey(kind, name string) string {
	return kind + ":" + name
}

// Register pre-registers an upstream (with an optional /healthz probe URL).
func (t *Tracker) Register(kind, name, healthURL string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := recordKey(kind, name)
	if existing, ok := t.records[key]; ok {
		if healthURL != "" {
			existing.healthURL = healthURL
		}
		return
	}
	t.records[key] = &upstreamRecord{
		kind:      kind,
		name:      name,
		healthURL: healthURL,
		state:     StateUnknown,
		window:    make([]bool, t.windowSize),
	}
}

// Unregister stops tracking kind/name, for an upstream that was deleted or
// disabled at runtime. It emits no event, so an alert that is still firing
// for it is not resolved by this call.
func (t *Tracker) Unregister(kind, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.records, recordKey(kind, name))
}

// Record records a single call or probe outcome for kind/name and emits a
// deduplicated FIRING or RESOLVED event if the upstream crossed a threshold.
func (t *Tracker) Record(kind, name string, err error) *Event {
	now := time.Now()
	var emitted *Event

	t.mu.Lock()
	key := recordKey(kind, name)
	rec, ok := t.records[key]
	if !ok {
		rec = &upstreamRecord{
			kind:   kind,
			name:   name,
			state:  StateUnknown,
			window: make([]bool, t.windowSize),
		}
		t.records[key] = rec
	}

	rec.totalCalls++
	rec.updatedAt = now
	rec.window[rec.windowPos] = (err == nil)
	rec.windowPos = (rec.windowPos + 1) % len(rec.window)
	if rec.windowPos == 0 {
		rec.windowFilled = true
	}

	if err == nil {
		prevState := rec.state
		rec.consecutiveFailures = 0
		rec.lastSuccessAt = now
		rec.lastError = ""
		rec.state = StateHealthy
		if prevState == StateFiring {
			ev := Event{
				Status:              EventResolved,
				Kind:                kind,
				Upstream:            name,
				ConsecutiveFailures: 0,
				Summary:             fmt.Sprintf("upstream %s/%s recovered", kind, name),
				Timestamp:           now,
			}
			emitted = &ev
		}
	} else {
		prevState := rec.state
		rec.totalFailures++
		rec.consecutiveFailures++
		rec.lastFailureAt = now
		rec.lastError = err.Error()
		if rec.consecutiveFailures >= t.failureThreshold {
			rec.state = StateFiring
			if prevState != StateFiring {
				ev := Event{
					Status:              EventFiring,
					Kind:                kind,
					Upstream:            name,
					ConsecutiveFailures: rec.consecutiveFailures,
					Error:               err.Error(),
					Summary:             fmt.Sprintf("upstream %s/%s failed %d consecutive times: %s", kind, name, rec.consecutiveFailures, err.Error()),
					Timestamp:           now,
				}
				emitted = &ev
			}
		} else {
			rec.state = StateDegraded
		}
	}
	t.mu.Unlock()

	if emitted != nil && t.emitter != nil {
		_ = t.emitter.Emit(context.Background(), *emitted)
	}
	return emitted
}

// Snapshot returns a sorted slice of UpstreamStatus for all tracked upstreams.
func (t *Tracker) Snapshot() []UpstreamStatus {
	t.mu.Lock()
	defer t.mu.Unlock()

	out := make([]UpstreamStatus, 0, len(t.records))
	for _, rec := range t.records {
		winTotal := rec.windowPos
		if rec.windowFilled {
			winTotal = len(rec.window)
		}
		winFail := 0
		for i := 0; i < winTotal; i++ {
			if !rec.window[i] {
				winFail++
			}
		}
		out = append(out, UpstreamStatus{
			Kind:                rec.kind,
			Name:                rec.name,
			State:               rec.state,
			ConsecutiveFailures: rec.consecutiveFailures,
			WindowTotal:         winTotal,
			WindowFailures:      winFail,
			TotalCalls:          rec.totalCalls,
			TotalFailures:       rec.totalFailures,
			LastError:           rec.lastError,
			LastSuccessAt:       rec.lastSuccessAt,
			LastFailureAt:       rec.lastFailureAt,
			UpdatedAt:           rec.updatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ProbeOnce runs one health probe pass across all registered upstreams that
// have a HealthURL configured.
func (t *Tracker) ProbeOnce(ctx context.Context) {
	type target struct {
		kind string
		name string
		url  string
	}
	t.mu.Lock()
	var targets []target
	for _, rec := range t.records {
		if rec.healthURL != "" {
			targets = append(targets, target{kind: rec.kind, name: rec.name, url: rec.healthURL})
		}
	}
	t.mu.Unlock()

	for _, tg := range targets {
		err := t.probeURL(ctx, tg.url)
		t.Record(tg.kind, tg.name, err)
	}
}

func (t *Tracker) probeURL(ctx context.Context, url string) error {
	pctx, cancel := context.WithTimeout(ctx, t.probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := t.probeClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("health probe %s returned HTTP %d", url, resp.StatusCode)
	}
	return nil
}

// StartProbes starts a background periodic probe loop when probe_interval > 0.
// It stops when ctx is cancelled.
func (t *Tracker) StartProbes(ctx context.Context) {
	if t.probeInterval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(t.probeInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				t.ProbeOnce(ctx)
			}
		}
	}()
}
