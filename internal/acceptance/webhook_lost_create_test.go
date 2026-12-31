package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

const webhookOwnSecret = `  secret_wo         = sha256("acc-lost-create")
  secret_wo_version = 1
`

// lostWebhook spoils the answer to the first create of the subscriptions of
// one test, and can put another run's create for the same endpoint beside it.
type lostWebhook struct {
	t       *testing.T
	url     string
	spoil   func(*http.Response) error
	foreign bool // another run creates the same subscription meanwhile
	unsent  bool // the first create never reaches the platform
	hidden  bool // the list never shows what this run's create made

	mu     sync.Mutex
	posts  int
	theirs string // the ID of the other run's subscription
}

func (l *lostWebhook) first(req *http.Request) bool {
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/notifications/webhooks") {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.posts++
	return l.posts == 1
}

func (l *lostWebhook) intercept(w http.ResponseWriter, req *http.Request) bool {
	if !l.first(req) {
		return false
	}
	if l.foreign {
		body := fmt.Sprintf(`{"url":%q,"event_types":["ai.k0rdent.compute.cluster.created"],"secret":%q}`, l.url, strings.Repeat("f", 32))
		if err := postFake("/v1/regions/global/notifications/webhooks", body); err != nil {
			l.t.Error(err)
		}
		l.mu.Lock()
		for id := range webhooksAt(l.t, l.url) {
			l.theirs = id
		}
		l.mu.Unlock()
	}
	if l.unsent {
		dropConnection(w)
		return true
	}
	req.Header.Set("X-Acc-Spoil", "1")
	return false
}

// hideOwn takes this run's subscription out of a list.
func (l *lostWebhook) hideOwn(resp *http.Response) error {
	var page map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rows, ok := page["subscriptions"].([]any)
	if !ok {
		return fmt.Errorf("the list holds %T", page["subscriptions"])
	}
	page["subscriptions"] = slices.DeleteFunc(rows, func(row any) bool {
		listed, ok := row.(map[string]any)
		return !ok || listed["url"] == l.url && listed["id"] != l.theirs
	})
	body, err := json.Marshal(page)
	if err != nil {
		return err
	}
	return spoilWith(string(body), int64(len(body)))(resp)
}

func (l *lostWebhook) modify(resp *http.Response) error {
	if l.hidden && resp.Request.Method == http.MethodGet && strings.HasSuffix(resp.Request.URL.Path, "/notifications/webhooks") {
		return l.hideOwn(resp)
	}
	if resp.Request.Header.Get("X-Acc-Spoil") == "" {
		return nil
	}
	if resp.StatusCode != http.StatusCreated {
		body, err := io.ReadAll(resp.Body)
		return fmt.Errorf("the fake answered %d: %s: %w", resp.StatusCode, body, err)
	}
	return l.spoil(resp)
}

func (l *lostWebhook) sent() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.posts
}

