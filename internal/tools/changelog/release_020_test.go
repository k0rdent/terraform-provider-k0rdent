package main

import (
	"os"
	"strings"
	"testing"
)

func TestRelease020RecordsChangesSince010(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"../../../.changelog/.published.md", "../../../CHANGELOG.md"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		_, rest, found := strings.Cut(string(raw), "\n## 0.2.0 (")
		if !found {
			t.Fatalf("%s has no 0.2.0 section", file)
		}
		section, _, _ := strings.Cut(rest, "\n## ")
		for _, change := range []string{
			"Projects and file stores recover by token only if their IDs were derived from it. If you set `id`, verify the live object's UID and use `adopt_uid` to recover it.",
			"`-refresh=false` over v0.1.0 state can't check",
			"apply writes the configured token as its last change",
			"doubtful_create",
			"recovers between the plan and apply",
			"older copy left in state",
			"the new address supplies a different ID",
			"platform-owned object from state",
			"keeps the old row if the new address's create fails",
			"the response came from a gateway",
			"each provider block that calls the API asks for its own token",
			"another operation cancels its token request",
			"null values in `tags` or `default_tags`",
			"a later apply can still delete the old cluster",
			"reports the platform's failure reason",
			"keeps a new cluster or instance group that changes from `active` to `updating`",
			"can't read the versions or node counts needed for an upgrade",
			"growing a pool left out of v0.1.0 state",
			"check named hosts before a replacement deletes the group",
			"waits for a running scale before deleting an instance group",
			"`CONFLICT_STATE` or `CONFLICT_VERSION`",
			"`GROUP_NO_LONGER_GRANTABLE`",
			"`dhcp_enabled` or `index0` as `false`",
			"pins a different `infiniband.pkey`",
			"imports while still `creating`",
			"a missing VPC during a retried destroy",
			"no default security group to fall back to",
			"when there is no `available` version",
			"data-source/k0rdent_cluster_type_version: Add `allow_unavailable`",
			"provider: If a cluster type read rejects `k0sConfig`, the error reports the byte offset",
			"Before, the first retry could fail if that operation was still running",
			"state, in the cases the provider can detect",
			"If you set `create_before_destroy`, remove it",
			"a short or empty page",
			"names a different instance, region, or project",
			"past repeated deliveries",
			"`secret_wo_version` can be unknown at plan",
			"an earlier replacement deleted the subscription named by `adopt_uid`",
			"a CA bundle without a valid certificate",
			"Sort the interfaces in the example",
		} {
			if !strings.Contains(section, change) {
				t.Errorf("%s 0.2.0 is missing %q", file, change)
			}
		}
	}
}
