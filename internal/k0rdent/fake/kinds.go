package fake

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
)

const deleteWaiterProbeReads = settleAfter + 1

var (
	projectKind = &kind[*fakeProject]{
		name:     "project",
		teardown: teardownReads,
		rows:     func(o *objects) table[*fakeProject] { return o.projects },
		advance:  func(*objects, *fakeProject) (bool, error) { return false, nil },
	}

	clusterKind = &kind[*cluster]{
		name:          "cluster",
		idPrefix:      "cluster",
		teardown:      settleAfter,
		slowTeardown:  slowReads,
		failsTeardown: clusterFailsTeardown,
		inDeletingProject: func(w http.ResponseWriter, project string) {
			recordedConflict(w, fmt.Sprintf("conflict: project %q is being deleted and cannot accept new clusters", project), "")
		},
		rows:    func(o *objects) table[*cluster] { return o.clusters },
		advance: (*objects).advance,
		gone: func(o *objects, c *cluster) {
			o.dropOwner("cluster", c.id, c.uid)
			o.release(c.instances(o))
		},
		duplicate: alreadyExists("cluster", ""),
	}

	instanceGroupKind = &kind[*instanceGroup]{
		name:          "instance group",
		idPrefix:      "group",
		detailed404:   true,
		teardown:      settleAfter,
		slowTeardown:  slowTeardownReads,
		failsTeardown: groupFailsTeardown,
		rows:          func(o *objects) table[*instanceGroup] { return o.groups },
		advance:       advanceGroup,
		gone: func(o *objects, g *instanceGroup) {
			o.dropOwner("instance_group", g.id, g.uid)
			o.release(o.instancesOf(g))
		},
		duplicate: alreadyExists("instance group", ""),
	}
)

var (
	networkKind = &kind[*fakeNetwork]{
		name:               "network",
		idPrefix:           "network",
		teardown:           settleAfter,
		refusesDeleteWhile: []string{"creating", "updating", "deleting"},
		children:           childRule{refusedWhile: []string{"deleting"}, refuse: inUse},
		rows:               func(o *objects) table[*fakeNetwork] { return o.networks },
		duplicate:          alreadyExists("network", ""),
	}

	subnetKind = &kind[*fakeSubnet]{
		name:           "subnet",
		parent:         networkKind,
		parentParam:    "networkId",
		idPrefix:       "subnet",
		teardown:       settleAfter,
		deletableWhile: []string{"active", "failed"},
		rows:           func(o *objects) table[*fakeSubnet] { return o.subnets },
		duplicate:      alreadyExists("subnet", " here"),
	}

	vpcKind = &kind[*fakeVPC]{
		name:     "vpc",
		children: childRule{onlyWhile: "active", refuse: inUse},
		rows:     func(o *objects) table[*fakeVPC] { return o.vpcs },
		advance: func(_ *objects, v *fakeVPC) (bool, error) {
			v.render.settle(&v.state, &v.reads, nil)
			return false, nil
		},
	}

	securityGroupKind = &kind[*fakeSecurityGroup]{
		name:            "security group",
		idPrefix:        "sg",
		detailed404:     true,
		teardown:        settleAfter,
		deletableWhile:  []string{"active", "failed"},
		deletingAgainOK: true,
		rows:            func(o *objects) table[*fakeSecurityGroup] { return o.groupsSec },
		advance: func(_ *objects, g *fakeSecurityGroup) (bool, error) {
			name := g.displayName
			if g.repaired {
				// The update applies the whole group again, so a create that
				// failed once doesn't fail every later write.
				name = nil
			}
			g.render.settle(&g.state, &g.reads, name)
			return false, nil
		},
		duplicate: alreadyExists("security group", ""),
	}

	peeringKind = &kind[*fakePeering]{
		name:           "vpc peering",
		parent:         vpcKind,
		parentParam:    "vpcId",
		idPrefix:       "peering",
		teardown:       settleAfter,
		deletableWhile: []string{"active", "failed"},
		rows:           func(o *objects) table[*fakePeering] { return o.peerings },
		duplicate:      alreadyExists("peering", " here"),
	}

	fileStoreKind = &kind[*fakeFileStore]{
		name:        "file store",
		idPrefix:    "fs",
		detailed404: true,
		inDeletingProject: func(w http.ResponseWriter, project string) {
			recordedConflict(w, fmt.Sprintf("conflict: project %q is being deleted and cannot accept new file stores", project),
				"CONFLICT_IN_USE")
		},
		// A file store stays visible after DELETE so the provider has to wait for it.
		teardown: deleteWaiterProbeReads,
		rows:     func(o *objects) table[*fakeFileStore] { return o.fileStores },
		advance:  advanceFileStore,
		observe:  observeFileStore,
		// Storage answers CONFLICT_DUPLICATE where compute answers ALREADY_EXISTS.
		duplicate: func(w http.ResponseWriter, id string) {
			storageError(w, http.StatusConflict, "CONFLICT_DUPLICATE",
				"a file store named "+id+" already exists in this project")
		},
	}
)