// webhooksAt returns the subscriptions the fake holds for an endpoint, by ID.
func webhooksAt(t *testing.T, url string) map[string]webhookRow {
	t.Helper()
	_, body, err := readFake("/v1/regions/global/notifications/webhooks")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Subscriptions []webhookRow `json:"subscriptions"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	rows := map[string]webhookRow{}
	for _, listed := range page.Subscriptions {
		if listed.URL != url {
			continue
		}
		row, err := readWebhookRow(listed.ID)
		if err != nil {
			t.Fatal(err)
		}
		rows[row.ID] = row
	}
	return rows
}

func newLostWebhookRun(t *testing.T, l *lostWebhook, name string) (c *cliRun, config string) {
	t.Helper()
	l.t, l.url = t, "https://hooks.example.com/"+name
	c = newCLIRun(t)
	c.destroyOnCleanup()
	c.write(besideWebhook(name))
	c.must("apply", "-auto-approve")
	proxyClusterRequests(t, c, l.modify, l.intercept)
	return c, besideWebhook(name) + webhookWithoutSecret(name, webhookOwnSecret)
}

func besideWebhook(name string) string {
	return strings.Replace(webhookWithoutSecret(name+"-beside", webhookOwnSecret), `"test"`, `"beside"`, 1)
}

func requireBesideWebhook(t *testing.T, name string, before map[string]webhookRow) {
	t.Helper()
	after := webhooksAt(t, "https://hooks.example.com/"+name+"-beside")
	if len(before) != 1 || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the subscription beside it was %v and is %v", before, after)
	}
}

// A subscription doesn't show who made it, so the only new match can be another
// run's. The error names it, and following it ends with one subscription.
func TestAccWebhook_LostCreateNamesTheNewSubscription(t *testing.T) {
	fakeOnly(t, "it spoils the platform's answers")
	t.Parallel()
	for how, spoil := range spoiledAnswers() {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			l := &lostWebhook{spoil: spoil}
			name := "lost-" + how
			c, config := newLostWebhookRun(t, l, name)
			beside := webhooksAt(t, l.url+"-beside")
			c.write(config)
			out, code := c.runCode("apply", "-auto-approve")
			line := adoptUIDLine.FindStringSubmatch(out)
			rows := webhooksAt(t, l.url)
			if code == 0 || line == nil || len(rows) != 1 {
				t.Fatalf("exit %d, line %v, subscriptions %v:\n%s", code, line, rows, out)
			}
			if _, ok := rows[line[1]]; !ok {
				t.Fatalf("the error names %s, and the platform has %v", line[1], rows)
			}
			c.write(besideWebhook(name) + webhookWithoutSecret(name, webhookOwnSecret+"  "+line[0]+"\n"))
			c.must("apply", "-auto-approve")
			c.must("plan", "-detailed-exitcode")
			if rows := webhooksAt(t, l.url); len(rows) != 1 || l.sent() != 1 {
				t.Errorf("%d creates were sent and %v is there", l.sent(), rows)
			}
			requireBesideWebhook(t, name, beside)
			c.must("destroy", "-auto-approve")
			if left := webhooksAt(t, l.url); len(left) != 0 {
				t.Errorf("destroy left %v", left)
			}
		})
	}
}

var adoptUIDLine = regexp.MustCompile(`adopt_uid = "([0-9a-f-]{36})"`)

// Another run creates the same subscription at the same moment. Whatever
// happened to this run's create, the other one keeps its secret and stays out
// of this state.
func TestAccWebhook_LostCreateLeavesAnotherRunsSubscription(t *testing.T) {
	fakeOnly(t, "it spoils the platform's answers")
	t.Parallel()
	for name, l := range map[string]*lostWebhook{
		"foreign-garbled": {spoil: spoiledAnswers()["garbled"], foreign: true},
		"foreign-dropped": {spoil: spoiledAnswers()["dropped"], foreign: true},
		"foreign-unsent":  {foreign: true, unsent: true},
		"foreign-only":    {spoil: spoiledAnswers()["garbled"], foreign: true, hidden: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, config := newLostWebhookRun(t, l, name)
			c.write(config)
			out, code := c.runCode("apply", "-auto-approve")
			if code == 0 || !strings.Contains(out, "A matching webhook subscription appeared during this create") {
				t.Errorf("exit %d:\n%s", code, out)
			}
			if rows := c.rowsAt(webhookType + ".test"); len(rows) != 0 {
				t.Errorf("state holds %v, and the other run's is %s", rows, l.theirs)
			}
			c.must("destroy", "-auto-approve")
			others := 0
			for _, row := range webhooksAt(t, l.url) {
				if row.SigningSecret == strings.Repeat("f", 32) && row.SecretVersion == 1 {
					others++
				}
				if err := deleteFakeWebhook(row.ID); err != nil {
					t.Error(err)
				}
			}
			if others != 1 {
				t.Error("the other run's subscription is gone or has another secret")
			}
		})
	}
}

func deleteFakeWebhook(id string) error {
	token, err := mintFakeToken()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodDelete, endpoint+webhookPath(map[string]string{"id": id}), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Two addresses create the same subscription in one apply, and the first
// answer is lost. The error names only the lost one, and following it gives each
// address its own.
func TestAccWebhook_LostCreateBesideItsTwin(t *testing.T) {
	fakeOnly(t, "it spoils the platform's answers")
	t.Parallel()
	l := &lostWebhook{spoil: spoiledAnswers()["garbled"]}
	const name = "lost-twin"
	c, _ := newLostWebhookRun(t, l, name)
	c.write(besideWebhook(name) + webhookWithoutSecret(name, "  count = 2\n"+webhookOwnSecret))
	out, code := c.runCode("apply", "-auto-approve")
	named := adoptUIDLine.FindAllStringSubmatch(out, -1)
	if code == 0 || len(named) != 1 {
		t.Fatalf("exit %d, and the error names %v, want one:\n%s", code, named, out)
	}
	lost := 0
	if strings.Contains(c.must("state", "list"), webhookType+".test[0]") {
		lost = 1
	}
	adopt := fmt.Sprintf("  adopt_uid = count.index == %d ? %q : null\n", lost, named[0][1])
	c.write(besideWebhook(name) + webhookWithoutSecret(name, "  count = 2\n"+webhookOwnSecret+adopt))
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	rows := webhooksAt(t, l.url)
	var ids []string
	for i := range 2 {
		shown := c.must("state", "show", "-no-color", fmt.Sprintf("%s.test[%d]", webhookType, i))
		id := regexp.MustCompile(`(?m)^\s+id\s+= "([^"]+)"`).FindStringSubmatch(shown)
		if id == nil {
			t.Fatalf("no ID in state:\n%s", shown)
		}
		ids = append(ids, id[1])
	}
	slices.Sort(ids)
	if len(rows) != 2 || l.sent() != 2 || len(slices.Compact(ids)) != 2 {
		t.Errorf("%d creates, subscriptions %v, state %v", l.sent(), rows, ids)
	}
	c.must("destroy", "-auto-approve")
	if left := webhooksAt(t, l.url); len(left) != 0 {
		t.Errorf("destroy left %v", left)
	}
}
