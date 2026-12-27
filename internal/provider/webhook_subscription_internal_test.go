package provider

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const testSubscriptionID = "0f8fad5b-d9cb-469f-a165-70867728950e"

func num(n int64) tftypes.Value { return tftypes.NewValue(tftypes.Number, big.NewFloat(float64(n))) }

func TestWebhookRecoveryRequiresConfirmingDuplicateURLMatches(t *testing.T) {
	var resp datasource.SchemaResponse
	(&webhookSubscriptionsDataSource{}).Schema(context.Background(), datasource.SchemaRequest{}, &resp)
	doc := resp.Schema.MarkdownDescription
	for _, want := range []string{"created_at", "is_active", "event_types", "even if only one entry matches", "confirm", "URL alone"} {
		if !strings.Contains(doc, want) {
			t.Errorf("recovery description lacks %q: %s", want, doc)
		}
	}
}

func TestWebhookLostCreateRequiresConfirmingTheMatch(t *testing.T) {
	const endpoint = "https://hooks.example.test/x"
	const older = `{"id":"` + testSubscriptionID + `","url":"` + endpoint +
		`","created_at":"2026-10-10T00:00:00Z","is_active":true,"event_types":[]}`
	const newer = `{"id":"f9c3911d-4380-47a9-92da-763d1230552a","url":"` + endpoint +
		`","created_at":"2026-10-11T00:00:00Z","is_active":true,"event_types":["io.k0rdent.cluster.ready.v1"]}`

	for _, tc := range []struct {
		name  string
		after string
		count int
	}{
		{"only the older subscription is visible", older, 1},
		{"both subscriptions share the URL", older + "," + newer, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkWebhookLostCreateWarning(t, endpoint, older, tc.after, tc.count)
		})
	}
}

func checkWebhookLostCreateWarning(t *testing.T, endpoint, older, after string, count int) {
	t.Helper()
	ctx := context.Background()
	rows := older
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			rows = after
			writeRotatedSubscriptionList(t, w, false)
			return
		}
		if _, err := w.Write([]byte(`{"subscriptions":[` + rows + `]}`)); err != nil {
			t.Error(err)
		}
	}))
	meta := &Meta{Client: client}
	r := &webhookSubscriptionResource{meta: meta}
	raw, schema := testValue(t, r, map[string]tftypes.Value{"url": str(endpoint)})
	created := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema}}
	r.Create(ctx, resource.CreateRequest{
		Config: tfsdk.Config{Raw: raw, Schema: schema.Schema},
		Plan:   tfsdk.Plan{Raw: raw, Schema: schema.Schema},
	}, &created)
	if !created.Diagnostics.HasError() || !created.State.Raw.IsNull() {
		t.Fatal("the failed create must leave the subscription ID unknown")
	}

	source := &webhookSubscriptionsDataSource{meta: meta}
	var listSchema datasource.SchemaResponse
	source.Schema(ctx, datasource.SchemaRequest{}, &listSchema)
	listed := datasource.ReadResponse{State: tfsdk.State{Schema: listSchema.Schema}}
	data := webhookSubscriptionsModel{
		URL:           types.StringValue(endpoint),
		Subscriptions: types.ListNull(types.ObjectType{AttrTypes: webhookSubscriptionViewTypes()}),
	}
	if diags := listed.State.Set(ctx, &data); diags.HasError() {
		t.Fatal(diags)
	}
	source.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config(listed.State)}, &listed)
	listed.Diagnostics.Append(listed.State.Get(ctx, &data)...)
	if listed.Diagnostics.HasError() || len(data.Subscriptions.Elements()) != count {
		t.Fatalf("URL lookup found %d subscriptions, want %d: %s",
			len(data.Subscriptions.Elements()), count, diagText(listed.Diagnostics))
	}

	warning := diagText(created.Diagnostics.Warnings())
	for _, want := range []string{
		"k0rdent_webhook_subscriptions", "`url`", "created_at", "is_active", "event_types",
		"even if only one entry matches", "Import only an entry you can confirm",
	} {
		if !strings.Contains(warning, want) {
			t.Errorf("recovery warning must require confirmation using the lookup fields, got:\n%s", warning)
			break
		}
	}
}

