package kubeconfig_test

import (
	"context"
	"math"
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/kubeconfig"
)

func TestReadCatalogHonorsMaxIntPageBudget(t *testing.T) {
	pages := 0
	fetch := func(_ context.Context, _ *k0rdent.ListKubeconfigsParams) (kubeconfig.Page, error) {
		pages++
		next := "cursor-" + strconv.Itoa(pages)
		if pages == 1200 {
			return kubeconfig.Page{}, nil
		}
		return kubeconfig.Page{NextPageToken: &next}, nil
	}
	_, err := kubeconfig.PageReader(fetch).ReadCatalog(t.Context(), 1, math.MaxInt)
	if err != nil || pages != 1200 {
		t.Fatalf("read %d pages with error %v, want 1200 pages without an error", pages, err)
	}
}

func TestKubeconfigMetadataSelection(t *testing.T) {
	active, failed := new(k0rdent.KubeconfigStatusActive), new(k0rdent.KubeconfigStatusFailed)
	items := kubeconfig.MetadataList{
		{},
		{Id: new("unreported"), Status: failed},
		{Id: new("expired"), Status: failed, FailureReason: new("first issuance failed")},
		{Id: new("current"), Status: active},
		{Id: new("later"), Status: active},
		{Id: new("another"), Status: failed, FailureReason: new("another issuance failed")},
	}

	if chosen, ok := items.ByID("expired"); !ok || chosen.Status != failed {
		t.Fatalf("explicit selection = %+v, found = %t", chosen, ok)
	}
	if _, ok := items.ByID("missing"); ok {
		t.Fatal("found a kubeconfig whose ID was absent")
	}
	if chosen, active := items.Preferred(); !active || chosen.Id == nil || *chosen.Id != "current" {
		t.Fatalf("preferred selection = %+v, active = %t", chosen, active)
	}
	if chosen, active := items[1:3].Preferred(); active || chosen.Id == nil || *chosen.Id != "unreported" {
		t.Fatalf("fallback selection = %+v, active = %t", chosen, active)
	}
	if got := items.FirstFailureReason(); got != "first issuance failed" {
		t.Fatalf("failure reason = %q", got)
	}

	var empty kubeconfig.MetadataList
	if chosen, active := empty.Preferred(); active || chosen.Id != nil || empty.FirstFailureReason() != "" {
		t.Fatalf("empty list selection = %+v, active = %t", chosen, active)
	}
}

func TestSelectKubeconfigKeepsMissingFieldsAndSelectionOutcome(t *testing.T) {
	first := k0rdent.Kubeconfig{Id: new("first"), IssuedFor: new("")}
	active := k0rdent.Kubeconfig{Id: new("active"), Status: new(k0rdent.KubeconfigStatusActive)}
	items := kubeconfig.MetadataList{first, active}
	cases := []struct {
		name    string
		items   kubeconfig.MetadataList
		ask     string
		want    k0rdent.Kubeconfig
		outcome kubeconfig.SelectionOutcome
	}{
		{name: "empty list", ask: "wanted", outcome: kubeconfig.NoKubeconfigs},
		{name: "missing id", items: items, ask: "wanted", outcome: kubeconfig.RequestedIDMissing},
		{name: "requested inactive entry", items: items, ask: "first", want: first, outcome: kubeconfig.KubeconfigSelected},
		{name: "active entry", items: items, want: active, outcome: kubeconfig.KubeconfigSelected},
		{name: "first entry", items: items[:1], want: first, outcome: kubeconfig.FirstListedKubeconfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.items.Select(tc.ask)
			want := kubeconfig.Selection{Outcome: tc.outcome, ID: tc.want.Id, IssuedFor: tc.want.IssuedFor, Status: tc.want.Status}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("metadata selection differs (-want +got):\n%s", diff)
			}
		})
	}
}
