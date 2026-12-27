package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// The delete decision depends on absence and equality. Two distinct receipts
// cover both directions of a change, with and without a previously saved UID.
func TestClusterDeleteReceiptDecision(t *testing.T) {
	for _, uid := range []string{"", "held"} {
		for _, held := range []string{"", "a", "b"} {
			for _, live := range []string{"", "a", "b"} {
				checkDeleteReceipt(t, uid, held, live)
			}
		}
	}
}

func checkDeleteReceipt(t *testing.T, uid, held, live string) {
	t.Helper()
	var ds diag.Diagnostics
	d := clusterDelete{h: heldCluster{uid: uid}, digest: receiptDigest(held), diags: &ds}
	a := clusterAnswer{kind: clusterSame, cluster: &cluster.Observation{}}
	if uid == "" {
		a.kind = clusterUnbound
	}
	if live != "" {
		a.cluster.Tags = map[string]string{derivedOwnershipTag: live}
	}
	d.read = func(ctx context.Context) (clusterNow, error) { return d.observe(ctx, a) }
	next := d.preread(t.Context())
	expected := deleteNextStop
	if held == live {
		expected = deleteNextAsk
	}
	lost := held != "" && live == ""
	transferred := live != "" && held != live
	if next != expected || ds.HasError() != lost || d.superseded != transferred || d.gone {
		t.Errorf("UID %q, saved %q, live %q yielded next=%d, superseded=%t, gone=%t and diagnostics %v", uid, held, live, next, d.superseded, d.gone, ds)
	}
}
