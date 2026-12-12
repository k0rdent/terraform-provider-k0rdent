package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

type webhookRequest func(method, path, bearer, body string) (int, map[string]any)
type webhookDeliveryRequest func(method, path, body string) (int, map[string]any)

func webhookRequests(t *testing.T, h http.Handler, expectsJSON func(*httptest.ResponseRecorder) bool) webhookRequest {
	t.Helper()
	return func(method, path, bearer, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "127.0.0.1:" + testPort
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := serve(h, req)
		out := map[string]any{}
		if expectsJSON(rec) {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
			}
		}
		return rec.Code, out
	}
}

// A subscription through the API and the store, the way the provider and the
// harness reach it: the secret is answered once and never listed, a rotation
// parks the old secret for the overlap unless told not to, and a delete is
// gone at once.
func TestWebhookSubscriptionLifecycle(t *testing.T) {
	h, secrets := guardedFake(t)
	send := webhookRequests(t, h, func(rec *httptest.ResponseRecorder) bool {
		return rec.Body.Len() > 0
	})
	const hooks = "/v1/regions/global/notifications/webhooks"
	first := strings.Repeat("a", 32)
	second := strings.Repeat("b", 32)

	for _, refused := range []string{
		`{"url":"ftp://hooks.example.test/x"}`,
		`{"url":"/relative"}`,
		`{"url":"https://hooks.example.test/x","secret":"short"}`,
	} {
		if code, _ := send(http.MethodPost, hooks, secrets.AccessToken, refused); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d, want 422", refused, code)
		}
	}

	code, created := send(http.MethodPost, hooks, secrets.AccessToken,
		`{"url":"https://hooks.example.test/x","event_types":["a.b.c","d.e.f"],"secret":"`+first+`"}`)
	if code != http.StatusCreated || created["signing_secret"] != first {
		t.Fatalf("create: %d %v", code, created)
	}
	id, ok := created["id"].(string)
	if !ok {
		t.Fatalf("create answered no id: %v", created)
	}

	checkWebhookVisibility(t, send, secrets, hooks, id, first)

	checkWebhookRotations(t, send, secrets, hooks, id, first, second)

	if deleted, _ := send(http.MethodDelete, hooks+"/"+id, secrets.AccessToken, ""); deleted != http.StatusNoContent {
		t.Fatalf("delete: %d", deleted)
	}
	code, gone := send(http.MethodDelete, hooks+"/"+id, secrets.AccessToken, "")
	if _, envelope := gone["error"]; code != http.StatusNotFound || !envelope {
		t.Errorf("a second delete: %d %v, want the service's 404", code, gone)
	}
	if code, _ := send(http.MethodGet, "/_harness/store"+hooks+"/"+id, secrets.OwnerToken, ""); code != http.StatusNotFound {
		t.Errorf("the store still has the deleted subscription: %d", code)
	}
}

// A marked subscription's delivery history, through the API: newest first,
// two to a page behind a cursor only that subscription takes, with the
// contract's refusals. Every delivery has a `next_attempt_at`, as the
// platform stores one. An id the caller's organization doesn't have is an
// empty page, and an unmarked subscription has no history.
func TestWebhookDeliveryHistory(t *testing.T) {
	h, secrets := guardedFake(t)
	send := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "127.0.0.1:" + testPort
		req.Header.Set("Authorization", "Bearer "+secrets.AccessToken)
		rec := serve(h, req)
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
		return rec.Code, out
	}
	const hooks = "/v1/regions/global/notifications/webhooks"
	create := func(url string) string {
		t.Helper()
		code, created := send(http.MethodPost, hooks, `{"url":"`+url+`"}`)
		id, ok := created["id"].(string)
		if code != http.StatusCreated || !ok {
			t.Fatalf("create %s: %d %v", url, code, created)
		}
		return id
	}
	marked := create("https://hooks.example.test/" + webhookDeliveryHistory)
	plain := create("https://hooks.example.test/plain")

	statuses, created := readWebhookDeliveries(t, send, hooks, marked)
	if want := "[queued failed failed delivered delivered]"; fmt.Sprint(statuses) != want {
		t.Errorf("statuses %v, want %s", statuses, want)
	}
	if !sort.IsSorted(sort.Reverse(sort.StringSlice(created))) {
		t.Errorf("not newest first: %v", created)
	}

	checkWebhookDeliveryQueries(t, send, hooks, marked, plain)
}

