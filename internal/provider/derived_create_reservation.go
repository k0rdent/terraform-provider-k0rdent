package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

const generatedIDPrefix = "tf-"

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type derivedCreateSlot struct {
	endpoint, id string
}

// derivedIDScope is the region, project (or organization), and resource type
// that qualify a derived ID on a platform endpoint.
type derivedIDScope struct {
	target       clusterTarget
	resourceType string
}

func (s derivedIDScope) derive(token string) string {
	return sdk.DeriveCreateID(s.target.project, s.target.region, s.resourceType, token)
}

// explicitID is a configured ID whose create token lets a create adopt the
// object that already has it. Only clusters, networks and security groups do.
type explicitID struct {
	scope derivedIDScope
	id    string
}

// slot qualifies the ID, because another project or resource type can use the
// same one for a different object.
func (e explicitID) slot() string {
	return fmt.Sprintf("%s/%s/%s/%s", e.scope.resourceType, e.scope.target.region, e.scope.target.project, e.id)
}

type heldCreateID struct {
	scope        derivedIDScope
	endpoint, id string
}

func rememberPriorCreateID(ctx context.Context, state tfsdk.State, private privateState, meta *Meta, resourceType string, ds *diag.Diagnostics) {
	if state.Raw.IsNull() || ds.HasError() || meta == nil || meta.derivedIDs == nil {
		return
	}
	var id, region, scope types.String
	scopeAttr := nameProject
	if resourceType == projectResourceSuffix {
		scopeAttr = nameOrganizationID
	}
	ds.Append(state.GetAttribute(ctx, path.Root("id"), &id)...)
	ds.Append(state.GetAttribute(ctx, path.Root(nameRegion), &region)...)
	ds.Append(state.GetAttribute(ctx, path.Root(scopeAttr), &scope)...)
	target, known := knownTarget(meta, region, scope)
	if !ds.HasError() && known && id.ValueString() != "" {
		meta.derivedIDs.prior.Store(heldCreateID{derivedIDScope{target, resourceType}, meta.Endpoint, id.ValueString()}, struct{}{})
		shareHeldCreateID(ctx, meta, id.ValueString(), private, ds)
	}
}

func rememberRefreshedCreateID(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, meta *Meta, resourceType string) {
	if id := heldStateID(ctx, resp.State); meta != nil && id != "" {
		meta.heldPlans.read(id)
	}
	rememberPriorCreateID(ctx, resp.State, req.Private, meta, resourceType, &resp.Diagnostics)
}

// shareHeldCreateID records an object held in state as already created, so a
// create at a second address stops in this run, under any provider alias. The
// plan only warns, because a refused plan also stops `terraform destroy`.
// Without a shared store no create goes ahead, so a failure here is safe. An
// imported object has no receipt, so only its own provider knows its ID.
func shareHeldCreateID(ctx context.Context, meta *Meta, id string, private privateState, ds *diag.Diagnostics) {
	uid := heldUID(ctx, private)
	receipt, _ := derivedReceiptKey.get(ctx, private)
	if uid == "" || receipt == "" {
		return
	}
	reservation := openCreatingReservation(meta, id)
	if reservation.run == nil {
		return
	}
	first, err := reservation.swap(createrun.Creation{}, createrun.Creation{UID: uid, Receipt: receipt})
	if err != nil || !first {
		return
	}
	// The other address can be planned before this one is read.
	planned, err := reservation.run.PlannedCreate(meta.Endpoint, id)
	if planned && err == nil {
		warnHeldCreateToken(id, ds)
	}
}

func warnHeldCreateToken(id string, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root(createTokenAttribute), "The create token is already used by an object in state",
		fmt.Sprintf("This plan creates %q at one address while state holds an object with that ID at another. An apply that makes its own plan refuses the create. Applying a saved plan can leave both addresses managing one object. Make `create_token` unique per instance before applying.", id))
}

func holdsDerivedID(meta *Meta, scope derivedIDScope, id string) bool {
	if meta == nil || meta.derivedIDs == nil {
		return false
	}
	_, held := meta.derivedIDs.prior.Load(heldCreateID{scope, meta.Endpoint, id})
	return held
}

func refuseHeldDerivedCreateID(meta *Meta, scope derivedIDScope, id string, ds *diag.Diagnostics) bool {
	if !holdsDerivedID(meta, scope, id) {
		return false
	}
	addHeldDerivedIDError(id, ds)
	return true
}

func reservePlannedDerivedID(meta *Meta, resourceType, id string, ds *diag.Diagnostics) bool {
	return reservePlan(meta, resourceType, id, false, ds)
}