var webhookKind = &kind[*fakeWebhook]{
	name:    "webhook subscription",
	rows:    func(o *objects) table[*fakeWebhook] { return o.webhooks },
	advance: func(*objects, *fakeWebhook) (bool, error) { return false, nil },
}

type row interface {
	life() (state *string, reads *int, name *string)
}

type at struct{ parent, id string }

type table[T row] map[at]T

type kind[T row] struct {
	name        string
	parent      parentKind
	parentParam string
	idPrefix    string
	// Recorded per kind, not reasoned: one service answers both ways.
	detailed404        bool
	teardown           int
	slowTeardown       int
	failsTeardown      func(T) bool
	children           childRule
	inDeletingProject  func(w http.ResponseWriter, project string)
	deletableWhile     []string
	refusesDeleteWhile []string
	deletingAgainOK    bool

	rows      func(*objects) table[T]
	advance   func(*objects, T) (bool, error)
	observe   func(*objects, T)
	gone      func(*objects, T)
	duplicate func(w http.ResponseWriter, id string)
}

type childRule struct {
	onlyWhile    string
	refusedWhile []string
	refuse       func(w http.ResponseWriter, message string)
}

func bareConflict(w http.ResponseWriter, message string) {
	errorEnvelope(w, http.StatusConflict, "", message, nil)
}

type parentKind interface {
	notFound(w http.ResponseWriter, id string)
	missingOnCreate(w http.ResponseWriter, id string)
	stateIn(o *objects, id string) (string, bool)
	refuseChild(w http.ResponseWriter, id, state string) bool
}

func (k *kind[T]) notFound(w http.ResponseWriter, id string) {
	k.missing(w, id, k.detailed404)
}

// Detailed even where the kind's own 404 isn't, as recorded on v1.3.0-dev.4.
func (k *kind[T]) missingOnCreate(w http.ResponseWriter, id string) {
	k.missing(w, id, true)
}

func (k *kind[T]) missing(w http.ResponseWriter, id string, detailed bool) {
	message := fmt.Sprintf("not found: %s %q", k.name, id)
	var details []errorDetail
	if detailed {
		details = []errorDetail{{Reason: "NOT_FOUND", Message: message}}
	}
	writeBody(w, http.StatusNotFound, errorBody{Error: errorFields{
		Code: http.StatusNotFound, Message: message, RequestID: fakeRequestID, Details: details,
	}})
}

func (k *kind[T]) stateIn(o *objects, id string) (string, bool) {
	got, ok := k.rows(o)[at{id: id}]
	if !ok {
		return "", false
	}
	state, _, _ := got.life()
	return *state, true
}

func (k *kind[T]) refuseChild(w http.ResponseWriter, id, state string) bool {
	c := k.children
	if !slices.Contains(c.refusedWhile, state) && (c.onlyWhile == "" || state == c.onlyWhile) {
		return false
	}
	c.refuse(w, fmt.Sprintf("conflict: %s %q is %s and takes nothing new", k.name, id, state))
	return true
}