// A rotation the platform accepted is in state even when the read after it
// fails. Otherwise state keeps the old secret_wo_version, and the next apply
// rotates again: a second new secret_version, and with the overlap on, the
// secret the receivers were on before the first rotation stops working.
//
// A 2xx whose body the client can't decode is a rotation all the same, and
// is recorded too, with secret_version null until a read fills it in. Kept at
// the old version, the next refresh would take the rotation for one made
// outside Terraform and plan another.
func TestARotationIsRecordedWhenTheReadAfterItFails(t *testing.T) {
	for _, tc := range []struct {
		name          string
		answer        string
		secretVersion int64 // 0 is null
	}{
		{"an answer it reads", `{"id":"` + testSubscriptionID + `","signing_secret":"s","secret_version":2,` +
			`"previous_secret_expires_at":"2026-10-12T00:00:00Z","rotated_at":"2026-10-11T00:00:00Z"}`, 2},
		{"an answer it can't decode", `{"id":"` + testSubscriptionID + `","secret_version":"two"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { rotationRecordedWhenReadFails(t, tc.answer, tc.secretVersion) })
	}
}

func rotationRecordedWhenReadFails(t *testing.T, answer string, secretVersion int64) {
	var rotations int
	listUp := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rotate"):
			rotations++
			if _, err := w.Write([]byte(answer)); err != nil {
				t.Error(err)
			}
		default:
			writeRotatedSubscriptionList(t, w, listUp)
		}
	}))
	defer server.Close()

	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	resp := rotateSubscription(t, r)

	checkRecordedRotation(t, rotations, resp, secretVersion)

	// The next refresh reads the rotation back as this provider's own.
	listUp = true
	read := resource.ReadResponse{State: resp.State}
	r.Read(context.Background(), resource.ReadRequest{State: resp.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatalf("Read: %v", read.Diagnostics.Errors())
	}
	for _, w := range read.Diagnostics.Warnings() {
		t.Errorf("the refresh after the rotation warned: %s", w.Summary())
	}
	var after webhookSubscriptionModel
	read.Diagnostics.Append(read.State.Get(context.Background(), &after)...)
	if after.SecretWOVersion.ValueInt64() != 2 || after.SecretVersion.ValueInt64() != 2 {
		t.Errorf("state after the refresh has secret_wo_version %v and secret_version %v, want 2 and 2",
			after.SecretWOVersion, after.SecretVersion)
	}
}

// rotateSubscription runs the Update that moves the test subscription from
// secret_wo_version 1 to 2, which is a rotation.
func rotateSubscription(t *testing.T, r *webhookSubscriptionResource) resource.UpdateResponse {
	t.Helper()
	return rotateSubscriptionWithSecret(t, r, strings.Repeat("n", 32))
}

func rotateSubscriptionWithSecret(t *testing.T, r *webhookSubscriptionResource, secret string) resource.UpdateResponse {
	t.Helper()
	prior, s := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(1), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version": num(1), "is_active": tftypes.NewValue(tftypes.Bool, true),
		"created_at": str("2026-10-10T00:00:00Z"),
	})
	planned, _ := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(2), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version":             tftypes.NewValue(tftypes.Number, tftypes.UnknownValue),
		"is_active":                  tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue),
		"rotated_at":                 tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
		"previous_secret_expires_at": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
		"created_at":                 str("2026-10-10T00:00:00Z"),
	})
	config, _ := testValue(t, r, map[string]tftypes.Value{
		"url": str("https://hooks.example.test/x"), "secret_wo_version": num(2),
		"secret_wo": str(secret),
	})
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: prior, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State:  tfsdk.State{Raw: prior, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: planned, Schema: s.Schema},
		Config: tfsdk.Config{Raw: config, Schema: s.Schema},
	}, &resp)
	return resp
}

func TestRotationIdentityMismatchRedactsTheRequestID(t *testing.T) {
	const requestID = "Bearer request-secret.token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", requestID)
		if _, err := w.Write([]byte(`{"id":"11111111-1111-1111-1111-111111111111","secret_version":2}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	resp := rotateSubscription(t, r)
	text := diagText(resp.Diagnostics)
	if !resp.Diagnostics.HasError() || !strings.Contains(text, "different subscription") {
		t.Fatalf("rotation diagnostics = %q", text)
	}
	if strings.Contains(text, "request-secret.token") || !strings.Contains(text, "Request id: Bearer [REDACTED]") {
		t.Fatalf("request id was not redacted: %q", text)
	}
}

func TestRotationIdentityMismatchRedactsConfiguredSecret(t *testing.T) {
	const requestID = "nnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnn"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", requestID)
		if _, err := w.Write([]byte(`{"id":"11111111-1111-1111-1111-111111111111","secret_version":2}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	resp := rotateSubscription(t, r)
	text := diagText(resp.Diagnostics)
	if !resp.Diagnostics.HasError() || !strings.Contains(text, "different subscription") {
		t.Fatalf("rotation diagnostics = %q", text)
	}
	if strings.Contains(text, requestID) || !strings.Contains(text, "Request id: [REDACTED]") {
		t.Fatalf("configured signing secret was not redacted: %q", text)
	}
}

func TestRotationIdentityMismatchUsesWholeDiagnosticRedaction(t *testing.T) {
	const fixedDetail = "The platform returned a reply for a different subscription. " +
		"Check the intended subscription before applying again."
	for _, tc := range []struct {
		name, secret, requestID, wantDetail string
	}{
		{name: "secret within request id", secret: webhookTestSecret, requestID: "rid-" + webhookTestSecret,
			wantDetail: fixedDetail + "\n\nRequest id: rid-[REDACTED]"},
		{name: "two copies of the secret", secret: webhookTestSecret, requestID: webhookTestSecret + "/" + webhookTestSecret,
			wantDetail: fixedDetail + "\n\nRequest id: [REDACTED]/[REDACTED]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", tc.requestID)
				if _, err := w.Write([]byte(`{"id":"11111111-1111-1111-1111-111111111111","secret_version":2}`)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
			resp := rotateSubscriptionWithSecret(t, r, tc.secret)
			if len(resp.Diagnostics) != 1 || !resp.Diagnostics.HasError() {
				t.Fatalf("rotation diagnostics = %q, want one error", diagText(resp.Diagnostics))
			}
			got := resp.Diagnostics[0]
			const wantSummary = "Could not rotate the webhook subscription's secret"
			if got.Summary() != wantSummary || got.Detail() != tc.wantDetail {
				t.Fatalf("rotation diagnostic = %q / %q, want %q / %q", got.Summary(), got.Detail(), wantSummary, tc.wantDetail)
			}
		})
	}
}

func writeRotatedSubscriptionList(t *testing.T, w http.ResponseWriter, up bool) {
	t.Helper()
	if up {
		if err := json.NewEncoder(w).Encode(map[string]any{"subscriptions": []any{map[string]any{
			"id": testSubscriptionID, "url": "https://hooks.example.test/x", "event_types": []string{},
			"secret_version": 2, "is_active": true, "created_at": "2026-10-10T00:00:00Z",
		}}}); err != nil {
			t.Error(err)
		}
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
	if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": 500, "message": "down", "requestId": "req-1",
	}}); err != nil {
		t.Error(err)
	}
}

// webhookServer answers a create with status, contentType and body, and the
// list with whatever subscriptions the create made, as the platform would
// have stored them.
func webhookServer(t *testing.T, status int, contentType, body string, made string) *httptest.Server {
	t.Helper()
	created := false
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			created = true
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			if _, err := w.Write([]byte(body)); err != nil {
				t.Error(err)
			}
		default:
			subs := []any{}
			if created {
				subs = append(subs, map[string]any{
					"id": made, "url": "https://hooks.example.test/x", "event_types": []string{},
					"secret_version": 1, "is_active": true, "created_at": "2026-10-11T00:00:00Z",
				})
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{"subscriptions": subs}); err != nil {
				t.Error(err)
			}
		}
	}))
}

// A create the platform accepted with an answer the client couldn't decode
// lands in state, by the id in the body when there is one and by the list
// otherwise, and the body is never quoted. Left out of state, the next apply
// would make a second subscription and deliver every event twice.
func TestACreateWithAnUnreadableAnswerIsRecorded(t *testing.T) {
	for name, c := range map[string]struct {
		status            int
		contentType, body string
	}{
		"a 200 carrying the answer": {http.StatusOK, "application/json",
			`{"id":"` + testSubscriptionID + `","signing_secret":"whsec_leaked_value","created_at":"2026-10-11T00:00:00Z"}`},
		"a 201 with no body to read": {http.StatusCreated, "text/plain", "whsec_leaked_value"},
		"a 201 with a field that doesn't parse": {http.StatusCreated, "application/json",
			`{"id":"` + testSubscriptionID + `","signing_secret":"whsec_leaked_value","created_at":"not a time"}`},
	} {
		t.Run(name, func(t *testing.T) {
			server := webhookServer(t, c.status, c.contentType, c.body, testSubscriptionID)
			defer server.Close()
			r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
			unknown := func(typ tftypes.Type) tftypes.Value { return tftypes.NewValue(typ, tftypes.UnknownValue) }
			planned, s := testValue(t, r, map[string]tftypes.Value{
				"id": unknown(tftypes.String), "url": str("https://hooks.example.test/x"),
				"secret_wo_version": num(1), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
				"secret_version": unknown(tftypes.Number), "is_active": unknown(tftypes.Bool),
				"created_at": unknown(tftypes.String), "rotated_at": unknown(tftypes.String),
				"previous_secret_expires_at": unknown(tftypes.String),
			})
			config, _ := testValue(t, r, map[string]tftypes.Value{
				"url": str("https://hooks.example.test/x"), "secret_wo_version": num(1),
				"secret_wo": str(strings.Repeat("n", 32)),
			})
			empty, _ := testValue(t, r, nil)
			resp := resource.CreateResponse{State: tfsdk.State{Raw: empty, Schema: s.Schema}}
			r.Create(context.Background(), resource.CreateRequest{
				Plan:   tfsdk.Plan{Raw: planned, Schema: s.Schema},
				Config: tfsdk.Config{Raw: config, Schema: s.Schema},
			}, &resp)

			for _, d := range resp.Diagnostics {
				if strings.Contains(d.Summary()+d.Detail(), "whsec_leaked_value") {
					t.Errorf("a diagnostic quotes the answer: %q", d.Detail())
				}
			}
			if resp.Diagnostics.HasError() {
				t.Fatalf("the create failed: %v", resp.Diagnostics)
			}
			var got webhookSubscriptionModel
			resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
			if got.ID.ValueString() != testSubscriptionID || got.SecretVersion.ValueInt64() != 1 {
				t.Errorf("state holds id %v and secret_version %v", got.ID, got.SecretVersion)
			}
		})
	}
}

// A rotation somebody made outside Terraform moves secret_version past what
// state last held. The refresh then forgets secret_wo_version, so the next
// plan rotates back to the configured secret instead of leaving receivers on
// one the configuration never had.
func TestARotationOutsideTerraformPlansARotationBack(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"subscriptions": []any{map[string]any{
			"id": testSubscriptionID, "url": "https://hooks.example.test/x", "event_types": []string{},
			"secret_version": 3, "is_active": true, "created_at": "2026-10-10T00:00:00Z",
			"rotated_at": "2026-10-11T00:00:00Z",
		}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	prior, s := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(2), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version": num(2), "is_active": tftypes.NewValue(tftypes.Bool, true),
		"created_at": str("2026-10-10T00:00:00Z"),
	})
	resp := resource.ReadResponse{State: tfsdk.State{Raw: prior, Schema: s.Schema}}
	r.Read(context.Background(), resource.ReadRequest{State: tfsdk.State{Raw: prior, Schema: s.Schema}}, &resp)
	var got webhookSubscriptionModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if !got.SecretWOVersion.IsNull() || got.SecretVersion.ValueInt64() != 3 {
		t.Errorf("after a rotation outside Terraform state has secret_wo_version %v and secret_version %v, "+
			"want null and 3", got.SecretWOVersion, got.SecretVersion)
	}
}

// Validation sees every variable as unknown, so it passes an unknown secret
// version. At plan, a version only the apply works out plans with no warning
// on a create and on an update, even with an overlap open, since the plan
// can't tell whether it rotates. With no `secret_wo` beside it, the plan
// refuses it.
func TestAnUnknownSecretVersionPlans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := &webhookSubscriptionResource{}
	configured := func(secret tftypes.Value) (tftypes.Value, resource.SchemaResponse) {
		return testValue(t, r, map[string]tftypes.Value{
			"url":               str("https://hooks.example.test/x"),
			"secret_wo":         secret,
			"secret_wo_version": tftypes.NewValue(tftypes.Number, tftypes.UnknownValue),
			"rotation_overlap":  tftypes.NewValue(tftypes.Bool, true),
		})
	}
	raw, s := configured(str(strings.Repeat("s", 40)))
	noSecret, _ := configured(tftypes.NewValue(tftypes.String, nil))
	config := tfsdk.Config{Raw: raw, Schema: s.Schema}

	var validated resource.ValidateConfigResponse
	for _, v := range r.ConfigValidators(ctx) {
		v.ValidateResource(ctx, resource.ValidateConfigRequest{Config: config}, &validated)
	}
	if v, ok := any(r).(resource.ResourceWithValidateConfig); ok {
		v.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: config}, &validated)
	}
	if validated.Diagnostics.HasError() {
		t.Errorf("validation refused a version from a variable: %v", validated.Diagnostics)
	}

	none := tftypes.NewValue(s.Schema.Type().TerraformType(ctx), nil)
	prior, _ := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(1), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"is_active":                  tftypes.NewValue(tftypes.Bool, true),
		"previous_secret_expires_at": str(time.Now().Add(time.Hour).UTC().Format(time.RFC3339)),
	})
	plan := func(raw, state tftypes.Value) diag.Diagnostics {
		planned := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}
		r.ModifyPlan(ctx, resource.ModifyPlanRequest{
			Config: tfsdk.Config{Raw: raw, Schema: s.Schema}, Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema},
			State: tfsdk.State{Raw: state, Schema: s.Schema},
		}, &planned)
		return planned.Diagnostics
	}
	for name, state := range map[string]tftypes.Value{"create": none, "update": prior} {
		if diags := plan(raw, state); len(diags) > 0 {
			t.Errorf("%s: the plan of a version only the apply knows said %v", name, diags)
		}
		diags := plan(noSecret, state)
		if errs := diags.Errors(); len(errs) != 1 || errs[0].Summary() != "secret_wo_version needs secret_wo" {
			t.Errorf("%s: with no secret_wo, the plan said %v, want the refusal", name, diags)
		}
	}
}

func TestWebhookLostDeleteThenFailureSaysSo(t *testing.T) {
	deletes := 0
	answers := []int{http.StatusBadGateway, http.StatusInternalServerError}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			status := answers[min(deletes, len(answers)-1)]
			deletes++
			writeTestError(t, w, status, "delete answer")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	client, err := k0rdent.New(server.URL, k0rdent.WithTransport(noWaitRetry(testTransport(t))))
	if err != nil {
		t.Fatal(err)
	}
	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	r.meta.Client = client
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
	})
	state := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: state}
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
	text := diagText(resp.Diagnostics)
	if deletes != 2 {
		t.Errorf("DELETEs = %d, want 2 with the lost-delete diagnostic:\n%s", deletes, text)
	}
	if got, want := lastDiagnosticParagraph(text), lostDeleteAdvice("webhook subscription"); got != want {
		t.Errorf("lost-delete advice = %q, want %q", got, want)
	}
}

func TestWebhookURLValidationNeverEchoesUserinfo(t *testing.T) {
	for _, tc := range []struct {
		raw, wantSummary string
	}{
		{raw: "ftp://alice:s3cr3t@example.com/hooks", wantSummary: "A URL with credentials in it"},
		{raw: "https://alice:s3cr3t@example.com/hooks%zz", wantSummary: "Not a URL"},
	} {
		req := validator.StringRequest{Path: path.Root("url"), ConfigValue: types.StringValue(tc.raw)}
		var resp validator.StringResponse
		webhookURL.ValidateString(context.Background(), req, &resp)
		if !resp.Diagnostics.HasError() {
			t.Fatalf("%q passed validation", tc.raw)
		}
		text := diagText(resp.Diagnostics)
		if !strings.Contains(text, tc.wantSummary) {
			t.Errorf("diagnostics = %q, want summary %q", text, tc.wantSummary)
		}
		for _, leaked := range []string{tc.raw, "alice", "s3cr3t"} {
			if strings.Contains(text, leaked) {
				t.Errorf("diagnostics quote %q: %s", leaked, text)
			}
		}
	}
}

// An event type outside the catalog's form is warned about, not refused: the
// subscription's filter declares no pattern of its own.
func TestAnEventTypeOutsideTheCatalogFormWarns(t *testing.T) {
	t.Parallel()
	set, _ := types.SetValueFrom(context.Background(), types.StringType, []string{"Cluster.Ready", "io.k0rdent.cluster.ready.v1"})
	var resp validator.SetResponse
	eventTypesInCatalogForm{}.ValidateSet(context.Background(), validator.SetRequest{Path: path.Root("event_types"), ConfigValue: set}, &resp)
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 1 {
		t.Errorf("want one warning and no error, got %v", resp.Diagnostics)
	}
}

// A second rotation while the first one's overlap is still open drops the
// secret parked by the first, which receivers may still be on.
func TestARotationInsideAnOpenOverlapIsNamed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	open := types.StringValue("2026-10-12T00:00:00Z")
	if _, ok := parkedSecretDropped(open, types.BoolValue(true), now); !ok {
		t.Error("a rotation inside an open overlap wasn't named")
	}
	for name, until := range map[string]types.String{
		"closed": types.StringValue("2026-10-11T00:00:00Z"), "none": types.StringNull(),
	} {
		if _, ok := parkedSecretDropped(until, types.BoolValue(true), now); ok {
			t.Errorf("an overlap that's %s was named", name)
		}
	}
}

// A 200 without `subscriptions` isn't the list. Reading it as an empty one
// would drop the subscription from state, and the next apply would create a
// second one. Only an answer that holds the list, empty or not, says it's gone.
func TestAListAnswerWithoutSubscriptionsKeepsTheSubscription(t *testing.T) {
	for _, c := range []struct {
		body string
		kept bool
	}{
		{`{}`, true},
		{`{"subscriptions": null}`, true},
		{`{"subscriptions": []}`, false},
	} {
		t.Run(c.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write([]byte(c.body)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
			prior, s := testValue(t, r, map[string]tftypes.Value{
				"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
				"secret_version": num(1), "is_active": tftypes.NewValue(tftypes.Bool, true),
				"created_at": str("2026-10-10T00:00:00Z"),
			})
			resp := resource.ReadResponse{State: tfsdk.State{Raw: prior, Schema: s.Schema}}
			r.Read(context.Background(), resource.ReadRequest{State: tfsdk.State{Raw: prior, Schema: s.Schema}}, &resp)
			if kept := !resp.State.Raw.IsNull(); kept != c.kept {
				t.Fatalf("after %s the subscription is in state: %v, want %v", c.body, kept, c.kept)
			}
			if c.kept && !resp.Diagnostics.HasError() {
				t.Errorf("after %s Read raised no error", c.body)
			}
		})
	}
}

// Both read-only forms and the resource say when the platform turned a
// subscription off, from the list row.
func TestDisabledAtIsReadFromTheList(t *testing.T) {
	t.Parallel()
	id := uuid.New()
	off := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	active := false
	row := k0rdent.WebhookSubscription{Id: &id, IsActive: &active, DisabledAt: &off}
	view, diags := webhookSubscriptionViewFrom(context.Background(), row)
	if diags.HasError() || view.DisabledAt.ValueString() != "2026-11-30T12:00:00Z" {
		t.Errorf("the data sources read disabled_at %v: %v", view.DisabledAt, diags)
	}
	state, diags := webhookSubscriptionStateFrom(context.Background(), row, webhookSubscriptionModel{})
	if diags.HasError() || state.DisabledAt.ValueString() != "2026-11-30T12:00:00Z" {
		t.Errorf("the resource reads disabled_at %v: %v", state.DisabledAt, diags)
	}
}

func checkRecordedRotation(t *testing.T, rotations int, resp resource.UpdateResponse, secretVersion int64) {
	t.Helper()
	if rotations != 1 {
		t.Fatalf("rotated %d times, want 1", rotations)
	}
	if !resp.Diagnostics.HasError() {
		t.Fatal("a failed read after the rotation reported no error")
	}
	var got webhookSubscriptionModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	wantVersion := types.Int64Value(secretVersion)
	if secretVersion == 0 {
		wantVersion = types.Int64Null()
	}
	if got.SecretWOVersion.ValueInt64() != 2 || !got.SecretVersion.Equal(wantVersion) {
		t.Errorf("state after the rotation has secret_wo_version %v and secret_version %v, want 2 and %v",
			got.SecretWOVersion, got.SecretVersion, wantVersion)
	}
	if !resp.State.Raw.IsFullyKnown() {
		t.Error("state after the rotation holds an unknown value")
	}

}

// createSubscription runs a Create of a subscription to hooks.example.test.
func createSubscription(t *testing.T, r *webhookSubscriptionResource) resource.CreateResponse {
	t.Helper()
	unknown := func(typ tftypes.Type) tftypes.Value { return tftypes.NewValue(typ, tftypes.UnknownValue) }
	planned, s := testValue(t, r, map[string]tftypes.Value{
		"id": unknown(tftypes.String), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(1), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version": unknown(tftypes.Number), "is_active": unknown(tftypes.Bool),
		"created_at": unknown(tftypes.String), "rotated_at": unknown(tftypes.String),
		"previous_secret_expires_at": unknown(tftypes.String),
	})
	config, _ := testValue(t, r, map[string]tftypes.Value{
		"url": str("https://hooks.example.test/x"), "secret_wo_version": num(1),
		"secret_wo": str(strings.Repeat("n", 32)),
	})
	empty, _ := testValue(t, r, nil)
	resp := resource.CreateResponse{State: tfsdk.State{Raw: empty, Schema: s.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(context.Background(), resource.CreateRequest{
		Plan:   tfsdk.Plan{Raw: planned, Schema: s.Schema},
		Config: tfsdk.Config{Raw: config, Schema: s.Schema},
	}, &resp)
	return resp
}

// A create the platform accepted is in state before the list is read back.
// When that read fails, the next apply still knows the subscription, and
// doesn't make a second one that would get every event delivered twice.
func pendingWebhookServer(t *testing.T, listed *bool, posts *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			if *listed {
				writeRotatedSubscriptionList(t, w, true)
			} else if err := json.NewEncoder(w).Encode(map[string]any{"subscriptions": []any{}}); err != nil {
				t.Error(err)
			}
			return
		}
		*posts++
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"id":"` + testSubscriptionID + `","signing_secret":"s","created_at":"2026-10-11T00:00:00Z"}`)); err != nil {
			t.Error(err)
		}
	}))
}

