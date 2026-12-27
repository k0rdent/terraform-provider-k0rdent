package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func TestFileStoreDataSkipsAConsumerStatusWithNoRef(t *testing.T) {
	f := decodeInto[filestore.FileStore](t, `{"id":"fs","consumerStatus":[
		{"state":"failed"},
		{"ref":"","state":"creating"},
		{"ref":"10.0.0.31","state":"active","resolvedAddresses":["10.0.0.31"]}]}`)

	m, diags := fileStoreConsumerObservations(context.Background(), f.ConsumerStatus)
	if diags.HasError() {
		t.Fatal(diags)
	}
	elems := m.Elements()
	if _, ok := elems[""]; ok || len(elems) != 1 {
		t.Fatalf("consumer_status keys = %v, want only 10.0.0.31", keysOf(elems))
	}
	if _, ok := elems["10.0.0.31"]; !ok {
		t.Fatalf("consumer_status lost the entry that has a ref: %v", keysOf(elems))
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestFileStoreDataReadsEachConsumerStatusField(t *testing.T) {
	f := decodeInto[filestore.FileStore](t, `{"id":"fs","consumerStatus":[
		{"ref":"10.0.0.31","state":"failed","stateReason":"GROUP_NO_READY_HOSTS","stateMessage":"the export was refused","resolvedAddresses":["10.0.0.31"]},
		{"ref":"10.0.0.32","state":"active"}]}`)

	m, diags := fileStoreConsumerObservations(context.Background(), f.ConsumerStatus)
	if diags.HasError() {
		t.Fatal(diags)
	}
	addresses := func(v ...string) attr.Value {
		set, d := types.SetValueFrom(context.Background(), types.StringType, v)
		if d.HasError() {
			t.Fatal(d)
		}
		return set
	}
	for ref, want := range map[string]map[string]attr.Value{
		"10.0.0.31": {nameState: types.StringValue("failed"), nameStateReason: types.StringValue("GROUP_NO_READY_HOSTS"),
			nameStateMessage: types.StringValue("the export was refused"), nameResolvedAddresses: addresses("10.0.0.31")},
		"10.0.0.32": {nameState: types.StringValue("active"), nameStateReason: types.StringNull(),
			nameStateMessage: types.StringNull(), nameResolvedAddresses: types.SetNull(types.StringType)},
	} {
		got, ok := m.Elements()[ref].(types.Object)
		if !ok || len(got.Attributes()) != len(want) {
			t.Fatalf("consumer_status[%s] = %v, want %d attributes", ref, m.Elements()[ref], len(want))
		}
		for name, w := range want {
			if g := got.Attributes()[name]; !w.Equal(g) {
				t.Errorf("consumer_status[%s].%s = %s, want %s", ref, name, g, w)
			}
		}
	}
}
