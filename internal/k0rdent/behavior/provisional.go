package behavior

import (
	"net/http"
	"time"
)

// ProvisionalFailureWindow is the default time allowed for a lifecycle failure to clear.
const ProvisionalFailureWindow = 2 * time.Minute

// ProvisionalFailure tracks how long consecutive reads have reported a provisional failure.
type ProvisionalFailure struct {
	since time.Time
}

// Age records a read and ages a provisional failure from the first failing
// read or an earlier reported failure time. A healthy read resets the clock.
func (p *ProvisionalFailure) Age(failing bool, reported time.Time) time.Duration {
	if !failing {
		p.since = time.Time{}
		return 0
	}
	if p.since.IsZero() {
		p.since = time.Now()
	}
	if !reported.IsZero() && reported.Before(p.since) {
		p.since = reported
	}
	return time.Since(p.since)
}

// LocalFailureTime uses the response Date to age a failure independently of
// clock skew. It returns zero if either timestamp is unavailable.
func LocalFailureTime(completed time.Time, resp *http.Response) time.Time {
	if completed.IsZero() || resp == nil {
		return time.Time{}
	}
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return time.Time{}
	}
	return time.Now().Add(completed.Sub(date))
}
