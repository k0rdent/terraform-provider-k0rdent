package acceptance

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

// noDefaultBindingConfig is a cluster whose VPC has no subnets, and so no
// default group on API v1.3.0-rc.4, with a tenant group bound to that VPC.
// Nothing orders the group after the cluster, so a destroy deletes the two
// in parallel once the binding is gone.
func noDefaultBindingConfig(cluster, group string) string {
	return clusterConfig(cluster, 1) + securityGroupConfig(group, false) + fmt.Sprintf(`
resource %q "test" {
  vpc             = %s.test.vpc
  security_groups = [%s.test.id]
}
`, vpcBindingType, clusterType, securityGroupType)
}

// A VPC with no default group refuses `[]`, so a destroy that sent it failed
// and only `terraform state rm` got past it. The destroy leaves the groups on
// the VPC instead, and the group's delete waits for the VPC to go with its
// cluster, so one `terraform destroy` ends with nothing left.
func TestAccVPCSecurityGroups_BindingOnAVPCWithNoDefaultGroupDestroysInOneRun(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const cluster, group = "acc-nodef-no-subnets", "acc-nodef-filter"
	project := ownProject(t, "acc-nodef-destroys")
	c := newCLIRun(t)
	c.write(inProject(project, noDefaultBindingConfig(cluster, group)))
	destroyed := false
	t.Cleanup(func() {
		if !destroyed {
			c.run("state", "rm", vpcBindingType+".test")
			c.run("destroy", "-auto-approve")
		}
	})

	out, ok := c.run("apply", "-auto-approve")
	if !ok {
		t.Fatalf("the apply failed:\n%s", out)
	}
	// The VPC isn't known until the cluster exists, so only the apply can say.
	mustSay(t, "the apply", out, "This binding can't be taken off the VPC later",
		`"vpc-`+cluster+`" has no default security group to fall back to`)

	if out, ok = c.run("plan", "-detailed-exitcode"); !ok {
		t.Errorf("the plan after the apply isn't empty:\n%s", out)
	}

	vpcPath := vpcAPIPath(project, "vpc-"+cluster)
	written, err := fakeServed(http.MethodPost, vpcPath)
	if err != nil {
		t.Fatal(err)
	}
	out, ok = c.run("destroy", "-auto-approve")
	if !ok {
		t.Fatalf("the destroy failed:\n%s", out)
	}
	destroyed = true
	mustSay(t, "the destroy", out,
		"Destroying this resource leaves the groups on the VPC",
		"Left the security groups on a VPC with no default group",
		"3 destroyed")
	// The destroy read the VPC's groups first, so it never sent the `[]` the
	// VPC would refuse.
	if after, err := fakeServed(http.MethodPost, vpcPath); err != nil || after != written {
		t.Errorf("the destroy wrote the VPC's binding %d times, want none: %v", after-written, err)
	}
	if listed, ok := c.run("state", "list"); !ok || strings.TrimSpace(listed) != "" {
		t.Errorf("state isn't empty after the destroy:\n%s", listed)
	}
	for _, path := range []string{
		clusterPath(map[string]string{"region": accRegion, "project": project, "id": cluster}),
		vpcPath,
		securityGroupPath(map[string]string{"region": accRegion, "project": project, "id": group}),
	} {
		if status, _, err := readFake(path); err != nil || status != http.StatusNotFound {
			t.Errorf("%s is still there after the destroy: %d %v", path, status, err)
		}
	}
}

// The wait is only for a VPC this run's binding destroy left holding the
// group. A group bound to a VPC some other way still fails its delete at
// once, naming the VPC, as before.
func TestAccVPCSecurityGroups_GroupHeldByAVPCThisRunDidntLeaveFailsFast(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const cluster, group = "acc-nodef-held-no-subnets", "acc-nodef-held"
	c := newCLIRun(t)
	// A delete that waited would stop at this timeout, well past the bound
	// checked below.
	c.write(clusterConfig(cluster, 1) + fmt.Sprintf(`
resource %q "test" {
  id = %q
  ingress {
    action             = "permit"
    protocol           = "tcp"
    source_prefix      = "203.0.113.0/24"
    destination_prefix = "0.0.0.0/0"

    destination_port_range = "22"
  }
  timeouts {
    delete = "40s"
  }
}
`, securityGroupType, group))
	t.Cleanup(func() {
		c.run("destroy", "-auto-approve", "-target", clusterType+".test")
		c.run("destroy", "-auto-approve")
	})
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the apply failed:\n%s", out)
	}
	vpc := "vpc-" + cluster
	if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/vpcs/"+vpc,
		`{"securityGroups":["`+group+`"]}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, "/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/vpcs/"+vpc, "active")

	started := time.Now()
	out, ok := c.run("destroy", "-auto-approve", "-target", securityGroupType+".test")
	if ok {
		t.Fatalf("the delete of a group a VPC holds passed:\n%s", out)
	}
	mustSay(t, "the destroy", out, "Could not delete the security group", "vpc "+vpc)
	if took := time.Since(started); took > 20*time.Second {
		t.Errorf("the destroy took %s, so it waited on a holder it wasn't told about", took)
	}
}

// A plan to bind a VPC that's already known, and has no default group, warns
// before anything is written. A VPC with a default group doesn't.
func TestAccVPCSecurityGroups_PlanWarnsBeforeBindingAVPCWithNoDefaultGroup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const warning = "This binding can't be taken off the VPC later"
	for _, tc := range []struct {
		cluster string
		warns   bool
	}{
		{"acc-nodef-plan-no-subnets", true},
		{"acc-nodef-plan-subnets", false},
	} {
		t.Run(tc.cluster, func(t *testing.T) {
			group := tc.cluster + "-filter"
			project := ownProject(t, "acc-own-"+strings.TrimPrefix(tc.cluster, "acc-"))
			c := newCLIRun(t)
			c.write(inProject(project, clusterConfig(tc.cluster, 1)+securityGroupConfig(group, false)))
			t.Cleanup(func() { c.run("destroy", "-auto-approve") })
			if out, ok := c.run("apply", "-auto-approve"); !ok {
				t.Fatalf("the apply failed:\n%s", out)
			}
			c.write(inProject(project, clusterConfig(tc.cluster, 1)+securityGroupConfig(group, false)+fmt.Sprintf(`
