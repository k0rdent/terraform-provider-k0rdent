package fake

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type fakeProject struct {
	id               string
	uid              string
	org              string
	region           string
	displayName      string
	description      string
	status           string
	createdAt        time.Time
	updatedAt        time.Time // createdAt until a PATCH moves it
	readsSinceDelete int
}

const teardownReads = 3

var projectSeeds = []fakeProject{
	{
		id: "demo", org: demoOrg, region: projectRegion, displayName: "Demo", status: "active",
		createdAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	},
	{
		id: "example", org: demoOrg, region: projectRegion, displayName: "Example", status: "active",
		createdAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	},
	{
		id: legacyProject, org: demoOrg, displayName: "Before regions", status: "active",
		createdAt: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC),
	},
}

const projectRegion = "us-texas-1"

const legacyProject = "before-regions"

var regionIDPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

var fakeRegions = []map[string]any{
	{"id": "global", "type": "global", "hostsProjects": false},
	{"id": projectRegion, "type": "regional", "hostsProjects": true},
}

func hostsProjects(region string) bool {
	for _, r := range fakeRegions {
		if r["id"] == region {
			return r["hostsProjects"] == true
		}
	}
	return false
}

var projectIDPattern = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

func seededOrganizations() map[string]bool {
	return map[string]bool{demoOrg: true, "org-empty": true}
}

func organizationBody(id string) map[string]any {
	return map[string]any{
		"id":                 id,
		"uid":                uidFor(scope{"global", ""}, "organization", id),
		"displayName":        strings.TrimPrefix(id, "org-"),
		"description":        organizationDescriptions[id],
		"status":             "active",
		"labels":             map[string]any{},
		"version":            1,
		"memberCount":        0,
		"pendingInviteCount": 0,
		"createdAt":          "2026-01-01T00:00:00Z",
		"updatedAt":          "2026-01-01T00:00:00Z",
		"selfLink":           "/v1/regions/global/organizations/" + id,
	}
}

const demoOrg = "org-demo"

var organizationDescriptions = map[string]string{demoOrg: "The organization the fake's projects are in"}

const projectSummaryPreview = 5

func (s *state) projectSummary(org string) map[string]any {
	var mine []*fakeProject
	active := 0
	for _, p := range projectKind.under(s.global(), "") {
		if p.org != org {
			continue
		}
		mine = append(mine, p)
		if p.status == "active" {
			active++
		}
	}
	slices.SortStableFunc(mine, func(a, b *fakeProject) int {
		if c := b.createdAt.Compare(a.createdAt); c != 0 {
			return c
		}
		return strings.Compare(b.id, a.id)
	})
	preview := []any{}
	for _, p := range mine[:min(len(mine), projectSummaryPreview)] {
		preview = append(preview, map[string]any{"id": p.id, "displayName": p.displayName, "status": p.status})
	}
	return map[string]any{"totalCount": len(mine), "activeCount": active, "projects": preview}
}

func (s *state) listOrganizations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// Mixed paging is refused before applying status filters.
	if organizationList.refusesMixed(w, q) {
		return
	}
	items := []any{}
	switch status := q.Get("status"); status {
	case "", "active":
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, id := range sortedMapKeys(s.organizations) {
			if scopedTo(r).seesOrganization(id) {
				items = append(items, organizationBody(id))
			}
		}
	case "suspended", "disabled", "provisioning", "failed", "deleting":
		writeJSON(w, http.StatusOK, map[string]any{"organizations": items, "totalCount": 0})
		return
	default:
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "status "+status+" is not one the list filters on")
		return
	}
	organizationList.serve(w, r, items)
}

func (s *state) getOrganization(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("orgId")
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.organizations[id] {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "not found: organization \""+id+"\"")
		return
	}
	body := organizationBody(id)
	body["projectSummary"] = s.projectSummary(id)
	writeJSON(w, http.StatusOK, body)
}

func (p *fakeProject) body() map[string]any {
	out := map[string]any{
		"id":             p.id,
		"uid":            p.uid,
		"organizationId": p.org,
		"status":         p.status,
		"displayName":    p.displayName,
		"description":    p.description,
		"createdAt":      p.createdAt.Format(time.RFC3339),
		"updatedAt":      p.updated().Format(time.RFC3339),
		"selfLink":       "/v1/regions/global/organizations/" + p.org + "/projects/" + p.id,
	}
	if p.region != "" {
		out["region"] = p.region
	}
	return out
}

func (p *fakeProject) updated() time.Time {
	if p.updatedAt.IsZero() {
		return p.createdAt
	}
	return p.updatedAt
}

func generatedProjectID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "proj-" + hex.EncodeToString(b), nil
}

// The caller holds s.mu.
func (s *state) projectInOrg(w http.ResponseWriter, r *http.Request) (*fakeProject, at, bool) {
	org, where := r.PathValue("orgId"), at{id: r.PathValue("project")}
	p, found := projectKind.rows(s.global())[where]
	if !found || p.org != org {
		projectKind.notFound(w, where.id)
		return nil, at{}, false
	}
	return p, where, true
}

