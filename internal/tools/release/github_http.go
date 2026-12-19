package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/hashicorp/go-retryablehttp"
)

func (g githubREST) pages(endpoint string) ([]byte, error) {
	var out bytes.Buffer
	for page := 0; endpoint != ""; page++ {
		if page >= 1000 {
			return nil, errors.New("GitHub response exceeded 1000 pages")
		}
		raw, header, err := g.request(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		const maxPagesBytes = 64 << 20
		if out.Len()+len(raw)+1 > maxPagesBytes {
			return nil, errors.New("GitHub paginated response exceeded 64 MiB")
		}
		out.Write(raw)
		out.WriteByte('\n')
		endpoint = githubNextPage(header)
	}
	return out.Bytes(), nil
}

func githubNextPage(header http.Header) string {
	for _, link := range strings.Split(strings.Join(header.Values("Link"), ","), ",") {
		if strings.Contains(link, `rel="next"`) {
			address, _, _ := strings.Cut(strings.TrimSpace(link), ";")
			return strings.Trim(address, "<>")
		}
	}
	return ""
}

func sameGitHubOrigin(endpoint *url.URL, base url.URL) bool {
	return endpoint.Scheme == base.Scheme && endpoint.Host == base.Host &&
		endpoint.User == nil && strings.HasPrefix(endpoint.Path, base.Path+"repos/") && !hasDotSegment(endpoint.Path)
}

// hasDotSegment reports a "." or ".." path segment, which a server resolves
// out of the repos/ prefix. url.Parse has decoded %2e, so this also catches
// percent-encoded dot segments.
func hasDotSegment(path string) bool {
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

func (g githubREST) request(method, address string, body any) ([]byte, http.Header, error) {
	endpoint, err := url.Parse(address)
	if err != nil || !sameGitHubOrigin(endpoint, g.base) {
		return nil, nil, errors.New("invalid GitHub repository API URL")
	}
	var payload []byte
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
	}
	req, err := retryablehttp.NewRequestWithContext(context.Background(), method, endpoint.String(), payload)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token := g.token(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &retryablehttp.Client{
		HTTPClient: g.client, ErrorHandler: retryablehttp.PassthroughErrorHandler,
		CheckRetry: func(context.Context, *http.Response, error) (bool, error) { return false, nil },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	const maxResponse = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > maxResponse {
		return nil, nil, errors.New("GitHub response exceeded 16 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var response struct{ Message string }
		if err := json.Unmarshal(raw, &response); err == nil && response.Message != "" {
			return nil, nil, fmt.Errorf("GitHub HTTP %s: %s", resp.Status, response.Message)
		}
		return nil, nil, fmt.Errorf("GitHub HTTP %s", resp.Status)
	}
	return raw, resp.Header, nil
}
