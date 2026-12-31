package acceptance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// Sweepers, in the terraform-plugin-testing style: each managed kind
// registers one with resource.AddTestSweepers, and
//
//	make sweep SWEEP_REGION=<region> SWEEP_CONFIRM=<endpoint host>
//
// runs the sweepers against whatever API the provider's environment names,
// children first. They exist for one case: an acceptance run against a real
// stack that was killed before its destroys ran. On finite hardware a leaked
// cluster holds machines somebody else needs, and nothing else would ever
// remove it.
//
// A manual sweep takes only acc- IDs. A release sweep also looks for
// walkthrough and storage IDs and only writes to objects with recorded UIDs.

// sweepPrefix is the only prefix a manual sweep accepts.
const sweepPrefix = "acc-"

// sweepConfirm has to name the endpoint's host before anything is swept, as
// LIVE_CONFIRM does for `make live`, so an environment left pointing at the
// wrong stack fails rather than deleting from it.
const sweepConfirm = "SWEEP_CONFIRM"

// guardSweep is the manual sweep rule: an id that doesn't
// start with sweepPrefix is refused, whatever the list that found it said.
// It sits in sweepOne, on the path to the delete, rather than in the lists,
// so a list that matched more than it should can't get anything past it.
func guardSweep(kind, id string) error {
	prefix := sweepPrefix
	if strings.HasPrefix(id, prefix) && len(id) > len(prefix) {
		return nil
	}
	return fmt.Errorf("refusing to sweep %s %q: only an id that starts with %q is one this suite made",
		kind, id, prefix)
}

// ours is whether a listed object is a sweep candidate at all, so that a list
// full of other people's objects doesn't read as a list full of refusals.
func ours(id string) bool { return guardSweep("", id) == nil }

// sweeper is one kind's cleanup.
type sweeper struct {
	// kind is the resource suffix, so the registered name is the resource's
	// own type name.
	kind string
	// recordKind is the kind in a UID record.
	recordKind string
	// after names the kinds that have to be swept first, because the platform
	// refuses to delete this kind while one of those still references it.
	after []string
	sweep func(context.Context, *sweepRun) error
}

// sweepers is every kind's cleanup, in an order that already puts every kind
// after what it names in `after`, so runSweepers can walk it top to bottom.
// TestSweepersComeAfterWhatTheyNeed holds the order to that.
//
// The VPC security-group binding has none. It's a property of a VPC rather
// than an object, and the VPC goes with the cluster or group that owns it.
var sweepers = []sweeper{
	{kind: "file_store", recordKind: "file store", sweep: sweepFileStores},
	{kind: "vpc_peering", recordKind: "VPC peering", sweep: sweepPeerings},
	{kind: "kubernetes_cluster", recordKind: "cluster", after: []string{"file_store", "vpc_peering"}, sweep: sweepClusters},
	{kind: "instance_group", recordKind: "instance group", after: []string{"file_store", "vpc_peering"}, sweep: sweepInstanceGroups},
	{kind: "subnet", recordKind: "subnet", after: []string{"kubernetes_cluster", "instance_group"}, sweep: sweepSubnets},
	{kind: "network", recordKind: "network", after: []string{"subnet"}, sweep: sweepNetworks},
	{kind: "security_group", recordKind: "security group", after: []string{"kubernetes_cluster", "instance_group"}, sweep: sweepSecurityGroups},
	{kind: "project", recordKind: "project", after: []string{"network", "security_group"}, sweep: sweepProjects},
	{kind: "webhook_subscription", recordKind: "webhook subscription", sweep: sweepWebhookSubscriptions},
}

func init() {
	for _, s := range sweepers {
		var deps []string
		for _, d := range s.after {
			deps = append(deps, provider.ResourceName(d))
		}
		resource.AddTestSweepers(provider.ResourceName(s.kind), &resource.Sweeper{
			Name:         provider.ResourceName(s.kind),
			Dependencies: deps,
			F: func(region string) error {
				run, err := sweepRunFor(region)
				if err != nil {
					return err
				}
				return s.sweep(context.Background(), run)
			},
		})
	}
}

// sweeping is whether `go test` was asked to sweep rather than test. The
// flag is terraform-plugin-testing's, so it has to be parsed first.
func sweeping() bool {
	f := flag.Lookup("sweep")
	return f != nil && f.Value.String() != ""
}

// runSweepers runs every sweeper for the requested regions in order, which is how the
// acceptance run checks the sweepers, and returns every failure rather than
// the first.
func runSweepers(region string) error {
	run, err := newSweepRun(region)
	if err != nil {
		return err
	}
	if run.names == nil || run.snapshot {
		return errors.Join(run.sweepAll(), run.damageError())
	}
	ctx := context.Background()
	err = errors.Join(run.recoverSweepCreates(ctx), run.sweepMade(ctx), run.damageError())
	check := &sweepRun{meta: run.meta, region: region, names: run.names, before: run.before, made: run.made, verify: true}
	listErr := check.listProjects()
	if listErr == nil {
		listErr = check.sweepAll()
	}
	// Exact reads can check every recorded scope, including regions the
	// invocation didn't authorize for deletes.
	run.made = run.allMade
	return errors.Join(err, listErr, run.verifyMade(ctx))
}

func (r *sweepRun) sortedMade() []realapi.SweepObject {
	return slices.SortedFunc(maps.Keys(r.made), func(a, b realapi.SweepObject) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Region, b.Region),
			cmp.Compare(a.Project, b.Project), cmp.Compare(a.Parent, b.Parent), cmp.Compare(a.UID, b.UID))
	})
}

func (r *sweepRun) sweepMade(ctx context.Context) error {
	objects := r.sortedMade()
	var errs []error
	for _, s := range sweepers {
		for _, o := range objects {
			if o.Kind == s.recordKind {
				errs = append(errs, r.sweepMadeObject(ctx, o))
			}
		}
	}
	return errors.Join(errs...)
}

func (r *sweepRun) sweepMadeObject(ctx context.Context, o realapi.SweepObject) error {
	if r.wasBefore(o) {
		if o.Kind == "file store" && sweepScopeMatchesAPI(o) {
			code, _, err := r.readExactSweepObject(ctx, o, sendOnce)
			if err == nil && code == http.StatusNotFound {
				return nil // manually removed since the snapshot
			}
		}
		return fmt.Errorf("%s %q was there before this run, so the sweep leaves it alone", o.Kind, o.ID)
	}
	if !sweepScopeMatchesAPI(o) {
		return fmt.Errorf("refusing to sweep %s %q: no address in region %q, project %q and parent %q", o.Kind, o.ID, o.Region, o.Project, o.Parent)
	}
	return r.sweepUntilGone(ctx, o, true)
}

func sweepScopeMatchesAPI(o realapi.SweepObject) bool {
	switch o.Kind {
	case "project":
		return o.Region == "" && o.Project == ""
	case "webhook subscription":
		return o.Region == "" && o.Project == "" && o.Parent == ""
	case "VPC peering", "subnet":
		return true
	default:
		return o.Parent == ""
	}
}

func (r *sweepRun) verifyMade(ctx context.Context) error {
	var errs []error
	for _, o := range r.sortedMade() {
		errs = append(errs, r.verifyMadeObject(ctx, o))
	}
	return errors.Join(errs...)
}

var (
	errNoSweepRead     = errors.New("no exact GET")
	errSweepStillThere = errors.New("still there (GET answered 200)")
)

func (r *sweepRun) verifyMadeObject(ctx context.Context, o realapi.SweepObject) error {
	where := fmt.Sprintf("%s %q in region %q, project %q and parent %q", o.Kind, o.ID, o.Region, o.Project, o.Parent)
	var prior error
	err := r.until(ctx, where, func(ctx context.Context) (bool, error) {
		done, err := r.verifyMadeRead(ctx, o)
		// Keep the last read problem if the polling deadline interrupts a read.
		if !done && prior != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return false, prior
		}
		prior = err
		return done, err
	})
	if err == errSweepStillThere {
		return fmt.Errorf("%s is %w", where, err)
	}
	if err != nil {
		return fmt.Errorf("%s couldn't be proven gone: %w", where, err)
	}
	return nil
}

func (r *sweepRun) verifyMadeRead(ctx context.Context, o realapi.SweepObject) (bool, error) {
	// The final pass polls at the sweep's interval.
	code, view, err := r.readExactSweepObject(ctx, o, sendOnce)
	switch {
	case errors.Is(err, errNoSweepRead):
		return true, err
	case err != nil || retrySweepRequest(code):
		return false, sweepProblem(o, "GET", code, err)
	case sweepReadShowsGone(o, code, view):
		return true, nil
	case code == http.StatusOK:
		if uid, ok := view.UID.(string); ok && strings.EqualFold(uid, o.UID) {
			return true, errSweepStillThere
		}
		return true, fmt.Errorf("GET answered %d without a valid UID", code)
	default:
		return true, sweepProblem(o, "GET", code, nil)
	}
}

