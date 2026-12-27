package repocheck

import (
	"go/ast"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/tools/go/packages"
)

const reviewedWirePackage = "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

// The contract inventory stays the same when another caller starts using a
// deprecated API. Review each direct use, including removals and repeated uses
// in one function. Keep line numbers out so unrelated edits don't need review.
func TestDeprecatedAPIUses(t *testing.T) {
	want := []string{
		// LastChangeFailed checks for a diagnostic without parsing its text.
		"filestore/model.go LastChangeFailed FileStore.StatusReason",
		// Older API builds use includeDeprecated to find unavailable cluster types.
		"template/catalog.go ListClusterTypes ListClusterTypesParams.IncludeDeprecated",
		"template/catalog.go ListClusterTypes ListClusterTypesParams.IncludeDeprecated",
		"template/catalog.go Select ListClusterTypesParams.IncludeDeprecated",
		"template/catalog.go Select ListClusterTypesParams.IncludeDeprecated",
		// The configuration digest excludes the legacy operation status.
		"provider/instance_group_scale_observation.go groupScaleConfig InstanceGroup.StatusReason",
		// The download endpoint omits issuance status and failure details.
		"kubeconfig/reader.go ListKubeconfigs k0rdent.ListKubeconfigs",
		"provider/datasource_cluster_kubeconfig.go readKubeconfigList kubeconfig.ListKubeconfigs",
		"sdk/client.go AllKubeconfigs sdk.readKubeconfigPage",
		"sdk/client.go ListKubeconfigs sdk.readKubeconfigPage",
		"sdk/client.go readKubeconfigPage kubeconfig.ListKubeconfigs",
	}
	want = append(want, reviewedPagingUses()...)
	slices.Sort(want)
	root := repoRoot(t)
	got := deprecatedAPIUses(t, root, reviewedAPIFields(t, root))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Review changes to deprecated API dependencies (-reviewed +found)\n%s", diff)
	}
}

// Count references, including checks for incompatible cursor and offset
// options. A reference doesn't necessarily send a parameter to the server.
func reviewedPagingUses() []string {
	var uses []string
	record := func(caller, resource string, tokens, sizes, replies int) {
		for range tokens {
			uses = append(uses, caller+" List"+resource+"Params.PageToken")
		}
		for range sizes {
			uses = append(uses, caller+" List"+resource+"Params.PageSize")
		}
		for range replies {
			uses = append(uses, caller+" "+strings.TrimSuffix(resource, "s")+"Page.NextPageToken")
		}
	}
	record("addresspool/operations.go addressPoolPageProblem", "AddressPools", 1, 1, 1)
	record("cluster/client.go AllClustersWithEditors", "Clusters", 2, 2, 1)
	record("cluster/client.go ValidListPage", "Clusters", 0, 0, 1)
	record("fabric/network_scope.go inventoryPageProblem", "Networks", 1, 1, 1)
	for _, resource := range []string{"FileStores", "Instances"} {
		file := strings.ToLower(strings.TrimSuffix(resource, "s")) + "/paging.go "
		record(file+"Items", resource, 1, 0, 0)
		record(file+"pagingOf", resource, 1, 1, 0)
		record(file+"pagingPage", resource, 0, 0, 1)
	}
	record("instance/paging.go Items", "Instances", 0, 1, 0)
	record("instancegroup/reader.go ListInstanceGroups", "InstanceGroups", 0, 0, 1)
	record("kubeconfig/reader.go Items", "Kubeconfigs", 4, 0, 0)
	record("kubeconfig/reader.go ReadCatalog", "Kubeconfigs", 0, 1, 0)
	record("network/client.go AllNetworks", "Networks", 2, 2, 1)
	record("peering/list.go ListItems", "VPCPeerings", 4, 0, 0)
	record("peering/operations.go ListVPCPeerings", "VPCPeerings", 0, 1, 0)
	// Compare the caller's explicit cursor options and refuse a cursor
	// in offset responses. The provider requests offsets for this catalog.
	record("filestore/share_type_catalog.go ListShareTypes", "ShareTypes", 1, 1, 1)
	record("provider/datasource_share_types.go listShareTypes", "ShareTypes", 0, 0, 1)
	// Named release verifies every host through the same cursor pager as the catalog.
	record("provider/instance_group_hosts.go listGroupHosts", "Instances", 0, 1, 0)
	// Project deletion refuses inventory responses that return a cursor
	// after an offset request.
	record("provider/project_holding_pages.go listProjectClusters", "Clusters", 0, 0, 1)
	record("provider/project_holding_pages.go listProjectFileStores", "FileStores", 0, 0, 1)
	record("provider/project_holding_pages.go listProjectInstanceGroups", "InstanceGroups", 0, 0, 1)
	record("provider/list_calls.go listClusters", "Clusters", 1, 1, 1)
	record("provider/list_calls.go listFileStores", "FileStores", 0, 1, 0)
	record("provider/list_calls.go listInstanceGroups", "InstanceGroups", 1, 1, 1)
	record("sdk/cluster.go clusterTypeOffsets", "ClusterTypes", 3, 4, 0)
	for _, resource := range []string{
		"AddressPools", "InstanceGroups", "Instances", "Networks", "Organizations", "Projects", "Roles",
		"SecurityGroups", "ServiceAccountCredentials", "ServiceAccounts", "ShareTypes", "Subnets",
	} {
		record("sdk/operations.gen.go All"+resource, resource, 2, 1, 1)
	}
	record("sdk/operations.gen.go AllClusterTypes", "ClusterTypes", 0, 0, 1)
	record("sdk/operations.gen.go AllVPCPeerings", "VPCPeerings", 3, 0, 0)
	record("securitygroup/page.go collectionProblem", "SecurityGroups", 2, 0, 2)
	record("securitygroup/page.go securityGroupOffsetRequest", "SecurityGroups", 1, 1, 0)
	record("vpc/binding_client.go Items", "VPCs", 2, 1, 1)
	record("vpc/binding_client.go vpcPageProblem", "VPCs", 1, 1, 1)
	record("vpc/default_group_lookup.go check", "SecurityGroups", 0, 0, 2)
	return uses
}

