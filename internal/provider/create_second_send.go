package provider

import (
	"errors"
	"net"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// errResendUnchecked stops a second create before it's sent.
var errResendUnchecked = errors.New("cannot resend create without confirming absence. Check ownership and plan again")

// secondCreate is what became of sending a create again.
type secondCreate int

const (
	secondNotTried secondCreate = iota
	secondNotSent
	secondRefused
	secondUnclear
)

func secondCreateOf(unanswered, sendErr error) secondCreate {
	apiErr, answered := errors.AsType[*k0rdent.APIError](sendErr)
	switch {
	case unanswered == nil:
		return secondNotTried
	case errors.Is(sendErr, errResendUnchecked), errors.Is(sendErr, errMissingProof):
		// The check also runs before the transport sends the second create once
		// more. The error has an attempt ID then.
		if attempt, _ := k0rdent.RequestFailureIDs(sendErr); attempt.ID != "" {
			return secondUnclear
		}
		return secondNotSent
	case errors.Is(sendErr, k0rdent.ErrTokenMint), createNeverSent(sendErr):
		return secondNotSent
	case answered && apiErr.StatusCode/100 == 4 && apiErr.StatusCode != http.StatusRequestTimeout && apiErr.LastIncompleteAttempt == 0:
		return secondRefused
	}
	return secondUnclear
}

// said tells how the second create ended.
func (r secondCreate) said(sendErr error) string {
	switch r {
	case secondNotSent:
		return "The provider couldn't send it again: " + sendErrorText(sendErr)
	case secondRefused:
		return "It was sent again, and the platform refused that create: " + sendErrorText(sendErr)
	default:
		return "It was sent again, and the outcome of that create is unclear too: " + sendErrorText(sendErr)
	}
}

// sendErrorText leaves out the platform's next step, which is about a create
// that wasn't sent before.
func sendErrorText(err error) string {
	if busy, ok := errors.AsType[stillBusy](err); ok {
		return sendErrorText(busy.error) + "\n\n" + busy.wait.Error() + errorRequestIDs(busy.wait)
	}
	if apiErr, ok := errors.AsType[*k0rdent.APIError](err); ok {
		return apiErrorDetailGuided(apiErr, false)
	}
	return err.Error()
}

// stillBusy is a refusal that the provider waited out in vain.
type stillBusy struct {
	error
	wait error
}

func (e stillBusy) Unwrap() error { return e.error }

// createNeverSent reports whether err shows that no connection to the platform
// was made, so the create can't have reached it.
func createNeverSent(err error) bool {
	if errors.Is(err, k0rdent.ErrTokenMint) {
		return false // The error is about another request.
	}
	network, ok := errors.AsType[*net.OpError](err)
	return ok && network.Op == "dial"
}