func sweepReadShowsGone(o realapi.SweepObject, code int, view sweepView) bool {
	uid, ok := view.UID.(string)
	return code == http.StatusNotFound || code == http.StatusOK && ok && realapi.ValidSweepUID(uid) && !strings.EqualFold(uid, o.UID)
}

func (r *sweepRun) damageError() error {
	if len(r.damaged) == 0 {
		return nil
	}
	return fmt.Errorf("damaged hardware sweep list:\n%s", strings.Join(r.damaged, "\n"))
}

func (r *sweepRun) sweepAll() error {
	var errs []error
	regions := strings.Split(r.region, ",")
	for _, s := range sweepers {
		for i, region := range regions {
			if i > 0 && (s.kind == "project" || s.kind == "webhook_subscription") {
				break
			}
			run := *r
			run.region = region
			if err := s.sweep(context.Background(), &run); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.kind, err))
			}
		}
	}
	return errors.Join(errs...)
}

func hardwareSweepPath() string { return os.Getenv(realapi.HardwareSweepNames) }
func hardwareSweepList(endpoint string) realapi.SweepList {
	return realapi.SweepList{Path: hardwareSweepPath(), Run: os.Getenv(realapi.HardwareSweepRun), Endpoint: endpoint}
}

func recordSweepName(t *testing.T, kind, id string) {
	t.Helper()
	if err := realapi.RecordHardwareName(hardwareSweepList(os.Getenv(provider.EnvVar("ENDPOINT"))), kind, id); err != nil {
		t.Fatal(err)
	}
}

// sweepRun shares one client and one project list across all kinds.
type sweepRun struct {
	names  map[string]bool
	verify bool
	// snapshot records what's there under a test's name instead of deleting it.
	// A hardware run does that before its first create.
	snapshot bool
	before   map[realapi.SweepObject]bool // what was there before the run
	made     map[realapi.SweepObject]bool // creates in the requested delete regions
	allMade  map[realapi.SweepObject]bool // creates in all recorded regions
	proofs   []realapi.SweepCreateProof
	damaged  []string
	listed   map[string]string // the UID each listed ID had in the list
	meta     *provider.Meta
	region   string
	// projects is every project-scoped place a test object can be: the
	// configured project, and every project this suite made.
	projects []string
	// orgOf is the organization of each project this suite made, which is
	// what deleting one is addressed by.
	orgOf       map[string]string
	projectUIDs map[string]string
}

var (
	sweepRunsMu sync.Mutex
	sweepRuns   = map[string]*sweepRun{}
)

// sweepRunFor builds the shared state for a region once. A credential is
// allowed ten mints a minute, and eight sweepers each minting a token
// would spend most of that before deleting anything.
func sweepRunFor(region string) (*sweepRun, error) {
	sweepRunsMu.Lock()
	defer sweepRunsMu.Unlock()
	if run, ok := sweepRuns[region]; ok {
		return run, nil
	}
	run, err := newSweepRun(region)
	if err != nil {
		return nil, err
	}
	sweepRuns[region] = run
	return run, nil
}

func newSweepRun(region string) (*sweepRun, error) {
	// Without an endpoint the provider falls back to the production default.
	// A plan can do that safely and a sweep can't, so a sweep only goes where
	// it was pointed.
	if strings.TrimSpace(os.Getenv(provider.EnvVar("ENDPOINT"))) == "" {
		return nil, fmt.Errorf("a sweep deletes, so it needs %s set to the stack it's meant for, and it "+
			"never falls back to the provider's default endpoint", provider.EnvVar("ENDPOINT"))
	}
	// No Terraform runs a sweep, so it names no Terraform version. A pipeline
	// that names itself in TF_APPEND_USER_AGENT is named here too.
	meta, err := sweepMeta(context.Background())
	if err != nil {
		return nil, fmt.Errorf("the provider's environment doesn't configure a client: %w", err)
	}
	target, err := url.Parse(meta.Endpoint)
	if err != nil {
		return nil, err
	}
	// The host with its port, as LIVE_CONFIRM is, since two stacks on one
	// machine differ only by port.
	// The refusal doesn't print the value to set: typing the host is the
	// confirmation, and a line to paste would make it a formality.
	if got := os.Getenv(sweepConfirm); got != target.Host {
		return nil, fmt.Errorf("sweeping deletes from %s. Set %s to that endpoint's host and port to "+
			"confirm it's the stack meant, as `make live` asks for LIVE_CONFIRM (it's %q now)",
			meta.Endpoint, sweepConfirm, got)
	}
	if hardwareSweepPath() == "" && !k0rdent.IsLoopbackHost(target.Hostname()) {
		return nil, fmt.Errorf("set %s and %s from the run being cleaned up. A sweep against a real API only removes what a run recorded",
			realapi.HardwareSweepNames, realapi.HardwareSweepRun)
	}

	run := &sweepRun{meta: meta, region: region, snapshot: os.Getenv(realapi.HardwareSweepSnapshot) == "1"}
	if err := run.loadNames(); err != nil {
		return nil, err
	}
	if run.names == nil || run.snapshot {
		if err := run.listProjects(); err != nil {
			return nil, errors.Join(err, run.damageError())
		}
	}
	return run, nil
}

func (r *sweepRun) loadNames() error {
	binding := hardwareSweepList(r.meta.Endpoint)
	if binding.Path == "" {
		return nil
	}
	list, err := realapi.ReadHardwareSweep(binding.Path, binding.Run, binding.Endpoint)
	if err != nil {
		return err
	}
	r.allMade = maps.Clone(list.Made)
	regions := strings.Split(r.region, ",")
	for o := range list.Made {
		if o.Region != "" && !slices.Contains(regions, o.Region) {
			delete(list.Made, o)
		}
	}
	r.names, r.before, r.made, r.proofs, r.damaged = list.Names, list.Before, list.Made, list.Proofs, list.Damaged
	return nil
}

func (r *sweepRun) listProjects() error {
	meta := r.meta
	r.orgOf = map[string]string{}
	r.projectUIDs = map[string]string{}
	if meta.Project != "" {
		r.projects = append(r.projects, meta.Project)
	}
	ctx := context.Background()
	search := sweepPrefix
	rows, err := r.rows("projects", byOffset, func(offset int32, _ *string, limit int32) (int, []byte, error) {
		got, listErr := meta.Client.ListProjectsWithResponse(ctx, &k0rdent.ListProjectsParams{
			Search: &search, Offset: &offset, Limit: &limit,
		})
		if listErr != nil {
			return 0, nil, listErr
		}
		return got.StatusCode(), got.Body, nil
	})
	if err != nil {
		return fmt.Errorf("listing projects: %w", err)
	}
	for _, p := range rows {
		if ours(p.ID) && (p.OrganizationID != "" || r.names != nil || r.snapshot) {
			r.orgOf[p.ID] = p.OrganizationID
			r.projectUIDs[p.ID] = p.UID
			if r.names == nil && !slices.Contains(r.projects, p.ID) {
				r.projects = append(r.projects, p.ID)
			}
		}
	}
	return nil
}

// sweepRow is the part of any listed object a sweeper needs.
type sweepRow struct {
	ID             string `json:"id"`
	UID            string `json:"uid"`
	OrganizationID string `json:"organizationId"`
	// OwnerKind is set on a security group the platform owns, which goes
	// with its VPC rather than being anything a sweep deletes.
	OwnerKind string `json:"ownerKind"`
	OwnerID   string `json:"ownerId"`
	// Type tells a regional region from the global tier.
	Type string `json:"type"`
	// HostsProjects is set on a region. A global region can host projects too.
	HostsProjects *bool `json:"hostsProjects"`
}

// paging is which of the two pagination styles a list is read with: the one
// the provider reads it with.
type paging int

const (
	byOffset paging = iota
	byToken
)

// pageFetch reads one page. Only the argument that matches the list's paging
// is meaningful.
type pageFetch func(offset int32, token *string, limit int32) (int, []byte, error)

// sweepPageSize is the contract's largest page, and sweepMaxPages bounds a
// server that keeps saying there's more.
const (
	sweepPageSize = 500
	sweepMaxPages = 1000
)

// rows reads every page of a list and returns its rows under key.
func (r *sweepRun) rows(key string, style paging, fetch pageFetch) ([]sweepRow, error) {
	var (
		all    []sweepRow
		offset int32
		token  *string
	)
	for range sweepMaxPages {
		code, body, err := fetch(offset, token, sweepPageSize)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			return nil, fmt.Errorf("the list answered %d: %s", code, body)
		}
		var page map[string]json.RawMessage
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, err
		}
		var rows []sweepRow
		raw, ok := page[key]
		if !ok {
			return nil, fmt.Errorf("the list has no %s: %s", key, body)
		}
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
		all = append(all, rows...)

		var next struct {
			NextPageToken *string `json:"nextPageToken"`
			TotalCount    *int32  `json:"totalCount"`
		}
		if err := json.Unmarshal(body, &next); err != nil {
			return nil, err
		}
		switch style {
		case byToken:
			if next.NextPageToken == nil || *next.NextPageToken == "" {
				return all, nil
			}
			token = next.NextPageToken
		case byOffset:
			offset += int32(len(rows))
			if len(rows) == 0 || (next.TotalCount != nil && offset >= *next.TotalCount) ||
				(next.TotalCount == nil && len(rows) < sweepPageSize) {
				return all, nil
			}
		}
	}
	return nil, fmt.Errorf("the %s list was still going after %d pages", key, sweepMaxPages)
}

