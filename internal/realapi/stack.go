package realapi

import (
	"context"
	"errors"
	"fmt"
	"io"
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

func (s stackEnv) leftovers(ctx context.Context) ([]string, error) {
	c, err := client(s.endpoint, k0rdent.NewServiceAccountCredential(s.orgID, s.orgSecret, nil))
	if err != nil {
		return nil, err
	}
	regional, regionalErr := (projectInventory{c, s.region, s.project}).list(ctx, false)
	global, globalErr := globalInventory(ctx, c, s.project, os.Getenv("REAL_API_OTHER_PROJECT"))
	return append(regional, global...), errors.Join(regionalErr, globalErr)
}

// notOK says what a refused read answered.
func notOK(err error) string {
	var api *k0rdent.APIError
	if errors.As(err, &api) {
		return fmt.Sprintf("%d, not 200", api.StatusCode)
	}
	return "nothing, not 200 (" + err.Error() + ")"
}
