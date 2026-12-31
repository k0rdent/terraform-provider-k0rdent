package realapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

type inventoryRow struct {
	OrganizationID           string                 `json:"organizationId"`
	ID                       string                 `json:"id"`
	State                    string                 `json:"state"`
	TargetClusterTypeVersion string                 `json:"targetClusterTypeVersionId"`
	Kind                     string                 `json:"kind"`
	ClusterID                string                 `json:"clusterId"`
	OwnerKind                string                 `json:"ownerKind"`
	SecurityGroups           []string               `json:"securityGroups"`
	Consumers                []struct{ Ref string } `json:"consumers"`
	ConsumerStatus           []struct{ Ref string } `json:"consumerStatus"`
	NodePools                []struct {
		NodeCount    int64 `json:"nodeCount"`
		DesiredCount int64 `json:"desiredCount"`
	} `json:"nodePools"`
}

type inventoryQuery struct {
	token         *string
	offset, limit *int32
}

type inventoryList struct {
	path, field string
	offset      bool
	call        func(context.Context, inventoryQuery) (*http.Response, error)
}

func (l inventoryList) page(ctx context.Context, query inventoryQuery) (map[string]json.RawMessage, error) {
	status := 0
	body, err := get(ctx, func(ctx context.Context) (*http.Response, error) {
		resp, err := l.call(ctx, query)
		if resp != nil {
			status = resp.StatusCode
		}
		return resp, err
	})
	if err != nil {
		return nil, fail("reading %s answered %s", l.path, notOK(err))
	}
	if status != http.StatusOK {
		return nil, fail("reading %s answered %d, expected 200", l.path, status)
	}
	var page map[string]json.RawMessage
	if json.Unmarshal(body, &page) != nil || page == nil {
		return nil, fail("reading %s answered 200 with no JSON object", l.path)
	}
	return page, nil
}

func (l inventoryList) rows(ctx context.Context) ([]inventoryRow, error) {
	var all []inventoryRow
	var query inventoryQuery
	var offset int32
	const pageLimit int32 = 100
	limit := pageLimit
	if l.offset {
		query.offset, query.limit = &offset, &limit
	}
	tokens := map[string]bool{}
	for range 1000 {
		page, err := l.page(ctx, query)
		if err != nil {
			return all, err
		}
		rows, err := l.decodeRows(page)
		if err != nil {
			return all, err
		}
		all = append(all, rows...)
		if !l.offset {
			next, tokenErr := l.nextPageToken(page, tokens)
			if tokenErr != nil || next == nil {
				return all, tokenErr
			}
			query.token = next
			continue
		}
		done, err := l.advanceOffset(page, &offset, rows)
		if err != nil || done {
			return all, err
		}
	}
	return all, fail("reading %s exceeded 1000 pages", l.path)
}

func (l inventoryList) nextPageToken(page map[string]json.RawMessage, seen map[string]bool) (*string, error) {
	var next string
	if raw := page["nextPageToken"]; raw != nil && json.Unmarshal(raw, &next) != nil {
		return nil, fail("reading %s returned an invalid nextPageToken", l.path)
	}
	if next == "" {
		return nil, nil
	}
	if seen[next] {
		return nil, fail("reading %s repeated a page token", l.path)
	}
	seen[next] = true
	return &next, nil
}

func (l inventoryList) advanceOffset(page map[string]json.RawMessage, offset *int32, rows []inventoryRow) (bool, error) {
	count := len(rows)
	if count > math.MaxInt32 || int64(*offset)+int64(count) > math.MaxInt32 {
		return false, fail("reading %s exceeded the maximum API page offset", l.path)
	}
	*offset += int32(count)
	var total *int64
	if raw := page["totalCount"]; raw != nil && json.Unmarshal(raw, &total) != nil {
		return false, fail("reading %s returned an invalid totalCount", l.path)
	}
	switch {
	case total != nil && int64(*offset) == *total, total == nil && count == 0:
		return true, nil
	case count == 0, total != nil && int64(*offset) > *total:
		return false, fail("reading %s returned pages that disagree with totalCount", l.path)
	}
	return false, nil
}

