//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccCreateToken_TokenlessCreateWithMissingTags(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hides tags in cluster reads during create")
	const name = "tokenless-create-no-tags"
	c := newCLIRun(t)
	path := clusterAPIPath(name)
	var created atomic.Bool
	var stripped atomic.Int32
	var hideTags, changeToken atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		switch {
		case pipelineResponseIs(resp, http.MethodPost, clusterCollection, http.StatusCreated):
			created.Store(true)
		case hideTags.Load() && created.Load() && pipelineResponseIs(resp, http.MethodGet, path, http.StatusOK):
			stripped.Add(1)
			return editPipelineResponseBody(resp, func(row map[string]any) { delete(row, "tags") })
		case changeToken.Load() && pipelineResponseIs(resp, http.MethodGet, path, http.StatusOK):
			return editPipelineResponseBody(resp, func(row map[string]any) {
				row["tags"] = map[string]string{createTokenKey: laterToken}
			})
		}
		return nil
	}, nil)
	c.destroyOnCleanup()
	c.write(retagged("").config(name))
	hideTags.Store(true)
	c.must("apply", "-auto-approve")
	if stripped.Load() == 0 {
		t.Fatal("the fixture did not hide the cluster's tags")
	}
	checkMissingTagDestroyPlan(t, c, "-refresh=false", false)
	checkMissingTagDestroyPlan(t, c, "-refresh=true", false)
	hideTags.Store(false)
	checkMissingTagDestroyPlan(t, c, "-refresh=true", false)
	changeToken.Store(true)
	checkMissingTagDestroyPlan(t, c, "-refresh=true", true)
	changeToken.Store(false)
	c.deletesOnce(path)
}

func checkMissingTagDestroyPlan(t *testing.T, c *cliRun, refresh string, wantWarning bool) {
	t.Helper()
	out, code := c.runCode("plan", "-destroy", refresh)
	warned := strings.Contains(out, sharedClusterToken) || strings.Contains(out, carriesAnotherToken)
	if code != 0 || warned != wantWarning {
		t.Errorf("destroy plan %s exited %d, want sharing warning %t:\n%s", refresh, code, wantWarning, out)
	}
}
