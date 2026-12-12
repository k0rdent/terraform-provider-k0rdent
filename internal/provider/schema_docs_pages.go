package provider

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/list"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

const (
	schemaKindEphemeralResource = "ephemeral resource"

	docPageClusterResource                     = "resources/kubernetes_cluster"
	docPageClusterTypesDataSource              = "data-sources/cluster_types"
	docPageClusterTypeDataSource               = "data-sources/cluster_type"
	docPageClusterTypeVersionsDataSource       = "data-sources/cluster_type_versions"
	docPageSecurityGroupResource               = "resources/security_group"
	docPageClusterKubeconfigEphemeral          = "ephemeral-resources/cluster_kubeconfig"
	docPageEffectiveSecurityGroupsDataSource   = "data-sources/effective_security_groups"
	docPageVPCPeeringResource                  = "resources/vpc_peering"
	docPageClusterCancelOperationAction        = "actions/cluster_cancel_operation"
	docPageInstanceGroupResource               = "resources/instance_group"
	docPageInstancesDataSource                 = "data-sources/instances"
	docPageFileStoreResource                   = "resources/file_store"
	docPageSubnetResource                      = "resources/subnet"
	docPageAddressPoolsDataSource              = "data-sources/address_pools"
	docPageProjectResource                     = "resources/project"
	docPageOrganizationsDataSource             = "data-sources/organizations"
	docPageProjectQuotaDataSource              = "data-sources/project_quota"
	docPageVPCSecurityGroupsResource           = "resources/vpc_security_groups"
	docPageVPCDataSource                       = "data-sources/vpc"
	docPageVPCsDataSource                      = "data-sources/vpcs"
	docPageWebhookDeliveriesDataSource         = "data-sources/webhook_deliveries"
	docPageServiceAccountsDataSource           = "data-sources/service_accounts"
	docPageServiceAccountCredentialsDataSource = "data-sources/service_account_credentials"

	docEffectiveSecurityGroupsMerged = "reports what actually filters an object once every binding is merged."
	docDataSourcePathPrefix          = "data-sources/"
	docResourcePathPrefix            = "resources/"
)

type docSurface struct {
	kind, name, page, doc, deprecation string
	attributes, blocks                 reflect.Value
	importable                         bool
}

var pageDirs = map[string]string{
	nameResource:                "resources",
	"data source":               "data-sources",
	schemaKindEphemeralResource: "ephemeral-resources",
	"list resource":             "list-resources",
	nameAction:                  "actions",
}

func schemaSurface(kind, name, doc, deprecation string, attributes, blocks any) docSurface {
	s := docSurface{kind: kind, name: name, doc: doc, deprecation: deprecation,
		attributes: reflect.ValueOf(attributes), blocks: reflect.ValueOf(blocks)}
	if dir := pageDirs[kind]; dir != "" {
		s.page = dir + "/" + strings.TrimPrefix(name, ResourcePrefix())
	}
	return s
}

