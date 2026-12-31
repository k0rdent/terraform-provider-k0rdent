package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// longestOutage is how long a destroy keeps trying without any answer but an
// outage's, so a delete that always fails doesn't hold it for hours.
const longestOutage = 10 * time.Minute

// outage is a run of failed tries with no other answer in between.
type outage struct {
	// began is when the first of them started.
	began  time.Time
	pauses int
	// asks is how many lost answers a cluster's delete may always have, however
	// long the outage. It's zero for a read.
	asks int
}

// owes reports whether the next try goes out whatever the outage's limit says.
// spent says that the run has sat through a full outage. A read then has one more
// request: the DELETE behind it would get its own tries, but can't go out before
// the read has shown the object. A gateway can lose a delete's answer, so that's
// worth another try. The transport already resent a 503, a token request, and the
// deletes of the other kinds.
func (o *outage) owes(seen *deleteAnswers, cause error, spent bool) bool {
	if o.asks == 0 {
		return spent && o.pauses == 0
	}
	var answer *k0rdent.APIError
	if errors.Is(cause, k0rdent.ErrTokenMint) || errors.As(cause, &answer) && answer.StatusCode == http.StatusServiceUnavailable {
		return false
	}
	lost := seen.unanswered()
	if spent {
		// A try that its check stopped sent nothing. Only asks of them count.
		return lost < triesAfterFullOutage && o.pauses+1 < o.asks+lost
	}
	return o.pauses+1 < o.asks && lost < o.asks
}

// outageError reports whether err is a gateway's answer, a 503, or a connection
// that ended before an answer.
func outageError(err error) bool {
	if errors.Is(err, errDeleteTargetGone) || errors.Is(err, errDeleteUnderWay) {
		return false
	}
	var answer *k0rdent.APIError
	if errors.As(err, &answer) && answer.StatusCode != 0 {
		return outageStatus(answer.StatusCode)
	}
	return gatewayOrDrop(nil, err)
}

// outlastReads calls read until the outage it runs into is over, or the
// destroy stops waiting for that. It returns the last answer.
func outlastReads(ctx context.Context, read func() error) error {
	down := outage{began: time.Now()}
	for {
		err := read()
		if !outageError(err) || !down.pause(ctx, err) {
			return err
		}
	}
}

// outlasting makes read wait out an outage.
func outlasting[T any](read func(context.Context) (*T, bool, error)) func(context.Context) (*T, bool, error) {
	return func(ctx context.Context) (body *T, gone bool, err error) {
		err = outlastReads(ctx, func() error {
			var readErr error
			body, gone, readErr = read(ctx)
			return readErr
		})
		return body, gone, err
	}
}

// pause waits before the next try and reports whether there is one. It doubles
// from the poll interval. Half of the time left stays for the next try and its
// answer, so a Retry-After beyond that isn't waited out.
func (o *outage) pause(ctx context.Context, cause error) (again bool) {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return false
	}
	defer func() {
		if !again && !errors.Is(ctx.Err(), context.Canceled) && time.Since(o.began) >= fullOutage {
			seen.wait.full.add()
		}
	}()
	end, bounded := ctx.Deadline()
	spent := seen.wait.full.spent(seen.kind())
	owed := o.owes(seen, cause, spent)
	if ctx.Err() != nil || spent && !owed {
		return false
	}
	pause := o.retryDelay(seen.wait, end, bounded, spent, owed, cause)
	if pause < min(seen.wait.poll, time.Second) {
		return false
	}
	tflog.Info(ctx, "the platform can't be reached, so the destroy waits and tries again",
		map[string]any{"answer": cause.Error(), "pause": pause.String()})
	if sleepOrCancel(ctx, pause) != nil {
		return false
	}
	o.pauses++
	seen.mu.Lock()
	seen.carried = seen.sent
	seen.mu.Unlock()
	return true
}

func (o *outage) retryDelay(wait outageWait, end time.Time, bounded, spent, owed bool, cause error) time.Duration {
	limit := cmp.Or(wait.limit, longestOutage)
	if !bounded {
		// A webhook subscription has no delete timeout, so it gets the time
		// that one request gets.
		limit = min(limit, defaultRetryBudget)
	}
	if full := o.began.Add(limit); !bounded || !owed && full.Before(end) {
		end = full
	}
	half := time.Until(end) / 2
	pause := doubledUpTo(wait.poll, o.pauses, longestOutagePause)
	if spent {
		pause = pauseAfterFullOutage
	}
	// A little spread keeps the deletes of one destroy from arriving together.
	pause = min(pause+fullJitter(pause/5), half)
	if after := outageRetryAfter(cause); after <= half {
		pause = max(pause, after)
	}
	return pause
}

func outageRetryAfter(cause error) time.Duration {
	var answer *k0rdent.APIError
	if !errors.As(cause, &answer) {
		return 0
	}
	after, _ := retryAfter(answer.Header, time.Now())
	return after
}

// outageSummary says how often an unanswered delete went out, and what came back
// last. It's empty unless the destroy waited for an outage and that outage ended it.
func outageSummary(ctx context.Context, kind string) string {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return ""
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if seen.carried == 0 || seen.sent < 2 || seen.accepted > 0 || !seen.unreachable {
		return ""
	}
	return fmt.Sprintf("The delete was sent %d times, and the last answer was `%s`. "+
		"The next run checks the %s first and goes on from there. ", seen.sent, seen.last, kind)
}

// managedDelete is checkedDelete for a destroy that a gateway outage doesn't end.
// The DELETE goes out again, behind the same check, until longestOutage or the delete's time is over.
func managedDelete[T k0rdent.HTTPResulter](ctx context.Context, send func(context.Context) (T, error)) (T, error) {
	down := outage{began: time.Now(), asks: maxDeleteAsks}
	var lost func() (T, error)
	for {
		got, err := checkedDelete(ctx, send)
		if lost != nil && errors.Is(err, errMissingProof) {
			reportsLastAnswer(ctx)
			return lost()
		}
		answer := err
		if answer == nil {
			answer = k0rdent.CheckResponse(got.HTTPResult())
		}
		if !outageError(answer) {
			if seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers); ok && err == nil {
				seen.wait.full.answer(seen.kind())
			}
			return got, err
		}
		if !down.pause(ctx, answer) {
			return got, err
		}
		lost = func() (T, error) { return got, err }
	}
}

// reportsLastAnswer hands the last answer back to the caller, for a destroy that
// can't prove any more that the object is the one its lost delete went to. The
// advice to import it would contradict the advice to run the command again.
func reportsLastAnswer(ctx context.Context) {
	if seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers); ok {
		seen.mu.Lock()
		defer seen.mu.Unlock()
		seen.carried = min(seen.carried, seen.sent-1)
	}
}

func (c waitConfig) outage() outageWait {
	return outageWait{poll: c.pollInterval(), limit: c.OutageLimit, full: cmp.Or(c.Outages, new(fullOutages))}
}
