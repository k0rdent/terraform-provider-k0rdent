package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
)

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

// retryUnreadableMint waits to repeat a token request whose 200 can't be
// decoded. Without a retry left, the caller gets the answer to report.
func (t rateLimitTransport) retryUnreadableMint(ctx context.Context, req *http.Request, resp *http.Response, cause error, attempt int) (bool, error) {
	if !t.mayResend(req, attempt) {
		return false, nil
	}
	wait := t.jitter(t.backoff(attempt))
	if t.stopsAtDeadline(ctx, wait) {
		return false, nil
	}
	_ = resp.Body.Close()
	return true, t.sleepAfterDrop(ctx, req, cause, wait)
}