// A subscription the harness turns off reads as the platform's delivery worker
// leaves one: still listed, `is_active` false, `disabled_at` set, and the
// failure run that turned it off. Only the owner token can turn one off, a
// second disable keeps the first time, and a delete still works on it.
func TestWebhookDisabledByThePlatform(t *testing.T) {
	h, secrets := guardedFake(t)
	send := webhookRequests(t, h, func(rec *httptest.ResponseRecorder) bool {
		return rec.Body.Len() > 0 && strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json")
	})
	const hooks = "/v1/regions/global/notifications/webhooks"

	_, created := send(http.MethodPost, hooks, secrets.AccessToken, `{"url":"https://hooks.example.test/off"}`)
	id, ok := created["id"].(string)
	if !ok {
		t.Fatalf("create answered no id: %v", created)
	}
	disable := "/_harness/webhooks/" + id + "/disable"

	if row := listedWebhook(t, send, hooks, secrets.AccessToken, id); row["is_active"] != true || row["disabled_at"] != nil {
		t.Fatalf("a new subscription reads %v and %v, want on", row["is_active"], row["disabled_at"])
	}
	if code, _ := send(http.MethodPost, disable, secrets.AccessToken, ""); code != http.StatusUnauthorized {
		t.Errorf("the API's token turned a subscription off: %d", code)
	}
	if code, _ := send(http.MethodPost, disable, secrets.OwnerToken, ""); code != http.StatusNoContent {
		t.Fatalf("disable: %d", code)
	}
	checkWebhookDisableTime(t, send, secrets, hooks, id, disable)
	if code, _ := send(http.MethodPost, "/_harness/webhooks/0f8fad5b-d9cb-469f-a165-70867728950e/disable", secrets.OwnerToken, ""); code != http.StatusNotFound {
		t.Errorf("disabling a subscription that isn't there: %d", code)
	}
	if code, _ := send(http.MethodDelete, hooks+"/"+id, secrets.AccessToken, ""); code != http.StatusNoContent {
		t.Errorf("deleting a disabled subscription: %d", code)
	}
}

func checkWebhookVisibility(t *testing.T, send webhookRequest, secrets runSecrets, hooks, id, first string) {
	t.Helper()
	_, list := send(http.MethodGet, hooks, secrets.AccessToken, "")
	body, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), first) || !strings.Contains(string(body), id) {
		t.Errorf("the list carries the secret, or not the subscription: %s", body)
	}

	_, stored := send(http.MethodGet, "/_harness/store"+hooks+"/"+id, secrets.OwnerToken, "")
	if stored["signing_secret"] != first {
		t.Errorf("the store holds %v, want the configured secret", stored["signing_secret"])
	}
	if read, _ := send(http.MethodGet, hooks+"/"+id, secrets.AccessToken, ""); read == http.StatusOK {
		t.Error("the API answers a read of one subscription, which the contract has no operation for")
	}

}

func checkWebhookRotations(t *testing.T, send webhookRequest, secrets runSecrets, hooks, id, first, second string) {
	t.Helper()
	code, rotated := send(http.MethodPost, hooks+"/"+id+"/rotate", secrets.AccessToken, `{"secret":"`+second+`"}`)
	if code != http.StatusOK || rotated["secret_version"] != float64(2) || rotated["previous_secret_expires_at"] == nil {
		t.Fatalf("rotate: %d %v", code, rotated)
	}
	_, stored := send(http.MethodGet, "/_harness/store"+hooks+"/"+id, secrets.OwnerToken, "")
	if stored["signing_secret"] != second || stored["previous_secret"] != first {
		t.Errorf("after an overlapping rotation the store holds %v and %v", stored["signing_secret"], stored["previous_secret"])
	}

	code, rotated = send(http.MethodPost, hooks+"/"+id+"/rotate", secrets.AccessToken, `{"overlap":false}`)
	if code != http.StatusOK || rotated["previous_secret_expires_at"] != nil || rotated["signing_secret"] == second {
		t.Fatalf("cutover: %d %v", code, rotated)
	}
	_, stored = send(http.MethodGet, "/_harness/store"+hooks+"/"+id, secrets.OwnerToken, "")
	if stored["previous_secret"] != "" {
		t.Error("a cutover kept the previous secret")
	}
	// No body at all is the default rotation.
	if bare, _ := send(http.MethodPost, hooks+"/"+id+"/rotate", secrets.AccessToken, ""); bare != http.StatusOK {
		t.Errorf("a rotation with no body: %d", bare)
	}

}

