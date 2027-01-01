package health

import (
	"crypto/tls"
	"errors"
	"io/fs"
	"net"
	"net/url"
	"os/exec"
	"strings"
)

// Cause says what kind of trouble a failed call points to, so an operator can
// tell a server that is down from one Waygate is set up wrongly for.
type Cause string

const (
	// CauseDown: the upstream could not be reached or did not answer in time.
	CauseDown Cause = "down"
	// CauseMisconfigured: retrying will not help until the configuration
	// (address, path, command, token) is changed.
	CauseMisconfigured Cause = "misconfigured"
	// CauseErroring: the upstream answered, but with an error of its own.
	CauseErroring Cause = "erroring"
)

// Causer is implemented by errors that know their own Cause.
type Causer interface{ HealthCause() Cause }

// CauseOf classifies err. An error that is not recognised counts as down.
func CauseOf(err error) Cause {
	if err == nil {
		return ""
	}
	var c Causer
	if errors.As(err, &c) {
		return c.HealthCause()
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return CauseMisconfigured
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return CauseMisconfigured
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return CauseMisconfigured
	}
	var u *url.Error
	if errors.As(err, &u) && (u.Op == "parse" || strings.Contains(u.Err.Error(), "unsupported protocol scheme")) {
		return CauseMisconfigured
	}
	return CauseDown
}

// CauseOfHTTPStatus classifies an HTTP error status from an upstream.
func CauseOfHTTPStatus(status int) Cause {
	switch status {
	case 401, 403, 404, 405, 410:
		return CauseMisconfigured
	case 0, 502, 503, 504:
		return CauseDown
	default:
		return CauseErroring
	}
}
