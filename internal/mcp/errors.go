package mcp

import (
	"errors"
	"fmt"

	"github.com/waygate-ai/waygate/internal/health"
)

// JSON-RPC error codes that reject the request itself.
const (
	codeInvalidRequest   = -32600
	codeMethodNotFound   = -32601
	codeInvalidParams    = -32602
	codeResourceNotFound = -32002
)

// rpcError is a JSON-RPC error answered by an upstream.
type rpcError struct {
	source  string // e.g. `mcp upstream "docs"`
	code    int
	message string
	local   bool
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("%s rpc error %d: %s", e.source, e.code, e.message)
}

// HealthCause implements health.Causer.
func (e *rpcError) HealthCause() health.Cause {
	switch {
	case e.local:
		return health.CauseDown
	case e.code == codeMethodNotFound:
		return health.CauseMisconfigured
	default:
		return health.CauseErroring
	}
}

// httpStatusError is an HTTP error status answered by an upstream.
type httpStatusError struct {
	namespace string
	status    int
	body      string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("mcp upstream %q http %d: %s", e.namespace, e.status, e.body)
}

// HealthCause implements health.Causer.
func (e *httpStatusError) HealthCause() health.Cause { return health.CauseOfHTTPStatus(e.status) }

// refusedRequest reports whether err is a working upstream turning down one
// request: a caller's unknown tool or bad arguments, or an optional list the
// server does not offer. That says nothing bad about the upstream's health.
func refusedRequest(method string, err error) bool {
	var e *rpcError
	if !errors.As(err, &e) || e.local {
		return false
	}
	switch method {
	case "tools/call", "resources/read", "prompts/get":
		switch e.code {
		case codeInvalidRequest, codeMethodNotFound, codeInvalidParams, codeResourceNotFound:
			return true
		}
	case "resources/list", "prompts/list":
		return e.code == codeMethodNotFound
	}
	return false
}
