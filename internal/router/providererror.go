package router

import (
	"github.com/maximhq/bifrost/core/schemas"

	"github.com/waygate-ai/waygate/internal/health"
)

// providerError is a failed provider call as reported to the health observer.
type providerError struct {
	message string
	status  int // 0 when the provider did not answer
}

func newProviderError(bErr *schemas.BifrostError) *providerError {
	e := &providerError{message: bErr.GetErrorString()}
	if bErr.StatusCode != nil {
		e.status = *bErr.StatusCode
	}
	return e
}

func (e *providerError) Error() string { return e.message }

// HealthCause implements health.Causer.
func (e *providerError) HealthCause() health.Cause { return health.CauseOfHTTPStatus(e.status) }
