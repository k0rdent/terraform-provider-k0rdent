package provider

import (
	"errors"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

func newForCLI(version string, open func() (*createrun.Run, error)) func() provider.Provider {
	factory, _ := cliReservationStore(version, open)
	return factory
}

func TestDerivedCreateRefusesWhenSharedReservationIsUnavailable(t *testing.T) {
	t.Parallel()
	const cause = "the user cache directory /shared/cache is shared with other users"
	opens := 0
	open := func() (*createrun.Run, error) {
		opens++
		return nil, errors.New(cause)
	}
	p, ok := newForCLI("test", open)().(*aiProvider)
	if !ok {
		t.Fatal("newForCLI did not return an aiProvider")
	}
	meta := &Meta{Endpoint: "https://api.example.test", derivedIDs: &p.derivedIDs}
	var ds diag.Diagnostics
	if reserved := reservePlannedDerivedID(meta, networkResourceSuffix, "tf-first", &ds); reserved || !ds.HasError() {
		t.Fatalf("plan without shared reservations = %t, %v", reserved, ds)
	}
	if text := diagText(ds); !strings.Contains(text, "Could not reserve the derived create ID") || !strings.Contains(text, cause) {
		t.Errorf("the refusal doesn't name the shared reservation failure: %s", text)
	}
	if _, ok := reserveCreatingDerivedID(meta, networkResourceSuffix, "tf-first", &ds); ok || !ds.HasError() {
		t.Fatalf("apply without shared reservations = %t, %v", ok, ds)
	}
	if opens != 2 {
		t.Fatalf("Open ran %d times, want one attempt per failed operation", opens)
	}
}

func TestDerivedCreateApplyFailsClosedAcrossTwoProviders(t *testing.T) {
	t.Parallel()
	const cause = "shared reservation directory is unreadable"
	open := func() (*createrun.Run, error) { return nil, errors.New(cause) }
	newMeta := func() *Meta {
		p, ok := newForCLI("test", open)().(*aiProvider)
		if !ok {
			t.Fatal("newForCLI did not return an aiProvider")
		}
		return &Meta{Endpoint: "https://api.example.test", derivedIDs: &p.derivedIDs}
	}
	// Neither provider got a plan-time warning. Apply must still refuse.
	for i, meta := range []*Meta{newMeta(), newMeta()} {
		var ds diag.Diagnostics
		pending, ok := reserveCreatingDerivedID(meta, networkResourceSuffix, "tf-shared", &ds)
		if ok || pending.receipt != "" || !ds.HasError() {
			t.Fatalf("provider %d acquired a shared ID without the reservation store: %+v, %v", i, pending, ds)
		}
		if text := diagText(ds); !strings.Contains(text, cause) {
			t.Errorf("provider %d's refusal omits the cause: %s", i, text)
		}
	}
}

func derivedReservations(t *testing.T, p provider.Provider) *derivedCreateIDs {
	t.Helper()
	got, ok := p.(*aiProvider)
	if !ok {
		t.Fatalf("provider = %T, want *aiProvider", p)
	}
	return &got.derivedIDs
}

func TestCLIRecoversAfterReservationOpenFailure(t *testing.T) {
	t.Parallel()
	opens := 0
	store := new(createrun.Run)
	factory := newForCLI("test", func() (*createrun.Run, error) {
		opens++
		if opens == 1 {
			return nil, errors.New("temporary failure")
		}
		return store, nil
	})
	ids := derivedReservations(t, factory())
	if _, err := ids.shared(); err == nil {
		t.Fatal("first open succeeded")
	}
	for _, owner := range []*derivedCreateIDs{ids, derivedReservations(t, factory())} {
		if got, err := owner.shared(); err != nil || got != store || opens != 2 {
			t.Fatalf("shared store after retry: %v, opens %d", err, opens)
		}
	}
}

// aliasMeta is one provider process of a CLI run, with its own open store.
func aliasMeta(t *testing.T, open func() (*createrun.Run, error)) *Meta {
	t.Helper()
	factory, closeRun := cliReservationStore("test", open)
	t.Cleanup(func() {
		if err := closeRun(); err != nil {
			t.Error(err)
		}
	})
	p, ok := factory().(*aiProvider)
	if !ok {
		t.Fatal("the CLI factory did not return an aiProvider")
	}
	return &Meta{Endpoint: "https://api.example.test", derivedIDs: &p.derivedIDs}
}

func heldPrivate(t *testing.T) memPrivate {
	t.Helper()
	private := memPrivate{}
	ds := uidKey.set(t.Context(), private, "uid")
	ds.Append(derivedReceiptKey.set(t.Context(), private, "receipt")...)
	if ds.HasError() {
		t.Fatal(ds)
	}
	return private
}

const heldTokenWarning = "The create token is already used by an object in state"

// An object held in state counts as created for every alias until a delete
// is confirmed.
func TestAHeldObjectStaysReservedAcrossAliasesUntilItsDelete(t *testing.T) {
	const id = "tf-8538d29c4c35d37a"
	t.Setenv("TF_DATA_DIR", t.TempDir())
	first, second := aliasMeta(t, createrun.Open), aliasMeta(t, createrun.Open)
	private := heldPrivate(t)
	var ds diag.Diagnostics
	for range 2 { // Refresh and plan both see the object.
		shareHeldCreateID(t.Context(), first, id, private, &ds)
	}
	if ds.HasError() {
		t.Fatalf("holding an object was refused: %v", ds)
	}
	var planned diag.Diagnostics
	if !reservePlannedDerivedID(second, networkResourceSuffix, id, &planned) || planned.HasError() || !strings.Contains(diagText(planned), heldTokenWarning) {
		t.Errorf("planning a create of the held ID should only warn: %v", planned)
	}
	var refused diag.Diagnostics
	if _, ok := reserveCreatingDerivedID(second, networkResourceSuffix, id, &refused); ok || !strings.Contains(diagText(refused), "Duplicate create token") {
		t.Errorf("another alias could create the held ID: %v", refused)
	}
	guard, ok := checkDerivedDelete(t.Context(), first, deleteIdentity{id: id, uid: "uid"}, private, &ds)
	if !ok {
		t.Fatalf("the delete was refused: %v", ds)
	}
	guard.confirm(derivedIDScope{resourceType: networkResourceSuffix}, &ds)
	if _, ok := reserveCreatingDerivedID(second, networkResourceSuffix, id, &ds); !ok || ds.HasError() {
		t.Errorf("the ID stayed reserved after its delete: %v", ds)
	}
}

// Terraform can plan the second address before it reads the first. The
// provider that planned the create may have exited by then.
func TestReadingAHeldObjectWarnsAboutAnEarlierPlannedCreate(t *testing.T) {
	t.Setenv("TF_DATA_DIR", t.TempDir())
	const id = "tf-8538d29c4c35d37a"
	factory, closeRun := cliReservationStore("test", createrun.Open)
	planner, ok := factory().(*aiProvider)
	if !ok {
		t.Fatal("the CLI factory did not return an aiProvider")
	}
	var ds diag.Diagnostics
	if !reservePlannedDerivedID(&Meta{Endpoint: "https://api.example.test", derivedIDs: &planner.derivedIDs}, networkResourceSuffix, id, &ds) {
		t.Fatalf("the first plan was refused: %v", ds)
	}
	if err := closeRun(); err != nil {
		t.Fatal(err)
	}
	shareHeldCreateID(t.Context(), aliasMeta(t, createrun.Open), id, heldPrivate(t), &ds)
	if ds.HasError() || !strings.Contains(diagText(ds), heldTokenWarning) {
		t.Errorf("reading the held object should warn about the planned create: %v", ds)
	}
}

// A plan that creates nothing works without the shared store.
func TestReadingAHeldObjectNeedsNoReservationStore(t *testing.T) {
	t.Parallel()
	meta := aliasMeta(t, func() (*createrun.Run, error) { return nil, errors.New("cannot open") })
	var ds diag.Diagnostics
	shareHeldCreateID(t.Context(), meta, "tf-8538d29c4c35d37a", heldPrivate(t), &ds)
	if len(ds) != 0 {
		t.Errorf("reading a held object needed the reservation store: %v", ds)
	}
}
