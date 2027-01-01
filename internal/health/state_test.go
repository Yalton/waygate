package health

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

func TestPresentStateForgetsOldFailures(t *testing.T) {
	tr := NewTracker(config.HealthConfig{}, nil)
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return now }
	fail := errors.New("connection refused")
	status := func() UpstreamStatus { return tr.Snapshot()[0] }
	expect := func(when string, state State, cause Cause, recentFailures int) {
		t.Helper()
		st := status()
		if st.State != state || st.Cause != cause || st.RecentFailures != recentFailures || (st.LastError != "") != (cause != "") {
			t.Fatalf("%s: state %q cause %q recent failures %d error %q; want %q %q %d", when, st.State, st.Cause, st.RecentFailures, st.LastError, state, cause, recentFailures)
		}
	}

	tr.Record("mcp", "x", fail)
	expect("one failure", StateDegraded, CauseDown, 1)
	now = now.Add(recentPeriod + time.Second)
	expect("one old failure", StateUnknown, "", 0)

	for range 3 {
		tr.Record("mcp", "x", fail)
	}
	expect("outage", StateFiring, CauseDown, 3)
	tr.Record("mcp", "x", nil)
	expect("one success after failures", StateDegraded, CauseDown, 3)
	tr.Record("mcp", "x", nil)
	tr.Record("mcp", "x", nil)
	expect("three successes in a row", StateHealthy, "", 3)
	now = now.Add(recentPeriod + time.Second)
	expect("outage long over", StateHealthy, "", 0)
	if st := status(); st.WindowFailures != 4 || st.TotalFailures != 4 {
		t.Fatalf("history was lost: %+v", st)
	}

	for range 3 {
		tr.Record("mcp", "x", fail)
	}
	now = now.Add(time.Hour)
	if st := status(); st.State != StateFiring || st.LastError == "" {
		t.Fatalf("an open alert must stay visible, got %+v", st)
	}
}

func TestCauseOf(t *testing.T) {
	_, parseErr := url.Parse("http://[bad")
	for _, tc := range []struct {
		err  error
		want Cause
	}{
		{nil, ""},
		{errors.New("connection refused"), CauseDown},
		{fmt.Errorf("call: %w", context.DeadlineExceeded), CauseDown},
		{fmt.Errorf("dial: %w", &net.DNSError{IsNotFound: true}), CauseMisconfigured},
		{&net.DNSError{IsTimeout: true}, CauseDown},
		{fmt.Errorf("start: %w", exec.ErrNotFound), CauseMisconfigured},
		{parseErr, CauseMisconfigured},
		{&url.Error{Op: "Post", Err: errors.New(`unsupported protocol scheme "ftp"`)}, CauseMisconfigured},
	} {
		if got := CauseOf(tc.err); got != tc.want {
			t.Errorf("CauseOf(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	for status, want := range map[int]Cause{401: CauseMisconfigured, 404: CauseMisconfigured, 500: CauseErroring, 429: CauseErroring, 503: CauseDown, 0: CauseDown} {
		if got := CauseOfHTTPStatus(status); got != want {
			t.Errorf("CauseOfHTTPStatus(%d) = %q, want %q", status, got, want)
		}
	}
}
