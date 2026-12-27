package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

const maxArchiveBytes = 256 << 20

func readArchive(src io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(src, maxArchiveBytes+1))
	if len(data) > maxArchiveBytes {
		return nil, fmt.Errorf("archive exceeds %d bytes", maxArchiveBytes)
	}
	return data, err
}

func (a auditSystem) downloadArchive(rawURL string) ([]byte, error) {
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return nil, errors.New("archive URL must use HTTPS without user info")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	client := retryablehttp.NewClient()
	client.Logger = nil
	client.RetryMax = 3
	client.RetryWaitMax = 4 * time.Second
	client.CheckRetry = retryArchive
	if a.archiveClient != nil {
		client.HTTPClient = a.archiveClient
	} else {
		client.HTTPClient = &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true,
				TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second,
			},
			Timeout: 2 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" || req.URL.User != nil || len(via) >= 10 {
					return errors.New("invalid archive redirect")
				}
				return nil
			},
		}
		defer client.HTTPClient.CloseIdleConnections()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return readArchive(resp.Body)
}

func retryArchive(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		var timeout net.Error
		return errors.As(err, &timeout) && timeout.Timeout(), nil
	}
	switch resp.StatusCode {
	case 408, 429, 500, 502, 503, 504, 522, 524:
		return true, nil
	}
	return false, nil
}
