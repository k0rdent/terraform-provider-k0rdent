package fake

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"regexp"
	"slices"
	"time"
)

var (
	serviceAccountKind = &kind[*fakeServiceAccount]{
		name: "service account",
		rows: func(o *objects) table[*fakeServiceAccount] { return o.serviceAccounts },
		gone: func(o *objects, sa *fakeServiceAccount) {
			for where := range o.credentials {
				if where.parent == sa.id {
					delete(o.credentials, where)
				}
			}
		},
		duplicate: func(w http.ResponseWriter, id string) {
			apiError(w, http.StatusConflict, "ALREADY_EXISTS", "conflict: service account \""+id+"\" already exists")
		},
	}

	credentialKind = &kind[*fakeCredential]{
		name:        "credential",
		parent:      serviceAccountKind,
		parentParam: "serviceAccountId",
		rows:        func(o *objects) table[*fakeCredential] { return o.credentials },
	}
)

var (
	serviceAccountIDPattern = regexp.MustCompile(`^sa-[a-z0-9]+(-[a-z0-9]+)*$`)
	serviceAccountScopes    = []string{"organization", "folder", "project"}
)

const (
	credentialLifetime   = 90 * 24 * time.Hour
	activeCredentialsMax = 5
)

type fakeRole struct {
	id, name string
	scopes   []string
}

var fakeRoles = []fakeRole{
	{"cluster-admin", "Cluster Admin", []string{"platform"}},
	{"compute-admin", "Compute Admin", []string{"platform", "org", "project"}},
	{"compute-member", "Compute Member", []string{"platform", "org", "project"}},
	{"compute-viewer", "Compute Viewer", []string{"platform", "org", "project"}},
	{"credentials-admin", "Credentials Admin", []string{"platform", "project"}},
	{"credentials-consumer", "Credentials Consumer", []string{"platform", "project"}},
	{"iam-admin", "IAM Admin", []string{"platform", "org"}},
	{"iam-viewer", "IAM Viewer", []string{"platform", "org"}},
	{"infrastructure-admin", "Infrastructure Admin", []string{"platform"}},
	{"infrastructure-member", "Infrastructure Member", []string{"platform"}},
	{"infrastructure-viewer", "Infrastructure Viewer", []string{"platform"}},
	{"organizations-admin", "Organizations Admin", []string{"platform", "org"}},
	{"organizations-member", "Organizations Member", []string{"platform", "org"}},
	{"organizations-viewer", "Organizations Viewer", []string{"platform", "org"}},
	{"platform-admin", "Platform Admin", []string{"platform"}},
	{"quota-admin", "Quota Admin", []string{"platform"}},
	{"storage-admin", "Storage Admin", []string{"platform"}},
}

var selfServicePermissions = []string{
	"iam.apikeys.create", "iam.apikeys.read", "iam.apikeys.update", "iam.apikeys.delete",
	"iam.apikeys.rotate", "iam.profile.read", "iam.profile.update",
}

func orgPath(org string) string { return "/v1/regions/global/organizations/" + org }

func invalidStatus(w http.ResponseWriter, status, allowed string) {
	apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "status "+status+" is not one of "+allowed)
}

func roleExists(id string) bool {
	return slices.ContainsFunc(fakeRoles, func(r fakeRole) bool { return r.id == id })
}

func (s *state) listRoles(w http.ResponseWriter, r *http.Request) {
	if roleList.refusesMixed(w, r.URL.Query()) {
		return
	}
	org := r.PathValue("orgId")
	items := []any{}
	for _, role := range fakeRoles {
		items = append(items, map[string]any{
			"id":          role.id,
			"uid":         uidFor(scope{"global", org}, "role", role.id),
			"displayName": role.name,
			"description": "The built-in " + role.name + " role.",
			"permissions": selfServicePermissions,
			"scopes":      role.scopes,
			"createdAt":   fixedTime,
			"updatedAt":   fixedTime,
			"version":     1,
			"selfLink":    orgPath(org) + "/iam/roles/" + role.id,
		})
	}
	roleList.serve(w, r, items)
}

