package acceptance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// clusterAnswer records the cluster information the client received in one
// response.
type clusterAnswer struct {
	row        int // of the request in the recorder
	path       string
	uid, state string // from a read that found a cluster
	gone       bool   // the platform itself answered 404
	retryAfter time.Duration
}

// recordClusterAnswer records the response to a request for one cluster. Only a
// service 404 can confirm absence. A gateway 404 leaves the cluster's status
// unknown.
func (r *pipelineRecorder) recordClusterAnswer(resp *http.Response, index int) error {
	path := strings.TrimSuffix(r.rows[index].path, "/cancel")
	if _, id, found := strings.Cut(path, "/compute/clusters/"); !found || id == "" || strings.Contains(id, "/") {
		return nil
	}
	answer := clusterAnswer{row: index, path: path}
	if delay, ok := behavior.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
		answer.retryAfter = delay
	}
	method := resp.Request.Method
	ownPath := r.rows[index].path == path
	read := ownPath && method == http.MethodGet && resp.StatusCode == http.StatusOK
	if read || ownPath && (method == http.MethodGet || method == http.MethodDelete) && resp.StatusCode == http.StatusNotFound {
		raw, err := readPipelineResponseBody(resp)
		if err != nil {
			return err
		}
		if read {
			var row pipelineCluster
			if json.Unmarshal(raw, &row) == nil {
				answer.uid, answer.state = row.UID, row.State
			}
		} else if refusal, ok := errors.AsType[*k0rdent.APIError](k0rdent.CheckResponse(resp, raw)); ok {
			answer.gone = refusal.IsServiceNotFound()
		}
	}
	r.answers = append(r.answers, answer)
	return nil
}

// answersBetween returns the answers about the cluster at path to the requests from
// row start up to row end.
func (r *pipelineRecorder) answersBetween(path string, start, end int) []clusterAnswer {
	r.mu.Lock()
	defer r.mu.Unlock()
	var answers []clusterAnswer
	for _, answer := range r.answers {
		if answer.path == path && answer.row >= start && answer.row < end {
			answers = append(answers, answer)
		}
	}
	return answers
}

// destroyTrace is what a destroy sent, and what it was told about the cluster.
// Rows count from its first request.
type destroyTrace struct {
	rows    []pipelineRequest
	answers []clusterAnswer
}

func (r *pipelineRecorder) traceSince(path string, start int) destroyTrace {
	rows := r.snapshot()
	answers := r.answersBetween(path, start, len(rows))
	for i := range answers {
		answers[i].row -= start
	}
	return destroyTrace{rows: rows[start:], answers: answers}
}

// provesGone requires the last definitive response to be a platform 404 or show
// a different UID. If the trace includes a DELETE, only responses from the last
// DELETE onward count.
func (d destroyTrace) provesGone(path, uid string) error {
	from := -1
	for i, row := range slices.Backward(d.rows) {
		if row.method == http.MethodDelete && row.path == path {
			from = i
			break
		}
	}
	for _, answer := range slices.Backward(d.answers) {
		if answer.row < from {
			break
		}
		switch {
		case answer.gone || answer.uid != "" && !strings.EqualFold(answer.uid, uid):
			return nil
		case answer.uid != "":
			return fmt.Errorf("its last answer showed UID %s %s, want a 404 or another UID", uid, answer.state)
		}
	}
	const noAnswer = "it got no answer that says whether the cluster is there"
	if from >= 0 {
		return errors.New(noAnswer + " from its last DELETE on")
	}
	return errors.New(noAnswer)
}

// confirmDestroyed checks a successful apply starting at start. Its own request
// log must show that the provider waited for the cluster to disappear.
func (p *pipelineRun) confirmDestroyed(uid string, start int) {
	p.t.Helper()
	observation, err := p.checkDestroyed(uid, start)
	if err != nil {
		p.t.Fatal(err)
	}
	if observation != "" {
		p.t.Log(observation)
	}
}