func TestAPendingCreateSurvivesEmptyRefreshes(t *testing.T) {
	listed := false
	posts := 0
	server := pendingWebhookServer(t, &listed, &posts)
	defer server.Close()
	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	created := createSubscription(t, r)
	if created.Diagnostics.HasError() {
		t.Fatalf("the accepted create was left tainted: %v", created.Diagnostics.Errors())
	}
	if created.Diagnostics.WarningsCount() != 1 {
		t.Fatalf("the pending create has %d warnings, want one", created.Diagnostics.WarningsCount())
	}
	pending, _ := webhookPendingCreateKey.get(context.Background(), created.Private)
	if pending != testSubscriptionID {
		t.Fatalf("pending create id = %q, want %s", pending, testSubscriptionID)
	}

	for refresh := 1; refresh <= 2; refresh++ {
		read := resource.ReadResponse{State: created.State, Private: created.Private}
		r.Read(context.Background(), resource.ReadRequest{State: created.State, Private: created.Private}, &read)
		if read.Diagnostics.HasError() {
			t.Fatalf("empty refresh %d: %v", refresh, read.Diagnostics.Errors())
		}
		if read.State.Raw.IsNull() {
			t.Fatalf("empty refresh %d removed the accepted subscription", refresh)
		}
		created.State, created.Private = read.State, read.Private
	}
	if created.State.Raw.IsNull() {
		createSubscription(t, r)
	}
	if posts != 1 {
		t.Fatalf("retry after empty refreshes sent %d POSTs, want 1", posts)
	}

	listed = true
	webhookListOf(r.meta).forget()
	observed := resource.ReadResponse{State: created.State, Private: created.Private}
	r.Read(context.Background(), resource.ReadRequest{State: created.State, Private: created.Private}, &observed)
	if observed.Diagnostics.HasError() || observed.State.Raw.IsNull() {
		t.Fatalf("observing the accepted subscription failed: %v", observed.Diagnostics)
	}
	listed = false
	webhookListOf(r.meta).forget()
	gone := resource.ReadResponse{State: observed.State, Private: observed.Private}
	r.Read(context.Background(), resource.ReadRequest{State: observed.State, Private: observed.Private}, &gone)
	if !gone.State.Raw.IsNull() {
		t.Error("an empty refresh after the subscription was observed still kept it in state")
	}
}