// sweepOne reads before every write and waits for the object to be gone.
func (r *sweepRun) sweepOne(ctx context.Context, o realapi.SweepObject) error {
	kind, id := o.Kind, o.ID
	if r.snapshot {
		o.UID = r.listedUID(o)
		return realapi.RecordSweepBefore(hardwareSweepList(r.meta.Endpoint), o)
	}
	if r.names == nil {
		if err := guardSweep(kind, id); err != nil {
			return err
		}
	} else if err := r.recorded(o); err != nil {
		return err
	}
	return r.sweepUntilGone(ctx, o, false)
}

func (r *sweepRun) sweepUntilGone(ctx context.Context, o realapi.SweepObject, fromRecord bool) error {
	progress := sweepProgress{fromRecord: fromRecord, cancelled: map[string]bool{}}
	what := fmt.Sprintf("%s %q to be gone", o.Kind, o.ID)
	round := func(ctx context.Context) (bool, error) {
		return r.sweepRound(ctx, o, &progress)
	}
	err := r.until(ctx, what, func(ctx context.Context) (bool, error) {
		done, err := round(ctx)
		if errors.Is(err, errSweepSettled) {
			done, err = round(ctx)
		}
		return done || progress.deleteAccepted, err
	})
	if err == nil && progress.deleteAccepted {
		firstPoll := true
		err = r.until(ctx, what, func(ctx context.Context) (bool, error) {
			// Give the platform one polling interval to start the teardown.
			if firstPoll {
				firstPoll = false
				return false, nil
			}
			return round(ctx)
		})
	}
	return progress.cleanupResult(err)
}

var errSweepSettled = errors.New("object settled during sweep")

type sweepView struct {
	authorization            string
	ID                       string            `json:"id"`
	Tags                     map[string]any    `json:"tags"`
	UID                      any               `json:"uid"`
	State                    string            `json:"state"`
	Status                   string            `json:"status"`
	Consumers                []json.RawMessage `json:"consumers"`
	Etag                     *string           `json:"etag"`
	Reconciling              bool              `json:"reconciling"`
	StatusReason             string            `json:"statusReason"`
	TargetClusterTypeVersion string            `json:"targetClusterTypeVersionId"`
	Operation                struct {
		ExecutionID string `json:"executionId"`
	} `json:"operation"`
}

// authorizeWrite reuses the read's bearer token so the sweep doesn't need
// another token request before the write.
func (v sweepView) authorizeWrite(_ context.Context, req *http.Request) error {
	if v.authorization != "" {
		req.Header.Set("Authorization", v.authorization)
	}
	return nil
}

type sweepProgress struct {
	fromRecord       bool
	deleteBlock      error
	deleting         bool
	retryingTeardown bool
	retryAccepted    bool
	deletingAgain    bool // a read showed the second teardown under way
	deleteConflict   bool
	cancelled        map[string]bool
	createDeadline   time.Time
	waitingToSettle  bool
	deleteSent       bool
	deleteAccepted   bool
}

func (p *sweepProgress) cleanupResult(err error) error {
	switch {
	case err == nil:
		return nil
	case p.deleteAccepted:
		return fmt.Errorf("sweep DELETE was accepted but removal was not confirmed: %w", err)
	case p.deleteSent:
		return fmt.Errorf("sweep attempted DELETE but removal was not confirmed: %w", err)
	case p.waitingToSettle:
		return errors.Join(err, errLeftCreating)
	default:
		return err
	}
}

func (r *sweepRun) sweepRound(ctx context.Context, o realapi.SweepObject, p *sweepProgress) (bool, error) {
	// Check what would go with the object before its final read, so the UID
	// check stays next to the write.
	p.deleteBlock = nil
	if !p.deleting || o.Kind != "project" {
		p.deleteBlock = r.checkSweepDependents(ctx, o)
	}
	code, view, err := r.readSweepObject(ctx, o, p.fromRecord)
	switch {
	case errors.Is(err, errNoSweepRead):
		return true, err
	case code == 0 || temporarySweepStatus(code):
		return false, sweepProblem(o, "GET", code, err)
	case code == http.StatusNotFound || p.fromRecord && sweepReadShowsGone(o, code, view):
		return true, nil
	case code != http.StatusOK:
		return true, sweepProblem(o, "GET", code, err)
	}
	if r.names != nil {
		observed := o
		observed.UID = ""
		if uid, ok := view.UID.(string); ok {
			observed.UID = uid
		}
		if err := r.refuseForeign(observed); err != nil {
			return true, err
		}
	}
	if r.names == nil && sweepOwnerChanged(o, view, r.listedUID(o)) {
		return true, fmt.Errorf("refusing to delete %s %q: its UID changed after listing", o.Kind, o.ID)
	}
	return r.continueSweep(ctx, o, view, p)
}

func sweepOwnerChanged(o realapi.SweepObject, view sweepView, uid string) bool {
	current, ok := view.UID.(string)
	return (o.Kind == "cluster" || o.Kind == "instance group") && (!ok || !strings.EqualFold(current, uid))
}

func (r *sweepRun) continueSweep(ctx context.Context, o realapi.SweepObject, view sweepView, p *sweepProgress) (bool, error) {
	upgrading := o.Kind == "cluster" && view.State == "updating" && view.TargetClusterTypeVersion != ""
	wasSettling := p.waitingToSettle
	p.waitingToSettle = !p.deleting && r.waitForSweepSettle(o, view.State, upgrading)
	if p.waitingToSettle {
		return p.waitForSweepSettle(o, upgrading)
	}
	if wasSettling && !p.deleteAccepted {
		return true, errSweepSettled
	}
	state := view.State
	if o.Kind == "project" {
		state = view.Status
	}
	if state == "deleting" {
		p.deleting = true
		p.deletingAgain = p.retryAccepted
		return false, nil
	}
	if p.deleting {
		if state != "failed" {
			return false, nil
		}
		if p.retryAccepted {
			if p.deletingAgain {
				return true, fmt.Errorf("%s %q teardown failed, and so did a second one", o.Kind, o.ID)
			}
			return false, nil
		}
		p.deleting = false
		p.retryingTeardown = true
		if o.Kind == "project" {
			return false, nil // The next round checks its contents first.
		}
	}
	if p.deleteBlock != nil {
		return true, p.deleteBlock
	}
	return r.writeSweepObject(ctx, o, view, p)
}

func (r *sweepRun) waitForSweepSettle(o realapi.SweepObject, state string, upgrading bool) bool {
	return sweepCleanupBlocked(o.Kind, state) && (r.onHardware() || r.names != nil && upgrading)
}

func (p *sweepProgress) waitForSweepSettle(o realapi.SweepObject, upgrading bool) (bool, error) {
	if p.createDeadline.IsZero() {
		limit := cleanupCreateLimit
		if upgrading {
			limit = max(limit, realapi.HardwareUpgradeTimeout())
		}
		p.createDeadline = time.Now().Add(limit)
		log.Printf("sweep: %s %s may still be creating or updating, waiting up to %s for that", o.Kind, o.ID, limit)
	}
	return !time.Now().Before(p.createDeadline), fmt.Errorf("%s %q may still be creating or updating", o.Kind, o.ID)
}

func sweepCleanupBlocked(kind, state string) bool {
	return (kind == "cluster" || kind == "instance group") && hardwareturn.CleanupBlocked(state)
}

func (r *sweepRun) writeSweepObject(ctx context.Context, o realapi.SweepObject, view sweepView, p *sweepProgress) (bool, error) {
	operation := view.Operation.ExecutionID
	switch {
	case o.Kind == "cluster" && p.deleteConflict && operation != "" && !p.cancelled[operation] && !r.onHardware():
		return r.cancelSweepCluster(ctx, o, view, p)
	case o.Kind == "instance group" && view.State == "updating":
		return false, nil
	case o.Kind == "file store" && view.State != "failed":
		switch {
		case view.State != "active":
			return false, fmt.Errorf("file store %q is in state %q", o.ID, view.State)
		case view.Reconciling && view.StatusReason == "":
			return false, fmt.Errorf("file store %q is still reconciling", o.ID)
		case len(view.Consumers) != 0:
			return r.clearSweepConsumers(ctx, o, view)
		}
	}
	if !p.deleteSent {
		log.Printf("sweep: sending DELETE for %s %s in %s", o.Kind, o.ID, cmp.Or(o.Region, r.region))
	}
	p.deleteSent = true
	code, err := r.deleteSweepObject(ctx, o, view.authorizeWrite)
	return p.deleteAnswer(o, operation, code, err)
}

