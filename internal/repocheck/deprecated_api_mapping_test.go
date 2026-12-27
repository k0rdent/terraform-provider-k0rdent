package repocheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.yaml.in/yaml/v3"
)

const (
	computePath        = "/v1/regions/{region}/projects/{project}/compute/"
	kubeconfigListPath = computePath + "clusters/{clusterId}/kubeconfigs"
	instanceListPath   = computePath + "instances"
)

// Each entry names a generated field. A new flag needs a decision even when
// the current provider never reads the field.
func reviewedSchemaFields() []string {
	fields := []string{
		"ClusterCreateRequest.KubernetesVersion", "ClusterUpdateRequest.KubernetesVersion",
		"ControlPlaneBootstrapConfig.Standalone.PostStartCommands",
		"ControlPlaneBootstrapConfig.Standalone.PreStartCommands",
		"WorkerDefaults.PostStartCommands", "WorkerDefaults.PreStartCommands",
		"HostedControlPlane.Initialized", "HostedControlPlane.Ready", "HostedControlPlane.Replicas",
		"HostedControlPlane.UnavailableReplicas", "HostedControlPlane.UpdatedReplicas",
		"TenantQuotaView.Dimensions[].Limit", "TenantQuotaView.Dimensions[].Remaining",
		"TenantQuotaView.Dimensions[].Used",
	}
	for _, model := range []string{"AddressPool", "FileStore", "InstanceGroup", "NetworkEVPN", "NetworkInfiniBand", "NetworkNVLink", "Subnet"} {
		fields = append(fields, model+".StatusReason")
	}
	for _, model := range []string{
		"AddressPool", "Cluster", "ClusterType", "FileStore", "InstanceGroup", "Instance", "Network", "Organization",
		"Project", "Role", "SecurityGroup", "ServiceAccountCredential", "ServiceAccount", "ShareType", "Subnet", "VPC",
	} {
		fields = append(fields, model+"Page.NextPageToken")
	}
	return fields
}

func schemaFlag(key string) string {
	parts := strings.Split(key, ".")
	path := "/components/schemas/" + parts[0]
	for _, part := range parts[1:] {
		path += "/properties/" + strings.ToLower(part[:1]) + strings.TrimSuffix(part[1:], "[]")
		if strings.HasSuffix(part, "[]") {
			path += "/items"
		}
	}
	return path + "/deprecated"
}

func reviewedFlags() []string {
	flags := []string{
		"/components/parameters/IncludeDeprecated/deprecated",
		"/components/parameters/PageSize/deprecated",
		"/components/parameters/PageToken/deprecated",
		"/paths/" + strings.ReplaceAll(kubeconfigListPath, "/", "~1") + "/get/deprecated",
		"/paths/" + strings.ReplaceAll(instanceListPath, "/", "~1") + "/get/parameters/query:pageSize/deprecated",
	}
	for _, field := range reviewedSchemaFields() {
		flags = append(flags, schemaFlag(field))
	}
	slices.Sort(flags)
	return flags
}

// The lifecycle value "deprecated" and migration notes are text. Neither
// makes the containing field a deprecated API.
func checkReviewedFlags(inventory string, reviewed []string) error {
	var flags []string
	for line := range strings.Lines(inventory) {
		columns := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3)
		if len(columns) != 3 {
			return fmt.Errorf("invalid deprecation row %q", line)
		}
		if columns[1] != "flag" {
			continue
		}
		if columns[2] != "true" {
			return fmt.Errorf("review the flag value at %s", columns[0])
		}
		flags = append(flags, columns[0])
	}
	slices.Sort(flags)
	if diff := cmp.Diff(reviewed, flags); diff != "" {
		return fmt.Errorf("review deprecated API mappings (-reviewed +inventory)\n%s", diff)
	}
	return nil
}

// Shared parameter flags don't change when another operation adopts them.
// Instances declare pageSize inline. Kubeconfigs and VPC peerings still
// require cursor paging, and their response tokens have no deprecation flag.
func reviewedPagingFields() []string {
	var fields []string
	for _, resource := range []string{
		"AddressPools", "Clusters", "ClusterTypes", "FileStores", "InstanceGroups", "Instances", "Kubeconfigs",
		"Networks", "Organizations", "Projects", "Roles", "SecurityGroups", "ServiceAccountCredentials",
		"ServiceAccounts", "ShareTypes", "Subnets", "VPCPeerings", "VPCs",
	} {
		model := "List" + resource + "Params."
		fields = append(fields, model+"PageSize", model+"PageToken")
	}
	slices.Sort(fields)
	return fields
}

type reviewedOperation struct {
	ID         string `yaml:"operationId"`
	Deprecated bool   `yaml:"deprecated"`
	Parameters []struct {
		Ref        string `yaml:"$ref"`
		Name       string `yaml:"name"`
		In         string `yaml:"in"`
		Deprecated bool   `yaml:"deprecated"`
	} `yaml:"parameters"`
}

