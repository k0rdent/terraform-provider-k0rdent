// Package kubeconfig reads cluster credential metadata.
package kubeconfig

import (
	"encoding/json"
	"errors"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Page is one page of kubeconfig metadata.
type Page struct {
	Kubeconfigs   []k0rdent.Kubeconfig `json:"kubeconfigs"`
	NextPageToken *string              `json:"nextPageToken,omitempty"`
	Total         *int64               `json:"total,omitempty"`
}

// MetadataList is the kubeconfig metadata a completed walk returned.
type MetadataList []k0rdent.Kubeconfig

// SelectionOutcome says how Select chose a kubeconfig.
type SelectionOutcome int

const (
	// NoKubeconfigs means the list held no kubeconfigs.
	NoKubeconfigs SelectionOutcome = iota
	// RequestedIDMissing means the requested ID was not in the list.
	RequestedIDMissing
	// KubeconfigSelected means the requested ID matched, or an active kubeconfig was preferred.
	KubeconfigSelected
	// FirstListedKubeconfig means no kubeconfig was active and the first listed one was used.
	FirstListedKubeconfig
)

// Selection is the chosen kubeconfig's identity and status with the outcome of
// the choice.
type Selection struct {
	ID, IssuedFor *string
	Status        *k0rdent.KubeconfigStatus
	Outcome       SelectionOutcome
}

// Select uses the requested ID or the first active kubeconfig when no ID was supplied.
func (items MetadataList) Select(id string) Selection {
	if len(items) == 0 {
		return Selection{Outcome: NoKubeconfigs}
	}
	var item k0rdent.Kubeconfig
	outcome := KubeconfigSelected
	if id != "" {
		chosen, found := items.ByID(id)
		if !found {
			return Selection{Outcome: RequestedIDMissing}
		}
		item = chosen
	} else {
		chosen, active := items.Preferred()
		if !active {
			outcome = FirstListedKubeconfig
		}
		item = chosen
	}
	return Selection{ID: item.Id, IssuedFor: item.IssuedFor, Status: item.Status, Outcome: outcome}
}

// ByID returns the metadata with the given ID and whether the list held one.
func (items MetadataList) ByID(id string) (k0rdent.Kubeconfig, bool) {
	for _, item := range items {
		if item.Id != nil && *item.Id == id {
			return item, true
		}
	}
	return k0rdent.Kubeconfig{}, false
}

// Preferred returns the first active kubeconfig, or the first listed one with
// false when none is active.
func (items MetadataList) Preferred() (k0rdent.Kubeconfig, bool) {
	for _, item := range items {
		if hasStatus(item, k0rdent.KubeconfigStatusActive) {
			return item, true
		}
	}
	if len(items) == 0 {
		return k0rdent.Kubeconfig{}, false
	}
	return items[0], false
}

// FirstFailureReason returns the failure reason of the first failed kubeconfig,
// or an empty string when none failed with a reason.
func (items MetadataList) FirstFailureReason() string {
	for _, item := range items {
		if hasStatus(item, k0rdent.KubeconfigStatusFailed) && item.FailureReason != nil && *item.FailureReason != "" {
			return *item.FailureReason
		}
	}
	return ""
}

func hasStatus(item k0rdent.Kubeconfig, status k0rdent.KubeconfigStatus) bool {
	return item.Status != nil && *item.Status == status
}

// UnmarshalJSON checks the metadata rows and distinguishes an omitted total
// on an older server from a malformed total.
func (p *Page) UnmarshalJSON(body []byte) error {
	type fields Page
	var wire struct {
		fields
		Total json.RawMessage `json:"total"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	if wire.Kubeconfigs == nil {
		return errors.New("kubeconfig page is missing the required kubeconfigs array")
	}
	if wire.Total != nil {
		if err := json.Unmarshal(wire.Total, &wire.fields.Total); err != nil {
			return err
		}
		if wire.fields.Total == nil || *wire.fields.Total < 0 {
			return errors.New("kubeconfig page requires a nonnegative total")
		}
	}
	*p = Page(wire.fields)
	return nil
}
