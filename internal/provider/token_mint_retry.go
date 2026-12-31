package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// mintAttemptTimeout bounds one token request. Every operation waits on the same
// request, so one that never answers would otherwise hold them all until their deadlines.
const mintAttemptTimeout = 30 * time.Second

var (
	errMintTimeout    = errors.New("the token endpoint didn't answer within " + mintAttemptTimeout.String())
	errMintUnreadable = errors.New("the token endpoint's 200 answer wasn't complete JSON")
)

const planSignInLimit = 6 * time.Minute

type planSignInKey struct{}

// The plan lookups for one configured provider share the time spent trying to
// sign in. A completed token answer starts a new budget for later renewals.
type planSignInBudget struct{ spent atomic.Int64 }

var errPlanSignInLimit = errors.New("the plan ran out of time to get an access token")

type mintBody struct {
	io.Closer
	reader   *bytes.Reader
	err      error
	complete bool
}

func newMintBody(body io.Closer, raw []byte, err error) *mintBody {
	return &mintBody{Closer: body, reader: bytes.NewReader(raw), err: err, complete: json.Valid(raw)}
}

// Read returns the buffered body, then the error that ended the original read.
func (b *mintBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err == io.EOF && b.err != nil {
		return n, b.err
	}
	return n, err
}

// unreadableMint returns why a 200 to a token request can't be decoded. Its
// error never quotes the body, which can hold part of a token.
func unreadableMint(resp *http.Response) error {
	if resp == nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	body, ok := resp.Body.(*mintBody)
	switch {
	case !ok:
		return nil
	case body.err != nil:
		return body.err
	case !body.complete:
		return errMintUnreadable
	}
	return nil
}