func TestWebhookPendingExpires(t *testing.T) {
	listed := false
	posts := 0
	server := pendingWebhookServer(t, &listed, &posts)
	t.Cleanup(server.Close)
	r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	webhookListOf(r.meta).now = func() time.Time { return now }
	created := createSubscription(t, r)
	if created.Diagnostics.HasError() || created.State.Raw.IsNull() || posts != 1 {
		t.Fatalf("create sent %d POSTs and returned diagnostics %v", posts, created.Diagnostics)
	}
	now = now.Add(2 * time.Minute)
	resp := resource.ReadResponse{State: created.State, Private: created.Private}
	r.Read(t.Context(), resource.ReadRequest{State: created.State, Private: created.Private}, &resp)
	if resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Fatalf("a fresh empty list after the visibility window must remove the subscription: %s", diagText(resp.Diagnostics))
	}
}

func TestACreateIsRecordedWhenTheReadAfterItFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			writeRotatedSubscriptionList(t, w, false)
			return
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"id":"` + testSubscriptionID + `","signing_secret":"s","created_at":"2026-10-11T00:00:00Z"}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	resp := createSubscription(t, &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)})
	if resp.Diagnostics.HasError() {
		t.Fatalf("a create whose read back missed was left tainted: %v", resp.Diagnostics.Errors())
	}
	var got webhookSubscriptionModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	if got.ID.ValueString() != testSubscriptionID {
		t.Errorf("state holds id %v after a create the platform accepted, want %s", got.ID, testSubscriptionID)
	}
}