// onHardware is whether a delete can cost the landscape a server. The fake and a
// kind stack are on this machine.
func (r *sweepRun) onHardware() bool {
	target, err := url.Parse(r.meta.Endpoint)
	return err != nil || !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, target.Hostname())
}

func (r *sweepRun) clearSweepConsumers(ctx context.Context, o realapi.SweepObject, view sweepView) (bool, error) {
	if view.Etag == nil || *view.Etag == "" {
		return true, fmt.Errorf("file store %q has consumers but no ETag", o.ID)
	}
	none := []k0rdent.Consumer{}
	body := k0rdent.FileStoreUpdateRequest{Consumers: &none, Etag: view.Etag}
	code, err := sweepWriteStatus(r.meta.Client.UpdateFileStore(ctx, o.Region, o.Project, o.ID, body, view.authorizeWrite, sendOnce))
	if sweepSuccess(code) {
		return false, nil
	}
	return !retrySweepRequest(code) && code != http.StatusConflict, sweepProblem(o, "PATCH consumers", code, err)
}

func (r *sweepRun) cancelSweepCluster(ctx context.Context, o realapi.SweepObject, view sweepView, p *sweepProgress) (bool, error) {
	operation := view.Operation.ExecutionID
	body := k0rdent.CancelClusterJSONRequestBody{ExecutionId: operation}
	code, err := sweepWriteStatus(r.meta.Client.CancelCluster(ctx, o.Region, o.Project, o.ID, body, view.authorizeWrite, sendOnce))
	if sweepSuccess(code) || code == http.StatusNotFound || code == http.StatusConflict {
		p.cancelled[operation] = true
		p.deleteConflict = false
		return false, nil
	}
	return !retrySweepRequest(code), sweepProblem(o, "POST cancel", code, err)
}

func (p *sweepProgress) deleteAnswer(o realapi.SweepObject, operation string, code int, err error) (bool, error) {
	previousConflict := p.deleteConflict
	p.deleteConflict = code == http.StatusConflict && o.Kind == "cluster" && !p.retryingTeardown
	switch {
	case retrySweepRequest(code):
		return false, sweepProblem(o, "DELETE", code, err)
	case code == http.StatusNotFound:
		return true, nil
	case sweepSuccess(code):
		p.deleting = true
		p.deleteAccepted = true
		p.retryAccepted = p.retryingTeardown
		return false, nil
	case p.deleteConflict:
		if previousConflict && operation == "" {
			return true, fmt.Errorf("cluster %s refused its delete and names no operation to cancel (DELETE answered %d)", o.ID, code)
		}
		return false, sweepProblem(o, "DELETE", code, nil)
	case code == http.StatusConflict && p.retryingTeardown:
		return false, nil
	case code == http.StatusConflict && (o.Kind == "file store" || o.Kind == "instance group"):
		return false, sweepProblem(o, "DELETE", code, nil)
	default:
		return true, sweepProblem(o, "DELETE", code, nil)
	}
}

func sweepSuccess(code int) bool { return code >= 200 && code < 300 }

func temporarySweepStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retrySweepRequest reports whether the sweep can retry a request. A write
// requires a fresh read first. After a 401, the next request uses a new token.
func retrySweepRequest(code int) bool {
	return code == 0 || code == http.StatusUnauthorized || temporarySweepStatus(code)
}

func sweepProblem(o realapi.SweepObject, action string, code int, err error) error {
	if err != nil && code != 0 {
		return fmt.Errorf("%s %q %s answered %d: %w", o.Kind, o.ID, action, code, err)
	}
	if err != nil {
		return fmt.Errorf("%s %q %s: %w", o.Kind, o.ID, action, err)
	}
	return fmt.Errorf("%s %q %s answered %d", o.Kind, o.ID, action, code)
}

// recorded returns an error unless the records authorize deletion of this
// object. The run logs the name before creation, so a name can be on the list
// even if the platform refused the create because the name was taken.
func (r *sweepRun) recorded(o realapi.SweepObject) error {
	key := o.Kind + "\t" + o.ID
	o.UID = r.listedUID(o)
	switch {
	case !r.names[key]:
		return fmt.Errorf("refusing to sweep unrecorded %s %q", o.Kind, o.ID)
	case r.wasBefore(o):
		return fmt.Errorf("%s %q was there before this run, so the sweep leaves it alone", o.Kind, o.ID)
	}
	if !r.verify {
		return nil
	}
	return cmp.Or(r.refuseForeign(o), fmt.Errorf("project still lists %s %q after sweep", o.Kind, o.ID))
}

func (r *sweepRun) listedUID(o realapi.SweepObject) string {
	switch o.Kind {
	case "project":
		return cmp.Or(o.UID, r.projectUIDs[o.ID])
	case "webhook subscription":
		return o.UID
	default:
		return cmp.Or(o.UID, r.listed[o.ID])
	}
}

func (r *sweepRun) wasBefore(o realapi.SweepObject) bool {
	o.UID = strings.ToLower(o.UID)
	exact := r.before[o]
	if r.verify && o.UID != "" {
		return exact
	}
	o.UID = ""
	return exact || r.before[o]
}

// errNotOurs marks a refusal when the object's UID differs from the UID
// recorded by this run.
var errNotOurs = errors.New("which this run didn't create")

func (r *sweepRun) refuseForeign(o realapi.SweepObject) error {
	o.UID = strings.ToLower(o.UID)
	if realapi.ValidSweepUID(o.UID) && r.made[o] {
		return nil
	}
	owner := errNotOurs
	if !realapi.ValidSweepUID(o.UID) {
		owner = errors.New("which isn't valid")
	}
	for made := range r.made {
		if made.Kind == o.Kind && made.ID == o.ID {
			return fmt.Errorf("%s %q has UID %q in region %q, project %q and parent %q, %w, so the sweep leaves it alone",
				o.Kind, o.ID, o.UID, o.Region, o.Project, o.Parent, owner)
		}
	}
	return fmt.Errorf("%s %q has UID %q, and this run recorded none for it, so the sweep leaves it alone", o.Kind, o.ID, o.UID)
}

// until polls at the provider's interval, within its operation timeout.
// A round that can be retried returns false and its last problem.
func (r *sweepRun) until(ctx context.Context, what string, done func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, r.meta.Wait.Timeout)
	defer cancel()
	var last error
	for ctx.Err() == nil {
		ok, err := done(ctx)
		if ok {
			return err
		}
		if err != nil {
			last = err
		}
		select {
		case <-ctx.Done():
		case <-time.After(r.meta.Wait.Interval):
		}
	}
	if last != nil {
		return fmt.Errorf("gave up waiting for %s after %s: %w", what, r.meta.Wait.Timeout, last)
	}
	return fmt.Errorf("gave up waiting for %s after %s", what, r.meta.Wait.Timeout)
}

// eachProject runs a sweep in every project a test object can be in, and
// carries on past a failure in one.
func (r *sweepRun) eachProject(f func(project string) error) error {
	var errs []error
	for _, project := range r.projects {
		if err := f(project); err != nil {
			errs = append(errs, fmt.Errorf("in project %s: %w", project, err))
		}
	}
	return errors.Join(errs...)
}