type fakeServiceAccount struct {
	id, org     string
	displayName string
	description string
	scope       string
	scopeID     string
	roles       []string
	status      string
	createdAt   time.Time
	updatedAt   time.Time
}

type fakeCredential struct {
	id, account string
	secretHash  [32]byte
	expiresAt   time.Time
	createdAt   time.Time
}

func (sa *fakeServiceAccount) life() (*string, *int, *string) { return &sa.status, new(int), nil }
func (c *fakeCredential) life() (*string, *int, *string) {
	state := "active"
	return &state, new(int), nil
}

func (c *fakeCredential) expired(now time.Time) bool { return !now.Before(c.expiresAt) }

func (sa *fakeServiceAccount) clientID() string { return sa.id + "@" + sa.scopeID + ".iam" }

func (sa *fakeServiceAccount) body(o *objects) map[string]any {
	roles := sa.roles
	if roles == nil {
		roles = []string{}
	}
	body := map[string]any{
		"id":                    sa.id,
		"uid":                   uidFor(scope{"global", sa.org}, "service account", sa.id),
		"displayName":           sa.displayName,
		"clientId":              sa.clientID(),
		"scope":                 sa.scope,
		"scopeId":               sa.scopeID,
		"roles":                 roles,
		"status":                sa.status,
		"createdBy":             "usr-fake-admin",
		"createdAt":             sa.createdAt.Format(time.RFC3339),
		"updatedAt":             sa.updatedAt.Format(time.RFC3339),
		"activeCredentialCount": sa.activeCredentials(o, time.Now()),
		"selfLink":              orgPath(sa.org) + "/iam/service-accounts/" + sa.id,
	}
	if sa.description != "" {
		body["description"] = sa.description
	}
	return body
}

func (sa *fakeServiceAccount) activeCredentials(o *objects, now time.Time) int {
	n := 0
	for _, c := range credentialKind.under(o, sa.id) {
		if !c.expired(now) {
			n++
		}
	}
	return n
}

func (c *fakeCredential) body(org string, now time.Time) map[string]any {
	status := "active"
	if c.expired(now) {
		status = "expired"
	}
	return map[string]any{
		"id":               c.id,
		"uid":              uidFor(scope{"global", org}, "credential", c.id),
		"serviceAccountId": c.account,
		"status":           status,
		"expiresAt":        c.expiresAt.Format(time.RFC3339),
		"createdBy":        "usr-fake-admin",
		"createdAt":        c.createdAt.Format(time.RFC3339),
		"selfLink": orgPath(org) + "/iam/service-accounts/" + c.account +
			"/credentials/" + c.id,
	}
}

func (s *state) accountInOrg(w http.ResponseWriter, r *http.Request, param string) (*objects, *fakeServiceAccount, at, bool) {
	o := s.in(r)
	where := at{id: r.PathValue(param)}
	sa, found := serviceAccountKind.rows(o)[where]
	if !found || sa.org != r.PathValue("orgId") {
		serviceAccountKind.notFound(w, where.id)
		return nil, nil, at{}, false
	}
	return o, sa, where, true
}

func accountFields(w http.ResponseWriter, displayName, description *string, roles *[]string) bool {
	switch {
	case displayName != nil && (*displayName == "" || len(*displayName) > 255):
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "displayName must be 1 to 255 characters")
		return false
	case description != nil && len(*description) > 1024:
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "description must be at most 1024 characters")
		return false
	}
	if roles != nil {
		for _, role := range *roles {
			if !roleExists(role) {
				errorEnvelope(w, http.StatusUnprocessableEntity, "", "validation error: role \""+role+"\" does not exist", nil)
				return false
			}
		}
	}
	return true
}

