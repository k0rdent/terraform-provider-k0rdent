package fake

import (
	"fmt"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxCapacityGiB = 1024 * 1024 // 1 PiB, the schema maximum
	maxConsumers   = 64
)

const (
	consumerDriftsMarker      = "fake-drifts"
	consumerUnknownHostMarker = "fake-unknown-host"
)

const consumerUngrantableMarker = "fake-ungrantable"

const expansionFailsMarker = "fake-expansion-fails"

// The two markers below fail one change and let the next accepted update repair it.
const expansionFailsOnceMarker = "fake-expansion-fails-once"

const revokeFailsOnceMarker = "fake-revoke-fails-once"

const updateSettlingMarker = "fake-update-settling"

func storageError(w http.ResponseWriter, status int, reason, message string) {
	errorEnvelope(w, status, "", message, []any{map[string]any{"reason": reason}})
}

type fakeShareType struct {
	id             string
	displayName    string
	capabilities   map[string]string
	maxCapacityGiB int64 // 0 means the class sets no ceiling
}

var shareTypeFixture = []fakeShareType{
	{
		id: "archive", displayName: "Archive",
		capabilities: map[string]string{"protocol": "nfs", "tier": "archive", "redundancy": "erasure-coded"},
	},
	{
		id: "general", displayName: "General purpose",
		capabilities: map[string]string{"protocol": "nfs", "tier": "capacity", "redundancy": "replicated"},
	},
	{
		id: "high-speed", displayName: "High speed",
		capabilities:   map[string]string{"protocol": "nfs", "tier": "performance", "redundancy": "replicated"},
		maxCapacityGiB: 8192,
	},
}

func (s *state) findShareType(id string) (fakeShareType, bool) {
	for _, st := range s.shareTypes {
		if st.id == id {
			return st, true
		}
	}
	return fakeShareType{}, false
}

func shareTypeJSON(region string, st fakeShareType) map[string]any {
	out := map[string]any{
		"id":           st.id,
		"displayName":  st.displayName,
		"capabilities": st.capabilities,
		"selfLink":     regionPath(region) + "/storage/share-types/" + st.id,
		"state":        "active",
		"reconciling":  false,
		"etag":         "rev-1",
		"createdAt":    fixedTime,
		"updatedAt":    fixedTime,
	}
	if st.maxCapacityGiB > 0 {
		out["maxCapacityGiB"] = st.maxCapacityGiB
	}
	return out
}

func (s *state) listShareTypes(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	items := make([]any, 0, len(s.shareTypes))
	for _, st := range s.shareTypes {
		items = append(items, shareTypeJSON(region, st))
	}
	shareTypeList.serve(w, r, items)
}

func (s *state) getShareType(w http.ResponseWriter, r *http.Request) {
	st, ok := s.findShareType(r.PathValue("id"))
	if !ok {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "no such share type")
		return
	}
	writeJSON(w, http.StatusOK, shareTypeJSON(r.PathValue("region"), st))
}

type fakeConsumerNetwork struct {
	Type       string  `json:"type"`
	MacAddress *string `json:"macAddress,omitempty"`
	GUID       *string `json:"guid,omitempty"`
}

type fakeConsumer struct {
	Ref         string               `json:"ref"`
	Type        *string              `json:"type,omitempty"`
	AccessLevel *string              `json:"accessLevel,omitempty"`
	MountPath   *string              `json:"mountPath,omitempty"`
	Network     *fakeConsumerNetwork `json:"network,omitempty"`
}

// The default is never written back: an entry sent without type reads back without one.
func (c fakeConsumer) kind() string {
	if c.Type == nil {
		return "ipAddress"
	}
	return *c.Type
}

type fakeConsumerStatus struct {
	ref         string
	addresses   []string
	state       string
	target      string // where this entry settles once it has been read enough times
	reason      string // FileStoreConsumerStateReason token, on a settled failure
	reads       int
	narrowed    bool
	networkType string
	refused     bool // the backend will refuse this revocation
	stopped     bool // it did, and the entry stays `deleting` until the next update
}

