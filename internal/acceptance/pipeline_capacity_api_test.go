package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

type capacityAPI struct {
	endpoint string
	client   *http.Client
	token    func(context.Context) (string, error)
	now      func() time.Time
}

func (a capacityAPI) request(ctx context.Context, deadline time.Time, method, path string, payload any, expected ...int) ([]byte, error) {
	remaining := deadline.Sub(a.now())
	if remaining <= 0 {
		return nil, fmt.Errorf("%s %s: deadline expired before minting: %w", method, path, context.DeadlineExceeded)
	}
	bounded, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	token, err := a.token(bounded)
	if err != nil {
		return nil, fmt.Errorf("%s %s: minting authorization: %w", method, path, err)
	}
	return a.dispatch(bounded, deadline, method, path, token, payload, expected)
}

func (a capacityAPI) dispatch(ctx context.Context, deadline time.Time, method, path, token string, payload any, expected []int) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	remaining := deadline.Sub(a.now())
	if remaining <= 0 {
		return nil, fmt.Errorf("%s %s: deadline expired after minting: %w", method, path, context.DeadlineExceeded)
	}
	bounded, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	req, err := http.NewRequestWithContext(bounded, method, a.endpoint+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return a.send(req, expected)
}

func (a capacityAPI) send(req *http.Request, expected []int) ([]byte, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if !slices.Contains(expected, resp.StatusCode) {
		raw, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			raw = nil // The status still decides.
		}
		return nil, &unexpectedAnswer{request: req.Method + " " + req.URL.Path, status: resp.StatusCode, want: expected, body: raw}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &droppedBody{err}
	}
	return raw, nil
}