resource %q "test" {
  vpc             = "vpc-%s"
  security_groups = [%s.test.id]
}
`, vpcBindingType, tc.cluster, securityGroupType)))
			out, ok := c.run("plan")
			if !ok {
				t.Fatalf("the plan failed:\n%s", out)
			}
			if said := strings.Contains(strings.Join(strings.Fields(out), " "), warning); said != tc.warns {
				t.Errorf("the plan warned %v, want %v:\n%s", said, tc.warns, out)
			}
		})
	}
}

// A VPC with no default group refuses `[]`, so a binding that sends it fails
// at plan, whether it's created that way or changed to it, and the plan
// writes nothing. A VPC with a default group takes `[]` as before.
func TestAccVPCSecurityGroups_EmptyBindingOnAVPCWithNoDefaultGroupFailsAtPlan(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const refusal = "This VPC can't take an empty list"
	binding := func(cluster, groups string) string {
		return fmt.Sprintf(`
resource %q "test" {
  vpc             = "vpc-%s"
  security_groups = [%s]
}
`, vpcBindingType, cluster, groups)
	}
	for _, tc := range []struct {
		cluster string
		first   string
		refuses bool
	}{
		{"acc-nodef-empty-no-subnets", "", true},
		{"acc-nodef-emptied-no-subnets", securityGroupType + ".test.id", true},
		{"acc-nodef-empty-subnets", "", false},
	} {
		t.Run(tc.cluster, func(t *testing.T) {
			group := tc.cluster + "-filter"
			project := ownProject(t, "acc-own-"+strings.TrimPrefix(tc.cluster, "acc-"))
			c := newCLIRun(t)
			base := clusterConfig(tc.cluster, 1) + securityGroupConfig(group, false)
			c.write(inProject(project, base))
			// The refusal stops the plan a destroy runs first, so the
			// destroy skips it, as the refusal says to.
			t.Cleanup(func() { c.run("destroy", "-auto-approve", "-refresh=false") })
			if out, ok := c.run("apply", "-auto-approve"); !ok {
				t.Fatalf("the apply failed:\n%s", out)
			}
			if tc.first != "" {
				c.write(inProject(project, base+binding(tc.cluster, tc.first)))
				if out, ok := c.run("apply", "-auto-approve"); !ok {
					t.Fatalf("the apply of the first binding failed:\n%s", out)
				}
			}
			vpcPath := vpcAPIPath(project, "vpc-"+tc.cluster)
			written, err := fakeServed(http.MethodPost, vpcPath)
			if err != nil {
				t.Fatal(err)
			}
			c.write(inProject(project, base+binding(tc.cluster, "")))
			out, ok := c.run("plan", "-out", "empty.tfplan")
			if refused := !ok && strings.Contains(strings.Join(strings.Fields(out), " "), refusal); refused != tc.refuses {
				t.Fatalf("the plan refused %v, want %v:\n%s", refused, tc.refuses, out)
			}
			if tc.refuses {
				mustSay(t, "the plan", out, `"vpc-`+tc.cluster+`" has no default security group`)
				if after, err := fakeServed(http.MethodPost, vpcPath); err != nil || after != written {
					t.Errorf("the plan wrote the VPC's binding %d times, want none: %v", after-written, err)
				}
				mustSay(t, "the plan", out, "terraform destroy -refresh=false")
				if out, ok := c.run("destroy", "-auto-approve", "-refresh=false"); !ok {
					t.Errorf("the destroy the refusal names failed:\n%s", out)
				}
				return
			}
			if out, ok := c.run("apply", "empty.tfplan"); !ok {
				t.Fatalf("the apply of the empty binding failed:\n%s", out)
			}
		})
	}
}
