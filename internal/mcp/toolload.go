package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/waygate-ai/waygate/internal/health"
)

// listTimeout bounds one list request to an upstream. A server's own
// timeout_seconds may be minutes, sized for its slowest tool; a list that
// slow would hold up every client that is starting a session.
const listTimeout = 30 * time.Second

// toolLoad is one tools/list request in flight, shared by everyone who asks
// for that namespace meanwhile. tools and err are set before done is closed.
type toolLoad struct {
	gen   uint64
	done  chan struct{}
	tools []Tool
	err   error
}

// eachNamespace runs fn for every namespace at once and waits for all, so one
// slow upstream does not hold up the others.
func eachNamespace(namespaces []string, fn func(i int, ns string)) {
	var wg sync.WaitGroup
	for i, ns := range namespaces {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(i, ns)
		}()
	}
	wg.Wait()
}

// fetchToolsForNamespace returns ns's tools from the cache, or loads them when
// the cached list is missing, expired or failed (always, with force). The load
// does not belong to the caller: when ctx ends, only the waiting stops, and
// the load still fills the cache. A closed page or a client that hung up can
// therefore never leave its "context canceled" behind as the server's status.
func (s *Switchboard) fetchToolsForNamespace(ctx context.Context, ns string, force bool) ([]Tool, error) {
	s.cacheMu.Lock()
	c, ok := s.cache[ns]
	if !force && ok && c.lastErr == "" && time.Since(c.fetchedAt) < s.ttl {
		s.cacheMu.Unlock()
		return c.tools, nil
	}
	load := s.loads[ns]
	if load == nil || force || load.gen != s.cacheGen[ns] {
		load = &toolLoad{gen: s.cacheGen[ns], done: make(chan struct{})}
		s.loads[ns] = load
		go s.loadTools(context.WithoutCancel(ctx), ns, load)
	}
	s.cacheMu.Unlock()

	select {
	case <-load.done:
		return load.tools, load.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// loadTools runs one tools/list request and stores its outcome in the cache,
// unless the namespace was invalidated while it ran.
func (s *Switchboard) loadTools(ctx context.Context, ns string, load *toolLoad) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	load.tools, load.err = s.requestTools(ctx, ns)

	s.cacheMu.Lock()
	if s.loads[ns] == load {
		delete(s.loads, ns)
	}
	if s.cacheGen[ns] == load.gen {
		c := cachedTools{tools: load.tools, fetchedAt: time.Now()}
		if load.err != nil {
			c.tools = s.cache[ns].tools
			c.lastErr = load.err.Error()
			c.cause = health.CauseOf(load.err)
		}
		s.cache[ns] = c
	}
	s.cacheMu.Unlock()
	close(load.done)
}

func (s *Switchboard) requestTools(ctx context.Context, ns string) ([]Tool, error) {
	raw, err := s.callUpstream(ctx, ns, "tools/list", json.RawMessage(`{}`))
	if err != nil {
		return nil, err
	}
	var listResp struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		return nil, fmt.Errorf("decode tools/list from %q: %w", ns, err)
	}
	return listResp.Tools, nil
}
