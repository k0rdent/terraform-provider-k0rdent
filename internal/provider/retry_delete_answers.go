package provider

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"sync"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// deleteAnswers holds each transport answer for one destroy, resends included.
// A gateway or dropped connection can lose the answer, so the delete may have run.
type deleteAnswers struct {
	path string
	wait outageWait
	mu   sync.Mutex
	sent int
	// last is what the latest attempt brought back.
	last string
	// unreachable says that last came from an outage.
	unreachable bool
	// carried is how many deletes had gone out when an outage last paused the
	// destroy. No caller reports their answers.
	carried int
	// accepted counts the answers that took the delete.
	accepted int
	// A refusal can precede a poll of a delete that's already under way.
	polling bool
	lost    []lostDeleteAnswer
	// cutOff is the attempt that the end of the context left without an answer.
	cutOff int
}

type lostDeleteAnswer struct {
	attempt int
	answer  string
}

type deleteAnswersKey struct{}

// kind is the collection that the object's path names, such as "file-stores".
func (a *deleteAnswers) kind() string { return path.Base(path.Dir(a.path)) }

func deleteRequestOrigin(endpoint string) string {
	client, err := k0rdent.NewClient(endpoint, k0rdent.WithHTTPClient(&http.Client{Transport: NewPlatformTransport()}))
	if err != nil {
		return endpoint
	}
	return client.Server
}

// unanswered is how many deletes a gateway or a dropped connection left open.
func (a *deleteAnswers) unanswered() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.lost)
}

func deleteRequestPath(req *http.Request, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return req.URL.EscapedPath(), nil
}

func watchDeleteAnswers(ctx context.Context, targetPath string, wait outageWait) context.Context {
	if seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers); ok {
		if seen.path == "" {
			seen.path = targetPath
		}
		return ctx
	}
	return context.WithValue(ctx, deleteAnswersKey{}, &deleteAnswers{path: targetPath, wait: wait})
}

func noteDeletePoll(ctx context.Context) {
	if seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers); ok {
		seen.mu.Lock()
		defer seen.mu.Unlock()
		seen.polling = true
	}
}

// deleteLeftObject reports whether a failed delete surely left the object: the
// delete had begun, and each request it sent got a refusal. A read that fails
// before the first request sends nothing.
func deleteLeftObject(ctx context.Context) bool {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return false
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	return seen.path != "" && !seen.unreachable && seen.accepted == 0 && len(seen.lost) == 0 && seen.cutOff == 0 && !seen.polling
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
	seen.last, seen.unreachable = "no answer", true
	if err == nil && resp != nil {
		seen.last, seen.unreachable = resp.Status, outageStatus(resp.StatusCode)
	}
	if seen.cutOffWithoutLostAnswer(ctx, err) {
		return
	}
	switch {
	case err == nil && resp != nil && resp.StatusCode/100 == 2:
		seen.accepted++
	case err != nil && gatewayOrDrop(nil, err):
		seen.lost = append(seen.lost, lostDeleteAnswer{seen.sent, err.Error()})
	case err == nil && gatewayOrDrop(resp, nil):
		seen.lost = append(seen.lost, lostDeleteAnswer{seen.sent, resp.Status})
	}
}

// cutOffWithoutLostAnswer records a cutoff and reports whether it ends answer accounting.
// The caller holds the answer ledger's lock.
func (a *deleteAnswers) cutOffWithoutLostAnswer(ctx context.Context, err error) bool {
	if ctx.Err() != nil && err != nil {
		a.cutOff = a.sent
		// Other resources keep their existing cutoff diagnostics.
		operation, _ := k0rdent.OperationIDFromContext(ctx)
		return operation != "deleteCluster"
	}
	return false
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

// deleteReach is how far this destroy's own deletes may have come.
type deleteReach uint8

const (
	deleteUnsent deleteReach = iota
	deleteTurnedDown
	deleteMayHaveRun
)

func deleteReachOf(ctx context.Context) deleteReach {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return deleteUnsent
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	switch {
	case seen.sent == 0:
		return deleteUnsent
	case seen.accepted == 0 && len(seen.lost) == 0 && seen.cutOff == 0:
		return deleteTurnedDown
	}
	return deleteMayHaveRun
}

// maxListedAnswers is as many as one request's own attempts can lose.
const maxListedAnswers = 7

func lostDeleteAnswers(ctx context.Context, callerReportsLast bool) (listed []string, anyLost bool) {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok {
		return nil, false
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	for _, l := range seen.lost {
		if !callerReportsLast || l.attempt != seen.sent || l.attempt <= seen.carried {
			listed = append(listed, l.answer)
		}
	}
	if more := len(listed) - maxListedAnswers; more > 0 {
		listed = append([]string{fmt.Sprintf("%d others", more)}, listed[more:]...)
	}
	return listed, len(seen.lost) > 0
}