// A create that ends in a server error or in no answer may have landed all the
// same, and there's no id to find it by. The error comes with advice to look
// for the subscription by its url before applying again.
func TestACreateThatMayHaveLandedSaysHowToFindIt(t *testing.T) {
	for name, answer := range map[string]func(*httptest.Server){
		"a 500":     func(*httptest.Server) {},
		"no answer": func(s *httptest.Server) { s.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeRotatedSubscriptionList(t, w, false)
			}))
			defer server.Close()
			r := &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)}
			answer(server)
			resp := createSubscription(t, r)
			for _, w := range resp.Diagnostics.Warnings() {
				if w.Summary() == "The subscription may have been created anyway" {
					return
				}
			}
			t.Errorf("no advice to look for the subscription before applying again: %v", resp.Diagnostics)
		})
	}
}

// The list taken before a create is what an undecodable answer is matched
// against, and it can fail. The id in the answer's own body is then the only
// way to know what was made, so it's read first and the create still lands.
func TestAnUnreadableAnswerNamesItsIDWhenTheListBeforeFailed(t *testing.T) {
	created := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			writeRotatedSubscriptionList(t, w, created)
			return
		}
		created = true
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"id":"` + testSubscriptionID + `","signing_secret":"s","created_at":"not a time"}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	resp := createSubscription(t, &webhookSubscriptionResource{meta: testClusterMeta(t, server.URL, time.Minute)})
	if resp.Diagnostics.HasError() {
		t.Fatalf("the create failed with its id in the answer: %v", resp.Diagnostics)
	}
}