func distinct(roles []string) []string {
	out := []string{}
	for _, r := range roles {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

type serviceAccountCreate struct {
	ID          *string   `json:"id"`
	DisplayName *string   `json:"displayName"`
	Description *string   `json:"description"`
	Scope       *string   `json:"scope"`
	ScopeID     *string   `json:"scopeId"`
	Roles       *[]string `json:"roles"`
}

func (s *state) createServiceAccount(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("orgId")
	var body serviceAccountCreate
	if !decode(w, r, &body) {
		return
	}
	if !body.valid(w) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.admitServiceAccountScope(w, org, *body.Scope, *body.ScopeID) {
		return
	}

	id := ""
	if body.ID != nil && *body.ID != "" {
		id = *body.ID
		if !serviceAccountIDPattern.MatchString(id) || len(id) < 4 || len(id) > 63 {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				"id "+id+" does not match sa-[a-z0-9]+(-[a-z0-9]+)*")
			return
		}
	} else {
		id = "sa-" + randomHexString(4)
	}
	o := s.in(r)
	if _, ok := serviceAccountKind.claim(s, w, o, "", &id); !ok {
		return
	}

	now := time.Now().UTC().Truncate(time.Second)
	sa := &fakeServiceAccount{
		id: id, org: org, displayName: *body.DisplayName, scope: *body.Scope, scopeID: *body.ScopeID,
		status: "active", createdAt: now, updatedAt: now,
	}
	if body.Description != nil {
		sa.description = *body.Description
	}
	if body.Roles != nil {
		sa.roles = distinct(*body.Roles)
	}
	serviceAccountKind.put(o, "", id, sa)
	writeJSON(w, http.StatusCreated, sa.body(o))
}

func (body serviceAccountCreate) valid(w http.ResponseWriter) bool {
	switch {
	case body.DisplayName == nil || body.Scope == nil || body.ScopeID == nil:
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "displayName, scope and scopeId are required")
		return false
	case !slices.Contains(serviceAccountScopes, *body.Scope):
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "scope "+*body.Scope+" is not one of organization, folder, project")
		return false
	case *body.ScopeID == "":
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "scopeId is required")
		return false
	case !accountFields(w, body.DisplayName, body.Description, body.Roles):
		return false
	}
	return true
}

func (s *state) admitServiceAccountScope(w http.ResponseWriter, org, scope, scopeID string) bool {
	switch scope {
	case "organization":
		if scopeID != org {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				"an organization-scoped service account's scopeId is its organization, "+org)
			return false
		}
	case "project":
		if p, ok := projectKind.rows(s.global())[at{id: scopeID}]; !ok || p.org != org {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				"scopeId \""+scopeID+"\" is not a project in organization "+org)
			return false
		}
	}
	return true
}

func (s *state) getServiceAccount(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, sa, _, ok := s.accountInOrg(w, r, "id"); ok {
		writeJSON(w, http.StatusOK, sa.body(o))
	}
}

func (s *state) updateServiceAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisplayName *string   `json:"displayName"`
		Description *string   `json:"description"`
		Roles       *[]string `json:"roles"`
		Status      *string   `json:"status"`
	}
	if !decode(w, r, &body) {
		return
	}
	switch {
	case body.DisplayName == nil && body.Description == nil && body.Roles == nil && body.Status == nil:
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "at least one field must be provided")
		return
	case body.Status != nil && *body.Status != "active" && *body.Status != "disabled":
		invalidStatus(w, *body.Status, "active, disabled")
		return
	case !accountFields(w, body.DisplayName, body.Description, body.Roles):
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, sa, _, ok := s.accountInOrg(w, r, "id")
	if !ok {
		return
	}
	if body.DisplayName != nil {
		sa.displayName = *body.DisplayName
	}
	if body.Description != nil {
		sa.description = *body.Description
	}
	if body.Roles != nil {
		sa.roles = distinct(*body.Roles)
	}
	if body.Status != nil {
		sa.status = *body.Status
	}
	sa.updatedAt = time.Now().UTC().Truncate(time.Second)
	writeJSON(w, http.StatusOK, sa.body(o))
}

