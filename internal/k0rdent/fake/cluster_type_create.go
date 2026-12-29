package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
)

type typeCreatePool struct {
	ID                string            `json:"id"`
	Role              string            `json:"role"`
	DisplayName       string            `json:"displayName"`
	MachineType       string            `json:"machineType"`
	NodeCountDefault  *int32            `json:"nodeCountDefault"`
	NodeCountMin      *int32            `json:"nodeCountMin"`
	NodeCountMax      *int32            `json:"nodeCountMax"`
	NetworkAttachment json.RawMessage   `json:"networkAttachment"`
	NodeNetwork       json.RawMessage   `json:"nodeNetwork"`
	Labels            map[string]string `json:"labels"`
	Taints            []fakeTaint       `json:"taints"`
}

type typeCreateRequest struct {
	ID            string           `json:"id"`
	Status        string           `json:"status"`
	DisplayName   string           `json:"displayName"`
	Description   string           `json:"description"`
	NetworkSchema json.RawMessage  `json:"networkSchema"`
	K8s           json.RawMessage  `json:"k8s"`
	NodePools     []typeCreatePool `json:"nodePools"`
}

type versionCreatePool struct {
	ID                string          `json:"id"`
	DisplayName       *string         `json:"displayName"`
	NodeCountDefault  *int32          `json:"nodeCountDefault"`
	NodeCountMin      *int32          `json:"nodeCountMin"`
	NodeCountMax      *int32          `json:"nodeCountMax"`
	MachineType       json.RawMessage `json:"machineType"`
	NetworkAttachment json.RawMessage `json:"networkAttachment"`
	NodeNetwork       json.RawMessage `json:"nodeNetwork"`
	Labels            json.RawMessage `json:"labels"`
	Taints            json.RawMessage `json:"taints"`
}

func (p versionCreatePool) empty() bool {
	return p.DisplayName == nil && p.NodeCountDefault == nil && p.NodeCountMin == nil &&
		p.NodeCountMax == nil && p.MachineType == nil && p.NetworkAttachment == nil &&
		p.NodeNetwork == nil && p.Labels == nil && p.Taints == nil
}

type versionCreateRequest struct {
	Status      string              `json:"status"`
	DisplayName *string             `json:"displayName"`
	Description *string             `json:"description"`
	K8s         json.RawMessage     `json:"k8s"`
	NodePools   []versionCreatePool `json:"nodePools"`
}

func metadataError(w http.ResponseWriter, msg string) {
	errorEnvelope(w, http.StatusUnprocessableEntity, "", "validation: "+msg, nil)
}

func (p typeCreatePool) fake() fakePool {
	return fakePool{
		id: p.ID, role: p.Role, displayName: p.DisplayName,
		def: p.NodeCountDefault, min: p.NodeCountMin, max: p.NodeCountMax,
		labels: p.Labels, taints: p.Taints,
	}
}

type catalogK8s struct {
	ClusterTemplateName    string `json:"clusterTemplateName"`
	ClusterTemplateVersion string `json:"clusterTemplateVersion"`
	K0sVersion             string `json:"k0sVersion"`
	NetworkOperatorProfile string `json:"networkOperatorProfile"`
}

func newTypeVersion(body typeCreateRequest) (fakeVersion, error) {
	version := fakeVersion{
		version: 1, status: body.Status, createdAt: fixedTime,
		poolMin: map[string]int32{}, poolMax: map[string]int32{},
		bmaasOnly: len(body.K8s) == 0 || string(body.K8s) == "null",
	}
	if version.status == "" {
		version.status = "available"
	}
	if !version.bmaasOnly {
		var k8s catalogK8s
		if err := json.Unmarshal(body.K8s, &k8s); err != nil {
			return fakeVersion{}, err
		}
		version.k0sVersion = k8s.K0sVersion
		version.networkOperatorProfile = k8s.NetworkOperatorProfile
		version.clusterTemplateName = k8s.ClusterTemplateName
		version.clusterTemplateVersion = k8s.ClusterTemplateVersion
	}
	var schema struct {
		VPCs []struct{ ID string } `json:"vpcs"`
	}
	if err := json.Unmarshal(body.NetworkSchema, &schema); err != nil {
		return fakeVersion{}, err
	}
	for _, vpc := range schema.VPCs {
		version.vpcs = append(version.vpcs, vpc.ID)
	}
	return version, nil
}

func (s *state) createClusterType(w http.ResponseWriter, r *http.Request) {
	var body typeCreateRequest
	if !decode(w, r, &body) {
		return
	}
	pools := make([]fakePool, 0, len(body.NodePools))
	isK8s := len(body.K8s) > 0 && string(body.K8s) != "null"
	for i, sent := range body.NodePools {
		pool := sent.fake()
		if msg := validatePoolMetadata(fmt.Sprintf("nodePools[%d]", i), pool, isK8s); msg != "" {
			metadataError(w, msg)
			return
		}
		pools = append(pools, pool)
	}

	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	if _, found := s.findInCatalog(body.ID); found {
		apiError(w, http.StatusConflict, "ALREADY_EXISTS", "a cluster type named "+body.ID+" already exists")
		return
	}
	version, err := newTypeVersion(body)
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot decode the request body: "+err.Error())
		return
	}
	version.versionID = uidFor(scope{region: r.PathValue("region")}, "cluster-type-version", body.ID+"/1")
	ct := fakeClusterType{
		id: body.ID, displayName: body.DisplayName, description: body.Description,
		status: version.status, version: 1, pools: pools, versions: []fakeVersion{version},
	}
	ct.ownControlPlane = slices.ContainsFunc(pools, func(pool fakePool) bool { return pool.role == controlPlane })
	ct.reservesPools = ct.ownControlPlane && s.workloadNodes
	s.catalog = append(s.catalog, ct)
	writeJSON(w, http.StatusCreated, clusterTypeJSON(r.PathValue("region"), ct, version))
}

