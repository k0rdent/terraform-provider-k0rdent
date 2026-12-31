package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// createVisibilityWindow is how long a create that may have been accepted is
// looked for. A read can lag the create, and one that finds nothing doesn't
// show that nothing was made. Unit tests shorten it.
var createVisibilityWindow = time.Minute

// createSucceeded reports whether the platform answered a create with success,
// whether or not the rest of the answer could be read.
func createSucceeded(a createAnswer) bool {
	if a.admitted || statusOf(a.resp)/100 == 2 {
		return true
	}
	// If reading the body failed, the SDK preserves the status on the error.
	apiErr, ok := errors.AsType[*k0rdent.APIError](a.err)
	return ok && apiErr.StatusCode/100 == 2
}

// createAdmitted reports whether the platform answered 201, so it made the
// object. Another success without an ID can come from something in between.
func createAdmitted(a createAnswer) bool {
	apiErr, ok := errors.AsType[*k0rdent.APIError](a.err)
	return a.admitted || statusOf(a.resp) == http.StatusCreated || ok && apiErr.StatusCode == http.StatusCreated
}

// awaitVisible reads the create's ID until something is there, a read fails,
// or createVisibilityWindow is over. The first read comes at once.
func (s *createSubmission) awaitVisible(ctx context.Context) createLookup {
	c := s.c
	pause := min(time.Second, c.retryWait.pollInterval())
	start := time.Now()
	for waited := time.Duration(0); ; waited += pause {
		l := c.lookup(ctx, c.key.id)
		if waited > 0 && l.failed() && ctx.Err() != nil {
			return createLookup{} // The time ran out. The last read that ended found nothing.
		}
		if !l.absent() || max(waited, time.Since(start)) >= createVisibilityWindow || c.idle(ctx, pause) != nil {
			return l
		}
		tflog.Debug(ctx, "the create may have been accepted and its id reads as absent, so reading it again",
			map[string]any{"id": c.key.id})
	}
}

func (c convergingCreate) idle(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return sleepOrCancel(ctx, d)
}

// unconfirmed reports a create whose outcome stayed unknown. sendErr is what
// the last send ended with, and l the last read, nil if none was made.
func (s *createSubmission) unconfirmed(sendErr error, l *createLookup) (createEnd, bool) {
	s.unclear = sendErr
	s.c.addUnconfirmed(&s.diags, s.unanswered, sendErr, l)
	return s.failed()
}
