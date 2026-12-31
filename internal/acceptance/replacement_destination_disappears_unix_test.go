//go:build unix

package acceptance

import (
	"fmt"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const replacementChecksWarning = "If the checks fail, apply stops and keeps the original object in state."

func TestAccReplacement_DisappearingDestinationWithPlannedReduction(t *testing.T) {
	fakeOnly(t, "it removes an adoption destination after planning a reduction")
	t.Parallel()
	const old, next = "acc-reduce-old", "acc-reduce-next"
	for name, tc := range map[string]struct {
		config              func(string, int) string
		collection, address string
		attribute           string
		small, large        int
	}{
		"cluster": {
			config: func(id string, count int) string {
				return claimClusterConfig("test", id, "acceptance", count, "  allow_replace = true\n")
			},
			collection: clusterCollection, address: clusterAddr,
			attribute: "takeover_shrink", small: 1, large: 2,
		},
		"file-store": {
			config: func(id string, capacity int) string {
				return inLast(fileStoreConfig(id, "plain", capacity, oneConsumer), "  allow_replace = true\n")
			},
			collection: projectAPIPath("/storage/file-stores"), address: fileStoreAddr,
			attribute: "planned_capacity_decrease", small: 512, large: 1024,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.write(tc.config(old, tc.small))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			uid := c.heldUID(tc.address)

			dest := newCLIRun(t)
			dest.write(tc.config(next, tc.large))
			dest.destroyOnCleanup()
			dest.must("apply", "-auto-approve")
			c.write(inLast(tc.config(next, tc.small), fmt.Sprintf("  adopt_uid = %q\n", dest.heldUID(tc.address))))
			mustSay(t, "replacement plan", c.must("plan", "-out=before.tfplan"), tc.attribute)
			dest.must("destroy", "-auto-approve")

			out, code := c.runCode("apply", "before.tfplan")
			if code != 1 {
				t.Fatalf("saved apply exited %d, want 1:\n%s", code, out)
			}
			c.holds(tc.address, tc.collection+"/"+old)
			if got := c.heldUID(tc.address); got != uid {
				t.Fatalf("state holds UID %q, want the original %q", got, uid)
			}
			mustSay(t, "saved apply", out, "row stays in state")

			// A fresh plan can use a destination that already has the
			// desired size. If that one disappears, creation still works.
			dest.write(tc.config(next, tc.small))
			dest.must("apply", "-auto-approve")
			c.write(inLast(tc.config(next, tc.small), fmt.Sprintf("  adopt_uid = %q\n", dest.heldUID(tc.address))))
			c.must("plan", "-out=again.tfplan")
			dest.must("destroy", "-auto-approve")
			c.must("apply", "again.tfplan")
			c.holds(tc.address, tc.collection+"/"+next)
			c.must("plan", "-detailed-exitcode")
		})
	}
}

func TestAccReplacement_TakeoverWithNewSecurityGroup(t *testing.T) {
	fakeOnly(t, "it adopts a cluster from the local fake")
	t.Parallel()
	for _, tc := range []struct {
		name, config, group, cluster string
	}{
		{
			name:   "provider-alias",
			config: fmt.Sprintf("provider %q { alias = \"group\" }\n", provider.ProviderTypeName),
			group:  "  provider = " + provider.ProviderTypeName + ".group\n",
		},
		{
			name:   "computed-project",
			config: fmt.Sprintf("resource \"terraform_data\" \"scope\" { input = %q }\n", accProject),
			group:  "  project = terraform_data.scope.output\n",
		},
		{
			name:    "one-second-delete",
			cluster: "  timeouts { delete = \"1s\" }\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			old := "acc-" + tc.name + "-old"
			next := "acc-" + tc.name + "-next"
			group := "acc-" + tc.name + "-group"
			c, dest := newCLIRun(t), newCLIRun(t)
			c.write(replaceableCluster(old, tc.cluster))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			dest.write(replaceableCluster(next, ""))
			dest.destroyOnCleanup()
			dest.must("apply", "-auto-approve")
			uid := dest.heldUID(clusterAddr)

			c.write(tc.config + typedGroup("new", group, tc.group) + replaceableCluster(next,
				fmt.Sprintf("  adopt_uid = %q\n  security_groups = [%s.new.id]\n", uid, securityGroupType)+tc.cluster))
			c.must("plan", "-out=replace.tfplan")
			c.must("apply", "-parallelism=1", "replace.tfplan")
			if got := c.holds(clusterAddr, clusterAPIPath(next)); got != uid {
				t.Fatalf("state holds UID %q, want the destination %q", got, uid)
			}
			awaitFakeGone(t, clusterAPIPath(old))
			c.holds(securityGroupType+".new", projectAPIPath("/networking/security-groups/"+group))
			c.must("plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
			awaitFakeGone(t, clusterAPIPath(next))
		})
	}
}
