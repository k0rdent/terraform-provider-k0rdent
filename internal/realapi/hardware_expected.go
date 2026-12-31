package realapi

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// expectation is what the full example has to create, read, and check with a
// set of switches, by exact address.
type expectation struct {
	resources, reads []string
	checks           []string
}

func (e *expectation) resource(names ...string) {
	for _, name := range names {
		e.resources = append(e.resources, resourceName(name))
	}
}

func (e *expectation) read(names ...string) {
	for _, name := range names {
		e.reads = append(e.reads, resourceName(name))
	}
}

// expected lists it for the switches in use. A change to the example shows up
// here as an address that's missing.
func expected(build map[string]bool) expectation {
	data := func(name string) string { return "data." + resourceName(name) }
	e := expectation{resources: []string{"terraform_data.made"}, checks: []string{data("regions.all"), data("cluster_type_version.pinned[0]"),
		"output.cluster", "var.build", "var.subnets", "var.worker_counts"}}
	e.read("project.existing[0]", "cluster_types.available", "cluster_type.chosen", "cluster_type_version.pinned[0]", "cluster_type_versions.chosen", "regions.all",
		"vpcs.all", "networks.tagged", "security_groups.tagged")
	if readsOrganization() {
		e.read("organization.this[0]", "project_quota.this[0]", "tenant_quota.this[0]")
		e.checks = append(e.checks, data("organization.this[0]"))
	}
	if !build["own_project"] {
		e.checks = append(e.checks, data("project.existing[0]"))
	}
	var owners []string
	if build["network"] {
		const networkAddress = "network.this[0]"
		e.resource(networkAddress, `subnet.this["nodes"]`, `subnet.this["storage"]`)
		e.read("address_pools.active[0]", "address_pool.chosen[0]", networkAddress, "subnets.this[0]")
		e.checks = append(e.checks, data("address_pool.chosen[0]"), data(networkAddress), data("subnets.this[0]"),
			resourceName(`subnet.this["nodes"]`), resourceName(`subnet.this["storage"]`))
	}
	if build["cluster"] {
		owners = append(owners, "cluster")
		e.resource(clusterAddress)
		e.read(clusterAddress)
		e.checks = append(e.checks, resourceName(clusterAddress))
	}
	if build["instance_group"] {
		owners = append(owners, "hosts")
		e.resource("instance_group.this[0]")
		e.read("instance_group.hosts[0]", "instances.hosts[0]")
		e.checks = append(e.checks, resourceName("instance_group.this[0]"))
	}
	if build["security_group"] {
		e.resource("security_group.this[0]")
	}
	for _, owner := range owners {
		e.read(fmt.Sprintf("vpc.owned[%q]", owner))
		if build["vpc_security_groups"] {
			e.resource(fmt.Sprintf("vpc_security_groups.this[%q]", owner))
			e.read(fmt.Sprintf("security_groups.vpc_default[%q]", owner))
			e.checks = append(e.checks, resourceName(fmt.Sprintf("vpc_security_groups.this[%q]", owner)))
		}
		if build["security_group"] {
			e.read(fmt.Sprintf("effective_security_groups.owned[%q]", owner))
		}
	}
	if build["vpc_peering"] {
		e.resource(`vpc_peering.this["cluster-to-hosts"]`, `vpc_peering.this["hosts-to-cluster"]`)
		e.read("vpc_peerings.cluster[0]")
	}
	if build["file_store"] {
		e.resource(storeAddress)
		e.read("share_types.active[0]", "share_type.chosen[0]", storeAddress)
		e.checks = append(e.checks, data("share_type.chosen[0]"), resourceName(storeAddress))
	}
	return e
}

func (hw *hwRun) builds() map[string]bool {
	build := map[string]bool{}
	for _, s := range hw.onSwitches {
		build[s] = true
	}
	return build
}

func (w walkthroughRun) missingFromPlan(plan savedPlan) []string {
	want := expected(w.build)
	have := map[string]bool{}
	for _, r := range plan.Resources {
		have[r.Address] = r.does("no-op")
	}
	missing := slices.DeleteFunc(want.resources, func(address string) bool { return have[address] })
	return append(missing, missingChecks(plan, want.checks)...)
}

