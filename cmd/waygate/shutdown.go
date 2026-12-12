package main

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/waygate-ai/waygate/internal/server"
)

// Shutdown timing. Docker's stop grace period on ancillabox is 130 s and the
// new container cannot take :8900 until this process exits, so the gateway is
// down for as long as shutdown takes (waygate-6w3).
const (
	// requestGrace is how long in-flight requests may keep running after the
	// listener closes before they are cancelled.
	requestGrace = 10 * time.Second
	// shutdownLimit bounds the whole shutdown, including the time handlers
	// take to write their final shutdown error after cancellation.
	shutdownLimit = 15 * time.Second
)

// routerStopper is the part of *router.Router that shutdown needs.
type routerStopper interface {
	ShutdownContext(ctx context.Context) error
}

// gracefulShutdown stops the gateway within limit. It closes the listener and
// lets in-flight requests run for grace; then it cancels them with
// server.ErrShuttingDown so streams end with a retryable error, waits for the
// handlers to write it, and stops the router. Calls Bifrost cannot cancel
// (waygate-4ax) do not hold the process past limit.
func gracefulShutdown(srv *http.Server, cancelRequests context.CancelCauseFunc, rt routerStopper, grace, limit time.Duration) error {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	cut := time.AfterFunc(grace, func() { cancelRequests(server.ErrShuttingDown) })
	defer cut.Stop()

	err := srv.Shutdown(ctx)
	cancelRequests(server.ErrShuttingDown)
	if err != nil {
		log.Printf("shutdown: requests still running after %s; exiting anyway", limit)
	}
	if rerr := rt.ShutdownContext(ctx); rerr != nil {
		log.Printf("shutdown: model calls still hold the router; exiting without waiting for them")
	}
	log.Printf("waygate stopped in %s", time.Since(start).Round(time.Millisecond))
	return nil
}
