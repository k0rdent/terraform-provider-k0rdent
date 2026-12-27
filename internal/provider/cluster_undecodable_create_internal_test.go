package provider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A 201 confirms admission even when the body can't identify the cluster.
// A subsequent 404 leaves ownership unknown and can't justify another POST.
func TestClusterUndecodable201ThenAbsenceDoesNotResend(t *testing.T) {
	t.Parallel()
	p := hardwarePlatform(t, "cluster")
	inner := p.handler()
	var sawAbsence atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clusters"):
			admitted := httptest.NewRecorder()
			inner.ServeHTTP(admitted, r)
			if admitted.Code != http.StatusCreated {
				t.Errorf("fixture returned %d for create, want 201", admitted.Code)
			}
			p.reap()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			if _, err := io.WriteString(w, `{"id":"c1","uid":`); err != nil {
				t.Error(err)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+p.id) && p.sent(http.MethodPost, "/clusters") > 0:
			sawAbsence.Store(true)
			inner.ServeHTTP(w, r)
		default:
			inner.ServeHTTP(w, r)
		}
	})
	provider := &protocolHandlerProvider{t: t, handler: handler, aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	kind := pendingKinds()["cluster"]
	config := kind.plan(t, kind.build(&Meta{}))
	config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, config, map[string]string{"create": "5s"}, provider)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(t.Context(), null, run.plan(null, nil))
	checkStoppedCreateWrites(t, p)
	if !sawAbsence.Load() {
		t.Fatal("the provider didn't look up the cluster after the unreadable 201")
	}
	checkUnverifiedClusterAbsent(t, got)
}

func checkUnverifiedClusterAbsent(t *testing.T, got applied) {
	t.Helper()
	if len(diagnosticErrors(got.diags)) == 0 || !got.state.IsNull() {
		t.Errorf("expected an error and no cluster in state, got null=%t and diagnostics %s", got.state.IsNull(), protoDiagText(got.diags))
	}
	if len(got.private) == 0 {
		return
	}
	var keys memPrivate
	if err := json.Unmarshal(got.private, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"uid", createRecordKey.name, tagsKey.name, ownershipReceiptKey.name} {
		if len(keys[key]) != 0 {
			t.Errorf("unverified cluster left private ownership evidence in %q", key)
		}
	}
}