func missingChecks(plan savedPlan, want []string) []string {
	passed := map[string]bool{}
	for _, check := range plan.Checks {
		for _, instance := range check.Instances {
			if check.Status == "pass" && instance.Status == "pass" {
				passed[instance.Address.Name] = true
			}
		}
	}
	missing := slices.DeleteFunc(slices.Clone(want), func(address string) bool { return passed[address] })
	slices.Sort(missing)
	return missing
}

var finishedLine = regexp.MustCompile(`(?m)^(data\.)?(\S+): (Creation|Read) complete`)

// uncovered lists addresses the landscape applies should have created or read
// but missed. It ignores empty maps and disabled reads.
func (hw *hwRun) uncovered() []string {
	missing := hw.missingFromLog(fullEverything, hw.builds())
	if hw.layout.Skip == "" && !hw.claim {
		build := hw.builds()
		build["instance_group"], build["vpc_peering"], build["file_store"] = false, false, false
		missing = append(missing, hw.missingFromLog(hardwareMetadataDir, build)...)
	}
	return missing
}

func (hw *hwRun) missingFromLog(step string, build map[string]bool) []string {
	created, read := map[string]bool{}, map[string]bool{}
	for _, m := range finishedLine.FindAllStringSubmatch(stepLogs(filepath.Join(hw.dir, "real"), step+applyStepSuffix), -1) {
		switch {
		case m[1] == "" && m[3] == "Creation":
			created[m[2]] = true
		case m[1] != "" && m[3] == "Read":
			read[m[2]] = true
		}
	}
	want := expected(build)
	var missing []string
	for _, address := range want.resources {
		if !created[address] {
			missing = append(missing, step+" "+address)
		}
	}
	for _, address := range want.reads {
		if !read[address] {
			missing = append(missing, step+" data."+address)
		}
	}
	return missing
}

// expectedSteps names each step a side's journal has to hold with exit 0.
func (hw *hwRun) expectedSteps(landscape bool) []string {
	steps := []string{"look", fullEverything + applyStepSuffix, fullEverything + replanStepSuffix, fullEverything + "-destroy", "look-destroy"}
	if !hw.on("cluster") && hw.on("instance_group") && hw.groupGrows {
		steps = append(steps, fullEverything+"-grow-apply", fullEverything+"-grow-replan")
	}
	l := hw.layout
	if l.Skip != "" {
		return steps
	}
	steps = append(steps, workerApply, workerReplan, workerDestroy,
		poolStep+"create-state", poolCreateNodes, poolUpdateApply, poolStep+"update-replan", poolStep+"update-state", poolStep+"update-nodes", ClearedTaintStep,
		nodeLocalStep+replanStepSuffix, nodeLocalStep)
	if landscape {
		steps = append(steps, workerServers)
	}
	if l.Grown == 0 {
		return steps
	}
	if landscape {
		steps = append(steps, growServers)
	}
	if l.Secondary != "" && l.SecondMinimum < l.Second {
		steps = append(steps, poolStep+"drain-system-apply", poolStep+"drain-system-replan")
	}
	if l.FromZero {
		steps = append(steps, poolStep+"empty-apply", poolStep+"empty-replan", poolStep+"empty-state", poolStep+"empty-nodes")
	}
	steps = append(steps, poolGrowApply, poolStep+"grow-replan", poolStep+"grow-state", poolStep+"grow-nodes")
	if landscape && l.Control != "" && l.Initial > 0 && l.Grown > l.grownFrom() {
		steps = append(steps, poolStep+"grow-worker")
	}
	return steps
}

// missingSteps compares both journals with what the run had to do. A journal
// that couldn't be written lacks the line.
func (hw *hwRun) missingSteps() []string {
	if hw.claim {
		return nil
	}
	var missing []string
	for _, side := range []string{"fake", "real"} {
		lines := strings.Split(readText(filepath.Join(hw.dir, side, "steps")), "\n")
		for _, step := range hw.expectedSteps(side == "real") {
			if !slices.Contains(lines, step+" 0") {
				missing = append(missing, side+"/"+step)
			}
		}
	}
	return missing
}
