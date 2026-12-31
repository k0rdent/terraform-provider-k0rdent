package provider

import (
	"context"
	"net/http"
	"sync"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// deleteAnswers holds each transport answer for one destroy, resends included.
// A gateway or dropped connection can lose the answer, so the delete may have run.
type deleteAnswers struct {
	path string
	mu   sync.Mutex
	sent int
	lost []lostDeleteAnswer
	// cutOff is the attempt that the end of the context left without an answer.
	cutOff int
}

type lostDeleteAnswer struct {
	attempt int
	answer  string
}

type deleteAnswersKey struct{}

func deleteRequestOrigin(endpoint string) string {
	client, err := k0rdent.NewClient(endpoint, k0rdent.WithHTTPClient(&http.Client{Transport: NewPlatformTransport()}))
	if err != nil {
		return endpoint
	}
	return client.Server
}

func deleteRequestPath(req *http.Request, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return req.URL.EscapedPath(), nil
}

func watchDeleteAnswers(ctx context.Context, targetPath string) context.Context {
	if _, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers); ok {
		return ctx
	}
	return context.WithValue(ctx, deleteAnswersKey{}, &deleteAnswers{path: targetPath})
}

func noteDeleteAnswer(ctx context.Context, req *http.Request, resp *http.Response, err error) {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return
	}
	if req.Method != http.MethodDelete || req.URL.EscapedPath() != seen.path {
		return
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	seen.sent++
	if ctx.Err() != nil && err != nil {
		seen.cutOff = seen.sent
		// Other resources keep their existing cutoff diagnostics.
		operation, _ := k0rdent.OperationIDFromContext(ctx)
		if operation != "deleteCluster" {
			return
		}
	}
	switch {
	case err != nil && gatewayOrDrop(nil, err):
		seen.lost = append(seen.lost, lostDeleteAnswer{seen.sent, err.Error()})
	case err == nil && gatewayOrDrop(resp, nil):
		seen.lost = append(seen.lost, lostDeleteAnswer{seen.sent, resp.Status})
	}
}

// deleteCutOff reports whether the last delete got no answer because the time
// ran out or the run was stopped.
func deleteCutOff(ctx context.Context) bool {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return false
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	return seen.cutOff != 0 && seen.cutOff == seen.sent
}

func lostDeleteAnswers(ctx context.Context, callerReportsLast bool) (listed []string, anyLost bool) {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return nil, false
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	for _, l := range seen.lost {
		if !callerReportsLast || l.attempt != seen.sent {
			listed = append(listed, l.answer)
		}
	}
	return listed, len(seen.lost) > 0
}
