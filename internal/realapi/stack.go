package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// apiImage is a k0rdent API image, with its tag.
var apiImage = regexp.MustCompile(`/k0r-[a-z-]*:(.*)$`)

// stackAPIVersion is the one version every k0rdent API image in kube context
// ctx is tagged with. It fails when they differ.
func stackAPIVersion(kubeContext string) (string, error) {
	out, err := exec.Command("kubectl", "--context", kubeContext, "get", "deploy", "--all-namespaces", "-o", //nolint:gosec // the stack's own context
		`jsonpath={range .items[*]}{range .spec.template.spec.containers[*]}{.image}{"\n"}{end}{end}`).Output()
	if err != nil {
		return "", fail("could not read the API's deployments from kube context %s. Set REAL_API_KUBE_CONTEXT to the stack's", kubeContext)
	}
	var tags []string
	for _, img := range strings.Split(string(out), "\n") {
		if m := apiImage.FindStringSubmatch(img); m != nil {
			tags = append(tags, m[1])
		}
	}
	tags = slices.Compact(slices.Sorted(slices.Values(tags)))
	switch len(tags) {
	case 0:
		return "", fail("kube context %s runs no k0rdent API image. Set REAL_API_KUBE_CONTEXT to the stack's", kubeContext)
	case 1:
		return tags[0], nil
	}
	return "", fail("the stack's API images carry more than one version: %s", strings.Join(tags, " "))
}

func kubeContext() string { return cmpOr(os.Getenv("REAL_API_KUBE_CONTEXT"), "kind-k0rdent-rc5") }

// stackEnv is what a run against the kind stack reads, checked: an endpoint
// on this machine, and the region, project and organization's credential the
// env file make real-api-stack writes sets.
type stackEnv struct{ endpoint, region, project, orgID, orgSecret string }

func readStackEnv(owner string) (stackEnv, error) {
	s := stackEnv{getenv("ENDPOINT"), getenv("REGION"), getenv("PROJECT"), os.Getenv("REAL_API_ORG_CLIENT_ID"), os.Getenv("REAL_API_ORG_CLIENT_SECRET")}
	if s.endpoint == "" {
		return s, fail("%s is not set. It is the kind stack's gateway, such as http://localhost:14000", envVar("ENDPOINT"))
	}
	if !onThisMachine(host(s.endpoint)) {
		return s, fail("%s is %s. This check runs against a local kind stack only; make live is for other landscapes", envVar("ENDPOINT"), s.endpoint)
	}
	for _, v := range []struct{ name, value string }{
		{envVar("REGION"), s.region}, {envVar("PROJECT"), s.project},
		{"REAL_API_ORG_CLIENT_ID", s.orgID}, {"REAL_API_ORG_CLIENT_SECRET", s.orgSecret},
	} {
		if v.value == "" {
			return s, fail("%s is not set. %s", v.name, owner)
		}
	}
	return s, nil
}

// StackCheck is what any run against the kind stack owes it first, such as
// the upgrade test's against it: refuse a stack at another API version, and
// one holding an earlier run's objects. It creates nothing, says what it
// checked to out, and returns the stack's API version.
func StackCheck(ctx context.Context, out io.Writer, repo string) (string, error) {
	return stackCheck(ctx, newOutput(out, out), repo)
}

func stackCheck(ctx context.Context, o *output, repo string) (string, error) {
	if err := need("kubectl"); err != nil {
		return "", err
	}
	s, err := readStackEnv("The env file make real-api-stack writes sets it.")
	if err != nil {
		return "", err
	}
	return s.vet(ctx, o, repo, "whatever reads the stack next would count it")
}

// vet checks the stack's API version and that it holds nothing from an
// earlier run, and returns the version.
func (s stackEnv) vet(ctx context.Context, o *output, repo, why string) (string, error) {
	want, err := WantAPIVersion(repo)
	if err != nil {
		return "", err
	}
	have, err := stackAPIVersion(kubeContext())
	if err != nil {
		return "", err
	}
	if have != want {
		return "", fail("the stack runs API %s, and %s says %s. Run against a stack at %s, or change the file if the provider now tracks %s", have, apiVersionFile, want, want, have)
	}
	o.good("the stack runs API %s", have)
	left, err := s.leftovers(ctx)
	if err != nil {
		return "", err
	}
	if len(left) > 0 {
		return "", fail("the stack holds what an earlier run left: %s. look/ would read it, and %s. Rebuild the stack clean with REAL_API_FRESH=1 make real-api-stack, source the env file it writes, and run this again", strings.Join(left, ", "), why)
	}
	o.good("the stack holds nothing from an earlier run")
	return have, nil
}

