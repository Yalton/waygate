package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var headerNameRe = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// checkCallerHeader refuses a caller_header that could not be sent, or that
// would replace a header the connection itself needs.
func (m MCPServerConfig) checkCallerHeader() error {
	h := m.CallerHeader
	if h == "" {
		return nil
	}
	if m.Transport != "http" {
		return errors.New("caller_header needs the http transport")
	}
	if !headerNameRe.MatchString(h) {
		return fmt.Errorf("caller_header %q is not a valid HTTP header name", h)
	}
	switch strings.ToLower(h) {
	case "authorization", "accept", "content-type", "content-length", "host", "connection", "transfer-encoding", "mcp-session-id":
		return fmt.Errorf("caller_header may not be %s", h)
	}
	for name := range m.Headers {
		if strings.EqualFold(name, h) {
			return fmt.Errorf("caller_header %s is also set in headers", h)
		}
	}
	return nil
}