func readWebhookDeliveries(t *testing.T, send webhookDeliveryRequest, hooks, marked string) (statuses, created []string) {
	t.Helper()
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("the history didn't end")
		}
		path := hooks + "/" + marked + "/deliveries?limit=50"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		code, page := send(http.MethodGet, path, "")
		rows, ok := page["deliveries"].([]any)
		if code != http.StatusOK || !ok || len(rows) > webhookDeliveryPage {
			t.Fatalf("%s: %d %v", path, code, page)
		}
		pageStatuses, pageTimes := readWebhookDeliveryRows(t, rows)
		statuses = append(statuses, pageStatuses...)
		created = append(created, pageTimes...)
		next, more := page["next_cursor"].(string)
		if !more {
			break
		}
		cursor = next
	}
	return statuses, created
}

func readWebhookDeliveryRows(t *testing.T, rows []any) (statuses, created []string) {
	t.Helper()
	for _, r := range rows {
		row, ok := r.(map[string]any)
		if !ok {
			t.Fatalf("a delivery that isn't an object: %v", r)
		}
		if row["next_attempt_at"] == nil {
			t.Errorf("a delivery with no next_attempt_at, which the platform always has: %v", row)
		}
		statuses = append(statuses, fmt.Sprint(row["status"]))
		created = append(created, fmt.Sprint(row["created_at"]))
	}
	return statuses, created
}

func checkWebhookDeliveryQueries(t *testing.T, send webhookDeliveryRequest, hooks, marked, plain string) {
	t.Helper()
	for _, empty := range []string{plain, "0f8fad5b-d9cb-469f-a165-70867728950e"} {
		code, page := send(http.MethodGet, hooks+"/"+empty+"/deliveries", "")
		if rows, ok := page["deliveries"].([]any); code != http.StatusOK || !ok || len(rows) != 0 {
			t.Errorf("%s: %d %v, want an empty page", empty, code, page)
		}
	}
	if code, page := send(http.MethodGet, hooks+"/"+marked+"/deliveries?cursor=", ""); code != http.StatusOK || page["next_cursor"] == nil {
		t.Errorf("an empty cursor: %d %v, want the first page", code, page)
	}
	for _, refused := range []string{
		"?limit=0", "?limit=201", "?limit=x", "?limit=1&limit=2",
		"?cursor=" + plain + ":2", "?cursor=nonsense", "?cursor=%zz&limit=1", "?limit=1;cursor=ignored",
	} {
		if code, _ := send(http.MethodGet, hooks+"/"+marked+"/deliveries"+refused, ""); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", refused, code)
		}
	}
	const invalidID = "0f8fad5b-d9cb-469f-a165-70867728950z"
	if code, _ := send(http.MethodGet, hooks+"/"+invalidID+"/deliveries", ""); code != http.StatusBadRequest {
		t.Errorf("non-UUID delivery history: %d, want 400", code)
	}
}

func listedWebhook(t *testing.T, send webhookRequest, hooks, bearer, id string) map[string]any {
	t.Helper()
	_, list := send(http.MethodGet, hooks, bearer, "")
	rows, ok := list["subscriptions"].([]any)
	if !ok {
		t.Fatalf("the list has no subscriptions: %v", list)
	}
	for _, row := range rows {
		if m, ok := row.(map[string]any); ok && m["id"] == id {
			return m
		}
	}
	t.Fatalf("subscription %s isn't listed: %v", id, list)
	return nil
}

func checkWebhookDisableTime(t *testing.T, send webhookRequest, secrets runSecrets, hooks, id, disable string) {
	t.Helper()
	row := listedWebhook(t, send, hooks, secrets.AccessToken, id)
	if row["is_active"] != false || row["disabled_at"] == nil {
		t.Fatalf("after the disable it reads %v and %v, want off with a time", row["is_active"], row["disabled_at"])
	}
	if row["consecutive_failures"] != float64(webhookDisableAfterFailures) || row["failing_since"] == nil {
		t.Errorf("after the disable the failure run reads %v since %v", row["consecutive_failures"], row["failing_since"])
	}
	first := row["disabled_at"]
	if code, _ := send(http.MethodPost, disable, secrets.OwnerToken, ""); code != http.StatusNoContent {
		t.Errorf("a second disable: %d", code)
	}
	if again := listedWebhook(t, send, hooks, secrets.AccessToken, id); again["disabled_at"] != first {
		t.Errorf("a second disable moved disabled_at from %v to %v", first, again["disabled_at"])
	}
}