func (s *state) deleteServiceAccount(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, sa, where, ok := s.accountInOrg(w, r, "id")
	if !ok {
		return
	}
	serviceAccountKind.tearDown(o, where, sa)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) listServiceAccounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if serviceAccountList.refusesMixed(w, q) {
		return
	}
	scopeName, scopeID, status := q.Get("scope"), q.Get("scopeId"), q.Get("status")
	switch {
	case !slices.Contains(serviceAccountScopes, scopeName) || scopeID == "":
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "scope and scopeId are required")
		return
	case status != "" && status != "active" && status != "disabled":
		invalidStatus(w, status, "active, disabled")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, org := s.in(r), r.PathValue("orgId")
	items := []any{}
	for _, sa := range serviceAccountKind.under(o, "") {
		if sa.org != org || sa.scope != scopeName || sa.scopeID != scopeID || (status != "" && sa.status != status) {
			continue
		}
		items = append(items, sa.body(o))
	}
	serviceAccountList.serve(w, r, items)
}

func (s *state) createServiceAccountCredential(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpiresAt *time.Time `json:"expiresAt"`
	}
	if r.ContentLength != 0 && !decode(w, r, &body) {
		return
	}
	now := time.Now().UTC().Truncate(time.Second)
	if body.ExpiresAt != nil && !body.ExpiresAt.After(now) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "expiresAt is in the past")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, sa, _, ok := s.accountInOrg(w, r, "serviceAccountId")
	if !ok {
		return
	}
	if sa.activeCredentials(o, now) >= activeCredentialsMax {
		recordedConflict(w, "conflict: service account \""+sa.id+"\" already has 5 active credentials; "+
			"delete one before creating another", "")
		return
	}

	secret := s.credentialMarker + randomHexString(24)
	c := &fakeCredential{
		id: "cred-" + randomHexString(16), account: sa.id, secretHash: sha256.Sum256([]byte(secret)),
		expiresAt: now.Add(credentialLifetime), createdAt: now,
	}
	if body.ExpiresAt != nil {
		c.expiresAt = body.ExpiresAt.UTC()
	}
	credentialKind.put(o, sa.id, c.id, c)
	answer := c.body(sa.org, now)
	answer["clientSecret"] = secret
	writeJSON(w, http.StatusCreated, answer)
}

func (s *state) credentialOf(w http.ResponseWriter, r *http.Request) (*objects, *fakeServiceAccount, *fakeCredential, at, bool) {
	o, sa, _, ok := s.accountInOrg(w, r, "serviceAccountId")
	if !ok {
		return nil, nil, nil, at{}, false
	}
	c, where, ok := credentialKind.find(w, r, o)
	return o, sa, c, where, ok
}

func (s *state) getServiceAccountCredential(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, sa, c, _, ok := s.credentialOf(w, r); ok {
		writeJSON(w, http.StatusOK, c.body(sa.org, time.Now()))
	}
}

func (s *state) deleteServiceAccountCredential(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, _, c, where, ok := s.credentialOf(w, r); ok {
		credentialKind.tearDown(o, where, c)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *state) listServiceAccountCredentials(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if credentialList.refusesMixed(w, q) {
		return
	}
	status := q.Get("status")
	if status != "" && status != "active" && status != "expired" {
		invalidStatus(w, status, "active, expired")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, sa, _, ok := s.accountInOrg(w, r, "serviceAccountId")
	if !ok {
		return
	}
	now := time.Now()
	items := []any{}
	for _, c := range credentialKind.under(o, sa.id) {
		row := c.body(sa.org, now)
		if status == "" || row["status"] == status {
			items = append(items, row)
		}
	}
	credentialList.serve(w, r, items)
}

func (s *state) serviceAccountMints(clientID, secret string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.scopes[scope{}]
	if !ok {
		return false
	}
	now := time.Now()
	hash := sha256.Sum256([]byte(secret))
	for _, sa := range serviceAccountKind.under(o, "") {
		if !same(clientID, sa.clientID()) || sa.status != "active" {
			continue
		}
		for _, c := range credentialKind.under(o, sa.id) {
			if !c.expired(now) && subtle.ConstantTimeCompare(hash[:], c.secretHash[:]) == 1 {
				return true
			}
		}
	}
	return false
}

func randomHexString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
