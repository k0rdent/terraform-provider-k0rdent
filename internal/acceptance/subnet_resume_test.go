package acceptance

import (
	"net/http"
	"path"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccLifecycle_StoppedSubnetReadsPlatformMetadata(t *testing.T) {
	fakeOnly(t, "it holds the subnet in creating through the fake proxy")
	t.Parallel()
	for _, stop := range []string{"interrupt", "timeout"} {
		t.Run(stop, func(t *testing.T) {
			t.Parallel()
			if stop == "interrupt" && runtime.GOOS == "windows" {
				skipTest(t, "the CLI sequence runs on unix")
			}
			name := "acc-subnet-metadata-" + stop
			parent := name + "-parent"
			object := projectAPIPath("/networking/networks/" + parent + "/subnets/" + name)
			c := newCLIRun(t)
			watch := &interruptedCreateWatch{object: object, collection: path.Dir(object), waiting: make(chan struct{})}
			var hold atomic.Bool
			hold.Store(true)
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				if err := watch.observeCreate(resp); err != nil {
					return err
				}
				return editClusterRead(resp, object, func(row map[string]any) int {
					row["displayName"] = "platform name"
					row["description"] = "platform description"
					if hold.Load() {
						row["state"] = "creating"
						delete(row, "cidr")
						delete(row, "ipVersion")
						delete(row, "gateway")
					}
					return http.StatusOK
				})
			}, func(w http.ResponseWriter, req *http.Request) bool {
				if stop == "interrupt" {
					return watch.holdFirstRead(w, req)
				}
				if req.Method == http.MethodPost && req.URL.Path == watch.collection {
					watch.creates.Add(1)
				}
				return false
			})
			c.destroyOnCleanup()
			t.Cleanup(func() { hold.Store(false) })
			config := strings.Replace(subnetConfig(parent, name), "  allocate_gateway = true\n", "", 1)
			if stop == "interrupt" {
				c.write(addLifecycleTimeout(config, `"2m"`))
				interruptAcceptedCreate(t, c, watch)
			} else {
				config = strings.TrimSuffix(config, "}\n") + keepCreate + "}\n"
				c.write(addLifecycleTimeout(config, `"1s"`))
				mustSay(t, "the timed-out create", c.must("apply", "-auto-approve"), "State records it untainted")
			}
			row := c.cliInstance(subnetAddr)
			if row.Status != "" || row.Attributes.State != "creating" || row.Attributes.UID == "" {
				t.Fatalf("the stopped create didn't keep an untainted creating subnet with a UID: %+v", row)
			}
			c.write(addLifecycleTimeout(config, `"2m"`))
			c.must("plan", "-destroy")
			c.must("plan", "-out=resume.tfplan")
			change := networkResumePlan(t, c, "resume.tfplan")[subnetAddr]
			for field, want := range map[string]string{"display_name": "platform name", "description": "platform description"} {
				if change.Before[field] != want || change.Unknown[field] != true {
					t.Errorf("%s before resume = %v, after = %v, unknown = %v, want %q before and unknown after",
						field, change.Before[field], change.After[field], change.Unknown[field], want)
				}
			}
			hold.Store(false)
			c.must("apply", "resume.tfplan")
			if got := c.holds(subnetAddr, object); got != row.Attributes.UID {
				t.Fatalf("resuming kept UID %s, want %s", got, row.Attributes.UID)
			}
			if got := watch.creates.Load(); got != 1 {
				t.Errorf("sent %d subnet creates, want one", got)
			}
			config = strings.TrimSuffix(config, "}\n") + "  display_name = \"platform name\"\n  description = \"platform description\"\n}\n"
			c.write(addLifecycleTimeout(config, `"2m"`))
			c.must("plan", "-refresh=false", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
			awaitFakeGone(t, object)
		})
	}
}
