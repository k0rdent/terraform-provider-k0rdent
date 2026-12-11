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

type docSurface struct {
	kind, name, page, doc, deprecation string
	attributes, blocks                 reflect.Value
	importable                         bool
}

var pageDirs = map[string]string{
	"resource":           "resources",
	"data source":        "data-sources",
	"ephemeral resource": "ephemeral-resources",
	"list resource":      "list-resources",
	"action":             "actions",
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
		doc := schemaSurface("resource", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks)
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
		out = append(out, schemaSurface("ephemeral resource", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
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
		out = append(out, schemaSurface("action", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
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
	"resources/kubernetes_cluster": {
		{"data-sources/cluster_types", "lists the ClusterTypes whose `self_link` `cluster_type` takes."},
		{"data-sources/cluster_type", "reads one ClusterType, whose `self_link` `cluster_type` takes."},
		{"data-sources/cluster_type_version", "reads one version, whose `self_link` pins the cluster to it."},
		{"data-sources/cluster_type_versions", "lists the versions a cluster can be pinned to or upgraded through."},
		{"resources/security_group", "defines a group `security_groups` lists."},
		{"ephemeral-resources/cluster_kubeconfig", "fetches the credential for the cluster's API without writing it to state."},
		{"data-sources/effective_security_groups", "reports what actually filters the cluster's interfaces."},
		{"resources/vpc_peering", "peers the cluster's VPC with another."},
		{"actions/cluster_cancel_operation", "cancels the operation the cluster is running, and keeps the cluster."},
	},
	"resources/instance_group": {
		{"data-sources/cluster_types", "lists the ClusterTypes whose `self_link` `cluster_type` takes."},
		{"data-sources/cluster_type", "reads one ClusterType, whose `self_link` `cluster_type` takes."},
		{"data-sources/instances", "lists the hosts the group holds."},
		{"resources/file_store", "lets the group's hosts mount storage."},
		{"data-sources/effective_security_groups", "reports what actually filters the group's interfaces."},
	},
	"resources/file_store": {
		{"data-sources/share_types", "lists the classes `share_type` takes."},
		{"resources/instance_group", "a consumer that grants the group's hosts."},
		{"data-sources/instances", "reads the addresses a narrower grant names."},
	},
	"resources/network": {
		{"resources/subnet", "allocates a CIDR inside the network."},
	},
	"resources/subnet": {
		{"resources/network", "the network the subnet is allocated in."},
		{"data-sources/address_pools", "lists the pools whose `self_link` `address_pool` takes."},
	},
	"resources/project": {
		{"data-sources/organizations", "lists the organizations `organization_id` takes."},
		{"data-sources/project_quota", "reports what the project may still use."},
	},
	"resources/security_group": {
		{"resources/kubernetes_cluster", "binds groups to a cluster through `security_groups`."},
		{"resources/vpc_security_groups", "binds groups to a VPC."},
		{"data-sources/effective_security_groups", "reports what actually filters an object once every binding is merged."},
	},
	"resources/vpc_peering": {
		{"data-sources/vpc", "reads a VPC's `self_link`, which `remote_vpc` takes for one in another project."},
		{"data-sources/vpcs", "lists the VPCs `vpc` and `remote_vpc` name."},
		{"resources/kubernetes_cluster", "creates the VPC a peering is declared under."},
		{"resources/instance_group", "creates a VPC too, whose `vpc` a peering in this project takes as `remote_vpc`."},
	},
	"resources/vpc_security_groups": {
		{"resources/security_group", "defines a group `security_groups` lists."},
		{"resources/instance_group", "brings a VPC of its own, named by its `vpc`."},
		{"data-sources/vpcs", "lists the VPCs `vpc` takes."},
		{"data-sources/effective_security_groups", "reports what actually filters a VPC's interfaces."},
	},
	"resources/webhook_subscription": {
		{"data-sources/webhook_deliveries", "lists the subscription's recent deliveries, and what the endpoint answered each."},
	},

	"data-sources/address_pool":  {{"resources/subnet", "takes the pool's `self_link` in `address_pool`."}},
	"data-sources/address_pools": {{"resources/subnet", "takes a pool's `self_link` in `address_pool`."}},
	"data-sources/cluster_kubeconfig": {
		{"ephemeral-resources/cluster_kubeconfig", "fetches the kubeconfig itself, never written to state."},
		{"resources/kubernetes_cluster", "manages the cluster the kubeconfig reaches."},
	},
	"data-sources/cluster_type": {
		{"resources/kubernetes_cluster", "takes the ClusterType's `self_link` in `cluster_type`."},
		{"resources/instance_group", "takes the ClusterType's `self_link` in `cluster_type`."},
		{"data-sources/cluster_type_versions", "lists every version of it."},
	},
	"data-sources/cluster_types": {
		{"resources/kubernetes_cluster", "takes a ClusterType's `self_link` in `cluster_type`."},
		{"resources/instance_group", "takes a ClusterType's `self_link` in `cluster_type`."},
	},
	"data-sources/cluster_type_version": {
		{"resources/kubernetes_cluster", "is pinned to a version by the version's `self_link`."},
		{"data-sources/cluster_type", "reads the ClusterType at its newest version."},
	},
	"data-sources/cluster_type_versions": {
		{"resources/kubernetes_cluster", "is pinned to a version by the version's `self_link`."},
		{"data-sources/cluster_type", "reads the ClusterType at its newest version."},
	},
	"data-sources/effective_security_groups": {
		{"resources/security_group", "defines a group."},
		{"resources/kubernetes_cluster", "binds groups to a cluster."},
		{"resources/vpc_security_groups", "binds groups to a VPC."},
	},
	"data-sources/instance": {
		{"resources/instance_group", "manages the group the host belongs to."},
		{"resources/file_store", "grants a host by the addresses read here."},
	},
	"data-sources/instances": {
		{"resources/instance_group", "manages the groups the hosts belong to."},
		{"resources/file_store", "grants hosts by the addresses read here."},
	},
	"data-sources/instance_group": {
		{"data-sources/instances", "lists the hosts the group holds."},
	},
	"data-sources/kubernetes_cluster": {
		{"ephemeral-resources/cluster_kubeconfig", "fetches the credential for the cluster's API."},
		{"actions/cluster_cancel_operation", "cancels the operation `operation.execution_id` names."},
	},
	"data-sources/network": {{"resources/subnet", "allocates a CIDR inside a network."}},
	"data-sources/networks": {
		{"resources/subnet", "allocates a CIDR inside a network."},
		{"resources/kubernetes_cluster", "creates networks of its own, which carry a `cluster_id`."},
	},
	"data-sources/organization": {
		{"resources/project", "takes an organization's id in `organization_id`."},
	},
	"data-sources/organizations": {
		{"resources/project", "takes an organization's id in `organization_id`."},
	},
	"data-sources/project_quota": {
		{"resources/project", "manages the project the quota applies to."},
		{"data-sources/tenant_quota", "reports the organization's own limits."},
	},
	"data-sources/projects": {
		{"data-sources/organizations", "lists the organizations projects live in."},
	},
	"data-sources/roles": {
		{"data-sources/service_accounts", "reports the role ids each account holds in `roles`."},
	},
	"data-sources/service_account": {
		{"data-sources/service_accounts", "lists the accounts whose `id` this reads."},
		{"data-sources/service_account_credentials", "lists the account's credentials and when each expires."},
	},
	"data-sources/service_accounts": {
		{"data-sources/roles", "explains the role ids in each account's `roles`."},
		{"data-sources/service_account_credentials", "lists each account's credentials and when each expires."},
	},
	"data-sources/service_account_credentials": {
		{"data-sources/service_accounts", "lists the accounts whose `id` `service_account_id` takes."},
	},
	"data-sources/regions": {
		{"data-sources/cluster_types", "lists what a region offers to build clusters from."},
		{"data-sources/address_pools", "lists the pools a region allocates subnets from."},
	},
	"data-sources/security_group": {
		{"data-sources/vpc", "reads a VPC's binding, which names its default group."},
		{"data-sources/effective_security_groups", "reports what actually filters an object once every binding is merged."},
	},
	"data-sources/security_groups": {
		{"data-sources/effective_security_groups", "reports what actually filters an object once every binding is merged."},
	},
	"data-sources/share_type":  {{"resources/file_store", "takes a class's id in `share_type`."}},
	"data-sources/share_types": {{"resources/file_store", "takes a class's id in `share_type`."}},
	"data-sources/subnets": {
		{"data-sources/networks", "lists the networks whose subnets this reads."},
		{"data-sources/address_pools", "lists the pools subnets are allocated from."},
	},
	"data-sources/tenant_quota": {
		{"data-sources/project_quota", "reports one project's share of it."},
		{"resources/kubernetes_cluster", "sizes a node pool, which the quota caps."},
		{"data-sources/cluster_type", "reads the ClusterType a cluster is built from."},
		{"resources/project", "creates projects inside an organization."},
	},
	"data-sources/vpc": {
		{"resources/vpc_peering", "peers the VPC with another."},
		{"resources/vpc_security_groups", "binds security groups to the VPC."},
	},
	"data-sources/vpcs": {
		{"resources/vpc_peering", "peers a VPC with another."},
		{"resources/vpc_security_groups", "binds security groups to a VPC."},
		{"data-sources/effective_security_groups", "reports what actually filters a VPC's interfaces."},
	},
	"data-sources/vpc_peerings": {
		{"data-sources/vpcs", "lists the VPCs a peering joins."},
	},
	"data-sources/webhook_deliveries": {
		{"resources/webhook_subscription", "manages the subscription whose deliveries this reads."},
		{"data-sources/webhook_subscription", "reads the endpoint's rolled-up delivery health."},
	},
	"data-sources/webhook_subscription": {
		{"data-sources/webhook_deliveries", "lists the subscription's recent deliveries, and what the endpoint answered each."},
	},

	"actions/cluster_cancel_operation": {
		{"resources/kubernetes_cluster", "manages the cluster whose operation this cancels."},
		{"data-sources/kubernetes_cluster", "reads the operation the cluster is running, whose `execution_id` `execution_id` takes."},
	},

	"actions/instance_power": {
		{"data-sources/instances", "lists the hosts whose `id` `instance_id` takes, and reports `last_power_action_error`."},
		{"data-sources/instance", "reads one host's `last_power_action_error`, which is where a failure shows."},
		{"resources/instance_group", "manages the group whose hosts this acts on."},
	},

	"ephemeral-resources/cluster_kubeconfig": {
		{"resources/kubernetes_cluster", "manages the cluster the kubeconfig reaches."},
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
		link("data-sources/"+short, "reads one this configuration doesn't manage.")
		link("list-resources/"+short, "finds every one, for `terraform query` to adopt.")
	case "list-resources":
		link("resources/"+short, "manages one, and is what each result is adopted as.")
	case "data-sources":
		link("resources/"+short, "manages one.")
		lists := "lists every one."
		if short == clusterDataSourceSuffix {
			// The recovery lookup returns at most one cluster.
			lists = "finds one by exact id, or none, for adopt-only recovery."
		}
		link("data-sources/"+short+"s", lists)
		if singular, ok := strings.CutSuffix(short, "s"); ok {
			link("data-sources/"+singular, "reads one by id.")
			if singular == clusterDataSourceSuffix {
				link("resources/"+singular, "adopts what this finds, with `adopt_only`.")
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

// PageSections returns Timeouts and Related Markdown by page path, without the .md suffix.
func PageSections(ctx context.Context) map[string]string {
	registered := registeredDocPages(ctx)
	out := make(map[string]string, len(registered))
	for page, s := range registered {
		var b strings.Builder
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

var timeoutOrder = [...]string{"create", "read", "update", "delete", "open", "invoke"}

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
		canCreate = canCreate || op.name == "create"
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
	if s.kind == "resource" && canCreate {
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
	kind, indent, opening, closing := "resource", "  ", "", ""
	switch s.kind {
	case "ephemeral resource":
		kind = "ephemeral"
	case "action":
		// Action arguments go inside config.
		kind, indent, opening, closing = "action", "    ", "  config {\n", "  }\n"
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