// checkDestroyed also reads the cluster once more. The platform can still answer
// that read with an older copy, so it only reports a contradiction.
func (p *pipelineRun) checkDestroyed(uid string, start int) (string, error) {
	p.t.Helper()
	proof := p.recorder.traceSince(p.path, start).provesGone(p.path, uid)
	seen, there := p.lookOnceMore(uid)
	if proof != nil {
		return "", fmt.Errorf("the destroy of %s returned success before it saw the cluster gone: %w. The test's own read right after it %s",
			describeCluster(p.path, uid), proof, seen)
	}
	if there {
		return fmt.Sprintf("platform observation, not a provider fault: the destroy of %s saw the cluster gone, and the test's own read right after it %s",
			describeCluster(p.path, uid), seen), nil
	}
	return "", nil
}

// lookOnceMore says what one read shows, and whether that's the cluster with uid.
func (p *pipelineRun) lookOnceMore(uid string) (string, bool) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harnessCallLimit)
	defer cancel()
	row, err := p.readUntilDeadline(ctx)
	switch {
	case err != nil:
		return fmt.Sprintf("failed: %v", err), false
	case row == nil:
		return "answered 404", false
	}
	return fmt.Sprintf("showed UID %s %s", row.UID, row.State), strings.EqualFold(row.UID, uid)
}

// describeCluster names a cluster so that somebody can find it on the platform.
func describeCluster(path, uid string) string {
	parts := strings.Split(path, "/")
	if len(parts) != 9 || parts[2] != "regions" || parts[4] != "projects" {
		return fmt.Sprintf("%s (UID %s)", path, uid)
	}
	return fmt.Sprintf("%s (UID %s, project %s, region %s)", parts[8], uid, parts[5], parts[3])
}

const pipelineNotFound = `{"error":{"code":404,"reason":"NOT_FOUND","message":"no such cluster"}}`

// answerCluster answers a read with the cluster in state, or with the platform's
// 404 if state is empty.
func answerCluster(t *testing.T, w http.ResponseWriter, uid, state string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	body := pipelineNotFound
	if state == "" {
		w.WriteHeader(http.StatusNotFound)
	} else {
		body = fmt.Sprintf(`{"uid":%q,"state":%q}`, uid, state)
	}
	if _, err := fmt.Fprint(w, body); err != nil {
		t.Error(err)
	}
}

func TestDestroySuccessNeedsProofFromTheApply(t *testing.T) {
	t.Parallel()
	const held, other = "held-uid", "other-uid"
	type answer struct {
		uid, state string
		method     string
		status     int
		gateway    bool // a 404 that isn't the platform's
	}
	gone := answer{}
	deleted := answer{method: http.MethodDelete, status: http.StatusNoContent}
	for _, tc := range []struct {
		name            string
		apply           []answer
		after           answer
		interceptDelete bool
		wantErr, wantO  string
	}{
		{name: "gone", apply: []answer{{uid: held, state: "active"}, {uid: held, state: "deleting"}, gone}, after: gone},
		{name: "another UID", apply: []answer{{uid: held, state: "deleting"}, {uid: other, state: "active"}}, after: answer{uid: other, state: "active"}},
		{name: "a stale read afterwards", apply: []answer{{uid: held, state: "deleting"}, gone}, after: answer{uid: held, state: "deleting"},
			wantO: "one (UID held-uid, project demo, region east) saw the cluster gone, and the test's own read right after it showed UID held-uid deleting"},
		{name: "a tombstone afterwards", apply: []answer{gone}, after: answer{uid: held, state: "deleted"}, wantO: "platform observation"},
		{name: "left while deleting", apply: []answer{{uid: held, state: "active"}, {uid: held, state: "deleting"}}, after: gone,
			wantErr: "its last answer showed UID held-uid deleting"},
		{name: "left at the tombstone", apply: []answer{{uid: held, state: "deleted"}}, after: gone, wantErr: "its last answer showed UID held-uid deleted"},
		{name: "never asked", after: gone, wantErr: "it got no answer that says whether the cluster is there"},
		{name: "only a gateway's 404", apply: []answer{{uid: held, state: "deleting"}, {gateway: true}}, after: gone,
			wantErr: "its last answer showed UID held-uid deleting"},
		{name: "gone only before delete", apply: []answer{gone, deleted}, after: gone,
			wantErr: "it got no answer that says whether the cluster is there from its last DELETE on"},
		{name: "gone only before an intercepted delete", apply: []answer{gone, deleted}, after: gone, interceptDelete: true,
			wantErr: "it got no answer that says whether the cluster is there from its last DELETE on"},
		{name: "gone before and after delete", apply: []answer{gone, deleted, gone}, after: gone},
		{name: "platform 404 on delete", apply: []answer{{method: http.MethodDelete}}, after: gone},
		{name: "gateway 404 on delete", apply: []answer{{method: http.MethodDelete, gateway: true}}, after: gone,
			wantErr: "it got no answer that says whether the cluster is there from its last DELETE on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(tc.apply), tc.after)
			if tc.interceptDelete {
				script = slices.DeleteFunc(script, func(a answer) bool { return a.method == http.MethodDelete })
			}
			var asked atomic.Int32
			p := newPipelineDeletionFixture(t, httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next := script[int(asked.Add(1))-1]
				if want := cmp.Or(next.method, http.MethodGet); r.Method != want {
					t.Errorf("the request used %s, want %s", r.Method, want)
				}
				switch {
				case next.gateway:
					w.WriteHeader(http.StatusNotFound)
				case next.status != 0:
					w.WriteHeader(next.status)
				default:
					answerCluster(t, w, next.uid, next.state)
				}
			})))
			p.path = goneFixturePath
			if tc.interceptDelete {
				disarm := p.recorder.interceptWrite(t, http.MethodDelete, p.path, http.StatusNoContent)
				defer disarm()
			}
			for _, next := range tc.apply {
				p.api(t.Context(), cmp.Or(next.method, http.MethodGet), p.path, nil, http.StatusOK, http.StatusNoContent, http.StatusNotFound)
			}
			observation, err := p.checkDestroyed(held, 0)
			if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("checking the destroy returned %v, want %q", err, tc.wantErr)
			}
			if (observation != "") != (tc.wantO != "") || !strings.Contains(observation, tc.wantO) {
				t.Errorf("the observation is %q, want %q", observation, tc.wantO)
			}
		})
	}
}

