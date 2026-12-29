//go:build unix

package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// answerTokenWrite intercepts cluster PATCH requests while the returned switch
// is on. It responds with status without forwarding the requests. For a 2xx
// response it returns the current row, substituting the supplied tags if set.
func answerTokenWrite(t *testing.T, c *cliRun, name string, status int, tags map[string]string) *atomic.Bool {
	t.Helper()
	path := clusterAPIPath(name)
	var armed atomic.Bool
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if !armed.Load() || req.Method != http.MethodPatch || req.URL.Path != path {
			return false
		}
		body := []byte(`{"error":{"code":403,"reason":"PERMISSION_DENIED","message":"refused by the test"}}`)
		if status/100 == 2 {
			row := decodeFakeRow(t, path)
			if tags != nil {
				row["tags"] = tags
			}
			body = mustJSON(t, row)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if _, err := w.Write(body); err != nil {
			t.Error(err)
		}
		return true
	})
	return &armed
}

func retagged(token string) clusterChange {
	s := beforeTokenChange()
	s.token = token
	return s
}

// TestAccCreateToken_GivenUpTokenIsNoProof reverts A's configuration after the
// platform rejects a token change. Another deployment uses that token. A must
// leave a cluster created by that deployment untouched. If the deployment
// imported A's cluster, A's row still identifies it by UID.
func TestAccCreateToken_GivenUpTokenIsNoProof(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	for _, how := range []string{"refused", "refused, then applied", "lost, then read", "lost, then refused"} {
		for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
			for _, whose := range anothers {
				t.Run(how+"/"+then+"/"+whose, func(t *testing.T) {
					t.Parallel()
					name := dashed("given-up", how, then, whose)
					a := givesUpToken(t, name, how)
					actsBesideAnother(t, a, name, earlierToken, laterToken, then, whose)
				})
			}
		}
	}
}

// givesUpToken returns the CLI fixture after a failed attempt to change the
// cluster's token and a return to the previous configuration.
func givesUpToken(t *testing.T, name, how string) *cliRun {
	t.Helper()
	status := http.StatusForbidden
	if strings.HasPrefix(how, "lost") {
		status = http.StatusBadGateway
	}
	a := newCLIRun(t)
	armed := answerTokenWrite(t, a, name, status, nil)
	a.write(retagged(earlierToken).config(name))
	a.must("apply", "-auto-approve")
	a.write(retagged(laterToken).config(name))
	armed.Store(true)
	if out, code := a.runCode("apply", "-auto-approve"); code != 1 || strings.Contains(out, "wasn't changed yet") {
		t.Fatalf("the token write that fails exited %d:\n%s", code, out)
	}
	armed.Store(false)
	a.write(retagged(earlierToken).config(name))
	switch how {
	case "refused, then applied":
		a.step("back to the earlier token", 0, "No changes", "apply", "-auto-approve")
	case "lost, then read":
		a.must("apply", "-refresh-only", "-auto-approve")
	case "lost, then refused":
		// The update reads the cluster and then fails before it's done.
		renamed := retagged(earlierToken)
		renamed.display = "renamed"
		a.write(renamed.config(name))
		armed.Store(true)
		a.step("an update that fails", 1, "", "apply", "-auto-approve", "-refresh=false")
		armed.Store(false)
	}
	requireToken(t, name, earlierToken)
	return a
}

// TestAccCreateToken_WriteThatLandsLate simulates a token write that succeeds
// after a lost response and a read showing the old token. The same
// configuration recovers the cluster. Destroy can run without a preceding
// apply.
func TestAccCreateToken_WriteThatLandsLate(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	for _, refreshed := range []bool{true, false} {
		for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
			t.Run(fmt.Sprintf("refreshed=%t/%s", refreshed, then), func(t *testing.T) {
				t.Parallel()
				name := dashed("late-token", fmt.Sprint(refreshed), then)
				path := clusterAPIPath(name)
				c := newCLIRun(t)
				armed := answerTokenWrite(t, c, name, http.StatusBadGateway, nil)
				c.write(retagged(earlierToken).config(name))
				c.must("apply", "-auto-approve")
				uid := fakeUID(t, path)
				c.write(retagged(laterToken).config(name))
				armed.Store(true)
				c.step("the write whose answer is lost", 1, "", "apply", "-auto-approve")
				armed.Store(false)
				if refreshed {
					c.must("apply", "-refresh-only", "-auto-approve")
				}
				setToken(t, path, laterToken)
				if then != "apply" {
					c.deletesOnce(path, strings.Fields(then)[1:]...)
					return
				}
				unchanged := clusterWrites(t, path)
				c.step("apply again", 0, "", "apply", "-auto-approve")
				unchanged("the apply of a token that landed")
				c.finishes(name, uid)
			})
		}
	}
}

func decodeFakeRow(t *testing.T, path string) map[string]any {
	t.Helper()
	status, body, err := readFake(path)
	var row map[string]any
	if err = errors.Join(err, json.Unmarshal(body, &row)); err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %s %v", path, status, body, err)
	}
	return row
}
