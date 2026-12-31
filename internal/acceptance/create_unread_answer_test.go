package acceptance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// unreadCreate sits in front of the fake. It lets the first create sent to
// collection through, spoils its answer, and then hides the new object for a
// number of reads.
type unreadCreate struct {
	collection string
	spoil      func(*http.Response) error
	hide       int

	mu       sync.Mutex
	statuses []int  // of every create the fake answered
	path     string // of the object the first one made
	hidden   int
}

func (u *unreadCreate) modify(resp *http.Response) error {
	req := resp.Request
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, u.collection) {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.statuses = append(u.statuses, resp.StatusCode)
	if resp.StatusCode != http.StatusCreated || u.path != "" {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &made); err != nil {
		return err
	}
	u.path = req.URL.Path + "/" + made.ID
	return u.spoil(resp)
}

func (u *unreadCreate) intercept(w http.ResponseWriter, req *http.Request) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if req.Method != http.MethodGet || u.path == "" || req.URL.Path != u.path || u.hidden >= u.hide {
		return false
	}
	u.hidden++
	// The fake's own answer for a name nothing has.
	status, body, err := readFake(u.path + "-absent")
	if err != nil {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		dropConnection(w)
	}
	return true
}

func (u *unreadCreate) seen() (statuses []int, path string, hidden int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int(nil), u.statuses...), u.path, u.hidden
}

func spoilWith(body string, length int64) func(*http.Response) error {
	return func(resp *http.Response) error {
		resp.Body = io.NopCloser(bytes.NewReader([]byte(body)))
		resp.ContentLength = length
		resp.Header.Set("Content-Length", fmt.Sprint(length))
		return nil
	}
}

// spoiledAnswers are ways a create's success can arrive unusable.
func spoiledAnswers() map[string]func(*http.Response) error {
	const page = "<html>ok</html>"
	return map[string]func(*http.Response) error{
		"garbled": spoilWith(page, int64(len(page))),
		"empty":   spoilWith("", 0),
		"cut-off": spoilWith(`{"id":`, 4096),
		"dropped": dropAnswer,
	}
}

// dropConnection ends a request without an answer. The handler returns right
// after it. If the connection can't be taken over, the answer is one that no
// test here expects.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusTeapot)
		return
	}
	_ = conn.Close()
}

// dropAnswer closes the connection before any of the answer. The proxy ends the
// request like that when the first read of the body fails.
func dropAnswer(resp *http.Response) error {
	err := resp.Body.Close()
	resp.Body = io.NopCloser(iotest.ErrReader(errors.New("the test drops this answer")))
	return err
}

type unreadKind struct {
	name, collection string
	// config makes `k0rdent_X.it`. NAME is replaced per case.
	config string
	// parents is made before the create that loses its answer.
	parents string
	// adopts is set for a kind that needs `adopt_uid` to take over the object.
	adopts bool
}

func unreadKinds() []unreadKind {
	pool := fmt.Sprintf("  cluster_type = %q\n  display_name = \"NAME\"\n", clusterTypeRef)
	return []unreadKind{
		{name: "network", collection: "/networking/networks", config: `
resource "k0rdent_network" "it" {
  id           = "NAME"
  display_name = "NAME"
  evpn         = { service_type = "l3vpn", mtu = 9000 }
}`},
		{name: "subnet", collection: "/subnets", parents: `
resource "k0rdent_network" "parent" {
  id           = "NAME-net"
  display_name = "NAME"
  evpn         = { service_type = "l3vpn", mtu = 9000 }
}`, config: fmt.Sprintf(`
resource "k0rdent_subnet" "it" {
  id            = "NAME"
  network       = k0rdent_network.parent.id
  address_pool  = "/v1/regions/%s/networking/address-pools/%s"
  prefix_length = 28
}`, accRegion, accAddressPool)},
		{name: "security-group", collection: "/networking/security-groups", config: `
resource "k0rdent_security_group" "it" {
  id           = "NAME"
  display_name = "NAME"
}`},
		{name: "peering", collection: "/peerings", parents: `
resource "k0rdent_kubernetes_cluster" "parent" {
  id = "NAME-c"
` + pool + fmt.Sprintf(`  node_pool = { %q = { node_count = 1 } }
}`, accWorkerPool), config: fmt.Sprintf(`
resource "k0rdent_vpc_peering" "it" {
  id           = "NAME"
  vpc          = "vpc-NAME-c"
  remote_vpc   = "/v1/regions/%s/projects/other/networking/vpcs/vpc-inference"
  display_name = "NAME"
  depends_on   = [k0rdent_kubernetes_cluster.parent]
}`, accRegion)},
		{name: "cluster", collection: "/clusters", config: `
resource "k0rdent_kubernetes_cluster" "it" {
  id = "NAME"
` + pool + fmt.Sprintf("  node_pool = { %q = { node_count = 1 } }\n}", accWorkerPool)},
		// Nothing on a group shows who made it, so the provider names it and
		// leaves the claim to the user.
		{name: "instance-group", collection: "/instance-groups", adopts: true, config: `
resource "k0rdent_instance_group" "it" {
  id = "NAME"
` + pool + fmt.Sprintf("  node_pool = { %q = { size = 1 } }\n}", accWorkerPool)},
		{name: "file-store", collection: "/storage/file-stores", config: `
resource "k0rdent_file_store" "it" {
  display_name = "NAME"
  share_type   = "general"
  capacity_gib = 1024
  consumers    = { "10.0.0.31" = { mount_path = "/mnt/datasets" } }
}`},
		{name: "project", collection: "/projects", config: fmt.Sprintf(`
resource "k0rdent_project" "it" {
  organization_id = %q
  region          = %q
  display_name    = "NAME"
}`, accOrg, accRegion)},
	}
}

