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
	clusterReceiptToken      = "original-cluster-token"
	clusterReceiptKind       = "cluster"
	clusterReceiptCancelPath = "/cancel"
)

type clusterReceiptCase struct {
	name                            string
	refresh, loseAfterRefresh, lose bool
	firstDeleteStatus               int
}

type clusterReceiptFixture struct {
	platform        *slowPlatform
	run             *protocolRun
	missing         atomic.Bool
	readAfterDelete atomic.Bool
	expectRead      bool
	deletes         atomic.Int32
	uid, receipt    string
}

func TestClusterReceiptLoss(t *testing.T) {
	for _, tc := range []clusterReceiptCase{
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
			f, row := createClusterWithReceipt(t, tc)
			row = f.prepareDestroy(t, row, tc)
			var priorDeletes int32
			if tc.firstDeleteStatus != 0 {
				priorDeletes = 1
			}
			if tc.lose {
				row = f.refuseDestroy(t, row, priorDeletes, tc.firstDeleteStatus)
				f.missing.Store(false)
			}
			f.destroyWithReceipt(t, row, priorDeletes)
		})
	}
}

func createClusterWithReceipt(t *testing.T, tc clusterReceiptCase) (*clusterReceiptFixture, applied) {
	t.Helper()
	f := &clusterReceiptFixture{platform: hardwarePlatform(t, clusterReceiptKind), expectRead: tc.firstDeleteStatus != 0}
	f.platform.createState = "active"
	endpoint := f.server(t, tc)
	kind := pendingKinds()[clusterReceiptKind]
	cfg := kind.plan(t, kind.build(&Meta{}))
	cfg[createTokenAttribute] = str(clusterReceiptToken)
	f.run = newProtocolRun(t, endpoint, clusterResourceSuffix, cfg, nil)
	null := tftypes.NewValue(f.run.obj, nil)
	row := f.run.apply(t.Context(), null, f.run.plan(null, nil))
	if errs := diagnosticErrors(row.diags); len(errs) != 0 || row.state.IsNull() {
		t.Fatalf("create failed: %v", errs)
	}
	raw, present := platformReceipt(f.platform)
	receipt, ok := raw.(string)
	uid := privateUID(t, row.private)
	if !present || !ok || receipt == "" || uid == "" {
		t.Fatal("create needs a nonempty receipt and UID")
	}
	f.uid, f.receipt = uid, receipt
	f.checkProof(t, row)
	return f, row
}

func (f *clusterReceiptFixture) prepareDestroy(t *testing.T, row applied, tc clusterReceiptCase) applied {
	t.Helper()
	f.missing.Store(tc.lose && tc.firstDeleteStatus == 0 && !tc.loseAfterRefresh)
	if tc.refresh {
		row.state, row.private = f.run.read(row.state, row.private)
		f.missing.Store(tc.lose)
		f.checkProof(t, row)
	}
	return row
}

func (f *clusterReceiptFixture) refuseDestroy(t *testing.T, row applied, priorDeletes int32, status int) applied {
	t.Helper()
	got := f.run.destroy(row.state, row.private)
	errs := strings.Join(diagnosticErrors(got.diags), " ")
	want := "receipt"
	if status == http.StatusGatewayTimeout {
		// An inconclusive read after a 504 preserves the original gateway error.
		want = "504"
	}
	if !strings.Contains(strings.ToLower(errs), want) {
		t.Errorf("expected a destroy error mentioning %q, got %s", want, protoDiagText(got.diags))
	}
	f.checkWrites(t, priorDeletes, "receipt loss allowed a write")
	if !got.state.Equal(row.state) {
		t.Fatal("refused destroy changed the cluster state")
	}
	f.checkProof(t, got)
	return got
}

func (f *clusterReceiptFixture) destroyWithReceipt(t *testing.T, row applied, priorDeletes int32) {
	t.Helper()
	gone := f.run.destroy(row.state, row.private)
	if errs := diagnosticErrors(gone.diags); len(errs) != 0 || !gone.state.IsNull() {
		t.Fatalf("destroy with the original receipt failed: %v", errs)
	}
	f.checkWrites(t, priorDeletes+1, "expected one accepted delete and no cancel")
}

func (f *clusterReceiptFixture) checkWrites(t *testing.T, wantDeletes int32, message string) {
	t.Helper()
	deletes := f.deletes.Load()
	cancels := f.platform.sent(http.MethodPost, clusterReceiptCancelPath)
	if f.expectRead && !f.readAfterDelete.Load() {
		t.Error("the provider didn't read the cluster after the first DELETE")
	}
	if deletes != wantDeletes || cancels != 0 {
		t.Fatalf("%s: DELETEs=%d, cancels=%d", message, deletes, cancels)
	}
}

func (f *clusterReceiptFixture) checkProof(t *testing.T, row applied) {
	t.Helper()
	var private memPrivate
	if err := json.Unmarshal(row.private, &private); err != nil {
		t.Fatal(err)
	}
	saved, ok := ownershipReceiptKey.get(t.Context(), private)
	proof, pinned := tagsKey.get(t.Context(), private)
	if !ok || saved != f.receipt || !pinned || proof != proofFor(clusterReceiptToken, f.receipt) || heldUID(t.Context(), private) != f.uid {
		t.Fatal("private state lost the original UID, token or receipt proof")
	}
	if !recoveryValue(t, row.state, "uid").Equal(str(f.uid)) ||
		!recoveryValue(t, row.state, "create_receipt_digest").Equal(str(receiptDigest(f.receipt))) {
		t.Fatal("cluster state lost the original UID or receipt digest")
	}
}

func (f *clusterReceiptFixture) server(t *testing.T, tc clusterReceiptCase) string {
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

func (f *clusterReceiptFixture) observeRead(t *testing.T, body map[string]any, lose bool) {
	t.Helper()
	if f.missing.Load() {
		omitClusterReceipt(t, body)
	}
	if f.deletes.Load() != 1 || body["state"] != "active" || f.readAfterDelete.Load() {
		return
	}
	tags, ok := body["tags"].(map[string]any)
	if !ok || (ownershipReceipt(&tags) == "") != lose {
		t.Error("unexpected cluster receipt on the first read after DELETE")
	}
	f.readAfterDelete.Store(true)
}

func omitClusterReceipt(t *testing.T, body map[string]any) {
	t.Helper()
	tags, ok := body["tags"].(map[string]any)
	if !ok {
		t.Error("the cluster response has no tags to edit")
		return
	}
	visible := maps.Clone(tags)
	delete(visible, derivedOwnershipTag)
	body["tags"] = visible
}