func (l inventoryList) decodeRows(page map[string]json.RawMessage) ([]inventoryRow, error) {
	_, present := page[l.field]
	if !present {
		var next string
		nextRaw, hasNext := page["nextPageToken"]
		var total int64
		totalRaw, hasTotal := page["totalCount"]
		more := hasNext && (json.Unmarshal(nextRaw, &next) != nil || next != "")
		more = more || hasTotal && (json.Unmarshal(totalRaw, &total) != nil || total != 0)
		optionalEmptyFileStores := l.field == "fileStores" && !more
		if optionalEmptyFileStores {
			return nil, nil
		}
		return nil, fail("reading %s returned no valid %s list", l.path, l.field)
	}
	rows, err := decodeList[inventoryRow](page, l.field)
	if err != nil {
		return nil, fail("reading %s returned no valid %s list", l.path, l.field)
	}
	for _, row := range rows {
		if row.ID == "" {
			return nil, fail("reading %s returned a %s entry without an id", l.path, l.field)
		}
	}
	return rows, nil
}

type projectInventory struct {
	c               *k0rdent.ClientWithResponses
	region, project string
}

type projectInventoryList struct {
	label string
	inventoryList
	platformOwned func(inventoryRow) bool
	rows          []inventoryRow
}

func (p projectInventory) collections() []projectInventoryList {
	c, r, id := p.c, p.region, p.project
	base := "/v1/regions/" + r + "/projects/" + id + "/"
	platform := func(inventoryRow) bool { return true }
	return []projectInventoryList{
		{label: "clusters", inventoryList: inventoryList{base + "compute/clusters", "clusters", false, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListClusters(ctx, r, id, &k0rdent.ListClustersParams{PageToken: q.token})
		}}},
		{label: "instance-groups", inventoryList: inventoryList{base + "compute/instance-groups", "instanceGroups", false, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListInstanceGroups(ctx, r, id, &k0rdent.ListInstanceGroupsParams{PageToken: q.token})
		}}},
		{label: "instances", platformOwned: platform, inventoryList: inventoryList{base + "compute/instances", "instances", false, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListInstances(ctx, r, id, &k0rdent.ListInstancesParams{PageToken: q.token})
		}}},
		{label: "networks", platformOwned: func(row inventoryRow) bool { return row.ClusterID != "" },
			inventoryList: inventoryList{base + "networking/networks", "networks", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
				return c.ListNetworks(ctx, r, id, &k0rdent.ListNetworksParams{Offset: q.offset, Limit: q.limit})
			}}},
		{label: "vpcs", platformOwned: platform, inventoryList: inventoryList{base + "networking/vpcs", "vpcs", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListVPCs(ctx, r, id, &k0rdent.ListVPCsParams{Offset: q.offset, Limit: q.limit})
		}}},
		{label: "security-groups", platformOwned: func(row inventoryRow) bool { return row.OwnerKind != "" },
			inventoryList: inventoryList{base + "networking/security-groups", "securityGroups", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
				return c.ListSecurityGroups(ctx, r, id, &k0rdent.ListSecurityGroupsParams{Offset: q.offset, Limit: q.limit})
			}}},
		{label: "file-stores", inventoryList: inventoryList{base + "storage/file-stores", "fileStores", false, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListFileStores(ctx, r, id, &k0rdent.ListFileStoresParams{PageToken: q.token})
		}}},
	}
}

// serverHolders are the lists of what holds servers.
func (p projectInventory) serverHolders() []projectInventoryList {
	return slices.DeleteFunc(p.collections(), func(c projectInventoryList) bool {
		return c.label != "clusters" && c.label != "instance-groups"
	})
}

func (c projectInventoryList) hasPlatformRows() bool {
	return c.platformOwned != nil && slices.ContainsFunc(c.rows, c.platformOwned)
}

func (p projectInventory) list(ctx context.Context, wait bool) ([]string, error) {
	collections := p.collections()
	var errs []error
	for i := range collections {
		c := &collections[i]
		rows, err := c.inventoryList.rows(ctx)
		c.rows = rows
		errs = append(errs, err)
	}
	if wait && errors.Join(errs...) == nil {
		errs = append(errs, awaitInventory(ctx, collections))
	}
	var left []string
	for _, c := range collections {
		for _, row := range c.rows {
			left = append(left, c.label+" "+row.ID)
			children, err := p.children(ctx, c.label, row)
			left = append(left, children...)
			errs = append(errs, err)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(left))), errors.Join(errs...)
}