func docSurfaces(ctx context.Context) []docSurface {
	p := &aiProvider{version: "docs"}
	var ps fwprovider.SchemaResponse
	p.Schema(ctx, fwprovider.SchemaRequest{}, &ps)
	s := ps.Schema
	out := []docSurface{schemaSurface("provider", ProviderTypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks)}
	mdReq := resource.MetadataRequest{ProviderTypeName: ProviderTypeName}
	for _, newResource := range p.Resources(ctx) {
		r := newResource()
		var md resource.MetadataResponse
		var sr resource.SchemaResponse
		r.Metadata(ctx, mdReq, &md)
		r.Schema(ctx, resource.SchemaRequest{}, &sr)
		s := sr.Schema
		doc := schemaSurface(nameResource, md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks)
		_, doc.importable = r.(resource.ResourceWithImportState)
		out = append(out, doc)
	}
	for _, newDataSource := range p.DataSources(ctx) {
		d := newDataSource()
		var md datasource.MetadataResponse
		var sr datasource.SchemaResponse
		d.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		d.Schema(ctx, datasource.SchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface("data source", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	for _, newEphemeral := range p.EphemeralResources(ctx) {
		e := newEphemeral()
		var md ephemeral.MetadataResponse
		var sr ephemeral.SchemaResponse
		e.Metadata(ctx, ephemeral.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		e.Schema(ctx, ephemeral.SchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface(schemaKindEphemeralResource, md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	return append(out, listAndActionSurfaces(ctx, p)...)
}

func listAndActionSurfaces(ctx context.Context, p interface {
	ListResources(context.Context) []func() list.ListResource
	Actions(context.Context) []func() action.Action
}) []docSurface {
	var out []docSurface
	mdReq := resource.MetadataRequest{ProviderTypeName: ProviderTypeName}
	for _, newList := range p.ListResources(ctx) {
		l := newList()
		var md resource.MetadataResponse
		var sr list.ListResourceSchemaResponse
		l.Metadata(ctx, mdReq, &md)
		l.ListResourceConfigSchema(ctx, list.ListResourceSchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface("list resource", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	for _, newAction := range p.Actions(ctx) {
		a := newAction()
		var md action.MetadataResponse
		var sr action.SchemaResponse
		a.Metadata(ctx, action.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		a.Schema(ctx, action.SchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface(nameAction, md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	return out
}

func registeredDocPages(ctx context.Context) map[string]docSurface {
	pages := map[string]docSurface{}
	for _, s := range docSurfaces(ctx) {
		if s.page != "" {
			pages[s.page] = s
		}
	}
	return pages
}

type relatedLink struct {
	page, why string
}

// Counterpart links are inferred from names. Keep only the other links here.
var relatedPages = map[string][]relatedLink{
	docPageClusterResource: {
		{docPageClusterTypesDataSource, "lists the ClusterTypes whose `self_link` `cluster_type` takes."},
		{docPageClusterTypeDataSource, "reads one ClusterType, whose `self_link` `cluster_type` takes."},
		{"data-sources/cluster_type_version", "reads one version, whose `self_link` pins the cluster to it."},
		{docPageClusterTypeVersionsDataSource, "lists the versions a cluster can be pinned to or upgraded through."},
		{docPageSecurityGroupResource, "defines a group `security_groups` lists."},
		{docPageClusterKubeconfigEphemeral, "fetches the credential for the cluster's API without writing it to state."},
		{docPageEffectiveSecurityGroupsDataSource, "reports what actually filters the cluster's interfaces."},
		{docPageVPCPeeringResource, "peers the cluster's VPC with another."},
		{docPageClusterCancelOperationAction, "cancels the operation the cluster is running, and keeps the cluster."},
	},
	docPageInstanceGroupResource: {
		{docPageClusterTypesDataSource, "lists the ClusterTypes whose `self_link` `cluster_type` takes."},
		{docPageClusterTypeDataSource, "reads one ClusterType, whose `self_link` `cluster_type` takes."},
		{docPageInstancesDataSource, "lists the hosts the group holds."},
		{docPageFileStoreResource, "lets the group's hosts mount storage."},
		{docPageEffectiveSecurityGroupsDataSource, "reports what actually filters the group's interfaces."},
	},
	docPageFileStoreResource: {
		{"data-sources/share_types", "lists the classes `share_type` takes."},
		{docPageInstanceGroupResource, "a consumer that grants the group's hosts."},
		{docPageInstancesDataSource, "reads the addresses a narrower grant names."},
	},
	"resources/network": {
		{docPageSubnetResource, "allocates a CIDR inside the network."},
	},
	docPageSubnetResource: {
		{"resources/network", "the network the subnet is allocated in."},
		{docPageAddressPoolsDataSource, "lists the pools whose `self_link` `address_pool` takes."},
	},
	docPageProjectResource: {
		{docPageOrganizationsDataSource, "lists the organizations `organization_id` takes."},
		{docPageProjectQuotaDataSource, "reports what the project may still use."},
	},
	docPageSecurityGroupResource: {
		{docPageClusterResource, "binds groups to a cluster through `security_groups`."},
		{docPageVPCSecurityGroupsResource, "binds groups to a VPC."},
		{docPageEffectiveSecurityGroupsDataSource, docEffectiveSecurityGroupsMerged},
	},
	docPageVPCPeeringResource: {
		{docPageVPCDataSource, "reads a VPC's `self_link`, which `remote_vpc` takes for one in another project."},
		{docPageVPCsDataSource, "lists the VPCs `vpc` and `remote_vpc` name."},
		{docPageClusterResource, "creates the VPC a peering is declared under."},
		{docPageInstanceGroupResource, "creates a VPC too, whose `vpc` a peering in this project takes as `remote_vpc`."},
	},
	docPageVPCSecurityGroupsResource: {
		{docPageSecurityGroupResource, "defines a group `security_groups` lists."},
		{docPageInstanceGroupResource, "brings a VPC of its own, named by its `vpc`."},
		{docPageVPCsDataSource, "lists the VPCs `vpc` takes."},
		{docPageEffectiveSecurityGroupsDataSource, "reports what actually filters a VPC's interfaces."},
	},
	"resources/webhook_subscription": {
		{docPageWebhookDeliveriesDataSource, "lists the subscription's recent deliveries, and what the endpoint answered each."},
	},

	"data-sources/address_pool":   {{docPageSubnetResource, "takes the pool's `self_link` in `address_pool`."}},
	docPageAddressPoolsDataSource: {{docPageSubnetResource, "takes a pool's `self_link` in `address_pool`."}},
	"data-sources/cluster_kubeconfig": {
		{docPageClusterKubeconfigEphemeral, "fetches the kubeconfig itself, never written to state."},
		{docPageClusterResource, "manages the cluster the kubeconfig reaches."},
	},
	docPageClusterTypeDataSource: {
		{docPageClusterResource, "takes the ClusterType's `self_link` in `cluster_type`."},
		{docPageInstanceGroupResource, "takes the ClusterType's `self_link` in `cluster_type`."},
		{docPageClusterTypeVersionsDataSource, "lists every version of it."},
	},
	docPageClusterTypesDataSource: {
		{docPageClusterResource, "takes a ClusterType's `self_link` in `cluster_type`."},
		{docPageInstanceGroupResource, "takes a ClusterType's `self_link` in `cluster_type`."},
	},
	"data-sources/cluster_type_version": {
		{docPageClusterResource, "is pinned to a version by the version's `self_link`."},
		{docPageClusterTypeDataSource, "reads the ClusterType at its newest version."},
	},
	docPageClusterTypeVersionsDataSource: {
		{docPageClusterResource, "is pinned to a version by the version's `self_link`."},
		{docPageClusterTypeDataSource, "reads the ClusterType at its newest version."},
	},
	docPageEffectiveSecurityGroupsDataSource: {
		{docPageSecurityGroupResource, "defines a group."},
		{docPageClusterResource, "binds groups to a cluster."},
		{docPageVPCSecurityGroupsResource, "binds groups to a VPC."},
	},
	"data-sources/instance": {
		{docPageInstanceGroupResource, "manages the group the host belongs to."},
		{docPageFileStoreResource, "grants a host by the addresses read here."},
	},
	docPageInstancesDataSource: {
		{docPageInstanceGroupResource, "manages the groups the hosts belong to."},
		{docPageFileStoreResource, "grants hosts by the addresses read here."},
	},
	"data-sources/instance_group": {
		{docPageInstancesDataSource, "lists the hosts the group holds."},
	},
	"data-sources/kubernetes_cluster": {
		{docPageClusterKubeconfigEphemeral, "fetches the credential for the cluster's API."},
		{docPageClusterCancelOperationAction, "cancels the operation `operation.execution_id` names."},
	},
	"data-sources/network": {{docPageSubnetResource, "allocates a CIDR inside a network."}},
	"data-sources/networks": {
		{docPageSubnetResource, "allocates a CIDR inside a network."},
		{docPageClusterResource, "creates networks of its own, which carry a `cluster_id`."},
	},
	"data-sources/organization": {
		{docPageProjectResource, "takes an organization's id in `organization_id`."},
	},
	docPageOrganizationsDataSource: {
		{docPageProjectResource, "takes an organization's id in `organization_id`."},
	},
	docPageProjectQuotaDataSource: {
		{docPageProjectResource, "manages the project the quota applies to."},
		{"data-sources/tenant_quota", "reports the organization's own limits."},
	},
	"data-sources/projects": {
		{docPageOrganizationsDataSource, "lists the organizations projects live in."},
	},
	"data-sources/roles": {
		{docPageServiceAccountsDataSource, "reports the role ids each account holds in `roles`."},
	},
	"data-sources/service_account": {
		{docPageServiceAccountsDataSource, "lists the accounts whose `id` this reads."},
		{docPageServiceAccountCredentialsDataSource, "lists the account's credentials and when each expires."},
	},
	docPageServiceAccountsDataSource: {
		{"data-sources/roles", "explains the role ids in each account's `roles`."},
		{docPageServiceAccountCredentialsDataSource, "lists each account's credentials and when each expires."},
	},
	docPageServiceAccountCredentialsDataSource: {
		{docPageServiceAccountsDataSource, "lists the accounts whose `id` `service_account_id` takes."},
	},
	"data-sources/regions": {
		{docPageClusterTypesDataSource, "lists what a region offers to build clusters from."},
		{docPageAddressPoolsDataSource, "lists the pools a region allocates subnets from."},
	},
	"data-sources/security_group": {
		{docPageVPCDataSource, "reads a VPC's binding, which names its default group."},
		{docPageEffectiveSecurityGroupsDataSource, docEffectiveSecurityGroupsMerged},
	},
	"data-sources/security_groups": {
		{docPageEffectiveSecurityGroupsDataSource, docEffectiveSecurityGroupsMerged},
	},
	"data-sources/share_type":  {{docPageFileStoreResource, "takes a class's id in `share_type`."}},
	"data-sources/share_types": {{docPageFileStoreResource, "takes a class's id in `share_type`."}},
	"data-sources/subnets": {
		{"data-sources/networks", "lists the networks whose subnets this reads."},
		{docPageAddressPoolsDataSource, "lists the pools subnets are allocated from."},
	},
	"data-sources/tenant_quota": {
		{docPageProjectQuotaDataSource, "reports one project's share of it."},
		{docPageClusterResource, "sizes a node pool, which the quota caps."},
		{docPageClusterTypeDataSource, "reads the ClusterType a cluster is built from."},
		{docPageProjectResource, "creates projects inside an organization."},
	},
	docPageVPCDataSource: {
		{docPageVPCPeeringResource, "peers the VPC with another."},
		{docPageVPCSecurityGroupsResource, "binds security groups to the VPC."},
	},
	docPageVPCsDataSource: {
		{docPageVPCPeeringResource, "peers a VPC with another."},
		{docPageVPCSecurityGroupsResource, "binds security groups to a VPC."},
		{docPageEffectiveSecurityGroupsDataSource, "reports what actually filters a VPC's interfaces."},
	},
	"data-sources/vpc_peerings": {
		{docPageVPCsDataSource, "lists the VPCs a peering joins."},
	},
	docPageWebhookDeliveriesDataSource: {
		{"resources/webhook_subscription", "manages the subscription whose deliveries this reads."},
		{"data-sources/webhook_subscription", "reads the endpoint's rolled-up delivery health."},
	},
	"data-sources/webhook_subscription": {
		{docPageWebhookDeliveriesDataSource, "lists the subscription's recent deliveries, and what the endpoint answered each."},
	},

	docPageClusterCancelOperationAction: {
		{docPageClusterResource, "manages the cluster whose operation this cancels."},
		{"data-sources/kubernetes_cluster", "reads the operation the cluster is running, whose `execution_id` `execution_id` takes."},
	},

	"actions/instance_power": {
		{docPageInstancesDataSource, "lists the hosts whose `id` `instance_id` takes, and reports `last_power_action_error`."},
		{"data-sources/instance", "reads one host's `last_power_action_error`, which is where a failure shows."},
		{docPageInstanceGroupResource, "manages the group whose hosts this acts on."},
	},

	docPageClusterKubeconfigEphemeral: {
		{docPageClusterResource, "manages the cluster the kubeconfig reaches."},
		{"data-sources/cluster_kubeconfig", "is deprecated. It stops working when the platform moves to API 1.4 and is removed in v1.0.0."},
	},
}

func counterpartLinks(page string, registered map[string]docSurface) []relatedLink {
	dir, short, _ := strings.Cut(page, "/")
	var out []relatedLink
	link := func(path, why string) {
		if _, ok := registered[path]; ok {
			out = append(out, relatedLink{path, why})
		}
	}
	switch dir {
	case "resources":
		link(docDataSourcePathPrefix+short, "reads one this configuration doesn't manage.")
		link("list-resources/"+short, "finds every one, for `terraform query` to adopt.")
	case "list-resources":
		link(docResourcePathPrefix+short, "manages one, and is what each result is adopted as.")
	case "data-sources":
		link(docResourcePathPrefix+short, "manages one.")
		lists := "lists every one."
		if short == clusterDataSourceSuffix {
			// The recovery lookup returns at most one cluster.
			lists = "finds one by exact id, or none, for adopt-only recovery."
		}
		link(docDataSourcePathPrefix+short+"s", lists)
		if singular, ok := strings.CutSuffix(short, "s"); ok {
			link(docDataSourcePathPrefix+singular, "reads one by id.")
			if singular == clusterDataSourceSuffix {
				link(docResourcePathPrefix+singular, "adopts what this finds, with `adopt_only`.")
			}
		}
	}
	return out
}

func relatedLinks(page string, registered map[string]docSurface) []relatedLink {
	var out []relatedLink
	seen := map[string]bool{page: true}
	for _, l := range append(counterpartLinks(page, registered), relatedPages[page]...) {
		if seen[l.page] {
			continue
		}
		seen[l.page] = true
		out = append(out, l)
	}
	return out
}

// PageSections returns supplemental Markdown by page path, without the .md suffix.
func PageSections(ctx context.Context) map[string]string {
	registered := registeredDocPages(ctx)
	out := make(map[string]string, len(registered))
	for page, s := range registered {
		var b strings.Builder
		if page == "resources/"+clusterResourceSuffix {
			b.WriteString("## Known platform limitations\n\n")
			b.WriteString("API v1.3.1-rc.2 through v1.3.1-rc.4 can omit a worker pool created with `node_count = 0`. Set `K0RDENT_API_VERSION` to the deployed API version supplied by your platform operator. With an affected version set, Terraform warns at plan and refuses the scale at apply before changing the cluster. Set a positive count when creating the cluster, or recreate the pool with a positive count.\n\n")
		}
		b.WriteString(timeoutsSection(s))
		if links := relatedLinks(page, registered); len(links) > 0 {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString("## Related\n\n")
			for _, l := range links {
				target := registered[l.page]
				fmt.Fprintf(&b, "- [`%s`](../%s.md) %s: %s\n", target.name, l.page, target.kind, l.why)
			}
		}
		out[page] = b.String()
	}
	return out
}

var timeoutOrder = [...]string{nameCreate, "read", "update", nameDelete, "open", "invoke"}

type documentedTimeout struct {
	name string
	long bool
}

func documentedTimeouts(s docSurface) []documentedTimeout {
	block := timeoutBlock(s.blocks)
	if !block.IsValid() {
		return nil
	}
	attrs := block.FieldByName("Attributes")
	longSentence := longTimeoutDefaultSentence()
	var ops []documentedTimeout
	for _, name := range timeoutOrder {
		op := concrete(attrs.MapIndex(reflect.ValueOf(name)))
		if op.IsValid() {
			ops = append(ops, documentedTimeout{name, strings.Contains(op.FieldByName("MarkdownDescription").String(), longSentence)})
		}
	}
	return ops
}

func timeoutsSection(s docSurface) string {
	ops := documentedTimeouts(s)
	if len(ops) == 0 {
		return ""
	}
	def := shortDuration(DefaultOperationTimeout)
	var long, canCreate bool
	var b strings.Builder
	b.WriteString("## Timeouts\n\n")
	b.WriteString("The `timeouts` block sets how long each operation may take before it fails:\n\n")
	for _, op := range ops {
		d := def
		if op.long {
			d = shortDuration(DefaultLongOperationTimeout)
			long = true
		}
		canCreate = canCreate || op.name == nameCreate
		fmt.Fprintf(&b, "- `%s` (default `%s`). %s\n", op.name, d, timeoutOperations[op.name])
	}
	if long {
		fmt.Fprintf(&b, "\nA create or a delete builds or frees hardware, which can take more than 2 "+
			"hours, so it defaults to `%s`. Every other default is "+
			"the provider's `operation_timeout`, which is `%s` unless the provider block or `%s` sets "+
			"it. Once it's set, it's every operation's default, these two included. ",
			shortDuration(DefaultLongOperationTimeout), def, EnvVar(envOperationTimeout))
	} else {
		fmt.Fprintf(&b, "\nEach default is the provider's `operation_timeout`, which is `%s` unless the "+
			"provider block or `%s` sets it. An operation the block leaves out takes that value, so "+
			"raising `operation_timeout` raises all of them at once. ",
			def, EnvVar(envOperationTimeout))
	}
	b.WriteString("A value of zero or less is refused at plan time rather than read as no limit.\n\n")
	if s.kind == nameResource && canCreate {
		b.WriteString("A wait that runs out, or a run that is interrupted, stops nothing on the platform. " +
			"A create that stops waiting fails, and Terraform taints the object: run `terraform untaint` on it " +
			"and then `terraform apply`, which waits for the same object. ")
		if s.name == ResourceName(clusterResourceSuffix) {
			b.WriteString("`on_create_timeout` and `create_token` change that for a cluster, as their " +
				"descriptions say. ")
		}
		b.WriteString("A delete that stops waiting fails and stays in state, and the next `terraform destroy` " +
			"waits for the same delete without sending another.\n\n")
	}
	writeTimeoutExample(&b, s, ops)
	return b.String()
}

func writeTimeoutExample(b *strings.Builder, s docSurface, ops []documentedTimeout) {
	kind, indent, opening, closing := nameResource, "  ", "", ""
	switch s.kind {
	case schemaKindEphemeralResource:
		kind = "ephemeral"
	case nameAction:
		// Action arguments go inside config.
		kind, indent, opening, closing = nameAction, "    ", "  config {\n", "  }\n"
	}
	fmt.Fprintf(b, "```terraform\n%s %q \"example\" {\n%s%s# ...\n\n%stimeouts {\n", kind, s.name, opening, indent, indent)
	width := 0
	for _, op := range ops {
		width = max(width, len(op.name))
	}
	for _, op := range ops {
		fmt.Fprintf(b, "%s  %-*s = \"45m\"\n", indent, width, op.name)
	}
	fmt.Fprintf(b, "%s}\n%s}\n```\n", indent, closing)
}