const goneFixturePath = "/v1/regions/east/projects/demo/compute/clusters/one"

func TestDestroyProofRequiresClusterAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		method, suffix string
		code           int
		body           string
		gone           bool
	}{
		{http.MethodGet, "", 200, `{"uid":"HELD"}`, false},
		{http.MethodPost, "/cancel", 404, pipelineNotFound, false},
		{http.MethodPost, "", 404, pipelineNotFound, false},
		{http.MethodGet, "", 404, pipelineNotFound, true},
		{http.MethodDelete, "", 404, pipelineNotFound, true},
	} {
		path := goneFixturePath + tc.suffix
		r := pipelineRecorder{rows: []pipelineRequest{{method: tc.method, path: path}}}
		resp := &http.Response{StatusCode: tc.code, Request: httptest.NewRequest(tc.method, path, nil), Body: io.NopCloser(strings.NewReader(tc.body))}
		if err := r.recordClusterAnswer(resp, 0); err != nil {
			t.Fatal(err)
		}
		if err := r.traceSince(goneFixturePath, 0).provesGone(goneFixturePath, "held"); (err == nil) != tc.gone {
			t.Errorf("%s %s answered %d with %s, want gone %t, got %v", tc.method, path, tc.code, tc.body, tc.gone, err)
		}
	}
}

func TestCleanupRequiresServiceNotFound(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "no route"} {
		ctx, cancel := context.WithCancel(t.Context())
		reads := 0
		p := outageRun(t, nil)
		p.client.Transport = capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
			reads++
			if reads == 2 {
				cancel()
			}
			return &http.Response{StatusCode: 404, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		err := p.tryRemoveCleanupUID(ctx, "held")
		cancel()
		if err == nil || reads != 2 {
			t.Errorf("cleanup after a 404 with %q made %d reads and returned %v, want a retry and failure", body, reads, err)
		}
	}
}

func TestUpgradeDeletionRequiresServiceNotFound(t *testing.T) {
	t.Parallel()
	reads := 0
	api, err := k0rdent.New("https://upgrade.example.test", k0rdent.WithTransport(capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
		reads++
		body := pipelineNotFound
		switch reads {
		case 1:
			body = ""
		case 2:
			body = "no route"
		}
		return &http.Response{StatusCode: 404, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := readUpgradeDeletion(t.Context(), api, strings.Split(goneFixturePath, "/"), t.Logf)
	if err != nil || code != 404 || reads != 3 {
		t.Errorf("the upgrade got %d after %d reads with %v, want the third 404", code, reads, err)
	}
}