func deprecatedAPIUses(t *testing.T, root string, keys []string) []string {
	t.Helper()
	cfg := &packages.Config{Dir: root, Mode: packages.LoadSyntax}
	pkgs, err := packages.Load(cfg, "./internal/k0rdent/...", "./internal/provider")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) != 0 {
		t.Fatal("couldn't check API uses because packages failed to load")
	}
	fields := reviewedWireFields(t, pkgs, keys)
	var uses []string
	for _, pkg := range pkgs {
		if pkg.PkgPath == reviewedWirePackage+"/fake" || strings.HasPrefix(pkg.PkgPath, reviewedWirePackage+"/fake/") {
			continue
		}
		for _, file := range pkg.Syntax {
			name := filepath.Base(pkg.Fset.Position(file.Pos()).Filename)
			if pkg.PkgPath == reviewedWirePackage && (name == "client.gen.go" || name == "types.gen.go") {
				continue
			}
			for _, decl := range file.Decls {
				uses = append(uses, deprecatedUsesIn(pkg, name, decl, fields)...)
			}
		}
	}
	slices.Sort(uses)
	return uses
}

// Match the field declaration so promoted fields and keyed literals count,
// while Terraform's computed KubernetesVersion and grant StatusReason don't.
func reviewedWireFields(t *testing.T, pkgs []*packages.Package, keys []string) map[types.Object]string {
	t.Helper()
	fields := make(map[types.Object]string)
	for _, pkg := range pkgs {
		if pkg.PkgPath != reviewedWirePackage {
			continue
		}
		for _, key := range keys {
			member := reviewedWireField(t, pkg.Types, key)
			if prior, ok := fields[member]; ok {
				t.Fatalf("%s and %s map to the same field", prior, key)
			}
			fields[member] = key
		}
		return fields
	}
	t.Fatal("couldn't find the wire client")
	return nil
}

func reviewedWireField(t *testing.T, pkg *types.Package, key string) *types.Var {
	t.Helper()
	parts := strings.Split(key, ".")
	model := pkg.Scope().Lookup(parts[0])
	if model == nil {
		t.Fatalf("review removal of %s", key)
	}
	current := model.Type()
	var member *types.Var
	for _, part := range parts[1:] {
		obj, _, _ := types.LookupFieldOrMethod(current, false, nil, strings.TrimSuffix(part, "[]"))
		field, ok := obj.(*types.Var)
		if !ok || !field.IsField() {
			t.Fatalf("review the mapping of %s at %s", key, part)
		}
		member, current = field, field.Type()
		if strings.HasSuffix(part, "[]") {
			items, ok := current.Underlying().(*types.Slice)
			if !ok {
				t.Fatalf("expected a slice at %s in %s", part, key)
			}
			current = items.Elem()
		}
	}
	return member
}