// reserveHeldDerivedID reserves the replacement of a row this provider holds,
// so the created object on record is the row's own.
func reserveHeldDerivedID(meta *Meta, resourceType, id string, ds *diag.Diagnostics) bool {
	return reservePlan(meta, resourceType, id, true, ds)
}

func reservePlan(meta *Meta, resourceType, id string, held bool, ds *diag.Diagnostics) bool {
	if meta == nil || meta.derivedIDs == nil {
		return true
	}
	slot := derivedCreateSlot{endpoint: meta.Endpoint, id: id}
	run, unshared := meta.derivedIDs.shared()
	if unshared != nil {
		return reportDerivedReservation(resourceType, id, false, unshared, ds)
	}
	_, duplicate := meta.plannedDerivedIDs.LoadOrStore(slot, struct{}{})
	var err error
	if !duplicate && run != nil {
		// An apply plans again what this run's plan already warned about.
		var replanned bool
		replanned, err = run.PlannedCreate(slot.endpoint, slot.id)
		if err == nil {
			duplicate, err = run.ReservePlan(slot.endpoint, slot.id)
		}
		if err == nil && !duplicate && !held && !replanned {
			var created createrun.Creation
			created, err = run.ReadCreation(slot.endpoint, slot.id)
			if created != (createrun.Creation{}) {
				warnHeldCreateToken(id, ds)
			}
		}
	}
	return reportDerivedReservation(resourceType, id, duplicate, err, ds)
}

// Only embedded providers without a CLI opener use local reservations.
// CLI aliases must share a store, even when the opener returns no error.
func (ids *derivedCreateIDs) shared() (*createrun.Run, error) {
	if ids.run == nil {
		return nil, nil
	}
	run, err := ids.run()
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, errors.New("no shared reservation store is available for this CLI run")
	}
	return run, nil
}

type creatingReservation struct {
	ids      *derivedCreateIDs
	plan     *sync.Map
	slot     derivedCreateSlot
	run      *createrun.Run
	unshared error
}

// openCreatingReservation records a shared-store failure so creates and
// deletes can stop instead of falling back to process-local evidence.
func openCreatingReservation(meta *Meta, id string) creatingReservation {
	if meta == nil || meta.derivedIDs == nil {
		return creatingReservation{}
	}
	reservation := creatingReservation{
		ids: meta.derivedIDs, plan: &meta.plannedDerivedIDs,
		slot: derivedCreateSlot{endpoint: meta.Endpoint, id: id},
	}
	reservation.run, reservation.unshared = reservation.ids.shared()
	return reservation
}

func (r creatingReservation) swap(prior, next createrun.Creation) (bool, error) {
	if r.run != nil {
		return r.run.SwapCreation(r.slot.endpoint, r.slot.id, prior, next)
	}
	switch {
	case prior == (createrun.Creation{}):
		_, loaded := r.ids.creating.LoadOrStore(r.slot, next)
		return !loaded, nil
	case next == (createrun.Creation{}):
		return r.ids.creating.CompareAndDelete(r.slot, prior), nil
	default:
		return r.ids.creating.CompareAndSwap(r.slot, prior, next), nil
	}
}

func (r creatingReservation) read() (createrun.Creation, error) {
	if r.run != nil {
		return r.run.ReadCreation(r.slot.endpoint, r.slot.id)
	}
	current, exists := r.ids.creating.Load(r.slot)
	if !exists {
		return createrun.Creation{}, nil
	}
	creation, ok := current.(createrun.Creation)
	if !ok {
		return createrun.Creation{}, errors.New("invalid derived create reservation")
	}
	return creation, nil
}

type pendingDerivedCreate struct {
	reservation creatingReservation
	receipt     string
}

func reserveCreatingDerivedID(meta *Meta, resourceType, id string, ds *diag.Diagnostics) (pendingDerivedCreate, bool) {
	reservation := openCreatingReservation(meta, id)
	if reservation.ids == nil {
		return pendingDerivedCreate{}, true
	}
	if reservation.unshared != nil {
		return pendingDerivedCreate{}, reportDerivedReservation(resourceType, id, false, reservation.unshared, ds)
	}
	receipt, err := randomHex(16)
	if err != nil {
		return pendingDerivedCreate{}, reportDerivedReservation(resourceType, id, false, err, ds)
	}
	acquired, err := reservation.swap(createrun.Creation{}, createrun.Creation{Receipt: receipt})
	return pendingDerivedCreate{reservation: reservation, receipt: receipt}, reportDerivedReservation(resourceType, id, !acquired, err, ds)
}

