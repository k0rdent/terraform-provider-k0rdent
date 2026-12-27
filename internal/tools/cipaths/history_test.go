package main

import "testing"

// These are the added paths between fd93a8ac and d8575094. The workflow and
// Makefile also changed, so exercise them separately from those new files.
func TestPathsAddedOnMainBeforeRebase(t *testing.T) {
	for _, tc := range []struct {
		paths   []string
		jobs    string
		release bool
	}{
		{[]string{".changelog/92.txt", "internal/repocheck/docs_test.go", "scripts/generate-provider-docs.sh", ".github/workflows/ci.yml", "Makefile"}, everyJob, true},
		{[]string{"internal/realapi/capture.go", "internal/realapi/capture_test.go", "internal/realapi/check_test.go", "internal/realapi/inventory_test.go"},
			wholeTreeJobs + " " + goJobs + " " + lifecycleJobs + " docs real-api-record release-validation", false},
		{[]string{"internal/tools/bench/bench_test.go", "internal/tools/bench/budget.go", "internal/tools/bench/config.go",
			"internal/tools/bench/main.go", "internal/tools/bench/memory.go", "internal/tools/bench/requests.go", "internal/tools/bench/results.go"},
			wholeTreeJobs + " " + goJobs, false},
		{[]string{"internal/tools/bench/budget.json"}, wholeTreeJobs + " lint", false},
		{[]string{"internal/tools/release/hardware_process_unix_test.go"}, wholeTreeJobs + " " + goJobs + " release-validation", true},
	} {
		for _, path := range tc.paths {
			t.Run(path, func(t *testing.T) {
				candidate := emptySelection()
				if !shared.matches(path) && !candidate.addPath(path) {
					t.Fatal("path has no rule and would use the fallback")
				}
				got := selectPaths([]string{path})
				requireExactJobs(t, got, tc.jobs)
				if got.Release != tc.release {
					t.Errorf("release rehearsal = %t, want %t", got.Release, tc.release)
				}
			})
		}
	}
}