func awaitInventory(ctx context.Context, collections []projectInventoryList) error {
	window := provider.DefaultLeftoverWindow
	if deadline, ok := ctx.Deadline(); ok {
		window = min(window, time.Until(deadline)/2)
	}
	if window <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for slices.ContainsFunc(collections, projectInventoryList.hasPlatformRows) {
		if err := sleep(ctx, provider.DefaultPollInterval); err != nil {
			return nil
		}
		for i := range collections {
			c := &collections[i]
			if !c.hasPlatformRows() {
				continue
			}
			rows, err := c.inventoryList.rows(ctx)
			if err != nil {
				return err
			}
			c.rows = rows
		}
	}
	return nil
}

func (p projectInventory) children(ctx context.Context, label string, parent inventoryRow) ([]string, error) {
	var left []string
	for _, g := range parent.SecurityGroups {
		left = append(left, securityBinding(label, parent.ID, g))
	}
	for _, consumer := range slices.Concat(parent.Consumers, parent.ConsumerStatus) {
		left = append(left, "file-store consumer "+parent.ID+"/"+consumer.Ref)
	}

	c, r, id, parentID := p.c, p.region, p.project, parent.ID
	base := "/v1/regions/" + r + "/projects/" + id + "/networking/"
	var l inventoryList
	switch label {
	case "networks":
		l = inventoryList{base + "networks/" + parentID + "/subnets", "subnets", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListSubnets(ctx, r, id, parentID, &k0rdent.ListSubnetsParams{Offset: q.offset, Limit: q.limit})
		}}
	case "vpcs":
		l = inventoryList{base + "vpcs/" + parentID + "/peerings", "peerings", false, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListVPCPeerings(ctx, r, id, parentID, &k0rdent.ListVPCPeeringsParams{PageToken: q.token})
		}}
	case "security-groups":
		l = inventoryList{base + "security-groups/" + parentID + "/attachments", "attachments", false, func(ctx context.Context, _ inventoryQuery) (*http.Response, error) {
			return c.ListSecurityGroupAttachments(ctx, r, id, parentID)
		}}
	default:
		return left, nil
	}
	rows, err := l.rows(ctx)
	for _, row := range rows {
		if l.field == "attachments" {
			kind := strings.ReplaceAll(row.Kind, "_", "-") + "s"
			left = append(left, securityBinding(kind, row.ID, parentID))
		} else {
			left = append(left, l.field+" "+parentID+"/"+row.ID)
		}
	}
	return left, err
}

func securityBinding(kind, id, group string) string {
	return fmt.Sprintf("security-group binding %s %s/%s", kind, id, group)
}

func globalInventory(ctx context.Context, c *k0rdent.ClientWithResponses, allowed ...string) ([]string, error) {
	hooks, hookErr := (inventoryList{"/v1/regions/global/notifications/webhooks", "subscriptions", false, func(ctx context.Context, _ inventoryQuery) (*http.Response, error) {
		return c.ListWebhookSubscriptions(ctx)
	}}).rows(ctx)
	orgs, orgErr := (inventoryList{"/v1/regions/global/organizations", "organizations", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
		return c.ListOrganizations(ctx, &k0rdent.ListOrganizationsParams{Offset: q.offset, Limit: q.limit})
	}}).rows(ctx)
	if orgErr == nil && len(orgs) == 0 {
		orgErr = fail("the organization's service account sees no organization")
	}
	var left []string
	for _, hook := range hooks {
		left = append(left, "webhook "+hook.ID)
	}
	errs := []error{hookErr, orgErr}
	for _, org := range orgs {
		projects, err := (inventoryList{"/v1/regions/global/projects in organization " + org.ID, "projects", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
			return c.ListProjects(ctx, &k0rdent.ListProjectsParams{OrganizationId: &org.ID, Offset: q.offset, Limit: q.limit})
		}}).rows(ctx)
		errs = append(errs, err)
		for _, project := range projects {
			if !slices.Contains(allowed, project.ID) {
				left = append(left, "project "+project.ID+" in "+org.ID)
			}
		}
	}
	return left, errors.Join(errs...)
}

func CheckDestroyedProject(ctx context.Context, c *k0rdent.ClientWithResponses, region, project string) error {
	left, err := (projectInventory{c, region, project}).list(ctx, true)
	return inventoryError(region, project, left, err)
}