func versionK8sEmpty(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var k8s struct {
		ClusterTemplateName    *json.RawMessage `json:"clusterTemplateName"`
		ClusterTemplateVersion *json.RawMessage `json:"clusterTemplateVersion"`
		K0sVersion             *json.RawMessage `json:"k0sVersion"`
		NodeNetwork            *json.RawMessage `json:"nodeNetwork"`
		NetworkProfile         *json.RawMessage `json:"networkOperatorProfile"`
	}
	if err := json.Unmarshal(raw, &k8s); err != nil {
		return false
	}
	return k8s.ClusterTemplateName == nil && k8s.ClusterTemplateVersion == nil &&
		k8s.K0sVersion == nil && k8s.NodeNetwork == nil && k8s.NetworkProfile == nil
}

func versionRequestEmpty(body versionCreateRequest) bool {
	return body.Status == "" && body.DisplayName == nil && body.Description == nil &&
		versionK8sEmpty(body.K8s) && len(body.NodePools) == 0
}

func versionMetadataError(w http.ResponseWriter, body versionCreateRequest) bool {
	for _, pool := range body.NodePools {
		if pool.ID == "" {
			metadataError(w, "nodePools[].id must not be empty")
			return true
		}
		if pool.empty() {
			metadataError(w, fmt.Sprintf("nodePools[] entry %q has no fields to change", pool.ID))
			return true
		}
		for _, field := range []struct {
			name string
			raw  json.RawMessage
		}{
			{"machineType", pool.MachineType},
			{"networkAttachment", pool.NetworkAttachment},
			{"nodeNetwork", pool.NodeNetwork},
			{"labels", pool.Labels},
			{"taints", pool.Taints},
		} {
			if field.raw != nil {
				metadataError(w, fmt.Sprintf("nodePools[%q].%s cannot be changed after the ClusterType is created; it is invariant across versions", pool.ID, field.name))
				return true
			}
		}
	}
	return false
}

func (s *state) addClusterTypeVersion(w http.ResponseWriter, r *http.Request) {
	var body versionCreateRequest
	if !decode(w, r, &body) {
		return
	}
	if versionRequestEmpty(body) {
		metadataError(w, "nothing to add")
		return
	}
	if versionMetadataError(w, body) {
		return
	}

	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	ct, index, found := s.findCatalogEntry(r.PathValue("id"))
	if !found {
		noSuchClusterType(w)
		return
	}
	previous := newestCatalogVersion(ct)
	if previous.version == 0 {
		noSuchClusterType(w)
		return
	}
	if !checkVersionPools(w, ct, previous, body) {
		return
	}
	version := previous
	if len(body.K8s) > 0 {
		k8s := catalogK8s{
			NetworkOperatorProfile: previous.networkOperatorProfile,
			ClusterTemplateName:    previous.clusterTemplateName,
			ClusterTemplateVersion: previous.clusterTemplateVersion,
		}
		if err := json.Unmarshal(body.K8s, &k8s); err != nil {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot decode the request body: "+err.Error())
			return
		}
		version.networkOperatorProfile = k8s.NetworkOperatorProfile
		version.clusterTemplateName = k8s.ClusterTemplateName
		version.clusterTemplateVersion = k8s.ClusterTemplateVersion
	}
	version.version++
	version.versionID = uidFor(scope{region: r.PathValue("region")}, "cluster-type-version",
		fmt.Sprintf("%s/%d", ct.id, version.version))
	version.status = body.Status
	if version.status == "" {
		version.status = "draft"
	}
	if body.DisplayName != nil {
		version.displayName = *body.DisplayName
	}
	if body.Description != nil {
		version.description = *body.Description
	}
	ct.versions = append(append([]fakeVersion(nil), ct.versions...), version)
	visible, _ := reportedVersion(ct, true)
	ct.version = visible.version
	ct.status = visible.status
	s.catalog[index] = ct
	w.Header().Set("Location", clusterTypePath(r.PathValue("region"), ct.id)+versionsSegment+version.versionID)
	writeJSON(w, http.StatusCreated, clusterTypeJSON(r.PathValue("region"), ct, version))
}

func newestCatalogVersion(ct fakeClusterType) fakeVersion {
	// Writes inherit the newest version, including a draft. A read can still
	// report an older available version until the new one is published.
	var previous fakeVersion
	for _, row := range ct.versions {
		if row.version > previous.version {
			previous = row
		}
	}
	return previous
}

func checkVersionPools(w http.ResponseWriter, ct fakeClusterType, previous fakeVersion, body versionCreateRequest) bool {
	active := map[string]bool{}
	for _, pool := range poolsForVersion(ct, previous) {
		active[pool.id] = true
	}
	for _, pool := range body.NodePools {
		if !active[pool.ID] {
			metadataError(w, fmt.Sprintf("node pool %q not found", pool.ID))
			return false
		}
	}
	return true
}
