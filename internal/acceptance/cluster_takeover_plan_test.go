package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccCluster_SettlingDestinationReplacementOmitsKeptSSHUsers(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it reports the destination cluster as updating during the plan")
	const old, next = "acc-ssh-source", "acc-ssh-destination"
	c := newCLIRun(t)
	source := clusterConfig(old, 1)
	destination := inLast(clusterConfig(next, 1), fmt.Sprintf("  create_token = %q\n  depends_on = [%s]\n  ssh_access = [%s\n  ]\n", next, clusterAddr, sshAdam))
	destination = strings.Replace(destination, `"test" {`, `"destination" {`, 1)
	c.write(source + destination)
	c.must("apply", "-auto-approve")
	object := clusterAPIPath(next)
	uid := fakeUID(t, object)
	mustSay(t, "destination before replacement", c.must("state", "show", clusterType+".destination"), `username = "adam"`)

	var settling atomic.Bool
	proxyClusterRequestsTo(t, c, c.endpoint(), func(res *http.Response) error {
		if !settling.Load() {
			return nil
		}
		return editClusterRead(res, object, func(row map[string]any) int {
			row["state"] = "updating"
			return http.StatusOK
		})
	}, nil)
	c.destroyOnCleanup()
	t.Cleanup(func() { settling.Store(false) })
	c.write(inLast(clusterConfig(next, 1), fmt.Sprintf("  create_token = %q\n  allow_replace = true\n", next)))
	settling.Store(true)
	out := c.must("plan", "-out=replacement.tfplan")
	settling.Store(false)
	mustSay(t, "settling destination replacement", out, `Could not compare the cluster "`+next+`"`, "reports it as `updating`")
	mustNotSay(t, "settling destination replacement", out, "The takeover keeps the cluster's SSH users")
	assertDestinationReplacement(t, c, "replacement.tfplan", clusterType)
	c.must("apply", "-parallelism=1", "replacement.tfplan")
	awaitFakeGone(t, clusterAPIPath(old))
	if got := fakeUID(t, object); got == uid {
		t.Errorf("replacement retained UID %q", uid)
	}
	status, body, err := readFake(object + "/ssh-access")
	var users []json.RawMessage
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &users) != nil || len(users) != 0 {
		t.Errorf("expected no SSH users after replacement, got status %d, error %v, body %s", status, err, body)
	}
}