func inventoryError(region, project string, left []string, err error) error {
	if len(left) != 0 {
		err = errors.Join(fail("inventory for project %s in %s still lists %s", project, region, strings.Join(left, ", ")), err)
	}
	return err
}

type destroyInventory struct {
	client                    *k0rdent.ClientWithResponses
	seedProject, otherProject string
	steps                     orderedSteps
	managedResources          map[string]struct{}
}

func (r *tfRun) destroyAndCheck(ctx context.Context, name, dir, region, project, retainedProject string, actions ...tfAction) error {
	var types map[string]struct{}
	var coverageErr error
	if r.inventory != nil && r.inventory.managedResources != nil {
		types, coverageErr = r.managedTypes(dir)
	}
	action := tfAction{operation: tfDestroy}
	if len(actions) != 0 {
		action = actions[0]
	}
	err := r.step(ctx, name, dir, action)
	if r.inventory == nil || err == errStopped {
		return stopped(err)
	}
	err = errors.Join(err, coverageErr, r.checkDestroyInventory(ctx, name, region, project, retainedProject))
	if err != nil {
		return err
	}
	maps.Copy(r.inventory.managedResources, types)
	return awaitFreeServers(ctx, os.Getenv(FreeServersAddress))
}

// FreeServersAddress is where the kind fixture on this machine says when its
// servers can be claimed. It answers a connection with FreeServersAnswer, or
// with why not. The API frees a server a few seconds after its cluster is gone,
// and refuses a cluster that asks for it before that.
const (
	FreeServersAddress = "REAL_API_FREE_SERVERS_ADDRESS"
	FreeServersAnswer  = "free"
)

const freeServersTimeout = 150 * time.Second

func awaitFreeServers(ctx context.Context, address string) error {
	if address == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return fail("%s isn't an address on this machine", FreeServersAddress)
	}
	ctx, cancel := context.WithTimeout(ctx, freeServersTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("ask the fixture for free servers: %w", err)
	}
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	defer conn.Close()
	answer, err := io.ReadAll(conn)
	if string(answer) != FreeServersAnswer {
		return fmt.Errorf("the fixture's servers weren't free after a destroy: %w", cmp.Or(ctx.Err(), err, errors.New(string(answer))))
	}
	return nil
}

func (r *tfRun) checkDestroyInventory(ctx context.Context, name, region, project, retainedProject string) error {
	i := r.inventory
	label := filepath.Base(r.dir) + "/" + name + " inventory"
	regionalErr := CheckDestroyedProject(ctx, i.client, region, project)
	global, globalErr := globalInventory(ctx, i.client, i.seedProject, i.otherProject, retainedProject)
	if len(global) > 0 {
		globalErr = errors.Join(fail("organization inventory still lists %s", strings.Join(global, ", ")), globalErr)
	}
	if err := errors.Join(regionalErr, globalErr); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	i.steps = append(i.steps, [2]string{label, "PASS"})
	r.o.good("%s is empty", label)
	return nil
}

func (r *tfRun) destroyWalkthrough(ctx context.Context, name, dir string, pick walkthrough.Picks, prefix string) error {
	step := name + "-destroy"
	if r.inventory != nil && walkthroughOwnProject(name) {
		// The gateway stops serving regional lists once the project is gone.
		out, err := r.output(dir, tfAction{operation: tfStateLS})
		if err != nil {
			return fmt.Errorf("%s: list Terraform state for the staged destroy: %w", step, err)
		}
		var targets []string
		for addr := range strings.FieldsSeq(string(out)) {
			if !strings.HasPrefix(addr, "data.") && !strings.HasPrefix(addr, resourceName("project")+".") {
				targets = append(targets, addr)
			}
		}
		project := prefix + "-walkthrough"
		if len(targets) > 0 {
			err = r.destroyAndCheck(ctx, step+"-resources", dir, pick.Region, project, project, tfAction{operation: tfDestroy, addresses: targets})
		} else {
			err = r.checkDestroyInventory(ctx, step+"-resources", pick.Region, project, project)
		}
		if err != nil {
			return err
		}
	}
	return r.destroyAndCheck(ctx, step, dir, pick.Region, pick.Project, "")
}

func walkthroughOwnProject(name string) bool {
	return name == "cluster-own-project" || name == fullEverything
}
