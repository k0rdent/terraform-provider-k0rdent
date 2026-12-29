package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// saysAdopt checks that recovery advice suggests `adopt_uid` when there's no
// row or token. Import uses different checks, so the advice omits it.
func saysAdopt(t *testing.T, text string, wants ...string) {
	t.Helper()
	containsAll(t, "the advice", text, append(wants, "adopt_uid")...)
	if strings.Contains(strings.ToLower(text), "import") {
		t.Errorf("the advice names an import where `adopt_uid` does it:\n%s", text)
	}
}

func answersCreateWith(t *testing.T, body map[string]any) func(http.ResponseWriter) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write(raw); err != nil {
			t.Errorf("answer the create: %v", err)
		}
	}
}

func TestAProjectCreateWithoutAUIDSaysHowToTakeItOver(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Project, ownership.NoRow, ownership.Absent, ownership.NoProof)
	w.p.lose = answersCreateWith(t, map[string]any{
		"id": w.id, "organizationId": ownedOrg, nameRegion: formalRegion, "status": "ACTIVE",
	})
	done := w.apply()
	if len(done.applyErrs) == 0 || done.row != nil {
		t.Fatalf("want an error and no row, got %q and %+v", done.applyErrs, done.row)
	}
	saysAdopt(t, strings.Join(done.applyErrs, "\n"), "Check whether project \"org-demo/"+w.id+"\" exists")

	// Verify that the recovery steps in the diagnostic succeed.
	w.set(map[string]any{adoptUIDAttribute: w.liveUID()})
	w.applies()
	w.settled()
}

func TestACreateThatNamesAnotherObjectSaysHowToTakeItOver(t *testing.T) {
	t.Parallel()
	c := convergingCreate{kind: "file store", key: createKey{id: "mine"}, importID: func(id string) string { return id }}
	for name, uid := range map[string]string{"with its UID": otherDeleteUID, "without a UID": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var diags diag.Diagnostics
			c.addNamedAnother(&diags, http.StatusCreated, "other", uid)
			wants := []string{`"mine"`, "set `id` to \"other\""}
			if uid != "" {
				wants = append(wants, adoptLine(uid))
			}
			saysAdopt(t, diagText(diags), wants...)
		})
	}
}

// The refresh that found the other cluster has dropped the row, so a destroy
// has nothing left to remove.
func TestAReusedNameSaysThatTheRowIsGone(t *testing.T) {
	t.Parallel()
	var diags diag.Diagnostics
	existing{kind: nameCluster, id: "mine", state: settledState, key: createKey{id: "mine"},
		live: createLookup{found: true, uid: otherDeleteUID}}.warnReusedID(&diags)
	text := diagText(diags)
	saysAdopt(t, text, "The refresh dropped the row", "`terraform destroy` has nothing to delete", adoptLine(otherDeleteUID))
	if strings.Contains(text, "removing the old row") {
		t.Errorf("the warning promises a removal that the refresh has already done:\n%s", text)
	}
}

func TestALostWebhookCreateSaysHowToTakeItOver(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Webhook, ownership.NoRow, ownership.Absent, ownership.NoProof)
	w.p.lose = func(answer http.ResponseWriter) { answer.WriteHeader(http.StatusBadGateway) }
	done := w.apply()
	if len(done.applyErrs) == 0 || done.row != nil {
		t.Fatalf("want an error and no row, got %q and %+v", done.applyErrs, done.row)
	}
	saysAdopt(t, strings.Join(done.applyWarn, "\n"), "created_at", "even if only one entry matches")

	w.set(map[string]any{adoptUIDAttribute: w.liveUID()})
	w.applies()
	w.settled()
}

// TestDescriptionsSendALostCreateToAdoptUID checks that descriptions and
// errors recommend the same recovery steps.
func TestDescriptionsSendALostCreateToAdoptUID(t *testing.T) {
	t.Parallel()
	var list datasource.SchemaResponse
	(&webhookSubscriptionsDataSource{}).Schema(t.Context(), datasource.SchemaRequest{}, &list)
	for name, text := range map[string]string{
		"instance group": schemaOf(t, &instanceGroupResource{}).MarkdownDescription,
		"webhook":        schemaOf(t, &webhookSubscriptionResource{}).MarkdownDescription,
		"webhook list":   list.Schema.MarkdownDescription,
	} {
		containsAll(t, "the description of the "+name, text, "`adopt_uid`")
		for _, old := range []string{"shows import instructions", "before importing", "import it by UUID", "Import only an entry"} {
			if strings.Contains(text, old) {
				t.Errorf("the description of the %s still says %q", name, old)
			}
		}
	}
}