func (k *kind[T]) parentOf(w http.ResponseWriter, r *http.Request, o *objects) (string, bool) {
	if k.parent == nil {
		return "", true
	}
	id := r.PathValue(k.parentParam)
	if _, ok := k.parent.stateIn(o, id); !ok {
		k.parent.notFound(w, id)
		return "", false
	}
	return id, true
}

func (k *kind[T]) find(w http.ResponseWriter, r *http.Request, o *objects) (T, at, bool) {
	var none T
	parent, ok := k.parentOf(w, r, o)
	if !ok {
		return none, at{}, false
	}
	where := at{parent, r.PathValue("id")}
	got, ok := k.rows(o)[where]
	if !ok {
		k.notFound(w, where.id)
		return none, at{}, false
	}
	return got, where, true
}

func (k *kind[T]) read(w http.ResponseWriter, r *http.Request, o *objects) (T, bool) {
	got, where, ok := k.find(w, r, o)
	if !ok || !k.survives(w, o, where, got) {
		var none T
		return none, false
	}
	return got, true
}

func (k *kind[T]) survives(w http.ResponseWriter, o *objects, where at, got T) bool {
	state, reads, name := got.life()
	gone := false
	switch {
	case k.teardown > 0 && *state == "deleting":
		*reads++
		lasts := k.teardown
		if k.slowTeardown > 0 && nameCarries(name, deletesSlowly) {
			lasts = k.slowTeardown
		}
		gone = *reads >= lasts
		if gone && k.failsTeardown != nil && k.failsTeardown(got) {
			gone, *reads = false, 0
		}
	case k.advance != nil:
		var err error
		gone, err = k.advance(o, got)
		if err != nil {
			apiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return false
		}
	default:
		settle(state, reads, name)
	}
	if gone {
		k.drop(o, where, got)
		k.notFound(w, where.id)
		return false
	}
	if k.observe != nil {
		k.observe(o, got)
	}
	return true
}

func (k *kind[T]) list(w http.ResponseWriter, r *http.Request, o *objects) ([]T, bool) {
	parent, ok := k.parentOf(w, r, o)
	if !ok {
		return nil, false
	}
	return k.under(o, parent), true
}

func (k *kind[T]) under(o *objects, parent string) []T {
	var ids []string
	rows := k.rows(o)
	for where := range rows {
		if where.parent == parent {
			ids = append(ids, where.id)
		}
	}
	sort.Strings(ids)
	out := make([]T, 0, len(ids))
	for _, id := range ids {
		out = append(out, rows[at{parent, id}])
	}
	return out
}

func (k *kind[T]) admit(s *state, w http.ResponseWriter, r *http.Request) (*objects, string, bool) {
	project := r.PathValue("project")
	state, ok := projectKind.stateIn(s.global(), project)
	if !ok {
		projectKind.notFound(w, project)
		return nil, "", false
	}
	if state == "deleting" && k.inDeletingProject != nil {
		k.inDeletingProject(w, project)
		return nil, "", false
	}
	o := s.in(r)
	if k.parent == nil {
		return o, "", true
	}
	parent := r.PathValue(k.parentParam)
	state, ok = k.parent.stateIn(o, parent)
	if !ok {
		k.parent.missingOnCreate(w, parent)
		return nil, "", false
	}
	if k.parent.refuseChild(w, parent, state) {
		return nil, "", false
	}
	return o, parent, true
}

func (k *kind[T]) claim(s *state, w http.ResponseWriter, o *objects, parent string, sent *string) (string, bool) {
	id := ""
	if sent != nil && *sent != "" {
		id = *sent
	} else {
		s.seq++
		id = fmt.Sprintf("%s-%d", k.idPrefix, s.seq)
	}
	if _, taken := k.rows(o)[at{parent, id}]; taken {
		k.duplicate(w, id)
		return "", false
	}
	return id, true
}