// The paths are the first-parent diffs of the 20 commits through fd93a8ac.
// Keep the inputs in the test so it also runs in a shallow checkout. The
// final three entries cover paths absent from those first-parent diffs.
func TestMainHistory(t *testing.T) {
	for _, commit := range []struct {
		name          string
		paths         []string
		jobs          string
		skipRehearsal bool
	}{
		{name: "fd93a8ac", jobs: everyJob, paths: []string{
			".github/workflows/ci.yml",
			"Makefile",
			"TESTING.md",
			"docs/adr/0012-repository-quality-gates.md",
			"internal/tools/commentratchet/density.go",
			"internal/tools/commentratchet/density_test.go",
			"internal/tools/commentratchet/main.go",
			"internal/tools/commentratchet/main_test.go",
			"internal/tools/scorecard/ratchets.go",
			"internal/tools/scorecard/ratchets_test.go",
		}},
		{name: "db69e648", jobs: everyJob, paths: []string{
			".changelog/89.txt",
		}},
		{name: "4bbc2101", jobs: everyJob, paths: []string{
			"ci/real-api/record.json",
		}},
		{name: "f6cbe99b", jobs: everyJob, paths: []string{
			".github/workflows/ci.yml",
			"Makefile",
			"TESTING.md",
			"ci/comment-density.tsv",
			"ci/comment-lines.tsv",
			"ci/sonar-issues.tsv",
			"docs/adr/0012-repository-quality-gates.md",
			"internal/tools/commentratchet/density.go",
			"internal/tools/commentratchet/density_test.go",
			"internal/tools/commentratchet/main.go",
			"internal/tools/commentratchet/main_test.go",
		}},
		{name: "f74fca1f", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/README.md",
			"internal/k0rdent/behavior/offset.go",
			"internal/k0rdent/behavior/page_test.go",
			"internal/k0rdent/sdk/client_test.go",
			"internal/k0rdent/sdk/examples_test.go",
			"internal/k0rdent/sdk_examples_test.go",
		}},
		{name: "01025f03", jobs: everyJob, paths: []string{
			"internal/k0rdent/README.md",
			"internal/k0rdent/sdk_examples_test.go",
			"internal/repocheck/docs_pages_test.go",
		}},
		{name: "5d8a5c38", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/addresspool/operations.go",
			"internal/k0rdent/auth.go",
			"internal/k0rdent/behavior/call_page.go",
			"internal/k0rdent/behavior/offset.go",
			"internal/k0rdent/behavior/page.go",
			"internal/k0rdent/behavior/request.go",
			"internal/k0rdent/behavior/wait.go",
			"internal/k0rdent/client.go",
			"internal/k0rdent/cluster/client.go",
			"internal/k0rdent/cluster/observation.go",
			"internal/k0rdent/cluster/runtime_events.go",
			"internal/k0rdent/cluster/scale.go",
			"internal/k0rdent/cluster/scale_wire.go",
			"internal/k0rdent/cluster/settled_sizes.go",
			"internal/k0rdent/cluster/sizes.go",
			"internal/k0rdent/cluster/ssh_access.go",
			"internal/k0rdent/cluster/template/catalog.go",
			"internal/k0rdent/cluster/template/model.go",
			"internal/k0rdent/cluster/template/network_schema.go",
			"internal/k0rdent/cluster/template/route.go",
			"internal/k0rdent/cluster/template/snapshot.go",
			"internal/k0rdent/cluster/version_history.go",
			"internal/k0rdent/cluster/wire_observation.go",
			"internal/k0rdent/cluster/write.go",
			"internal/k0rdent/error.go",
			"internal/k0rdent/fabric/choice.go",
			"internal/k0rdent/fabric/network_create.go",
			"internal/k0rdent/fabric/network_scope.go",
			"internal/k0rdent/fake/churn.go",
			"internal/k0rdent/filestore/client.go",
			"internal/k0rdent/filestore/model.go",
			"internal/k0rdent/filestore/paging.go",
			"internal/k0rdent/filestore/share_type_catalog.go",
			"internal/k0rdent/httpresult.go",
			"internal/k0rdent/iam/project_credential.go",
			"internal/k0rdent/iam/role.go",
			"internal/k0rdent/iam/service_account.go",
			"internal/k0rdent/instance/observation.go",
			"internal/k0rdent/instance/operations.go",
			"internal/k0rdent/instance/paging.go",
			"internal/k0rdent/instancegroup/model.go",
			"internal/k0rdent/instancegroup/reader.go",
			"internal/k0rdent/instancegroup/requests.go",
			"internal/k0rdent/instancegroup/write.go",
			"internal/k0rdent/kubeconfig/page.go",
			"internal/k0rdent/kubeconfig/reader.go",
			"internal/k0rdent/lifecycle/operation.go",
			"internal/k0rdent/network/client.go",
			"internal/k0rdent/network/create.go",
			"internal/k0rdent/network/models.go",
			"internal/k0rdent/network/response.go",
			"internal/k0rdent/network/security_group.go",
			"internal/k0rdent/network/subnet.go",
			"internal/k0rdent/organization/catalog.go",
			"internal/k0rdent/peering/create.go",
			"internal/k0rdent/peering/list.go",
			"internal/k0rdent/peering/mirror.go",
			"internal/k0rdent/peering/operations.go",
			"internal/k0rdent/peering/reader.go",
			"internal/k0rdent/project/client.go",
			"internal/k0rdent/quota/catalog.go",
			"internal/k0rdent/region/catalog.go",
			"internal/k0rdent/sdk/client.go",
			"internal/k0rdent/sdk/cluster.go",
			"internal/k0rdent/sdk/instance_group.go",
			"internal/k0rdent/sdk/network.go",
			"internal/k0rdent/sdk/network_ops.go",
			"internal/k0rdent/sdk/template.go",
			"internal/k0rdent/sdk/token.go",
			"internal/k0rdent/sdk/vpc.go",
			"internal/k0rdent/sdk/wait.go",
			"internal/k0rdent/securitygroup/attachments.go",
			"internal/k0rdent/securitygroup/client.go",
			"internal/k0rdent/securitygroup/compat.go",
			"internal/k0rdent/securitygroup/effective.go",
			"internal/k0rdent/securitygroup/model.go",
			"internal/k0rdent/securitygroup/page.go",
			"internal/k0rdent/securitygroup/rules.go",
			"internal/k0rdent/spec/spectest/transport.go",
			"internal/k0rdent/subnet/client.go",
			"internal/k0rdent/subnet/model.go",
			"internal/k0rdent/vpc/binding.go",
			"internal/k0rdent/vpc/binding_client.go",
			"internal/k0rdent/vpc/default_group.go",
			"internal/k0rdent/vpc/default_group_lookup.go",
			"internal/k0rdent/vpcref/reference.go",
			"internal/k0rdent/webhook/history/delivery.go",
			"internal/k0rdent/webhook/reader.go",
			"internal/k0rdent/webhook/subscription.go",
			"internal/k0rdent/webhook/write.go",
		}},
		{name: "93ae9dbd", jobs: everyJob, paths: []string{
			".github/workflows/ci.yml",
			"Makefile",
			"ci/deadcode-kept.tsv",
			"docs/adr/0007-sensitive-value-boundaries.md",
			"internal/acceptance/main_test.go",
			"internal/k0rdent/auth.go",
			"internal/k0rdent/auth_test.go",
			"internal/k0rdent/client.go",
			"internal/k0rdent/client_test.go",
			"internal/k0rdent/error.go",
			"internal/k0rdent/error_test.go",
			"internal/provider/action_instance_power_internal_test.go",
			"internal/provider/config.go",
			"internal/provider/diagnostic_escape_internal_test.go",
			"internal/provider/kubeconfig_connection.go",
			"internal/provider/kubeconfig_connection_internal_test.go",
			"internal/provider/readiness_internal_test.go",
			"internal/provider/redact.go",
			"internal/provider/resource_webhook_subscription.go",
			"internal/provider/resume_internal_test.go",
			"internal/provider/vpc_peering_counterpart_internal_test.go",
			"internal/provider/webhook_secret_redaction_internal_test.go",
			"internal/testmatrix/record.go",
			"main.go",
			"main_test.go",
		}},
		{name: "9c99355b", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/sdk/wide_values_test.go",
		}},
		{name: "7d1dc471", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/sdk/service_account_scope_test.go",
			"internal/k0rdent/sdk/subnet_scope_test.go",
		}},
		{name: "ec05d5af", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/network/client_test.go",
			"internal/k0rdent/subnet/client.go",
		}},
		{name: "4d77dcf0", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/sdk/wait.go",
			"internal/k0rdent/sdk/wait_test.go",
		}},
		{name: "f7360e97", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/project/client.go",
			"internal/k0rdent/project/client_test.go",
			"internal/provider/project_lifecycle_internal_test.go",
		}},
		{name: "2db1c03c", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"docs/adr/0003-provider-owned-lifecycle.md",
			"docs/adr/0007-sensitive-value-boundaries.md",
			"internal/k0rdent/auth.go",
			"internal/k0rdent/behavior/request.go",
			"internal/k0rdent/behavior/request_test.go",
			"internal/k0rdent/client.go",
			"internal/k0rdent/client_test.go",
			"internal/k0rdent/sdk/client_test.go",
			"internal/provider/datasource_cluster_kubeconfig.go",
			"internal/provider/provider.go",
			"internal/provider/retry.go",
			"internal/provider/retry_internal_test.go",
		}},
		{name: "4d18965b", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/sdk/client_test.go",
		}},
		{name: "05806d9b", jobs: everyJob, paths: []string{
			"ci/comment-lines.tsv",
			"internal/k0rdent/behavior/request.go",
			"internal/k0rdent/kubeconfig/reader.go",
			"internal/k0rdent/sdk/client_test.go",
			"internal/provider/readiness_internal_test.go",
			"internal/provider/transport.go",
		}},
		{name: "4d486e49", jobs: everyJob, paths: []string{
			"ci/comment-lines.tsv",
			"internal/provider/config.go",
			"internal/provider/schema_docs_pages.go",
		}},
		{name: "bf73c0e8", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/behavior/request.go",
			"internal/k0rdent/sdk/client_test.go",
			"internal/provider/kubeconfig_wait_internal_test.go",
		}},
		{name: "54795b55", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/provider/resource_vpc_security_groups.go",
			"internal/provider/vpc_security_groups_internal_test.go",
		}},
		{name: "053ce9a6", jobs: wholeTreeJobs + " " + productJobs, paths: []string{
			"internal/k0rdent/kubeconfig/reader.go",
			"internal/k0rdent/sdk/client_test.go",
		}},
		{name: "walkthrough-example", paths: []string{"examples/walkthrough/full/main.tf"},
			jobs: wholeTreeJobs + " docs testacc testacc-opentofu against-fake plan-quality real-api-hardware", skipRehearsal: true},
		{name: "formal-go", paths: []string{"formal/drift/main.go"},
			jobs: wholeTreeJobs + " " + goJobs + " formal", skipRehearsal: true},
		{name: "release-tool", paths: []string{"internal/tools/release/artifacts.go"},
			jobs: wholeTreeJobs + " " + goJobs + " release-validation"},
	} {
		t.Run(commit.name, func(t *testing.T) {
			got := selectPaths(commit.paths)
			requireExactJobs(t, got, commit.jobs)
			if got.Release == commit.skipRehearsal {
				t.Errorf("release rehearsal = %t, want %t", got.Release, !commit.skipRehearsal)
			}
		})
	}
}
