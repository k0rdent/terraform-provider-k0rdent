package provider

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	tagLossToken      = "original-cluster-token"
	tagLossCluster    = "cluster"
	tagLossCancelPath = "/cancel"
)

type clusterTagCase struct {
	name                            string
	refresh, loseAfterRefresh, lose bool
	firstDeleteStatus               int
}

type clusterTagFixture struct {
	platform        *slowPlatform
	run             *protocolRun
	missing         atomic.Bool
	readAfterDelete atomic.Bool
	expectRead      bool
	deletes         atomic.Int32
	uid             string
}

// A cluster that lost its create token is still the row's cluster. The destroy
// goes by the UID, before and after a delete that wasn't accepted.
func TestClusterTagLoss(t *testing.T) {
	for _, tc := range []clusterTagCase{
		{name: "unchanged"},
		{name: "without refresh", lose: true},
		{name: "refresh sees loss", refresh: true, lose: true},
		{name: "lost after clean refresh", refresh: true, loseAfterRefresh: true, lose: true},
		{name: "unchanged after conflict", firstDeleteStatus: http.StatusConflict},
		{name: "lost after conflict", firstDeleteStatus: http.StatusConflict, lose: true},
		{name: "unchanged after 429", firstDeleteStatus: http.StatusTooManyRequests},
		{name: "lost after 429", firstDeleteStatus: http.StatusTooManyRequests, lose: true},
		{name: "unchanged after 504", firstDeleteStatus: http.StatusGatewayTimeout},
		{name: "lost after 504", firstDeleteStatus: http.StatusGatewayTimeout, lose: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, row := createTaggedCluster(t, tc)
			row = f.prepareDestroy(t, row, tc)
			var priorDeletes int32
			if tc.firstDeleteStatus != 0 {
				priorDeletes = 1
			}
			f.destroy(t, row, priorDeletes)
		})
	}
}

func createTaggedCluster(t *testing.T, tc clusterTagCase) (*clusterTagFixture, applied) {
	t.Helper()
	f := &clusterTagFixture{platform: hardwarePlatform(t, tagLossCluster), expectRead: tc.firstDeleteStatus != 0}
	f.platform.createState = "active"
	endpoint := f.server(t, tc)
	kind := pendingKinds()[tagLossCluster]
	cfg := kind.plan(t, kind.build(&Meta{}))
	cfg[createTokenAttribute] = str(tagLossToken)
	f.run = newProtocolRun(t, endpoint, clusterResourceSuffix, cfg, nil)
	null := tftypes.NewValue(f.run.obj, nil)
	row := f.run.apply(t.Context(), null, f.run.plan(null, nil))
	if errs := diagnosticErrors(row.diags); len(errs) != 0 || row.state.IsNull() {
		t.Fatalf("create failed: %v", errs)
	}
	f.uid = privateUID(t, row.private)
	if f.uid == "" {
		t.Fatal("the create recorded no UID")
	}
	f.checkProof(t, row)
	return f, row
}

func (f *clusterTagFixture) prepareDestroy(t *testing.T, row applied, tc clusterTagCase) applied {
	t.Helper()
	f.missing.Store(tc.lose && tc.firstDeleteStatus == 0 && !tc.loseAfterRefresh)
	if tc.refresh {
		row.state, row.private = f.run.read(row.state, row.private)
		f.missing.Store(tc.lose)
		f.checkProof(t, row)
	}
	return row
}

func (f *clusterTagFixture) destroy(t *testing.T, row applied, priorDeletes int32) {
	t.Helper()
	gone := f.run.destroy(row.state, row.private)
	if errs := diagnosticErrors(gone.diags); len(errs) != 0 || !gone.state.IsNull() {
		t.Fatalf("destroy failed: %v", errs)
	}
	f.checkWrites(t, priorDeletes+1, "expected one accepted delete and no cancel")
}

func (f *clusterTagFixture) checkWrites(t *testing.T, wantDeletes int32, message string) {
	t.Helper()
	deletes := f.deletes.Load()
	cancels := f.platform.sent(http.MethodPost, tagLossCancelPath)
	if f.expectRead && !f.readAfterDelete.Load() {
		t.Error("the provider didn't read the cluster after the first DELETE")
	}
	if deletes != wantDeletes || cancels != 0 {
		t.Fatalf("%s: DELETEs=%d, cancels=%d", message, deletes, cancels)
	}
}

func (f *clusterTagFixture) checkProof(t *testing.T, row applied) {
	t.Helper()
	var private memPrivate
	if err := json.Unmarshal(row.private, &private); err != nil {
		t.Fatal(err)
	}
	if heldUID(t.Context(), private) != f.uid || !recoveryValue(t, row.state, "uid").Equal(str(f.uid)) {
		t.Fatal("the row lost the cluster's UID")
	}
}

func (f *clusterTagFixture) server(t *testing.T, tc clusterTagCase) string {
	t.Helper()
	f.platform.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodDelete {
			f.platform.reap()
		}
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+f.platform.id) {
			f.observeRead(t, body, tc.lose)
		}
	})
	next := f.platform.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete && f.deletes.Add(1) == 1 && tc.firstDeleteStatus != 0 {
			// Leave the cluster active so the unchanged control can retry.
			f.missing.Store(tc.lose)
			writeTestError(t, w, tc.firstDeleteStatus, http.StatusText(tc.firstDeleteStatus))
			return
		}
		next.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func (f *clusterTagFixture) observeRead(t *testing.T, body map[string]any, lose bool) {
	t.Helper()
	if f.missing.Load() {
		omitClusterTags(t, body)
	}
	if f.deletes.Load() != 1 || body["state"] != "active" || f.readAfterDelete.Load() {
		return
	}
	tags, ok := body["tags"].(map[string]any)
	if !ok || (createTokenOfFreeform(&tags) == "") != lose {
		t.Error("unexpected create token on the first read after DELETE")
	}
	f.readAfterDelete.Store(true)
}

func omitClusterTags(t *testing.T, body map[string]any) {
	t.Helper()
	tags, ok := body["tags"].(map[string]any)
	if !ok {
		t.Error("the cluster response has no tags to edit")
		return
	}
	visible := maps.Clone(tags)
	delete(visible, createTokenTag())
	body["tags"] = visible
}
