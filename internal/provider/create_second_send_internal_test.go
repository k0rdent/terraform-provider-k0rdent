package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The error for a create that stayed unseen says whether a second one was sent
// and whether the platform refused it.
func TestTheUnseenCreateErrorSaysWhatBecameOfTheSecondSend(t *testing.T) {
	const (
		oneOfThem = "may still have accepted one of them"
		firstOnly = "may still have accepted the first"
	)
	lost := createAnswer{err: errors.New("connection reset")}
	for name, tc := range map[string]struct {
		first, second createAnswer
		// readFails makes the read before the second send fail, so it isn't sent.
		readFails bool
		sent      int
		says      []string
		never     []string
	}{
		"both answered 200 without an ID": {first: submissionAnswer(200, "{}"), second: submissionAnswer(200, "{}"), sent: 2,
			says: []string{"sent the create more than once"}, never: []string{"did not send another create"}},
		"the second lost its ID after a 201": {first: lost, second: submissionAnswer(201, "{}"), sent: 2,
			says: []string{"sent the create more than once", "connection reset"}, never: []string{"did not send another create"}},
		"stopped before the second": {first: lost, readFails: true, sent: 1,
			says: []string{"couldn't send it again", firstOnly}, never: []string{oneOfThem}},
		"stopped before the transport sent the second again": {first: lost, sent: 2,
			second: createAnswer{err: k0rdent.WithRequestFailure(errResendUnchecked, k0rdent.RequestAttempt{ID: "op", Number: 2}, "")},
			says:   []string{"It was sent again", oneOfThem}, never: []string{"couldn't send it again", firstOnly}},
		"no connection for the second": {first: lost, second: createAnswer{err: errNoConnection}, sent: 1 + createAttempts,
			says: []string{"couldn't send it again", firstOnly}, never: []string{oneOfThem}},
		"no token for the second": {first: lost, second: createAnswer{err: errors.Join(k0rdent.ErrTokenMint, errNoConnection)}, sent: 2,
			says: []string{"couldn't send it again", firstOnly}, never: []string{oneOfThem}},
		"refused": {first: lost, second: submissionAnswer(422, `{"error":{"code":422,"message":"no servers"}}`), sent: 2,
			says: []string{"the platform refused that create", "no servers", firstOnly}, never: []string{oneOfThem}},
		"refused after an attempt without an answer": {first: lost, sent: 2,
			second: createAnswer{err: &k0rdent.APIError{StatusCode: http.StatusUnprocessableEntity, Status: "422", LastIncompleteAttempt: 1}},
			says:   []string{oneOfThem}, never: []string{"refused that create"}},
		"lost again": {first: lost, second: lost, sent: 2, says: []string{oneOfThem}},
		"a 500":      {first: lost, second: submissionAnswer(500, `{"error":{"code":500,"message":"oops"}}`), sent: 2, says: []string{oneOfThem}},
	} {
		t.Run(name, func(t *testing.T) {
			c, sends, _ := submissionCreate(createAnswer{}, createLookup{})
			c.sleep = func(context.Context, time.Duration) error { return nil }
			sending := false
			c.lookup = func(context.Context, string) createLookup {
				if sending && tc.readFails {
					return createLookup{err: errors.New("403")}
				}
				return createLookup{}
			}
			c.send = func(ctx context.Context) createAnswer {
				sending = true
				defer func() { sending = false }()
				a, err := managedWrite(ctx, func(context.Context) (createAnswer, error) {
					*sends++
					if *sends == 1 {
						return tc.first, nil
					}
					return tc.second, nil
				})
				if err != nil {
					return createAnswer{err: err}
				}
				return a
			}
			outcome, made, diags := c.run(t.Context())
			text := diagText(diags)
			if outcome != createFailed || made != (createdAs{}) || *sends != tc.sent {
				t.Errorf("outcome %v, made %+v, %d sends, want a failure after %d:\n%s", outcome, made, *sends, tc.sent, text)
			}
			for _, want := range tc.says {
				if !strings.Contains(text, want) {
					t.Errorf("the error doesn't say %q:\n%s", want, text)
				}
			}
			for _, lie := range tc.never {
				if strings.Contains(text, lie) {
					t.Errorf("the error says %q:\n%s", lie, text)
				}
			}
		})
	}
}
