package network

import (
	"encoding/json"
	"testing"
)

func TestNetworkReadsNullSettingsFromOtherFabricsAsAbsent(t *testing.T) {
	t.Parallel()

	const body = `{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"nvlink":null,"infiniband":null}`
	var observed Network
	if err := json.Unmarshal([]byte(body), &observed); err != nil {
		t.Fatalf("null settings from other fabrics: %v", err)
	}
	variant, ok := observed.AsEVPN()
	if observed.ID != "fabric" || !ok || variant.Evpn.Type != "l2vpn" {
		t.Fatalf("EVPN reply with null settings yielded %+v, EVPN %+v, present %t", observed, variant, ok)
	}
}

func TestNetworkRejectsSettingsFromAnotherFabric(t *testing.T) {
	t.Parallel()

	var observed Network
	err := json.Unmarshal([]byte(`{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"nvlink":{"partition":"shared"}}`), &observed)
	if err == nil || observed.ID != "" || observed.Known() {
		t.Fatalf("mixed fabric reply yielded %+v, %v", observed, err)
	}

	const future = `{"id":"fabric","type":"future-kind","evpn":{},"future":{"domain":"new"}}`
	if err := json.Unmarshal([]byte(future), &observed); err != nil {
		t.Fatal(err)
	}
	if observed.ID != "fabric" || observed.Type != "future-kind" || observed.Known() || string(observed.OriginalJSON()) != future {
		t.Fatalf("future fabric reply lost fields: %s", observed.OriginalJSON())
	}
}