func reportDerivedReservation(resourceType, id string, duplicate bool, err error, ds *diag.Diagnostics) bool {
	if err != nil {
		ds.AddAttributeError(path.Root(createTokenAttribute), "Could not reserve the derived create ID",
			"The provider could not check whether another instance in this run needs the same ID. "+err.Error())
		return false
	}
	if duplicate {
		ds.AddAttributeError(path.Root(createTokenAttribute), "Duplicate create token for "+ResourceName(resourceType),
			fmt.Sprintf("Another instance in this configuration derives the same ID, %q, from the same `create_token`. Make `create_token` unique per instance. Include `each.key` for `for_each` or `count.index` for `count`. If this replaces a tainted resource, change its token.\n\n"+refusedDestroyAdvice, id))
	}
	return !duplicate
}

var derivedReceiptKey = privateKey[string]{"derived_create_receipt", "the derived create receipt"}

func (p pendingDerivedCreate) record(ctx context.Context, private privateWriter, ds *diag.Diagnostics) {
	if p.receipt != "" {
		ds.Append(derivedReceiptKey.set(ctx, private, p.receipt)...)
	}
}

func (p pendingDerivedCreate) release(ds *diag.Diagnostics) {
	if p.receipt == "" {
		return
	}
	r := p.reservation
	released, err := r.swap(createrun.Creation{Receipt: p.receipt}, createrun.Creation{})
	if err != nil {
		ds.AddWarning("Could not release the derived create ID", err.Error())
	}
	if !released {
		return
	}
	if r.run != nil {
		if err := r.run.ReleasePlan(r.slot.endpoint, r.slot.id); err != nil {
			ds.AddWarning("Could not release the planned derived create ID", err.Error())
		}
	}
	r.plan.Delete(r.slot)
}

func (p pendingDerivedCreate) confirm(uid string, ds *diag.Diagnostics) {
	if p.receipt == "" || uid == "" || ds.HasError() {
		return
	}
	pending := createrun.Creation{Receipt: p.receipt}
	confirmed := createrun.Creation{UID: uid, Receipt: p.receipt}
	swapped, err := p.reservation.swap(pending, confirmed)
	switch {
	case err != nil:
		ds.AddWarning("Could not record the derived create", err.Error())
	case !swapped:
		ds.AddWarning("Could not record the derived create", "This run no longer holds the reservation for the created object.")
	}
}

type derivedDelete struct {
	reservation creatingReservation
	current     createrun.Creation
}

func checkDerivedDelete(ctx context.Context, meta *Meta,
	identity deleteIdentity, private privateState, ds *diag.Diagnostics) (derivedDelete, bool) {
	if planned, _ := plannedDerivedIDKey.get(ctx, private); planned != "" && planned == identity.id {
		addReusedDerivedIDError(planned, ds)
		return derivedDelete{}, false
	}
	// v0.1.0 generated IDs of the same shape without recording a receipt.
	// The normal delete UID check is sufficient for those objects.
	receipt, _ := derivedReceiptKey.get(ctx, private)
	if receipt == "" {
		return derivedDelete{}, true
	}
	reservation := openCreatingReservation(meta, identity.id)
	if reservation.ids == nil {
		return derivedDelete{}, true
	}
	if reservation.unshared != nil {
		ds.AddError("Could not check the derived create before deleting", reservation.unshared.Error()+". Restore access to the shared reservation directory and retry the destroy.")
		return derivedDelete{}, false
	}
	current, err := reservation.read()
	if err != nil {
		ds.AddError("Could not check the derived create before deleting", err.Error()+". Restore access to the shared reservation directory and retry the destroy.")
		return derivedDelete{}, false
	}
	sameUID := current.UID != "" && current.UID == identity.uid
	sameReceipt := current.Receipt == receipt
	if !sameUID && (current.UID != "" || !sameReceipt) {
		current = createrun.Creation{}
	}
	return derivedDelete{reservation: reservation, current: current}, true
}

func (d derivedDelete) confirm(scope derivedIDScope, ds *diag.Diagnostics) {
	if d.reservation.ids == nil || ds.HasError() {
		return
	}
	if d.current.Receipt != "" {
		if _, err := d.reservation.swap(d.current, createrun.Creation{}); err != nil {
			ds.AddWarning("Could not release the derived create ID", err.Error())
			return
		}
	}
	slot := d.reservation.slot
	d.reservation.ids.prior.Delete(heldCreateID{scope, slot.endpoint, slot.id})
	d.reservation.plan.Delete(slot)
}