type fakeFileStore struct {
	id             string
	uid            string
	shareType      string
	capacityGiB    int64
	displayName    *string
	description    *string
	consumers      []fakeConsumer
	statuses       []*fakeConsumerStatus // a superset of consumers, keyed by ref
	createStatuses []*fakeConsumerStatus
	operation      *fakeOperation
	changing       bool // operation is a change to the active store, not its create
	rev            int
	seq            int // creation order, for the newest-first list
	createdAt      time.Time
	updatedAt      time.Time
	state          string
	reads          int

	expanding    bool
	expandReads  int
	expandFailed bool
	delivered    int64  // capacity after the last successful resize
	usedGiB      *int64 // nil until measured, and only the harness measures

	failedOnce bool // the marker has already triggered a failure

	refusedBusy     bool
	refusedSettling bool

	absoluteSelfLink bool
}

func advanceFileStore(_ *objects, fs *fakeFileStore) (bool, error) {
	if holdsUntilRefused(fs.state, fs.displayName, fs.refusedBusy) {
		return false, nil
	}
	was := fs.state
	settle(&fs.state, &fs.reads, fs.displayName)
	if was == "creating" && fs.state != was {
		// Settling counts as a modification, so an etag read while creating goes stale.
		fs.rev++
	}
	return false, nil
}

// beginChange starts an operation on an active store for either an update or a
// grant repair initiated by the platform.
func (fs *fakeFileStore) beginChange() {
	if fs.operation != nil && fs.operation.status == "running" {
		return
	}
	fs.createStatuses = nil
	fs.changing = true
	fs.operation = &fakeOperation{executionID: newUUID(), status: "running", startedAt: time.Now().UTC().Format(time.RFC3339Nano)}
}

// finishChange completes the operation and updates the etag.
func (fs *fakeFileStore) finishChange() {
	if !fs.changing || fs.state != "active" || fs.expanding || fs.applying() {
		return
	}
	fs.changing = false
	fs.rev++
	fs.operation.completedAt = time.Now().UTC().Format(time.RFC3339Nano)
	fs.operation.status = "succeeded"
	if fs.stopped() {
		fs.operation.status = "failed"
	}
}

// stopped reports a failed change that only another update starts again.
func (fs *fakeFileStore) stopped() bool {
	return fs.expandFailed || slices.ContainsFunc(fs.statuses, func(cs *fakeConsumerStatus) bool { return cs.stopped })
}

// resume starts everything a failed change left undone, as any accepted update does.
func (fs *fakeFileStore) resume() {
	if fs.expandFailed {
		fs.expanding, fs.expandReads, fs.expandFailed = true, 0, false
	}
	for _, cs := range fs.statuses {
		if cs.stopped {
			cs.stopped, cs.reads = false, 0
		}
	}
}

func (fs *fakeFileStore) finishCreate() {
	if fs.changing || fs.operation == nil || fs.operation.status != "running" || fs.state == "creating" ||
		(fs.state == "active" && applyingStatuses(fs.createStatuses)) {
		return
	}
	fs.operation.completedAt = time.Now().UTC().Format(time.RFC3339Nano)
	fs.operation.status = "succeeded"
	if fs.state == "failed" {
		fs.operation.status = "failed"
		fs.operation.message = "storage_failed (ref: fake-execution-1)"
		return
	}
	for _, cs := range fs.createStatuses {
		if cs.state == "failed" {
			fs.operation.status = "failed"
			fs.operation.message = strings.ToLower(cs.reason) + " (ref: fake-execution-1)"
			return
		}
	}
}

func (fs *fakeFileStore) etag() string { return fmt.Sprintf("rev-%d", fs.rev) }

// Still true on a failed store, as the schema says. A drifted consumer doesn't hold it.
func (fs *fakeFileStore) reconciling() bool {
	if fs.state != "active" || fs.expanding || fs.stopped() {
		return true
	}
	return fs.applying()
}

func (fs *fakeFileStore) applying() bool {
	return applyingStatuses(fs.statuses)
}

func applyingStatuses(statuses []*fakeConsumerStatus) bool {
	for _, cs := range statuses {
		if cs.state == "creating" || cs.state == "deleting" && !cs.stopped {
			return true
		}
	}
	return false
}

func (s *state) listFileStores(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	state, shareType, consumer := query.Get("state"), query.Get("shareType"), query.Get("consumer")
	switch state {
	case "", "creating", "active", "deleting", "failed":
	default:
		storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "state must be creating, active, deleting or failed, got "+state)
		return
	}
	if shareType != "" {
		if _, ok := s.findShareType(shareType); !ok {
			storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "no share type named "+shareType+" in this region")
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	stores, _ := fileStoreKind.list(w, r, o)

	sort.SliceStable(stores, func(i, j int) bool { return stores[i].seq > stores[j].seq })

	items := make([]any, 0, len(stores))
	for _, fs := range stores {
		if (state != "" && fs.state != state) || (shareType != "" && fs.shareType != shareType) {
			continue
		}
		if consumer == "" || holdsConsumer(fs, consumer) {
			items = append(items, s.fileStoreJSON(o, fs))
		}
	}
	fileStoreList.serve(w, r, items)
}