func (k *kind[T]) put(o *objects, parent, id string, v T) {
	k.rows(o)[at{parent, id}] = v
}

func (k *kind[T]) drop(o *objects, where at, v T) {
	delete(k.rows(o), where)
	if k.gone != nil {
		k.gone(o, v)
	}
}

func (k *kind[T]) admitDelete(w http.ResponseWriter, where at, v T) bool {
	if k.deletableWhile == nil && k.refusesDeleteWhile == nil {
		return true
	}
	state, _, _ := v.life()
	switch {
	case *state == "deleting" && k.deletingAgainOK:
		w.WriteHeader(http.StatusNoContent)
		return false
	case slices.Contains(k.refusesDeleteWhile, *state),
		k.deletableWhile != nil && !slices.Contains(k.deletableWhile, *state):
		recordedConflict(w, fmt.Sprintf("conflict: %s %q cannot be deleted in current state", k.name, where.id),
			"CONFLICT_IN_USE")
		return false
	}
	return true
}

func (k *kind[T]) tearDown(o *objects, where at, v T) {
	if k.teardown == 0 {
		k.drop(o, where, v)
		return
	}
	state, reads, _ := v.life()
	*state, *reads = "deleting", 0
}

func alreadyExists(name, where string) func(http.ResponseWriter, string) {
	article := "a"
	if name[0] == 'i' {
		article = "an"
	}
	return func(w http.ResponseWriter, id string) {
		apiError(w, http.StatusConflict, "ALREADY_EXISTS", article+" "+name+" named "+id+" already exists"+where)
	}
}

func recordedConflict(w http.ResponseWriter, message, reason string) {
	var details []errorDetail
	if reason != "" {
		details = []errorDetail{{Reason: reason, Message: message}}
	}
	writeBody(w, http.StatusConflict, errorBody{Error: errorFields{
		Code: http.StatusConflict, Message: message, RequestID: fakeRequestID, Details: details,
	}})
}

type errorBody struct {
	Error errorFields `json:"error"`
}

type errorFields struct {
	Code      int           `json:"code"`
	Message   string        `json:"message"`
	RequestID string        `json:"requestId"`
	Details   []errorDetail `json:"details,omitempty"`
}

type errorDetail struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func (c *cluster) life() (*string, *int, *string) { return &c.state, &c.reads, c.displayName }
func (g *instanceGroup) life() (*string, *int, *string) {
	return &g.state, &g.reads, g.displayName
}
func (n *fakeNetwork) life() (*string, *int, *string) { return &n.state, &n.reads, n.displayName }
func (sub *fakeSubnet) life() (*string, *int, *string) {
	return &sub.state, &sub.reads, sub.displayName
}

func (v *fakeVPC) life() (*string, *int, *string) { return &v.state, &v.reads, nil }
func (g *fakeSecurityGroup) life() (*string, *int, *string) {
	return &g.state, &g.reads, g.displayName
}
func (p *fakePeering) life() (*string, *int, *string) { return &p.state, &p.reads, p.displayName }
func (fs *fakeFileStore) life() (*string, *int, *string) {
	return &fs.state, &fs.reads, fs.displayName
}
func (p *fakeProject) life() (*string, *int, *string) {
	return &p.status, &p.readsSinceDelete, nil
}

func serveObject[T row, Body any](s *state, w http.ResponseWriter, r *http.Request, k *kind[T], render func(*objects, T) Body) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	if item, ok := k.read(w, r, o); ok {
		writeBody(w, http.StatusOK, render(o, item))
	}
}

func serveObjects[T row](s *state, w http.ResponseWriter, r *http.Request, k *kind[T], page pager, render func(*objects, T) map[string]any, include func(T) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	items, ok := k.list(w, r, o)
	if !ok {
		return
	}
	body := make([]any, 0, len(items))
	for _, item := range items {
		if include == nil || include(item) {
			body = append(body, render(o, item))
		}
	}
	page.serve(w, r, body)
}
