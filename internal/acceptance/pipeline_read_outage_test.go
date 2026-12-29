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

// A case can poll a real API for hours, so a gateway restart is ridden out for
// about two minutes. The fake is local and gets the same number of tries.
const readOutageLimit = 24

// readOutage counts the reads in a row that got no usable answer.
type readOutage struct {
	misses int
	logf   func(string, ...any)
	sleep  func(time.Duration)
}

// ride waits before a read is sent again after err. It returns the error to
// stop on when err isn't an outage, or when the outage has lasted too long.
func (o *readOutage) ride(ctx context.Context, read string, err error) error {
	if !passingOutage(err) {
		return err
	}
	o.misses++
	if ctx.Err() != nil {
		return fmt.Errorf("%s: time ran out after %d reads in a row without an answer, the last: %w", read, o.misses, err)
	}
	if o.misses >= readOutageLimit {
		return fmt.Errorf("%s: the outage outlasted %d reads in a row, the last: %w", read, o.misses, err)
	}
	pause := 20 * time.Millisecond
	if realAPI {
		pause = 5 * time.Second
	}
	if o.logf != nil {
		o.logf("%s got no answer (%d of at most %d in a row), reading again in %s: %v", read, o.misses, readOutageLimit, pause, err)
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

// passingOutage is whether err says the gateway or the network failed, and
// nothing about the object that was read.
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