func holdsConsumer(fs *fakeFileStore, ref string) bool {
	for _, c := range fs.consumers {
		if c.Ref == ref || c.Ref == normalizeAddress(ref) {
			return true
		}
	}
	return false
}

func (s *state) createFileStore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          *string         `json:"id"`
		ShareType   string          `json:"shareType"`
		CapacityGiB int64           `json:"capacityGiB"`
		DisplayName *string         `json:"displayName"`
		Description *string         `json:"description"`
		Consumers   *[]fakeConsumer `json:"consumers"`
	}
	if !decode(w, r, &body) {
		return
	}
	class, ok := s.findShareType(body.ShareType)
	if !ok {
		storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"no share type named "+body.ShareType+" in this region")
		return
	}
	if body.CapacityGiB <= 0 || body.CapacityGiB > maxCapacityGiB {
		storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			fmt.Sprintf("capacityGiB must be between 1 and %d, got %d", maxCapacityGiB, body.CapacityGiB))
		return
	}
	if refusal := shareTypeCapacityRefusal(class, body.CapacityGiB); refusal != "" {
		storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", refusal)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, ok := fileStoreKind.admit(s, w, r)
	if !ok {
		return
	}
	id, ok := fileStoreKind.claim(s, w, o, "", body.ID)
	if !ok {
		return
	}

	consumers, statuses := []fakeConsumer{}, []*fakeConsumerStatus{}
	if body.Consumers != nil {
		var refusal string
		consumers, statuses, refusal = o.resolveConsumers(*body.Consumers)
		if refusal != "" {
			storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", refusal)
			return
		}
	}

	s.seq++
	now := time.Now().UTC()
	fs := &fakeFileStore{
		id: id, uid: o.newUID("file_store", id), shareType: body.ShareType, capacityGiB: body.CapacityGiB,
		displayName: body.DisplayName, description: body.Description,
		consumers: consumers, statuses: statuses, createStatuses: cloneConsumerStatuses(statuses),
		operation: &fakeOperation{executionID: newUUID(), status: "running", startedAt: now.Format(time.RFC3339Nano)},
		rev:       1, seq: s.seq, createdAt: now, updatedAt: now,
		state: "creating", delivered: body.CapacityGiB,
	}
	fileStoreKind.put(o, "", id, fs)

	writeBody(w, http.StatusCreated, s.fileStoreJSON(o, fs))
}

func (s *state) getFileStore(w http.ResponseWriter, r *http.Request) {
	serveObject(s, w, r, fileStoreKind, s.fileStoreJSON)
}

func (s *state) fileStoreAbsoluteLinkHarness(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fs, ok := s.in(r).fileStores[at{id: r.PathValue("id")}]
	if !ok {
		http.Error(w, "no such file store", http.StatusNotFound)
		return
	}
	fs.absoluteSelfLink = true
	w.WriteHeader(http.StatusNoContent)
}