// TestAStoppedTakeoverNamesTheProofItUsed checks that recovery advice for
// instance groups and webhooks omits `create_token`, which
// neither resource supports.
func TestAStoppedTakeoverNamesTheProofItUsed(t *testing.T) {
	t.Parallel()
	for _, k := range ruleKinds() {
		if k.proof != ownership.UIDProof {
			continue
		}
		t.Run(k.kind, func(t *testing.T) {
			t.Parallel()
			_, _, last := k.openTakeover(t).stopBefore(0)
			done, _, _ := k.openTakeover(t).stopBefore(last)
			containsAll(t, "the error", strings.Join(done.applyErrs, "\n"), "`adopt_uid`", "No state was recorded")
		})
	}
}

func TestARetryAfterATakeoverNamesBothProofs(t *testing.T) {
	t.Parallel()
	var retry, refused, deleted diag.Diagnostics
	warnClaimRetry(&retry)
	refuseClaimInput(&refused, instanceGroupKind, path.Root(nameClusterType), "It differs.")
	addDeletedElsewhere(instanceGroupKind, "mine", &deleted)
	for _, said := range []diag.Diagnostics{retry, refused, deleted} {
		containsAll(t, "the advice", diagText(said), "`adopt_uid`")
	}
}

// TestEveryAdoptErrorNamesTheObjectAndItsPlace checks that each error
// suggesting `adopt_uid` includes the object's ID and scope.
func TestEveryAdoptErrorNamesTheObjectAndItsPlace(t *testing.T) {
	t.Parallel()
	place := func(w *ownedWorld) string {
		switch w.cell.Kind.Name {
		case ownership.Project:
			return ownedOrg + "/" + w.id
		case ownership.VPCPeering:
			return formalRegion + "/cell-1/" + ownersVPC + "/" + w.id
		}
		return formalRegion + "/cell-1/" + w.id
	}
	unanswered := func(edit func(w *ownedWorld, body map[string]any)) func(t *testing.T, w *ownedWorld) coreRun {
		return func(t *testing.T, w *ownedWorld) coreRun {
			t.Helper()
			w.p.lose = func(answer http.ResponseWriter) {
				body := map[string]any{"id": w.id}
				edit(w, body)
				answersCreateWith(t, body)(answer)
				w.p.hide = func(path string) bool { return path == w.path() }
			}
			return w.apply()
		}
	}
	for name, run := range map[string]func(t *testing.T, w *ownedWorld) coreRun{
		"somebody else's object": func(_ *testing.T, w *ownedWorld) coreRun {
			w.p.first = func(path string, body map[string]any) { w.p.must(http.MethodPost, path, body) }
			return w.apply()
		},
		"an answer without a UID": unanswered(func(*ownedWorld, map[string]any) {}),
		"an answer without an ID": unanswered(func(_ *ownedWorld, body map[string]any) {
			body["id"], body["uid"] = "", otherDeleteUID
		}),
		"a takeover that stops": func(t *testing.T, w *ownedWorld) coreRun {
			t.Helper()
			w.applies()
			w.set(map[string]any{adoptUIDAttribute: w.liveUID()})
			_, _, last := w.stopBefore(0)
			done, _, _ := w.stopBefore(last)
			return done
		},
	} {
		for _, kind := range []string{ownership.InstanceGroup, ownership.FileStore, ownership.Project, ownership.VPCPeering} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				t.Parallel()
				w := start(t, kind, ownership.NoRow, ownership.Absent, ownership.NoProof)
				offered := 0
				for _, text := range run(t, w).applyErrs {
					if strings.Contains(text, "adopt_uid") {
						offered++
						containsAll(t, "the error", text, place(w))
					}
				}
				if offered == 0 && name == "somebody else's object" && kind != ownership.VPCPeering {
					t.Error("no error offers `adopt_uid`")
				}
			})
		}
	}
}

func TestAdoptErrorsOfAnUnprovenCreateNameItsPlace(t *testing.T) {
	t.Parallel()
	c := convergingCreate{kind: fileStoreKind, key: createKey{id: "mine"}, importID: func(id string) string { return "region/project/" + id }}
	s := &createSubmission{c: c}
	s.reportUnidentifiedReceipt(createLookup{}, "answered without a resource UID")
	errs := map[string]diag.Diagnostics{"an answer without a UID": s.diags}
	for name, add := range map[string]func(*diag.Diagnostics){
		"an ID that proves nothing": func(ds *diag.Diagnostics) { c.addUnprovable(ds, "answered 504 naming it as created") },
		"a wait without a read":     func(ds *diag.Diagnostics) { c.addUnseen(ds, errWaitTimeout) },
		"a stopped takeover":        func(ds *diag.Diagnostics) { stopTakeover(c, ds) },
	} {
		var ds diag.Diagnostics
		add(&ds)
		errs[name] = ds
	}
	for name, ds := range errs {
		containsAll(t, name, diagText(ds), "`adopt_uid`", `file store "region/project/mine"`)
	}
	var webhook diag.Diagnostics
	stopWebhookTakeover(otherDeleteUID, types.StringNull(), &webhook)
	containsAll(t, "a webhook", diagText(webhook), otherDeleteUID)
}
