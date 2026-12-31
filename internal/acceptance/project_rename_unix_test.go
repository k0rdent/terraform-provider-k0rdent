//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccExplicitCreate_ProjectRecordsALateCreateAnswer(t *testing.T) {
	fakeOnly(t, "it delays a project create answer in front of the fake")
	t.Parallel()
	const id = "acc-project-late-create-answer"
	collection := "/v1/regions/global/organizations/" + accOrg + "/projects"
	object := collection + "/" + id
	tr := newLifecycleTrace(t, id)
	t.Cleanup(func() { deleteFakeFixture(t, object) })
	tr.setEdit(func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == collection && resp.StatusCode == http.StatusCreated {
			select {
			case <-resp.Request.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}
		return nil
	})
	c := tr.c
	c.write(fmt.Sprintf(`
provider %q {
  operation_timeout = "1s"
}
resource %q "test" {
  id              = %q
  organization_id = %q
  region          = %q
}
`, provider.ProviderTypeName, projectType, id, accOrg, accRegion))
	c.must("apply", "-auto-approve")
	c.holds(projectType+".test", object)
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
	if status, _, err := readFake(object); err != nil || status != http.StatusNotFound {
		t.Fatalf("reading the project after destroy returned HTTP %d and %v", status, err)
	}
}

func TestAccExplicitCreate_ProjectRenameWaitsForDelete(t *testing.T) {
	fakeOnly(t, "it orders a project delete in front of the fake")
	t.Parallel()
	const token = "project-rename-delete-retry"
	k := adoptingKind{
		name: "project", resource: projectType,
		collection: "/v1/regions/global/organizations/" + accOrg + "/projects",
	}
	r := rename{c: newCLIRun(t), k: k, id: sdk.DeriveCreateID(accOrg, accRegion, sdk.KindProject, token)}
	r.order = orderInFrontOf(t, r.c, r.object())
	r.c.destroyOnCleanup()
	block := func(label, extra string) string {
		return fmt.Sprintf("resource %q %q {\n  organization_id = %q\n  region = %q\n  create_token = %q\n%s}\n",
			k.resource, label, accOrg, accRegion, token, extra)
	}
	writeAliased(r.c, block("a", ""))
	r.c.must("apply", "-auto-approve")
	r.uid = r.c.holds(k.resource+".a", r.object())
	r.order.take()

	writeAliased(r.c, block("b", afterTheDelete), newAddressWaits())
	end := r.apply(t, orderGates{deleteFirst: http.StatusTooManyRequests}, "-auto-approve")
	want := end.deleteWasFinished(t)
	want.sent = append([]string{r.deletes() + " answered 429"}, want.sent...)
	end.ended(t, want)
	end.settled(t)
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
}

func TestAccExplicitCreate_InterruptedProjectLeavesNoRow(t *testing.T) {
	fakeOnly(t, "it drops the project's create answer and holds the first recovery read")
	t.Parallel()
	const token = "acc-project-interrupt-recovery"
	collection := "/v1/regions/global/organizations/" + accOrg + "/projects"
	object := collection + "/" + sdk.DeriveCreateID(accOrg, accRegion, sdk.KindProject, token)
	c := newCLIRun(t)
	t.Cleanup(func() { deleteFakeFixture(t, object) })
	u := &unreadCreate{collection: collection, spoil: dropAnswer}
	reading := make(chan struct{})
	var firstRead atomic.Bool
	proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != object {
			return false
		}
		_, path, _ := u.seen()
		if path != object || !firstRead.CompareAndSwap(false, true) {
			return false
		}
		close(reading)
		select {
		case <-r.Context().Done():
		case <-t.Context().Done():
		}
		return true
	})
	c.write(fmt.Sprintf(`
resource %q "test" {
  organization_id = %q
  region          = %q
  create_token    = %q
}
`, projectType, accOrg, accRegion, token))
	run := interruptedPost{c: c}
	run.start(t)
	select {
	case <-reading:
	case out := <-run.done:
		t.Fatalf("apply ended before the recovery read:\n%s", out)
	case <-time.After(gateLimit):
		t.Fatal("the recovery read didn't reach the proxy")
	}
	run.signal(syscall.SIGINT)
	if !run.stopsWithin(cancelLimit) {
		t.Errorf("apply was still running %s after the interrupt", cancelLimit)
	}
	out := <-run.done
	t.Log(out)
	requireOneCreate(t, u, 0)
	requireNoManagedState(t, c)
}