func deprecatedUsesIn(pkg *packages.Package, name string, decl ast.Decl, fields map[types.Object]string) []string {
	caller := "package"
	if fn, ok := decl.(*ast.FuncDecl); ok {
		caller = fn.Name.Name
	}
	var uses []string
	for id := range ast.Preorder(decl) {
		ident, ok := id.(*ast.Ident)
		if !ok {
			continue
		}
		obj := pkg.TypesInfo.Uses[ident]
		key := fields[obj]
		if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && strings.HasPrefix(fn.Pkg().Path(), reviewedWirePackage) {
			switch fn.Name() {
			case "ListKubeconfigs", "ListKubeconfigsWithResponse", "NewListKubeconfigsRequest", "AllKubeconfigs", "readKubeconfigPage":
				key = fn.Pkg().Name() + "." + fn.Name()
			}
		}
		if key != "" {
			uses = append(uses, pkg.Name+"/"+name+" "+caller+" "+key)
		}
	}
	return uses
}

func TestDeprecatedAPIUsesDetectsNewConsumers(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod": "module github.com/k0rdent/terraform-provider-k0rdent\n\ngo 1.26\n",
		"internal/k0rdent/client.gen.go": `package k0rdent
type FileStore struct{ StatusReason *string }
type ClusterCreateRequest struct{ KubernetesVersion *string }
type ClusterUpdateRequest struct{ KubernetesVersion *string }
type Client interface{ ListKubeconfigs() }
type ListInstancesParams struct{ PageSize, PageToken string }
type InstancePage struct{ NextPageToken string }
type TenantQuotaView struct{ Dimensions []struct{ Used int } }
type ControlPlaneBootstrapConfig struct{ Standalone *struct{ PreStartCommands []string } }
type ClusterTypeVersionStatus string
const ClusterTypeVersionStatusDeprecated ClusterTypeVersionStatus = "deprecated"
func generated(c Client) { c.ListKubeconfigs() }`,
		"internal/provider/use.go": `package provider
import wire "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
type state struct{ KubernetesVersion string }
type local interface{ ListKubeconfigs() }
func unrelated(c local) { c.ListKubeconfigs() }
type storeFields wire.FileStore
type store struct{ storeFields }
func paging(p wire.InstancePage, q wire.TenantQuotaView, b wire.ControlPlaneBootstrapConfig) {
	_ = wire.ListInstancesParams{PageSize: "10", PageToken: p.NextPageToken}
	_ = q.Dimensions[0].Used
	_ = b.Standalone.PreStartCommands
	_ = wire.ClusterTypeVersionStatusDeprecated
}
func added(c wire.Client, s store) {
	v := state{KubernetesVersion: "ignored"}
	_ = wire.ClusterCreateRequest{KubernetesVersion: &v.KubernetesVersion}
	var update wire.ClusterUpdateRequest
	update.KubernetesVersion = &v.KubernetesVersion
	_ = s.StatusReason
	c.ListKubeconfigs()
	_ = c.ListKubeconfigs
}`,
	})
	want := []string{
		"provider/use.go added ClusterCreateRequest.KubernetesVersion",
		"provider/use.go added ClusterUpdateRequest.KubernetesVersion",
		"provider/use.go added FileStore.StatusReason",
		"provider/use.go added k0rdent.ListKubeconfigs",
		"provider/use.go added k0rdent.ListKubeconfigs",
		"provider/use.go paging ControlPlaneBootstrapConfig.Standalone.PreStartCommands",
		"provider/use.go paging InstancePage.NextPageToken",
		"provider/use.go paging ListInstancesParams.PageSize",
		"provider/use.go paging ListInstancesParams.PageToken",
		"provider/use.go paging TenantQuotaView.Dimensions[].Used",
	}
	keys := []string{
		"FileStore.StatusReason", "ClusterCreateRequest.KubernetesVersion", "ClusterUpdateRequest.KubernetesVersion",
		"ListInstancesParams.PageSize", "ListInstancesParams.PageToken", "InstancePage.NextPageToken",
		"TenantQuotaView.Dimensions[].Used", "ControlPlaneBootstrapConfig.Standalone.PreStartCommands",
	}
	if got := deprecatedAPIUses(t, root, keys); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