// fileStoreUsageHarness sets the store's measured usage for a test. API v1.3.2
// has fields for these measurements but doesn't collect them.
func (s *state) fileStoreUsageHarness(w http.ResponseWriter, r *http.Request) {
	used, err := strconv.ParseInt(r.PathValue("gib"), 10, 64)
	if err != nil || used < 0 {
		http.Error(w, "usage must be a whole number of GiB", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fs, ok := s.in(r).fileStores[at{id: r.PathValue("id")}]
	if !ok {
		http.Error(w, "no such file store", http.StatusNotFound)
		return
	}
	fs.usedGiB = &used
	w.WriteHeader(http.StatusNoContent)
}

func observeFileStore(o *objects, fs *fakeFileStore) {
	fs.statuses = advanceStatuses(fs.statuses)
	fs.createStatuses = advanceStatuses(fs.createStatuses)
	if o.sweepGroupGrants(fs) {
		fs.beginChange()
	}
	fs.finishCreate()
	if fs.expanding {
		// An expansion requested during creation continues after the create operation
		// finishes.
		fs.beginChange()
	}
	if fs.expanding {
		fs.expandReads++
		if fs.expandReads > settleAfter+2 {
			fs.expanding = false
			fs.expandFailed = fs.capacityGiB > fs.delivered && fs.failsExpansion()
			if !fs.expandFailed {
				fs.delivered = fs.capacityGiB
			}
		}
	}
	fs.finishChange()
}

func (fs *fakeFileStore) failsExpansion() bool {
	if !nameCarries(fs.displayName, expansionFailsOnceMarker) {
		return nameCarries(fs.displayName, expansionFailsMarker)
	}
	fails := !fs.failedOnce
	fs.failedOnce = true
	return fails
}

type fileStorePatch struct {
	DisplayName *string         `json:"displayName"`
	Description *string         `json:"description"`
	CapacityGiB *int64          `json:"capacityGiB"`
	Consumers   *[]fakeConsumer `json:"consumers"`
	Etag        *string         `json:"etag"`
	ShareType   *string         `json:"shareType"`
}

func (s *state) updateFileStore(w http.ResponseWriter, r *http.Request) {
	var body fileStorePatch
	if !decode(w, r, &body) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	fs, _, ok := fileStoreKind.find(w, r, o)
	if !ok {
		return
	}

	if !fs.admitPatch(w, body) {
		return
	}
	if body.CapacityGiB != nil && !s.checkFileStoreCapacity(w, fs, *body.CapacityGiB) {
		return
	}

	var consumers []fakeConsumer
	var statuses []*fakeConsumerStatus
	if body.Consumers != nil {
		var refusal string
		consumers, statuses, refusal = o.resolvePatchedConsumers(fs.statuses, *body.Consumers)
		if refusal != "" {
			storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", refusal)
			return
		}
	}

	fs.displayName = patchString(fs.displayName, body.DisplayName)
	fs.description = patchString(fs.description, body.Description)
	fs.resume()
	if body.CapacityGiB != nil {
		fs.applyCapacity(*body.CapacityGiB)
	}
	if body.Consumers != nil {
		fs.consumers = consumers
		fs.statuses = mergeConsumerStatuses(fs.statuses, statuses)
		fs.refuseRevocationOnce()
	}
	if fs.expanding || fs.applying() {
		fs.beginChange()
	}
	fs.rev++
	fs.updatedAt = time.Now().UTC()

	writeBody(w, http.StatusOK, s.fileStoreJSON(o, fs))
}

func (fs *fakeFileStore) admitPatch(w http.ResponseWriter, body fileStorePatch) bool {
	switch {
	case body.ShareType != nil:
		storageError(w, http.StatusConflict, "CONFLICT_IMMUTABLE",
			"shareType is fixed for the life of the store; moving between classes is a data migration")
		return false
	case body.DisplayName == nil && body.Description == nil && body.CapacityGiB == nil && body.Consumers == nil:
		storageError(w, http.StatusBadRequest, "INVALID_ARGUMENT",
			"an etag-only body is not an update; send displayName, description, capacityGiB or consumers")
		return false
	case fs.state != "active":
		fs.refusedBusy = fs.refusedBusy || fs.state == "creating"
		storageError(w, http.StatusConflict, "CONFLICT_IN_USE",
			"the store is "+fs.state+" and does not accept updates")
		return false
	case nameCarries(fs.displayName, updateSettlingMarker) && !fs.refusedSettling:
		fs.refusedSettling = true
		storageError(w, http.StatusConflict, "CONFLICT_IN_USE",
			"a previous capacity change is still settling its quota accounting; retry shortly")
		return false
	case body.Etag != nil && *body.Etag != fs.etag():
		storageError(w, http.StatusConflict, "CONFLICT_VERSION",
			"the store has changed since it was read; re-read it and retry")
		return false
	}
	return true
}

func (fs *fakeFileStore) refuseRevocationOnce() {
	if fs.failedOnce || !nameCarries(fs.displayName, revokeFailsOnceMarker) {
		return
	}
	for _, cs := range fs.statuses {
		if cs.state == "deleting" {
			cs.refused, fs.failedOnce = true, true
		}
	}
}

func (fs *fakeFileStore) applyCapacity(capacity int64) {
	if capacity != fs.capacityGiB {
		fs.expanding, fs.expandReads, fs.expandFailed = true, 0, false
	}
	fs.capacityGiB = capacity
}

func (s *state) checkFileStoreCapacity(w http.ResponseWriter, fs *fakeFileStore, capacity int64) bool {
	if capacity < fs.capacityGiB && fs.usedGiB != nil && capacity < *fs.usedGiB {
		storageError(w, http.StatusConflict, "CONFLICT_CAPACITY_BELOW_USAGE",
			fmt.Sprintf("capacityGiB %d is below the %d GiB the store already holds", capacity, *fs.usedGiB))
		return false
	}
	if capacity > maxCapacityGiB {
		storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			fmt.Sprintf("capacityGiB must be at most %d, got %d", maxCapacityGiB, capacity))
		return false
	}
	class, _ := s.findShareType(fs.shareType)
	if refusal := shareTypeCapacityRefusal(class, capacity); refusal != "" {
		storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", refusal)
		return false
	}
	return true
}

func shareTypeCapacityRefusal(class fakeShareType, capacity int64) string {
	if class.maxCapacityGiB > 0 && capacity > class.maxCapacityGiB {
		return fmt.Sprintf("capacityGiB %d exceeds the %s class's maxCapacityGiB of %d",
			capacity, class.id, class.maxCapacityGiB)
	}
	return ""
}

func (o *objects) resolvePatchedConsumers(prior []*fakeConsumerStatus, desired []fakeConsumer) ([]fakeConsumer, []*fakeConsumerStatus, string) {
	for _, entry := range desired {
		if !strings.Contains(entry.Ref, consumerUnknownHostMarker) {
			continue
		}
		if slices.ContainsFunc(prior, func(status *fakeConsumerStatus) bool {
			return status.ref == entry.Ref && status.state == "failed"
		}) {
			return nil, nil, "instance group " + entry.Ref + " has member host(s) the infrastructure service does not know (srv-ghost)"
		}
	}
	return o.resolveConsumers(desired)
}

func (s *state) deleteFileStore(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "true"

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	fs, where, ok := fileStoreKind.find(w, r, o)
	if !ok {
		return
	}

	if fs.state == "creating" {
		storageError(w, http.StatusConflict, "CONFLICT_IN_USE",
			"the store is still creating; poll until it is active or failed, then delete")
		return
	}
	if force {
		if o.forcedFileStores == nil {
			o.forcedFileStores = make(map[string]fileStoreTombstone)
		}
		o.forcedFileStores[fs.uid] = fileStoreTombstone{id: fs.id}
		fileStoreKind.drop(o, where, fs)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if fs.state == "deleting" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if fs.state == "active" && len(fs.consumers) > 0 {
		storageError(w, http.StatusConflict, "CONFLICT_IN_USE",
			fmt.Sprintf("the store still lists %d consumer(s); clear them with a PATCH first, or delete with force=true",
				len(fs.consumers)))
		return
	}
	// Don't use reconciling() here. It can remain true after a change fails even
	// when the platform has stopped applying it.
	if fs.state == "active" && (fs.expanding || fs.applying()) {
		storageError(w, http.StatusConflict, "CONFLICT_IN_USE",
			"a change to the store is still being applied; wait until reconciling is false and retry")
		return
	}

	fileStoreKind.tearDown(o, where, fs)
	for _, cs := range fs.statuses {
		cs.state, cs.reads = "deleting", 0
	}
	w.WriteHeader(http.StatusNoContent)
}

type fileStoreTombstone struct {
	id        string
	confirmed bool
}

func (o *objects) unconfirmedFileStores() int {
	count := 0
	for _, store := range o.forcedFileStores {
		if !store.confirmed {
			count++
		}
	}
	return count
}

func (s *state) confirmFileStoreRemoval(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	id := r.PathValue("id")

	uids := o.fileStoreTombstones(id)
	switch len(uids) {
	case 0:
		for _, fs := range o.fileStores {
			if fs.uid == id {
				storageError(w, http.StatusConflict, "CONFLICT_IN_USE", "delete the file store before confirming removal")
				return
			}
		}
		fileStoreKind.notFound(w, id)
	case 1:
		uid := uids[0]
		tombstone := o.forcedFileStores[uid]
		tombstone.confirmed = true
		o.forcedFileStores[uid] = tombstone
		w.WriteHeader(http.StatusNoContent)
	default:
		storageError(w, http.StatusConflict, "CONFLICT_IN_USE", "confirm removal by UID: "+strings.Join(uids, ", "))
	}
}

func (o *objects) fileStoreTombstones(id string) []string {
	if _, ok := o.forcedFileStores[id]; ok {
		return []string{id}
	}
	if _, live := o.fileStores[at{id: id}]; live {
		return nil
	}
	var uids []string
	for uid, store := range o.forcedFileStores {
		if store.id == id {
			uids = append(uids, uid)
		}
	}
	sort.Strings(uids)
	return uids
}

func (o *objects) resolveConsumers(list []fakeConsumer) ([]fakeConsumer, []*fakeConsumerStatus, string) {
	if len(list) > maxConsumers {
		return nil, nil, fmt.Sprintf("a store holds at most %d consumers, got %d", maxConsumers, len(list))
	}

	consumers := make([]fakeConsumer, 0, len(list))
	statuses := make([]*fakeConsumerStatus, 0, len(list))
	seen := map[string]bool{}

	for _, entry := range list {
		status, refusal := o.resolveConsumer(&entry)
		if refusal != "" {
			return nil, nil, refusal
		}

		if seen[entry.Ref] {
			return nil, nil, "two consumers normalize to the same ref: " + entry.Ref
		}
		seen[entry.Ref] = true
		status.ref = entry.Ref
		consumers = append(consumers, entry)
		statuses = append(statuses, status)
	}
	return consumers, statuses, ""
}

func (o *objects) resolveConsumer(entry *fakeConsumer) (*fakeConsumerStatus, string) {
	// The contract lists `ro`, but the backend can only grant read-write.
	if entry.AccessLevel != nil && *entry.AccessLevel != "rw" {
		return nil, "accessLevel " + *entry.AccessLevel + " cannot be granted; only rw can"
	}
	if entry.MountPath != nil && !cleanAbsolutePath(*entry.MountPath) {
		return nil, "mountPath must be a clean absolute POSIX path, got " + *entry.MountPath
	}

	status := &fakeConsumerStatus{state: "creating", target: "active"}
	switch entry.kind() {
	case "ipAddress":
		if entry.Network != nil {
			return nil, "network is not valid on an ipAddress entry; ref is already the address"
		}
		address := normalizeAddress(entry.Ref)
		if address == "" {
			return nil, "ref " + entry.Ref + " is not a routable literal IPv4 host address"
		}
		entry.Ref, status.addresses = address, []string{address}
	case "instanceGroup":
		if refusal := o.resolveGroupConsumer(*entry, status); refusal != "" {
			return nil, refusal
		}
	default:
		return nil, "type must be ipAddress or instanceGroup, got " + entry.kind()
	}
	return status, ""
}

func (o *objects) resolveGroupConsumer(entry fakeConsumer, status *fakeConsumerStatus) string {
	if strings.Contains(entry.Ref, "/") {
		return "an instanceGroup ref is a bare id, not a URI: " + entry.Ref
	}
	if entry.Network == nil {
		return "an instanceGroup entry must name the network its grant is mounted over"
	}
	if refusal := groupNetworkRefusal(*entry.Network); refusal != "" {
		return refusal
	}

	group, ok := o.groups[at{id: entry.Ref}]
	if !ok {
		return "no instance group named " + entry.Ref + " in this project"
	}
	instances := o.instancesOf(group)
	if len(instances)+pendingMemberCount(group) == 0 {
		return "instance group " + entry.Ref + " has no members to grant"
	}

	status.networkType = entry.Network.Type
	if entry.Network.MacAddress != nil || entry.Network.GUID != nil {
		narrowed, matched := narrowedAddresses(instances, *entry.Network)
		if !matched {
			return "the selector on " + entry.Ref + " matches no interface on any member of the group"
		}
		if len(narrowed) == 0 {
			return "no member of instance group " + entry.Ref + " carries a grantable IPv4 address yet; " +
				"attach it once its machines are addressed (group_no_ready_hosts)"
		}
		status.addresses, status.narrowed = narrowed, true
		return ""
	}

	observation := observeGroupMembers(instances, entry.Network.Type)
	if len(observation.addresses) == 0 {
		return "no member of instance group " + entry.Ref + " carries a grantable IPv4 address yet; " +
			"attach it once its machines are addressed (group_no_ready_hosts)"
	}
	status.addresses = observation.addresses

	if strings.Contains(entry.Ref, consumerUngrantableMarker) {
		status.target, status.reason = "failed", "GROUP_NO_LONGER_GRANTABLE"
	}
	return ""
}

func groupNetworkRefusal(network fakeConsumerNetwork) string {
	switch {
	case network.Type == "ethernet" && network.GUID != nil:
		return "guid goes with type infiniband, not ethernet"
	case network.Type == "infiniband" && network.MacAddress != nil:
		return "macAddress goes with type ethernet, not infiniband"
	case network.Type != "ethernet" && network.Type != "infiniband":
		return "network.type must be ethernet or infiniband, got " + network.Type
	default:
		return ""
	}
}

// sweepGroupGrants reports whether it started a repair.
func (o *objects) sweepGroupGrants(fs *fakeFileStore) bool {
	if fs.state != "active" {
		return false
	}
	repairing := false
	for _, cs := range fs.statuses {
		group, ok := o.groups[at{id: cs.ref}]
		if !ok || cs.state != "active" || cs.narrowed {
			continue
		}
		observation := observeGroupMembers(o.instancesOf(group), cs.networkType)
		cs.updateMembership(observation)
		repairing = repairing || cs.state == "creating"
	}
	return repairing
}

func (cs *fakeConsumerStatus) updateMembership(observation groupMembers) {
	if slices.Equal(observation.addresses, cs.addresses) {
		return
	}
	if reason := cs.membershipFailure(observation); reason != "" {
		cs.state, cs.target, cs.reason, cs.reads = "failed", "failed", reason, 0
		return
	}
	cs.addresses = observation.addresses
	cs.state, cs.target, cs.reason, cs.reads = "creating", "active", "", 0
}

func (cs *fakeConsumerStatus) membershipFailure(observation groupMembers) string {
	switch {
	case len(observation.addresses) == 0 && (len(cs.addresses) == 0 || observation.hasDegraded):
		return "GROUP_NO_READY_HOSTS"
	case len(observation.addresses) == 0,
		strings.Contains(cs.ref, consumerDriftsMarker), strings.Contains(cs.ref, consumerUnknownHostMarker):
		return "GROUP_MEMBERSHIP_DRIFTED"
	default:
		return ""
	}
}

type groupMembers struct {
	addresses   []string
	hasDegraded bool
}

func observeGroupMembers(instances []fakeInstance, networkType string) groupMembers {
	var out groupMembers
	for _, in := range instances {
		if in.degraded {
			out.hasDegraded = true
			continue
		}
		address := in.ethernet
		if networkType == "infiniband" {
			address = in.ibA
		}
		out.addresses = append(out.addresses, address)
	}
	return out
}

func pendingMemberCount(g *instanceGroup) int {
	if g.state != "creating" && g.state != "updating" {
		return 0
	}
	var members int
	for _, pool := range g.provisioning {
		members += max(0, int(g.pools[pool]-g.held[pool]))
	}
	return members
}

func mergeConsumerStatuses(old, next []*fakeConsumerStatus) []*fakeConsumerStatus {
	wanted := map[string]bool{}
	for _, cs := range next {
		wanted[cs.ref] = true
	}

	merged := make([]*fakeConsumerStatus, 0, len(next)+len(old))
	merged = append(merged, next...)
	for _, cs := range old {
		if wanted[cs.ref] {
			continue
		}
		cs.state, cs.reads = "deleting", 0
		merged = append(merged, cs)
	}
	return merged
}

func advanceStatuses(statuses []*fakeConsumerStatus) []*fakeConsumerStatus {
	kept := statuses[:0]
	for _, cs := range statuses {
		cs.reads++
		if cs.reads > settleAfter+2 {
			if cs.state == "deleting" && (cs.refused || cs.stopped) {
				cs.refused, cs.stopped = false, true
				kept = append(kept, cs)
				continue
			}
			if cs.state == "deleting" {
				continue
			}
			if cs.state != cs.target {
				cs.state, cs.reads = cs.target, 0
			}
		}
		kept = append(kept, cs)
	}
	return kept
}

func cloneConsumerStatuses(statuses []*fakeConsumerStatus) []*fakeConsumerStatus {
	out := make([]*fakeConsumerStatus, 0, len(statuses))
	for _, cs := range statuses {
		clone := *cs
		out = append(out, &clone)
	}
	return out
}

func normalizeAddress(ref string) string {
	ip, err := netip.ParseAddr(ref)
	if err != nil || !ip.Is4() {
		return ""
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return ""
	}
	return ip.String()
}

func cleanAbsolutePath(p string) bool {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return false
	}
	return !strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

type fileStoreResponse struct {
	ID              string                   `json:"id"`
	ShareType       string                   `json:"shareType"`
	CapacityGiB     int64                    `json:"capacityGiB"`
	State           string                   `json:"state"`
	Reconciling     bool                     `json:"reconciling"`
	ETag            string                   `json:"etag"`
	SelfLink        string                   `json:"selfLink"`
	UID             string                   `json:"uid"`
	CreatedBy       string                   `json:"createdBy"`
	CreatedAt       string                   `json:"createdAt"`
	UpdatedAt       string                   `json:"updatedAt"`
	DisplayName     *string                  `json:"displayName,omitempty"`
	Description     *string                  `json:"description,omitempty"`
	Consumers       []fakeConsumer           `json:"consumers,omitempty"`
	ConsumerStatus  []fileStoreConsumerState `json:"consumerStatus,omitempty"`
	ExportLocations []fileStoreExport        `json:"exportLocations,omitempty"`
	Operation       map[string]any           `json:"operation,omitempty"`
	StateReason     string                   `json:"stateReason,omitempty"`
	StateMessage    string                   `json:"stateMessage,omitempty"`
	StatusReason    string                   `json:"statusReason,omitempty"`
}

type fileStoreConsumerState struct {
	Ref               string   `json:"ref"`
	State             string   `json:"state"`
	ResolvedAddresses []string `json:"resolvedAddresses"`
	StateReason       string   `json:"stateReason,omitempty"`
	StateMessage      string   `json:"stateMessage,omitempty"`
	StatusReason      string   `json:"statusReason,omitempty"`
}

type fileStoreExport struct {
	Protocol  string `json:"protocol"`
	Server    string `json:"server"`
	Path      string `json:"path"`
	Options   string `json:"options,omitempty"`
	Preferred bool   `json:"preferred,omitempty"`
	AdminOnly bool   `json:"adminOnly,omitempty"`
}

func (s *state) fileStoreJSON(o *objects, fs *fakeFileStore) fileStoreResponse {
	out := fileStoreResponse{
		ID: fs.id, ShareType: fs.shareType, CapacityGiB: fs.capacityGiB,
		State: fs.state, Reconciling: fs.reconciling(), ETag: fs.etag(),
		SelfLink: projectPath(o.scope.region, o.scope.project) + "/storage/file-stores/" + fs.id,
		UID:      fs.uid, CreatedBy: wantClientID,
		CreatedAt: fs.createdAt.Format(time.RFC3339), UpdatedAt: fs.updatedAt.Format(time.RFC3339),
		DisplayName: fs.displayName, Description: fs.description, Consumers: fs.consumers,
		ConsumerStatus: fs.consumerStatus(), ExportLocations: fs.exportLocations(s.kindStorageExports),
	}
	if fs.absoluteSelfLink {
		out.SelfLink = "https://api.example.invalid" + out.SelfLink
	}
	switch {
	case fs.state == "failed":
		out.StateReason, out.StateMessage = "STORAGE_FAILED", "storage_failed (ref: fake-execution-1)"
	case fs.state == "active" && fs.expandFailed:
		out.StateReason, out.StateMessage = "STORAGE_ERROR", "storage_error (ref: fake-execution-2)"
	}
	out.StatusReason = out.StateMessage
	if fs.operation != nil {
		out.Operation = fs.operation.json()
	}
	return out
}

func (fs *fakeFileStore) exportLocations(kindStorageExports bool) []fileStoreExport {
	if fs.state != "active" && fs.state != "deleting" {
		return nil
	}
	tenant := fileStoreExport{Protocol: "nfs", Server: "10.96.0.20", Path: "/exports/" + fs.id, Preferred: true}
	if kindStorageExports {
		return []fileStoreExport{tenant}
	}
	tenant.Options = "vers=4.1,hard"
	operator := fileStoreExport{Protocol: "nfs", Server: "10.97.0.20", Path: tenant.Path, AdminOnly: true}
	return []fileStoreExport{tenant, operator}
}

func (fs *fakeFileStore) consumerStatus() []fileStoreConsumerState {
	statuses := make([]fileStoreConsumerState, 0, len(fs.statuses))
	for _, cs := range fs.statuses {
		entry := fileStoreConsumerState{Ref: cs.ref, State: cs.state, ResolvedAddresses: cs.addresses}
		if cs.state == "failed" && cs.reason != "" {
			entry.StateReason = cs.reason
			entry.StateMessage = "(ref: fake-execution-1)"
			entry.StatusReason = strings.ToLower(cs.reason) + " (ref: fake-execution-1)"
		}
		if cs.stopped {
			entry.StateReason = "STORAGE_ERROR"
			entry.StateMessage = "(ref: fake-execution-2)"
			entry.StatusReason = "storage_error (ref: fake-execution-2)"
		}
		statuses = append(statuses, entry)
	}
	return statuses
}