func (r *sweepRun) hardwareCandidate(id string) bool {
	if r.names == nil {
		return false
	}
	for _, prefix := range []string{"up-terraform-", "up-tofu-", "tf-live-storage-", "rapi-hw-"} {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return r.names["file store\t"+id]
}

// sweepEach sweeps every listed row that's ours, carrying on past a failure.
func (r *sweepRun) sweepEach(rows []sweepRow, sweep func(id string) error) error {
	var errs []error
	for _, row := range rows {
		if !ours(row.ID) && !r.hardwareCandidate(row.ID) {
			continue
		}
		if r.listed == nil {
			r.listed = map[string]string{}
		}
		r.listed[row.ID] = row.UID
		if err := sweep(row.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func sweepFileStores(ctx context.Context, r *sweepRun) error {
	c := r.meta.Client
	return r.eachProject(func(project string) error {
		rows, err := r.rows("fileStores", byToken, func(_ int32, token *string, limit int32) (int, []byte, error) {
			size := int(limit)
			got, err := c.ListFileStoresWithResponse(ctx, r.region, project,
				&k0rdent.ListFileStoresParams{PageToken: token, PageSize: &size})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		})
		if err != nil {
			return err
		}
		return r.sweepEach(rows, func(id string) error {
			return r.sweepOne(ctx, realapi.SweepObject{Kind: "file store", ID: id, Region: r.region, Project: project})
		})
	})
}

func (r *sweepRun) checkSweepDependents(ctx context.Context, o realapi.SweepObject) error {
	switch o.Kind {
	case "project":
		return r.checkProjectEmpty(ctx, o.ID)
	case "cluster", "instance group":
		return r.checkOwnerPeerings(ctx, o, r.listedUID(o))
	default:
		return nil
	}
}

func (r *sweepRun) checkOwnerPeerings(ctx context.Context, o realapi.SweepObject, uid string) error {
	if uid == "" {
		return fmt.Errorf("refusing to delete %s %q: the platform did not report its UID", o.Kind, o.ID)
	}
	vpcs, err := r.sweepVPCs(ctx, o.Region, o.Project)
	if err != nil {
		return fmt.Errorf("refusing to delete %s %q: listing VPCs: %w", o.Kind, o.ID, err)
	}
	for _, vpc := range vpcs {
		if !strings.EqualFold(vpc.OwnerID, uid) {
			continue
		}
		peerings, err := r.sweepVPCPeerings(ctx, o.Region, o.Project, vpc.ID)
		if err != nil {
			return fmt.Errorf("refusing to delete %s %q: listing peerings of VPC %q: %w", o.Kind, o.ID, vpc.ID, err)
		}
		if len(peerings) != 0 {
			return fmt.Errorf("refusing to delete %s %q: VPC %q still has peering %q. Remove its peerings and run the sweep again",
				o.Kind, o.ID, vpc.ID, peerings[0].ID)
		}
	}
	return nil
}

func sweepPeerings(ctx context.Context, r *sweepRun) error {
	return r.eachProject(func(project string) error {
		vpcs, err := r.sweepVPCs(ctx, r.region, project)
		if err != nil {
			return err
		}
		var errs []error
		for _, vpc := range vpcs {
			rows, err := r.sweepVPCPeerings(ctx, r.region, project, vpc.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("peerings of %s: %w", vpc.ID, err))
				continue
			}
			errs = append(errs, r.sweepEach(rows, func(id string) error {
				return r.sweepOne(ctx, realapi.SweepObject{Kind: "VPC peering", ID: id, Region: r.region, Project: project, Parent: vpc.ID})
			}))
		}
		return errors.Join(errs...)
	})
}

func (r *sweepRun) sweepVPCs(ctx context.Context, region, project string) ([]sweepRow, error) {
	return r.rows("vpcs", byOffset, func(offset int32, _ *string, limit int32) (int, []byte, error) {
		got, err := r.meta.Client.ListVPCsWithResponse(ctx, region, project,
			&k0rdent.ListVPCsParams{Offset: &offset, Limit: &limit})
		if err != nil {
			return 0, nil, err
		}
		return got.StatusCode(), got.Body, nil
	})
}

func (r *sweepRun) sweepVPCPeerings(ctx context.Context, region, project, vpc string) ([]sweepRow, error) {
	return r.rows("peerings", byToken, func(_ int32, token *string, limit int32) (int, []byte, error) {
		size := int(limit)
		got, err := r.meta.Client.ListVPCPeeringsWithResponse(ctx, region, project, vpc,
			&k0rdent.ListVPCPeeringsParams{PageToken: token, PageSize: &size})
		if err != nil {
			return 0, nil, err
		}
		return got.StatusCode(), got.Body, nil
	})
}

func sweepClusters(ctx context.Context, r *sweepRun) error {
	c := r.meta.Client
	return r.eachProject(func(project string) error {
		rows, err := r.rows("clusters", byToken, func(_ int32, token *string, limit int32) (int, []byte, error) {
			size := int(limit)
			got, err := c.ListClustersWithResponse(ctx, r.region, project,
				&k0rdent.ListClustersParams{PageToken: token, PageSize: &size})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		})
		if err != nil {
			return err
		}
		return r.sweepEach(rows, func(id string) error {
			return r.sweepOne(ctx, realapi.SweepObject{Kind: "cluster", ID: id, Region: r.region, Project: project})
		})
	})
}

func sweepInstanceGroups(ctx context.Context, r *sweepRun) error {
	c := r.meta.Client
	return r.eachProject(func(project string) error {
		rows, err := r.rows("instanceGroups", byToken, func(_ int32, token *string, limit int32) (int, []byte, error) {
			size := int(limit)
			got, err := c.ListInstanceGroupsWithResponse(ctx, r.region, project,
				&k0rdent.ListInstanceGroupsParams{PageToken: token, PageSize: &size})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		})
		if err != nil {
			return err
		}
		return r.sweepEach(rows, func(id string) error {
			return r.sweepOne(ctx, realapi.SweepObject{Kind: "instance group", ID: id, Region: r.region, Project: project})
		})
	})
}

// networksIn lists every network in a project, ours or not, because a subnet
// this suite made can sit in a network it didn't.
func networksIn(ctx context.Context, r *sweepRun, project string) ([]sweepRow, error) {
	return r.rows("networks", byOffset, func(offset int32, _ *string, limit int32) (int, []byte, error) {
		got, err := r.meta.Client.ListNetworksWithResponse(ctx, r.region, project,
			&k0rdent.ListNetworksParams{Offset: &offset, Limit: &limit})
		if err != nil {
			return 0, nil, err
		}
		return got.StatusCode(), got.Body, nil
	})
}

func sweepSubnets(ctx context.Context, r *sweepRun) error {
	c := r.meta.Client
	return r.eachProject(func(project string) error {
		networks, err := networksIn(ctx, r, project)
		if err != nil {
			return err
		}
		var errs []error
		for _, network := range networks {
			rows, err := r.rows("subnets", byOffset, func(offset int32, _ *string, limit int32) (int, []byte, error) {
				got, err := c.ListSubnetsWithResponse(ctx, r.region, project, network.ID,
					&k0rdent.ListSubnetsParams{Offset: &offset, Limit: &limit})
				if err != nil {
					return 0, nil, err
				}
				return got.StatusCode(), got.Body, nil
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("subnets of %s: %w", network.ID, err))
				continue
			}
			errs = append(errs, r.sweepEach(rows, func(id string) error {
				return r.sweepOne(ctx, realapi.SweepObject{Kind: "subnet", ID: id, Region: r.region, Project: project, Parent: network.ID})
			}))
		}
		return errors.Join(errs...)
	})
}

func sweepNetworks(ctx context.Context, r *sweepRun) error {
	return r.eachProject(func(project string) error {
		rows, err := networksIn(ctx, r, project)
		if err != nil {
			return err
		}
		return r.sweepEach(rows, func(id string) error {
			return r.sweepOne(ctx, realapi.SweepObject{Kind: "network", ID: id, Region: r.region, Project: project})
		})
	})
}

func sweepSecurityGroups(ctx context.Context, r *sweepRun) error {
	c := r.meta.Client
	return r.eachProject(func(project string) error {
		rows, err := r.rows("securityGroups", byOffset, func(offset int32, _ *string, limit int32) (int, []byte, error) {
			got, err := c.ListSecurityGroupsWithResponse(ctx, r.region, project,
				&k0rdent.ListSecurityGroupsParams{Offset: &offset, Limit: &limit})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		})
		if err != nil {
			return err
		}
		return r.sweepEach(rows, func(id string) error {
			return r.sweepOne(ctx, realapi.SweepObject{Kind: "security group", ID: id, Region: r.region, Project: project})
		})
	})
}

// sweepProjects deletes the projects this suite made, once each is empty.
//
// It can't leave that to the platform. On v1.3.0-dev.4 a project holding a
// network answered its DELETE with 204, and the network, a subnet and a
// security group made before it were still there and active two minutes
// after the project read 404, orphaned (a capture not in this
// repo). So a project that still holds anything after the other sweepers ran,
// in any region, is refused and what it holds is named. That covers an
// object without the prefix, which no sweeper touches, and one a sweeper
// failed to remove.
func sweepProjects(ctx context.Context, r *sweepRun) error {
	var ids []string
	for id := range r.orgOf {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var errs []error
	for _, id := range ids {
		errs = append(errs, r.sweepProject(ctx, id))
	}
	return errors.Join(errs...)
}

func (r *sweepRun) sweepProject(ctx context.Context, id string) error {
	o := realapi.SweepObject{Kind: "project", ID: id, Parent: r.orgOf[id], UID: r.projectUIDs[id]}
	if r.snapshot {
		return r.sweepOne(ctx, o)
	}
	if r.names != nil {
		key := "project\t" + id
		if r.wasBefore(o) && !r.names[key] {
			return nil
		}
		if !r.names[key] || (r.verify && !r.wasBefore(o)) {
			return fmt.Errorf("unexpected project %q", id)
		}
		if err := r.recorded(o); err != nil {
			return err
		}
	}
	if o.Parent == "" {
		return fmt.Errorf("refusing to delete project %q: the list has no organization ID", id)
	}
	return r.sweepOne(ctx, o)
}

func (r *sweepRun) checkProjectEmpty(ctx context.Context, id string) error {
	held, err := r.projectHolds(ctx, id)
	if err != nil {
		return fmt.Errorf("refusing to delete project %q: what it holds couldn't be listed: %w", id, err)
	}
	if len(held) > 0 {
		return fmt.Errorf("refusing to delete project %q: it still holds %s, and the platform "+
			"would leave those behind, still running, with no project to reach them through", id, strings.Join(held, ", "))
	}
	return nil
}

// sweepWebhookSubscriptions deletes every subscription whose endpoint's host
// starts with the prefix. The platform picks a subscription's id, so the id
// can't carry the prefix, and the endpoint is the one thing this suite names.
// Subscriptions live on the global tier, so the region changes nothing.
func sweepWebhookSubscriptions(ctx context.Context, r *sweepRun) error {
	got, hosts, err := r.listSweepWebhooks(ctx)
	if err != nil {
		return err
	}
	if got.StatusCode() != http.StatusOK {
		return fmt.Errorf("the list answered %d: %s", got.StatusCode(), got.Body)
	}
	var errs []error
	for id, host := range hosts {
		if ours(host) {
			errs = append(errs, r.sweepOne(ctx, realapi.SweepObject{Kind: "webhook subscription", ID: host + "/" + id}))
		}
	}
	return errors.Join(errs...)
}

func (r *sweepRun) listSweepWebhooks(ctx context.Context) (*k0rdent.ListWebhookSubscriptionsResponse, map[string]string, error) {
	got, err := r.meta.Client.ListWebhookSubscriptionsWithResponse(ctx)
	if err != nil {
		return nil, nil, err
	}
	if got.StatusCode() == http.StatusOK && got.JSON200 == nil {
		return nil, nil, fmt.Errorf("the list answered %d: %s", got.StatusCode(), got.Body)
	}
	if got.JSON200 == nil {
		return got, nil, nil
	}
	hosts := map[string]string{}
	for _, s := range got.JSON200.Subscriptions {
		if s.Id == nil || s.Url == nil {
			continue
		}
		if u, err := url.Parse(*s.Url); err == nil {
			hosts[s.Id.String()] = u.Host
		}
	}
	return got, hosts, nil
}

// projectHolds names everything a project still holds, in every region that
// hosts projects. VPCs and their peerings aren't listed: a VPC belongs to the cluster
// or instance group that made it and goes with its owner, which is listed.
// Neither is a security group the platform owns, for the same reason.
func (r *sweepRun) projectHolds(ctx context.Context, project string) ([]string, error) {
	c := r.meta.Client
	got, err := c.ListRegionsWithResponse(ctx)
	if err != nil {
		return nil, err
	}
	if got.StatusCode() != http.StatusOK {
		return nil, fmt.Errorf("listing regions answered %d", got.StatusCode())
	}
	var regions struct {
		Regions []sweepRow `json:"regions"`
	}
	if err = json.Unmarshal(got.Body, &regions); err != nil {
		return nil, err
	}

	var held []string
	hosted := false
	for _, region := range regions.Regions {
		if strings.TrimSpace(region.ID) == "" || region.Type != "regional" && region.Type != "global" {
			return nil, errors.New("the regions list has an incomplete region")
		}
		hosts := region.Type == "regional"
		if region.HostsProjects != nil {
			hosts = *region.HostsProjects
		}
		if !hosts {
			continue
		}
		hosted = true
		for _, kind := range projectKinds(ctx, c, region.ID, project) {
			rows, err := r.rows(kind.key, kind.paging, kind.fetch)
			if err != nil {
				return nil, fmt.Errorf("%s in %s: %w", kind.noun, region.ID, err)
			}
			for _, row := range rows {
				if row.OwnerKind == "" {
					held = append(held, fmt.Sprintf("%s %s in %s", kind.noun, row.ID, region.ID))
				}
			}
		}
	}
	if !hosted {
		return nil, errors.New("the regions list has no region that hosts projects")
	}
	return held, nil
}

// projectKind is one list projectHolds reads.
type projectKind struct {
	noun, key string
	paging    paging
	fetch     pageFetch
}

// projectKinds is every project-scoped list a project's contents show up in.
// A subnet sits in a network, so a network left over names both.
func projectKinds(ctx context.Context, c *k0rdent.ClientWithResponses, region, project string) []projectKind {
	byPage := func(token *string, limit int32) (*k0rdent.PageToken, *k0rdent.PageSize) {
		size := int(limit)
		return token, &size
	}
	return []projectKind{
		{noun: "file store", key: "fileStores", paging: byToken, fetch: func(_ int32, token *string, limit int32) (int, []byte, error) {
			tok, size := byPage(token, limit)
			got, err := c.ListFileStoresWithResponse(ctx, region, project, &k0rdent.ListFileStoresParams{PageToken: tok, PageSize: size})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		}},
		{noun: "cluster", key: "clusters", paging: byToken, fetch: func(_ int32, token *string, limit int32) (int, []byte, error) {
			tok, size := byPage(token, limit)
			got, err := c.ListClustersWithResponse(ctx, region, project, &k0rdent.ListClustersParams{PageToken: tok, PageSize: size})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		}},
		{noun: "instance group", key: "instanceGroups", paging: byToken, fetch: func(_ int32, token *string, limit int32) (int, []byte, error) {
			tok, size := byPage(token, limit)
			got, err := c.ListInstanceGroupsWithResponse(ctx, region, project, &k0rdent.ListInstanceGroupsParams{PageToken: tok, PageSize: size})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		}},
		{noun: "network", key: "networks", paging: byOffset, fetch: func(offset int32, _ *string, limit int32) (int, []byte, error) {
			got, err := c.ListNetworksWithResponse(ctx, region, project, &k0rdent.ListNetworksParams{Offset: &offset, Limit: &limit})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		}},
		{noun: "security group", key: "securityGroups", paging: byOffset, fetch: func(offset int32, _ *string, limit int32) (int, []byte, error) {
			got, err := c.ListSecurityGroupsWithResponse(ctx, region, project, &k0rdent.ListSecurityGroupsParams{Offset: &offset, Limit: &limit})
			if err != nil {
				return 0, nil, err
			}
			return got.StatusCode(), got.Body, nil
		}},
	}
}

func (r *sweepRun) readSweepObject(ctx context.Context, o realapi.SweepObject, fromRecord bool) (int, sweepView, error) {
	if o.Kind == "webhook subscription" && !fromRecord {
		return r.readSweepWebhook(ctx, o)
	}
	return r.readExactSweepObject(ctx, o)
}

func (r *sweepRun) readExactSweepObject(ctx context.Context, o realapi.SweepObject, editors ...k0rdent.RequestEditorFn) (int, sweepView, error) {
	c := r.meta.Client
	switch o.Kind {
	case "file store":
		return sweepObservation(c.GetFileStore(ctx, o.Region, o.Project, o.ID, editors...))
	case "VPC peering":
		return sweepObservation(c.GetVPCPeering(ctx, o.Region, o.Project, o.Parent, o.ID, editors...))
	case "cluster":
		return sweepObservation(c.GetCluster(ctx, o.Region, o.Project, o.ID, nil, editors...))
	case "instance group":
		return sweepObservation(c.GetInstanceGroup(ctx, o.Region, o.Project, o.ID, nil, editors...))
	case "subnet":
		return sweepObservation(c.GetSubnet(ctx, o.Region, o.Project, o.Parent, o.ID, editors...))
	case "network":
		return sweepObservation(c.GetNetwork(ctx, o.Region, o.Project, o.ID, editors...))
	case "security group":
		return sweepObservation(c.GetSecurityGroup(ctx, o.Region, o.Project, o.ID, editors...))
	case "project":
		return sweepObservation(c.GetProjectInOrg(ctx, o.Parent, o.ID, editors...))
	default:
		return 0, sweepView{}, fmt.Errorf("%w for %s", errNoSweepRead, o.Kind)
	}
}

func (r *sweepRun) readSweepWebhook(ctx context.Context, o realapi.SweepObject) (int, sweepView, error) {
	_, id, _ := strings.Cut(o.ID, "/")
	got, hosts, err := r.listSweepWebhooks(ctx)
	if err != nil {
		return sweepErrorStatus(err), sweepView{}, err
	}
	if _, exists := hosts[id]; got.StatusCode() == http.StatusOK && !exists {
		return http.StatusNotFound, sweepView{}, nil
	}
	return got.StatusCode(), sweepView{authorization: sweepAuthorization(got.HTTPResponse)}, nil
}

// sendOnce leaves the request body without a way to rewind it.
func sendOnce(_ context.Context, req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody {
		req.Body = io.NopCloser(strings.NewReader(""))
		req.ContentLength = 0
	}
	req.GetBody = nil
	return nil
}

func (r *sweepRun) deleteSweepObject(ctx context.Context, o realapi.SweepObject, authorize k0rdent.RequestEditorFn) (int, error) {
	c := r.meta.Client
	editors := []k0rdent.RequestEditorFn{authorize, sendOnce}
	switch o.Kind {
	case "file store":
		return sweepWriteStatus(c.DeleteFileStore(ctx, o.Region, o.Project, o.ID, nil, editors...))
	case "VPC peering":
		return sweepWriteStatus(c.DeleteVPCPeering(ctx, o.Region, o.Project, o.Parent, o.ID, editors...))
	case "cluster":
		return sweepWriteStatus(c.DeleteCluster(ctx, o.Region, o.Project, o.ID, editors...))
	case "instance group":
		return sweepWriteStatus(c.DeleteInstanceGroup(ctx, o.Region, o.Project, o.ID, editors...))
	case "subnet":
		return sweepWriteStatus(c.DeleteSubnet(ctx, o.Region, o.Project, o.Parent, o.ID, editors...))
	case "network":
		return sweepWriteStatus(c.DeleteNetwork(ctx, o.Region, o.Project, o.ID, editors...))
	case "security group":
		return sweepWriteStatus(c.DeleteSecurityGroup(ctx, o.Region, o.Project, o.ID, editors...))
	case "project":
		return sweepWriteStatus(c.DeleteProjectInOrg(ctx, o.Parent, o.ID, editors...))
	case "webhook subscription":
		_, id, _ := strings.Cut(o.ID, "/")
		subscription, err := uuid.Parse(id)
		if err != nil {
			return 0, err
		}
		return sweepWriteStatus(c.DeleteWebhookSubscription(ctx, subscription, editors...))
	default:
		return 0, fmt.Errorf("unknown sweep kind %q", o.Kind)
	}
}

func sweepObservation(resp *http.Response, err error) (int, sweepView, error) {
	if err != nil {
		return sweepErrorStatus(err), sweepView{}, err
	}
	if resp.StatusCode != http.StatusOK {
		code, statusErr := sweepWriteStatus(resp, nil)
		return code, sweepView{}, statusErr
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, sweepView{}, err
	}
	var view sweepView
	if err := json.Unmarshal(body, &view); err != nil {
		return 0, sweepView{}, err
	}
	view.authorization = sweepAuthorization(resp)
	return resp.StatusCode, view, nil
}

func sweepAuthorization(resp *http.Response) string {
	if resp.Request == nil {
		return ""
	}
	return resp.Request.Header.Get("Authorization")
}

func sweepWriteStatus(resp *http.Response, err error) (int, error) {
	if err != nil {
		return sweepErrorStatus(err), err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound && (err != nil || !k0rdent.NewAPIError(resp, body).IsServiceNotFound()) {
		return 0, errors.Join(errGatewayNotFound, err)
	}
	return resp.StatusCode, err
}

// errGatewayNotFound is a 404 without the API's own error body. A gateway sends
// one while it has no route to the API, so it says nothing about the object.
var errGatewayNotFound = errors.New("answered 404, but not from the API itself")

// Redirect refusals carry the answer even when the transport returns an error.
func sweepErrorStatus(err error) int {
	var apiErr *k0rdent.APIError
	if !errors.Is(err, k0rdent.ErrTokenMint) && errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// forgetSweepRuns drops the shared per-region state, so a test that changes
// the environment starts from it.
func forgetSweepRuns() {
	sweepRunsMu.Lock()
	defer sweepRunsMu.Unlock()
	sweepRuns = map[string]*sweepRun{}
}

func TestSweepGuardRefusesAnythingWithoutThePrefix(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"acc-cluster", "acc-x", "acc-to-inference-fake-vpc-lock-lost"} {
		if err := guardSweep("cluster", id); err != nil {
			t.Errorf("%q was refused: %v", id, err)
		}
	}
	// A generated id, a tenant's own name, the bare prefix, the prefix
	// somewhere other than the start, and nothing at all.
	for _, id := range []string{"tf-0123456789abcdef", "production", "acc-", "x-acc-cluster", "ACC-cluster", ""} {
		if err := guardSweep("cluster", id); err == nil {
			t.Errorf("%q was let through", id)
		}
	}
}

// The guard has to stop the write, not just report: an object without the
// prefix must never reach a delete, whatever a list said about it.
func TestSweepOneNeverWritesWithoutThePrefix(t *testing.T) {
	t.Parallel()
	transport := capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
		t.Errorf("sweeping keep-me sent %s %s", req.Method, req.URL.Path)
		return nil, errors.New("request refused")
	})
	client, err := k0rdent.New("https://sweep.example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	run := &sweepRun{region: "r", meta: &provider.Meta{Client: client}}
	if err := run.sweepOne(t.Context(), realapi.SweepObject{Kind: "network", ID: "keep-me"}); err == nil || !strings.Contains(err.Error(), "refusing to sweep") {
		t.Errorf("sweeping keep-me returned %v", err)
	}
}

// runSweepers walks the list top to bottom, so the list has to be in an
// order the platform accepts deletes in.
func TestSweepersComeAfterWhatTheyNeed(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, s := range sweepers {
		for _, dep := range s.after {
			if !seen[dep] {
				t.Errorf("%s is swept before %s, which it has to come after", s.kind, dep)
			}
		}
		seen[s.kind] = true
	}
}

// Every managed resource has a sweeper, or a reason it doesn't need one.
func TestSweepersCoverEveryResource(t *testing.T) {
	t.Parallel()
	noSweeper := map[string]bool{
		// A property of a VPC, not an object, and the VPC goes with its owner.
		"vpc_security_groups": true,
	}
	var want, got []string
	for _, c := range perpetualDiffCases() {
		if !noSweeper[c.kind] {
			want = append(want, c.kind)
		}
	}
	for _, s := range sweepers {
		got = append(got, s.kind)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Errorf("sweepers cover %v, and the managed resources needing one are %v", got, want)
	}
}

// Nothing is swept until SWEEP_CONFIRM names the endpoint's host.
func TestSweepRefusesWithoutConfirmation(t *testing.T) {
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	t.Setenv(provider.EnvVar("ENDPOINT"), "https://api.dev02.example.com")
	t.Setenv(provider.EnvVar("CLIENT_ID"), "sa-terraform@vendor.iam")
	t.Setenv(provider.EnvVar("CLIENT_SECRET"), "k0r_secret")
	t.Setenv(provider.EnvVar("API_KEY"), "")
	// The acceptance run polls its loopback fake faster than a remote
	// endpoint is allowed to be polled.
	t.Setenv(provider.EnvVar("POLL_INTERVAL"), "")
	for _, confirm := range []string{"", "localhost", "api.dev01.example.com", "api.dev02.example.com:443"} {
		t.Setenv(sweepConfirm, confirm)
		_, err := sweepRunFor(accRegion)
		if err == nil || !strings.Contains(err.Error(), sweepConfirm) {
			t.Errorf("with %s=%q: %v", sweepConfirm, confirm, err)
			continue
		}
		// The refusal says what to set, and never hands over a line to
		// paste: typing the host is the confirmation.
		if strings.Contains(err.Error(), sweepConfirm+"=api.dev02.example.com") {
			t.Errorf("with %s=%q the refusal prints the value to paste: %v", sweepConfirm, confirm, err)
		}
	}
}

// With no endpoint in the environment the provider falls back to the
// production default. A sweep never does, whatever SWEEP_CONFIRM says.
func TestSweepRefusesAnEndpointThatWasNotSet(t *testing.T) {
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	t.Setenv(provider.EnvVar("ENDPOINT"), "")
	t.Setenv(provider.EnvVar("CLIENT_ID"), "sa-terraform@vendor.iam")
	t.Setenv(provider.EnvVar("CLIENT_SECRET"), "k0r_secret")
	t.Setenv(provider.EnvVar("API_KEY"), "")
	t.Setenv(provider.EnvVar("POLL_INTERVAL"), "")
	prod, err := url.Parse(provider.DefaultEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(sweepConfirm, prod.Host)
	_, err = sweepRunFor(accRegion)
	if err == nil || !strings.Contains(err.Error(), provider.EnvVar("ENDPOINT")) {
		t.Errorf("a sweep with no endpoint set went ahead against %s: %v", provider.DefaultEndpoint, err)
	}
}

// sweepConfig is one of everything the sweepers remove, and beside it the
// same kinds under names without the prefix, which must survive. The subnet
// sits in a network that isn't the suite's, and the file store has an
// instance-group consumer, so its delete needs the detach first.
//
// The network inside the generated project isn't here. makeInnerNetwork
// adds it out of band, because once the sweep has deleted that project the
// gateway answers 403 for anything that was in it, as v1.3.0-dev.4 does, and
// a refresh of a managed network there would stop on it.
func sweepConfig() string {
	const evpn = `evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }`
	const egress = `egress {
    action             = "permit"
    protocol           = "any"
    source_prefix      = "0.0.0.0/0"
    destination_prefix = "0.0.0.0/0"
  }`
	remote := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	return fmt.Sprintf(`
resource %[1]q "acc" {
  id              = "acc-sweep-project"
  organization_id = %[9]q
}

resource %[1]q "keep" {
  id              = "keep-sweep-project"
  organization_id = %[9]q
}

resource %[2]q "acc" {
  id = "acc-sweep-net"
  %[10]s
}

resource %[2]q "keep" {
  id = "keep-sweep-net"
  %[10]s
}

resource %[3]q "acc" {
  id            = "acc-sweep-subnet"
  network       = %[2]s.keep.id
  address_pool  = "/v1/regions/`+accRegion+`/networking/address-pools/`+accAddressPool+`"
  prefix_length = 24
}

resource %[3]q "keep" {
  id            = "keep-sweep-subnet"
  network       = %[2]s.keep.id
  address_pool  = "/v1/regions/`+accRegion+`/networking/address-pools/`+accAddressPool+`"
  prefix_length = 24
}

resource %[4]q "acc" {
  id = "acc-sweep-sg"
  %[11]s
}

resource %[4]q "keep" {
  id = "keep-sweep-sg"
  %[11]s
}

resource %[5]q "acc" {
  id           = "acc-sweep-cluster"
  cluster_type = %[12]q
  node_pool    = { "`+accWorkerPool+`" = { node_count = 1 } }
}

resource %[5]q "keep" {
  id           = "keep-sweep-cluster"
  cluster_type = %[12]q
  node_pool    = { "`+accWorkerPool+`" = { node_count = 1 } }
}

resource %[6]q "acc" {
  id         = "acc-sweep-peering"
  vpc        = "vpc-acc-sweep-cluster"
  remote_vpc = %[13]q
  depends_on = [%[5]s.acc]
}

resource %[6]q "keep" {
  id         = "keep-sweep-peering"
  vpc        = "vpc-keep-sweep-cluster"
  remote_vpc = %[13]q
  depends_on = [%[5]s.keep]
}

resource %[7]q "acc" {
  id           = "acc-sweep-hosts"
  cluster_type = %[12]q
  node_pool    = { "`+accWorkerPool+`" = { size = 2 } }
}

resource %[7]q "keep" {
  id           = "keep-sweep-hosts"
  cluster_type = %[12]q
  node_pool    = { "`+accWorkerPool+`" = { size = 1 } }
}

resource %[8]q "acc" {
  id           = "acc-sweep-store"
  share_type   = "general"
  capacity_gib = 512
  consumers = {
    (%[7]s.acc.id) = {
      type    = "instanceGroup"
      network = { type = "ethernet" }
    }
  }
}

resource %[8]q "keep" {
  id           = "keep-sweep-store"
  share_type   = "general"
  capacity_gib = 512
  consumers = %[14]s
}

resource %[15]q "acc" {
  url               = %[16]q
  secret_wo         = sha256("acc-sweep")
  secret_wo_version = 1
}

resource %[15]q "keep" {
  url               = %[17]q
  secret_wo         = sha256("keep-sweep")
  secret_wo_version = 1
}
`, projectType, networkType, subnetType, securityGroupType, clusterType, peeringType,
		instanceGroupType, fileStoreType, accOrg, evpn, egress, clusterTypeRef, remote, oneConsumer,
		webhookType, sweptWebhookURL, keptWebhookURL)
}

// The endpoints of the two webhook subscriptions sweepConfig makes. The
// platform picks their ids, so checkWebhooksSwept finds them by endpoint.
const (
	sweptWebhookURL = "https://acc-hooks.example.test/sweep"
	keptWebhookURL  = "https://keep-hooks.example.test/sweep"
)

// checkWebhooksSwept reads the list after the sweep: the suite's subscription
// has to be gone and the other one still there.
func checkWebhooksSwept(*terraform.State) error {
	status, body, err := readFake("/v1/regions/global/notifications/webhooks")
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("listing subscriptions answered %d", status)
	}
	var list struct {
		Subscriptions []struct {
			URL string `json:"url"`
		} `json:"subscriptions"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return err
	}
	have := map[string]bool{}
	for _, s := range list.Subscriptions {
		have[s.URL] = true
	}
	switch {
	case have[sweptWebhookURL]:
		return fmt.Errorf("the subscription to %s survived the sweep", sweptWebhookURL)
	case !have[keptWebhookURL]:
		return fmt.Errorf("the sweep deleted the subscription to %s, which isn't the suite's", keptWebhookURL)
	}
	return nil
}

// sweepPaths are the objects sweepConfig and makeInnerNetwork make, by
// whether a sweep removes them.
var sweepPaths = map[bool][]string{
	true: {
		"/v1/regions/" + accRegion + "/projects/acc-sweep-project/networking/networks/acc-sweep-inner",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/acc-sweep-net",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/keep-sweep-net/subnets/acc-sweep-subnet",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups/acc-sweep-sg",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/acc-sweep-cluster",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/acc-sweep-hosts",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/acc-sweep-store",
	},
	false: {
		// It still holds keep-sweep-inner, which isn't the suite's, so the
		// sweep has to leave the project rather than orphan what's in it.
		"/v1/regions/global/organizations/org-demo/projects/acc-sweep-project",
		"/v1/regions/" + accRegion + "/projects/acc-sweep-project/networking/networks/keep-sweep-inner",
		"/v1/regions/global/organizations/org-demo/projects/keep-sweep-project",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/keep-sweep-net/subnets/keep-sweep-subnet",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/keep-sweep-hosts",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/keep-sweep-net",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups/keep-sweep-sg",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/keep-sweep-cluster",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/vpcs/vpc-keep-sweep-cluster/peerings/keep-sweep-peering",
		"/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/keep-sweep-store",
	},
}

// TestAccSweep_RemovesManagedResources runs every sweeper against the fake with the suite's
// objects and somebody else's side by side: each of the first has to be
// gone, and each of the second untouched. The peering on the swept cluster's
// VPC goes first, and is checked through its cluster.
func TestAccSweep_RemovesManagedResources(t *testing.T) {
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	host, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(sweepConfirm, host.Host)
	// The sweepers wait within the provider's operation timeout, and its
	// default is sized for real hardware, not for a fake that settles in
	// two reads.
	t.Setenv(provider.EnvVar("OPERATION_TIMEOUT"), "2m")

	config := sweepConfig()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(projectType, projectPath),
			checkGone(networkType, networkPath),
			checkGone(securityGroupType, securityGroupPath),
			checkGone(clusterType, clusterPath),
			checkGone(peeringType, peeringPath),
			checkGone(fileStoreType, fileStorePath),
			checkWebhookGone,
		),
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					for _, id := range []string{"acc-sweep-inner", "keep-sweep-inner"} {
						if err := makeInnerNetwork(id); err != nil {
							t.Fatalf("making %s inside the generated project: %v", id, err)
						}
					}
					// The one failure wanted: the project still holds a
					// network that isn't the suite's, so it is refused.
					err := runSweepers(accRegion)
					if err == nil || !strings.Contains(err.Error(), "acc-sweep-project") ||
						!strings.Contains(err.Error(), "keep-sweep-inner") {
						t.Fatalf("sweeping: want the project refused for holding keep-sweep-inner, got %v", err)
					}
					for _, sw := range sweepers {
						if sw.kind != "project" && strings.Contains(err.Error(), sw.kind+": ") {
							t.Fatalf("sweeping failed for more than the project: %v", err)
						}
					}
				},
				// The refresh finds the swept objects gone, so the plan after
				// it proposes making them again.
				RefreshState:       true,
				ExpectNonEmptyPlan: true,
				Check:              resource.ComposeAggregateTestCheckFunc(checkSwept(), checkWebhooksSwept),
			},
			{
				// The project's delete would keep keep-sweep-inner under its
				// id, as the platform does, and a later run's project would
				// list it again. So it goes before the destroy.
				PreConfig: func() {
					inner := innerNetwork + "/keep-sweep-inner"
					if status, body, err := callFake(http.MethodDelete, inner); err != nil || status/100 != 2 {
						t.Fatalf("deleting keep-sweep-inner answered %d: %v %s", status, err, body)
					}
					for range 20 {
						if status, _, err := readFake(inner); err != nil || status == http.StatusNotFound {
							return
						}
					}
					t.Fatal("keep-sweep-inner is still there after its delete")
				},
				RefreshState:       true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// innerNetwork is a network only reachable through the generated project,
// which the sweep has to find by looking in every acc- project.
var innerNetwork = "/v1/regions/" + accRegion + "/projects/acc-sweep-project/networking/networks"

// makeInnerNetwork creates a network in the generated project and waits for
// it to settle, as a run killed before its destroy would have left it.
func makeInnerNetwork(id string) error {
	token, err := mintFakeToken()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint+innerNetwork,
		strings.NewReader(`{"id":"`+id+`","type":"evpn","evpn":{"type":"l3vpn"}}`))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("the fake answered %s", resp.Status)
	}
	for range 10 {
		code, body, err := readFake(innerNetwork + "/" + id)
		if err != nil {
			return err
		}
		var read struct {
			State string `json:"state"`
		}
		if code == http.StatusOK && json.Unmarshal(body, &read) == nil && read.State == "active" {
			return nil
		}
	}
	return errors.New("the network never settled active")
}

// checkSwept reads every object sweepConfig made, and the inner network,
// from the fake's store. A swept object's project may be gone, and the API
// answers 403 there whether the object went with it or not.
func checkSwept() resource.TestCheckFunc {
	return func(*terraform.State) error {
		var errs []error
		for swept, paths := range sweepPaths {
			for _, path := range paths {
				code, _, err := readFakeStore(path)
				switch {
				case err != nil:
					errs = append(errs, err)
				case swept && code != http.StatusNotFound:
					errs = append(errs, fmt.Errorf("%s answered %d after the sweep, want 404", path, code))
				case !swept && code != http.StatusOK:
					errs = append(errs, fmt.Errorf("%s answered %d after the sweep, want 200: it isn't the suite's", path, code))
				}
			}
		}
		return errors.Join(errs...)
	}
}
