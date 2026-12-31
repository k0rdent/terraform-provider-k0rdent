package provider

import (
	"context"
	"fmt"
	"net/http"
)

func (s *createSubmission) answer(ctx context.Context, a createAnswer) (createEnd, bool) {
	if s.unanswered != nil && !createSucceeded(a) {
		return s.resendRefused(ctx, a)
	}
	switch status := statusOf(a.resp); {
	case a.rejected != nil:
		addWaitError(&s.diags, fmt.Sprintf("Could not %s", s.c.what), a.rejected)
		return s.failed()
	case createSucceeded(a):
		return s.accepted(ctx, a)
	case a.err != nil:
		return s.lostAnswer(ctx, a)
	case status == http.StatusConflict:
		return s.conflict(ctx, a, s.c.lookup(ctx, s.c.key.id))
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return s.gateway(ctx, a, status)
	default:
		if again, stopped := s.resendOnceFreed(ctx, a); again || stopped {
			return createEnd{}, stopped
		}
		if s.c.refused == nil || !s.c.refused(&s.diags, a.resp, a.body) {
			addAPIError(&s.diags, s.c.what, a.resp, a.body, nil)
		}
		return s.failed()
	}
}

func (s *createSubmission) accepted(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	if a.id != "" && a.id != c.key.id {
		c.addNamedAnother(&s.diags, statusOf(a.resp), a.id, a.uid)
		return s.failed()
	}
	// Without both the ID and the UID the answer doesn't say which object it made.
	if a.id == "" || a.uid == "" {
		return s.recoverUnidentifiedReceipt(ctx, a)
	}
	return createEnd{outcome: createDone, made: createdAs{id: c.key.id, uid: a.uid}}, true
}