func (s *state) createProjectInOrg(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("orgId")
	var body struct {
		ID          *string `json:"id"`
		DisplayName *string `json:"displayName"`
		Description *string `json:"description"`
		Region      *string `json:"region"`
	}
	if !decode(w, r, &body) {
		return
	}
	switch {
	case body.Region == nil || *body.Region == "":
		errorEnvelope(w, http.StatusUnprocessableEntity, "", "validation: region is required", nil)
		return
	case !regionIDPattern.MatchString(*body.Region):
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"validation: region "+*body.Region+" does not match the required pattern")
		return
	case !hostsProjects(*body.Region):
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"validation: region \""+*body.Region+"\" does not host projects")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.organizations[org] {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "not found: organization \""+org+"\"")
		return
	}
	id, err := generatedProjectID()
	if err != nil {
		apiError(w, http.StatusInternalServerError, "INTERNAL", "could not generate a project id: "+err.Error())
		return
	}
	if body.ID != nil && *body.ID != "" {
		id = *body.ID
		if !projectIDPattern.MatchString(id) || len(id) > 63 {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				"id "+id+" does not match the required pattern")
			return
		}
	}
	if _, found := projectKind.rows(s.global())[at{id: id}]; found {
		apiError(w, http.StatusConflict, "ALREADY_EXISTS", "conflict: slug \""+id+"\" already exists")
		return
	}

	p := &fakeProject{
		id: id, uid: s.global().newUID("project", id),
		org: org, region: *body.Region, status: "active", createdAt: time.Now().UTC(),
	}
	if body.DisplayName != nil {
		p.displayName = *body.DisplayName
	}
	if body.Description != nil {
		p.description = *body.Description
	}
	projectKind.put(s.global(), "", id, p)
	writeJSON(w, http.StatusCreated, p.body())
}

func (s *state) getProjectInOrg(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, where, ok := s.projectInOrg(w, r)
	if ok && projectKind.survives(w, s.global(), where, p) {
		writeJSON(w, http.StatusOK, p.body())
	}
}

func (s *state) updateProjectInOrg(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisplayName *string `json:"displayName"`
		Description *string `json:"description"`
		Region      *string `json:"region"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Region != nil {
		errorEnvelope(w, http.StatusConflict, "CONFLICT_IMMUTABLE",
			"conflict: a project's region cannot be changed after it is created",
			[]any{map[string]any{"reason": "CONFLICT_IMMUTABLE"}})
		return
	}
	if body.DisplayName == nil && body.Description == nil {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "at least one field must be provided")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, _, ok := s.projectInOrg(w, r)
	if !ok {
		return
	}
	if body.DisplayName != nil {
		p.displayName = *body.DisplayName
	}
	if body.Description != nil {
		p.description = *body.Description
	}
	p.updatedAt = time.Now().UTC()
	writeJSON(w, http.StatusOK, p.body())
}

func (s *state) deleteProjectInOrg(w http.ResponseWriter, r *http.Request) {
	const projectConflictPrefix = "conflict: project \""
	s.mu.Lock()
	defer s.mu.Unlock()

	p, where, ok := s.projectInOrg(w, r)
	if !ok {
		return
	}
	p.readsSinceDelete = 0
	if p.status == "deleting" {
		recordedConflict(w, projectConflictPrefix+p.id+"\" is already being deleted", "")
		return
	}
	if p.displayName == "fake-file-store-count-unavailable" {
		apiError(w, http.StatusServiceUnavailable, "UNAVAILABLE",
			"cannot confirm project \""+p.id+"\" holds no file stores")
		return
	}
	// The project retains registered file stores until their teardown completes.
	held, stores := 0, 0
	for sc, o := range s.scopes {
		if sc.project != p.id {
			continue
		}
		held += len(o.clusters)
		stores += len(o.fileStores) + o.unconfirmedFileStores()
	}
	if stores > 0 {
		apiError(w, http.StatusConflict, "CONFLICT", projectConflictPrefix+p.id+"\" still has "+
			strconv.Itoa(stores)+" file store(s); delete them before deleting the project")
		return
	}
	if held > 0 {
		apiError(w, http.StatusConflict, "CONFLICT", projectConflictPrefix+p.id+"\" still has "+
			strconv.Itoa(held)+" cluster(s); delete them before deleting the project")
		return
	}
	projectKind.tearDown(s.global(), where, p)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) listProjectsInOrg(w http.ResponseWriter, r *http.Request) {
	org, q := r.PathValue("orgId"), r.URL.Query()
	status := q.Get("status")
	switch status {
	case "", "active", "suspended", "disabled", "deleting":
	default:
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"status "+status+" is not one a project can be listed by")
		return
	}
	search := strings.ToLower(q.Get("search"))

	s.mu.Lock()
	defer s.mu.Unlock()
	items := []any{}
	for _, p := range projectKind.under(s.global(), "") {
		if p.org != org || (status != "" && p.status != status) {
			continue
		}
		if search != "" && !strings.Contains(p.id, search) && !strings.Contains(strings.ToLower(p.displayName), search) {
			continue
		}
		items = append(items, p.body())
	}
	projectInOrgList.serve(w, r, items)
}