const unreadNeighbor = `
resource "k0rdent_network" "beside" {
  id           = "NAME-beside"
  display_name = "NAME"
  evpn         = { service_type = "l3vpn", mtu = 9000 }
}
`

func newUnreadRun(t *testing.T, u *unreadCreate, kind unreadKind, name string) (c *cliRun, before, after string) {
	t.Helper()
	c, before, after = newBesideRun(t, kind, name)
	proxyClusterRequests(t, c, u.modify, u.intercept)
	return c, before, after
}

func newLateRun(t *testing.T, l *lateCreate, kind unreadKind, name string) (c *cliRun, config string) {
	t.Helper()
	c, _, config = newBesideRun(t, kind, name)
	proxyClusterRequests(t, c, nil, l.intercept)
	return c, config
}

// newBesideRun applies the network that has to stay untouched, and what the
// kind needs. after also has the object under test.
func newBesideRun(t *testing.T, kind unreadKind, name string) (c *cliRun, before, after string) {
	t.Helper()
	c = newCLIRun(t)
	c.addEnv(provider.EnvVar("POLL_INTERVAL"), "50ms")
	named := func(config string) string { return strings.ReplaceAll(config, "NAME", name) }
	before = named(unreadNeighbor + kind.parents)
	c.write(before)
	c.must("apply", "-auto-approve")
	return c, before, before + named(kind.config)
}

func requireOneCreate(t *testing.T, u *unreadCreate, hidden int) string {
	t.Helper()
	statuses, path, hid := u.seen()
	if len(statuses) != 1 || statuses[0] != http.StatusCreated || hid < hidden {
		t.Errorf("creates answered %v with %d hidden reads, want one 201 and at least %d", statuses, hid, hidden)
	}
	return path
}

// A create the platform accepted is never sent again, whatever its answer
// looks like and however late the object shows up.
func TestAccCreate_UnreadableSuccessIsNotSentAgain(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it spoils a create's answer in front of the fake")
	for _, kind := range unreadKinds() {
		for how, spoil := range spoiledAnswers() {
			t.Run(kind.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				u := &unreadCreate{collection: kind.collection, spoil: spoil, hide: 4}
				name := dashed("unread", kind.name, how)
				c, _, config := newUnreadRun(t, u, kind, name)
				beside := projectAPIPath("/networking/networks/" + name + "-beside")
				besideUID := fakeUID(t, beside)
				c.write(config)
				out, code := c.runCode("apply", "-auto-approve")
				path := requireOneCreate(t, u, 4)
				uid := fakeUID(t, path)
				if kind.adopts {
					if code != 1 {
						t.Fatalf("apply exited %d, want 1:\n%s", code, out)
					}
					mustSay(t, "apply", out, "adopt_uid", uid)
					c.write(strings.Replace(config, "  id = \""+name+"\"\n", "  id = \""+name+"\"\n  adopt_uid = \""+uid+"\"\n", 1))
					c.step("follow the advice", 0, "0 destroyed", "apply", "-auto-approve")
					requireOneCreate(t, u, 4)
				} else if code != 0 {
					t.Fatalf("apply exited %d:\n%s", code, out)
				}
				if held := c.heldUID("k0rdent_" + kindType(kind) + ".it"); held != uid {
					t.Errorf("the row holds UID %q, want %q", held, uid)
				}
				c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
				if got := fakeUID(t, beside); got != besideUID {
					t.Errorf("the network beside it went from %s to %s", besideUID, got)
				}
				c.must("destroy", "-auto-approve")
				awaitFakeGone(t, path)
				requireNoManagedState(t, c)
			})
		}
	}
}

func kindType(kind unreadKind) string {
	switch kind.name {
	case "peering":
		return "vpc_peering"
	case "cluster":
		return "kubernetes_cluster"
	}
	return strings.ReplaceAll(kind.name, "-", "_")
}

// An object that stays out of sight past the window is reported, not created
// again. Applying again, as the message says, finds it once it shows up.
func TestAccCreate_UnseenSuccessIsReported(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it spoils a create's answer in front of the fake")
	kinds := unreadKinds()
	for how, spoil := range spoiledAnswers() {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			u := &unreadCreate{collection: kinds[0].collection, spoil: spoil, hide: 1 << 20}
			name := dashed("unseen", how)
			c, _, config := newUnreadRun(t, u, kinds[0], name)
			config = strings.Replace(config, " \"it\" {\n",
				" \"it\" {\n  create_token = \""+name+"-token\"\n  timeouts {\n    create = \"5s\"\n  }\n", 1)
			c.write(config)
			says := "The provider did not send another create."
			if how == "dropped" {
				says = "so the provider didn't send it again."
			}
			c.step("apply", 1, says, "apply", "-auto-approve")
			path := requireOneCreate(t, u, 2)
			uid := fakeUID(t, path)
			u.mu.Lock()
			u.hide = 0
			u.mu.Unlock()
			c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
			requireOneCreate(t, u, 2)
			if held := c.heldUID("k0rdent_network.it"); held != uid {
				t.Errorf("the row holds UID %q, want %q", held, uid)
			}
			c.must("destroy", "-auto-approve")
			awaitFakeGone(t, path)
		})
	}
}