// leftovers are the objects in the project and the organization that look/
// or the walkthroughs would read: clusters, groups, VPCs, networks, security
// groups, file stores, webhook subscriptions and other projects but the one
// REAL_API_OTHER_PROJECT names, as "<kind> <id>". A passing run removes its
// own, so on a stack only this check uses, each came from an interrupted run. It reads with the organization's service
// account, and fails on any answer but a 200 with JSON, so a list it can't
// read never passes as an empty one.
func (s stackEnv) leftovers(ctx context.Context) ([]string, error) {
	c, err := client(s.endpoint, k0rdent.NewServiceAccountCredential(s.orgID, s.orgSecret, nil))
	if err != nil {
		return nil, err
	}
	// read is the answer's top-level fields, and fails unless it's a 200
	// with a JSON object.
	read := func(what string, call func(context.Context) (*http.Response, error)) (map[string]json.RawMessage, error) {
		body, gerr := get(ctx, call)
		if gerr != nil {
			return nil, fail("reading %s to check the stack is clean answered %s, so what an earlier run left can't be counted. Check REAL_API_ORG_CLIENT_ID's roles and the stack, then run this again", what, notOK(gerr))
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(body, &m) != nil {
			return nil, fail("reading %s to check the stack is clean answered 200 with no JSON object, so what an earlier run left can't be counted", what)
		}
		return m, nil
	}
	// ids is the id of each item of the answer's lists.
	ids := func(what string, call func(context.Context) (*http.Response, error)) ([]string, error) {
		m, rerr := read(what, call)
		var out []string
		for _, k := range slices.Sorted(maps.Keys(m)) {
			var items []struct{ ID string }
			if json.Unmarshal(m[k], &items) != nil {
				continue
			}
			for _, i := range items {
				if i.ID != "" {
					out = append(out, i.ID)
				}
			}
		}
		return out, rerr
	}
	var left []string
	r, p := s.region, s.project
	base := "/v1/regions/" + s.region + "/projects/" + s.project + "/"
	for _, l := range []struct {
		label, path string
		call        func(context.Context) (*http.Response, error)
	}{
		{"clusters", base + "compute/clusters", func(ctx context.Context) (*http.Response, error) { return c.ListClusters(ctx, r, p, nil) }},
		{"instance-groups", base + "compute/instance-groups", func(ctx context.Context) (*http.Response, error) { return c.ListInstanceGroups(ctx, r, p, nil) }},
		{"vpcs", base + "networking/vpcs", func(ctx context.Context) (*http.Response, error) { return c.ListVPCs(ctx, r, p, nil) }},
		{"networks", base + "networking/networks", func(ctx context.Context) (*http.Response, error) { return c.ListNetworks(ctx, r, p, nil) }},
		{"security-groups", base + "networking/security-groups", func(ctx context.Context) (*http.Response, error) { return c.ListSecurityGroups(ctx, r, p, nil) }},
		{"file-stores", base + "storage/file-stores", func(ctx context.Context) (*http.Response, error) { return c.ListFileStores(ctx, r, p, nil) }},
		{"webhook", "/v1/regions/global/notifications/webhooks", func(ctx context.Context) (*http.Response, error) { return c.ListWebhookSubscriptions(ctx) }},
	} {
		found, lerr := ids(l.path, l.call)
		if lerr != nil {
			return nil, lerr
		}
		for _, id := range found {
			left = append(left, l.label+" "+id)
		}
	}
	orgs, err := ids("/v1/regions/global/organizations", func(ctx context.Context) (*http.Response, error) { return c.ListOrganizations(ctx, nil) })
	if err != nil {
		return nil, err
	}
	if len(orgs) == 0 {
		return nil, fail("the organization's service account sees no organization on %s", s.endpoint)
	}
	projects, err := ids("/v1/regions/global/organizations/"+orgs[0]+"/projects", func(ctx context.Context) (*http.Response, error) {
		return c.ListProjects(ctx, &k0rdent.ListProjectsParams{OrganizationId: &orgs[0]})
	})
	if err != nil {
		return nil, err
	}
	other := os.Getenv("REAL_API_OTHER_PROJECT")
	for _, id := range projects {
		if id != s.project && id != other {
			left = append(left, "project "+id)
		}
	}
	return left, nil
}

// notOK says what a refused read answered.
func notOK(err error) string {
	var api *k0rdent.APIError
	if errors.As(err, &api) {
		return fmt.Sprintf("%d, not 200", api.StatusCode)
	}
	return "nothing, not 200 (" + err.Error() + ")"
}
