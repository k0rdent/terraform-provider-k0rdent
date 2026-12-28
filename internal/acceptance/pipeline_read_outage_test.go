package acceptance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// readOutageLimit caps consecutive failed reads when there's no deadline. With
// a deadline, reads can retry until it expires.
const readOutageLimit = 24

// harnessCallLimit is for one request, with room for a full minute of token
// throttling. A read goes again after that, until its own deadline.
const harnessCallLimit = 3 * time.Minute

// readContext uses the operation timeout so the test can tolerate a platform
// outage for the full duration of the operation.
func (p *pipelineRun) readContext() (context.Context, context.CancelFunc) {
	p.t.Helper()
	return context.WithDeadline(context.Background(), pipelineDeadline(p.t))
}

// readOutage counts the reads in a row that got no usable answer.
type readOutage struct {
	misses int
	logf   func(string, ...any)
	sleep  func(time.Duration)
}

// ride waits before retrying a read that failed with err. It returns an error
// if err doesn't indicate an outage or the outage has lasted too long.
func (o *readOutage) ride(ctx context.Context, read string, err error) error {
	if !passingOutage(err) {
		return err
	}
	return o.retry(ctx, read, err)
}

func (o *readOutage) retry(ctx context.Context, read string, err error) error {
	o.misses++
	if ctx.Err() != nil {
		return fmt.Errorf("%s: time ran out after %d reads in a row without an answer, the last: %w", read, o.misses, err)
	}
	deadline, bounded := ctx.Deadline()
	if !bounded && o.misses >= readOutageLimit {
		return fmt.Errorf("%s: the outage outlasted %d reads in a row, the last: %w", read, o.misses, err)
	}
	pause := 20 * time.Millisecond
	if realAPI {
		pause = 5 * time.Second
	}
	if o.logf != nil && (o.misses <= readOutageLimit || o.misses%readOutageLimit == 0) {
		limit := fmt.Sprintf("at most %d", readOutageLimit)
		if bounded {
			limit = "until " + deadline.Format(time.TimeOnly)
		}
		o.logf("%s got no answer (%d in a row, %s), reading again in %s: %v", read, o.misses, limit, pause, err)
	}
	if o.sleep != nil {
		o.sleep(pause)
		return nil
	}
	select {
	case <-ctx.Done():
	case <-time.After(pause):
	}
	return nil
}

// passingOutage reports whether a rate limit, gateway error, unavailable
// service, or network failure left the object's state unknown.
func passingOutage(err error) bool {
	var answer *unexpectedAnswer
	if errors.As(err, &answer) {
		return slices.Contains([]int{http.StatusTooManyRequests, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout}, answer.status)
	}
	var dropped *droppedBody
	var transport *url.Error
	return errors.As(err, &dropped) || errors.As(err, &transport)
}

type droppedBody struct{ error }

func (e *droppedBody) Unwrap() error { return e.error }

type unexpectedAnswer struct {
	request string
	status  int
	want    []int
	body    []byte
}

func (e *unexpectedAnswer) Error() string {
	return fmt.Sprintf("%s answered HTTP %d, want %v: %s", e.request, e.status, e.want, cmp.Or(string(e.body), "no body shown"))
}