func pagingReferences(raw []byte) ([]string, error) {
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	var list reviewedOperation
	get, ok := doc.Paths[kubeconfigListPath]["get"]
	if !ok || get.Decode(&list) != nil || list.ID != "listKubeconfigs" || !list.Deprecated {
		return nil, fmt.Errorf("review the deprecated listKubeconfigs operation")
	}
	var fields []string
	for path, item := range doc.Paths {
		for method, node := range item {
			uses, err := operationPagingFields(path, method, node)
			if err != nil {
				return nil, err
			}
			fields = append(fields, uses...)
		}
	}
	slices.Sort(fields)
	return fields, nil
}

func operationPagingFields(path, method string, node yaml.Node) ([]string, error) {
	var op reviewedOperation
	switch {
	case method == "parameters":
		// Path parameters apply to every operation. Refuse a shared cursor
		// here until its consumers have been reviewed individually.
		if err := node.Decode(&op.Parameters); err != nil {
			return nil, err
		}
	case node.Kind == yaml.MappingNode:
		if err := node.Decode(&op); err != nil {
			return nil, err
		}
	}
	return op.cursorFields(path, method)
}

func isCursorRef(ref string) bool {
	return ref == "#/components/parameters/PageSize" || ref == "#/components/parameters/PageToken"
}

func (op reviewedOperation) cursorFields(path, method string) ([]string, error) {
	var fields []string
	for _, p := range op.Parameters {
		field := strings.TrimPrefix(p.Ref, "#/components/parameters/")
		inline := path == instanceListPath && method == "get" && op.ID == "listInstances" && p.Name == "pageSize" && p.In == "query" && p.Deprecated
		switch {
		case inline:
			field = "PageSize"
		case !isCursorRef(p.Ref):
			continue
		case op.ID == "listInstances" && field == "PageSize":
			return nil, fmt.Errorf("review the change from inline pageSize on listInstances")
		}
		if method != "get" || !strings.HasPrefix(op.ID, "list") {
			return nil, fmt.Errorf("review %s on %s %s", field, method, path)
		}
		fields = append(fields, "List"+strings.TrimPrefix(op.ID, "list")+"Params."+field)
	}
	return fields, nil
}

func reviewedAPIFields(t *testing.T, root string) []string {
	t.Helper()
	dir := filepath.Join(root, "internal", "k0rdent", "spec")
	inventory, err := os.ReadFile(filepath.Join(dir, "testdata", "deprecations.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if err = checkReviewedFlags(string(inventory), reviewedFlags()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := pagingReferences(raw)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(reviewedPagingFields(), got); diff != "" {
		t.Fatalf("Review the operations that use deprecated paging parameters (-reviewed +found)\n%s", diff)
	}
	fields := append(reviewedSchemaFields(), "ListClusterTypesParams.IncludeDeprecated")
	return append(fields, got...)
}

func TestDeprecatedAPIUsesRequireMappingDecisions(t *testing.T) {
	const lifecycle = "/components/schemas/ClusterTypeVersionStatus/enum/deprecated\ttext\tdeprecated\n"
	const path = "/components/schemas/FileStore/properties/statusReason/deprecated"
	const flag = path + "\tflag\ttrue\n"
	if err := checkReviewedFlags(lifecycle+flag, []string{path}); err != nil {
		t.Fatal(err)
	}
	for name, inventory := range map[string]string{
		"removed":    lifecycle,
		"unreviewed": lifecycle + flag + "/components/schemas/Other/deprecated\tflag\ttrue\n",
		"repeated":   flag + flag,
		"disabled":   path + "\tflag\tfalse\n",
	} {
		if err := checkReviewedFlags(inventory, []string{path}); err == nil {
			t.Errorf("accepted a %s flag", name)
		}
	}
}

func TestDeprecatedAPIUsesTrackPagingByOperation(t *testing.T) {
	const spec = `paths:
  ` + kubeconfigListPath + `:
    get: {operationId: listKubeconfigs, deprecated: true}
  ` + instanceListPath + `:
    get:
      operationId: listInstances
      parameters:
        - {$ref: '#/components/parameters/PageToken'}
        - {name: pageSize, in: query, deprecated: true}
`
	want := []string{"ListInstancesParams.PageSize", "ListInstancesParams.PageToken"}
	got, err := pagingReferences([]byte(spec))
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("paging references = %q, %v. Want %q", got, err, want)
	}
	const extra = `  /other:
    get:
      operationId: listOther
      parameters:
        - {$ref: '#/components/parameters/PageSize'}
`
	got, err = pagingReferences([]byte(spec + extra))
	if err != nil || !slices.Equal(got, append(want, "ListOtherParams.PageSize")) {
		t.Fatalf("expected another consumer of the shared page size, got %q, %v", got, err)
	}
	for _, changed := range []string{
		strings.Replace(spec, "listKubeconfigs", "listOther", 1),
		strings.Replace(spec, "name: pageSize, in: query, deprecated: true", "$ref: '#/components/parameters/PageSize'", 1),
		spec + "  /other:\n    parameters: [{$ref: '#/components/parameters/PageToken'}]\n",
	} {
		if _, err := pagingReferences([]byte(changed)); err == nil {
			t.Errorf("accepted an unreviewed operation mapping in %s", changed)
		}
	}
}
