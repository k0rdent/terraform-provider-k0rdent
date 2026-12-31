package realapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// StackShared set to 1 leaves the check that a stack is empty to the release
// runner, which makes it before and after the tests it runs at once.
const StackShared = "REAL_API_STACK_SHARED"

var apiImage = regexp.MustCompile(`/k0r-[a-z-]*:(.*)$`)

func stackAPIVersion(ctx context.Context, kubeContext string) (string, error) {
	const imageJSONPath = `jsonpath={range .items[*]}{range .spec.template.spec.containers[*]}{.image}{"\n"}{end}{end}`
	// #nosec G204 G702 -- Pin makes the selected kubectl path absolute and checks it is a regular file. The context occupies one --context=value argument and the deployment query and JSONPath are fixed.
	cmd := exec.CommandContext(ctx, "kubectl", "--context="+kubeContext, "get", "deploy", "--all-namespaces", "-o", imageJSONPath)
	if err := execpath.Pin(cmd); err != nil {
		return "", fail("could not locate kubectl: %w", err)
	}
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fail("could not read the API's deployments from kube context %s: %w", kubeContext, errors.Join(ctx.Err(), err))
		}
		return "", fail("could not read the API's deployments from kube context %s: %v. Set REAL_API_KUBE_CONTEXT to the stack's", kubeContext, err)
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

// StackCheck requires the API version recorded in the repository and checks
// that the stack holds nothing from an earlier run.
func StackCheck(ctx context.Context, out io.Writer, repo string) (string, error) {
	return stackCheck(ctx, newOutput(out, out), repo, stackFull)
}

// SharedStackCheck checks the version. The pipeline runner checks inventory
// around the entire group.
func SharedStackCheck(ctx context.Context, out io.Writer, repo string) (string, error) {
	return stackCheck(ctx, newOutput(out, out), repo, stackShared)
}

// StackCheckForCleanup checks the version and project inventory. The caller
// uses its manifest to identify which fixture objects to remove.
func StackCheckForCleanup(ctx context.Context, out io.Writer, repo string) (string, error) {
	return stackCheck(ctx, newOutput(out, out), repo, stackCleanup)
}

type stackCheckMode int

const (
	stackFull stackCheckMode = iota
	stackShared
	stackCleanup
)

func stackCheck(ctx context.Context, o *output, repo string, mode stackCheckMode) (string, error) {
	if err := need("kubectl"); err != nil {
		return "", err
	}
	s, err := readStackEnv("The env file make real-api-stack writes sets it.")
	if err != nil {
		return "", err
	}
	return s.vet(ctx, o, repo, "whatever reads the stack next would count it", mode)
}

func (s stackEnv) vet(ctx context.Context, o *output, repo, why string, mode stackCheckMode) (string, error) {
	want, err := WantAPIVersion(repo)
	if err != nil {
		return "", err
	}
	have, err := stackAPIVersion(ctx, kubeContext())
	if err != nil {
		return "", err
	}
	if have != want {
		return "", fail("the stack runs API %s, and %s says %s. Run against a stack at %s, or change the file if the provider now tracks %s", have, apiVersionFile, want, want, have)
	}
	o.good("the stack runs API %s", have)
	if mode == stackShared {
		o.note("other tests of this run share the stack, so the runner checks what it holds")
		return have, nil
	}
	left, err := s.leftovers(ctx, mode)
	if err != nil {
		return "", err
	}
	if len(left) > 0 {
		return "", fail("the stack holds what an earlier run left: %s. look/ would read it, and %s. Rebuild the stack clean with REAL_API_FRESH=1 make real-api-stack, source the env file it writes, and run this again", strings.Join(left, ", "), why)
	}
	if mode == stackCleanup {
		o.good("the stack's project inventory is clean")
	} else {
		o.good("the stack holds nothing from an earlier run")
	}
	return have, nil
}

// KindFixtureClusterType and KindFixtureAddressPool start the ids in the kind
// fixture's catalog. The rest of both ids is the fixture's seed.
const (
	KindFixtureClusterType = "ct-deep-e2e-"
	KindFixtureAddressPool = "pool-deep-e2e-"
)

// fixtureCatalog lists what interrupted fixtures left in the region's catalog.
// A walkthrough can pick such a cluster type, and its servers or address pool
// may be gone. ownTypes are the cluster types of fixtures in use.
func (s stackEnv) fixtureCatalog(ctx context.Context, c *k0rdent.ClientWithResponses, ownTypes []string) ([]string, error) {
	base := "/v1/regions/" + s.region
	types, typeErr := (inventoryList{base + "/compute/cluster-types", "clusterTypes", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
		all := true
		return c.ListClusterTypes(ctx, s.region, &k0rdent.ListClusterTypesParams{IncludeUnavailable: &all, Offset: q.offset, Limit: q.limit})
	}}).rows(ctx)
	pools, poolErr := (inventoryList{base + "/networking/address-pools", "addressPools", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
		return c.ListAddressPools(ctx, s.region, &k0rdent.ListAddressPoolsParams{Offset: q.offset, Limit: q.limit})
	}}).rows(ctx)
	var left []string
	for _, row := range types {
		if strings.HasPrefix(row.ID, KindFixtureClusterType) && !slices.Contains(ownTypes, row.ID) {
			left = append(left, "fixture cluster type "+row.ID)
		}
	}
	for _, row := range pools {
		seed, fixture := strings.CutPrefix(row.ID, KindFixtureAddressPool)
		if fixture && !slices.Contains(ownTypes, KindFixtureClusterType+seed) {
			left = append(left, "fixture address pool "+row.ID)
		}
	}
	return left, errors.Join(typeErr, poolErr)
}

func (s stackEnv) leftovers(ctx context.Context, mode stackCheckMode) ([]string, error) {
	c, err := client(s.endpoint, k0rdent.NewServiceAccountCredential(s.orgID, s.orgSecret, nil))
	if err != nil {
		return nil, err
	}
	regional, regionalErr := (projectInventory{c, s.region, s.project}).list(ctx, false)
	global, globalErr := globalInventory(ctx, c, s.project, os.Getenv("REAL_API_OTHER_PROJECT"))
	if mode == stackCleanup {
		return slices.Concat(regional, global), errors.Join(regionalErr, globalErr)
	}
	catalog, catalogErr := s.fixtureCatalog(ctx, c, []string{os.Getenv(kindPoolMetadataTypeEnv)})
	return slices.Concat(regional, global, catalog), errors.Join(regionalErr, globalErr, catalogErr)
}

func notOK(err error) string {
	var api *k0rdent.APIError
	if errors.As(err, &api) {
		return fmt.Sprintf("%d, not 200", api.StatusCode)
	}
	return "nothing, not 200 (" + err.Error() + ")"
}
