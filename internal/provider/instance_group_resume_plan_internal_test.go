package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	groupResumePlanOriginal = "original description"
	groupResumePlanEdited   = "edited during recovery"
	groupResumePlanFreshURI = "https://api.example.invalid" + resumeBindingURI
)

type groupResumePlanCase struct {
	name      string
	attribute string
	initial   tftypes.Value
	final     tftypes.Value
	edit      bool
}

func TestInstanceGroupResumeFinalPlan(t *testing.T) {
	unknownText := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	unknownPermission := tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue)
	for _, tc := range []groupResumePlanCase{
		{"unknown description unchanged", nameDescription, unknownText, str(groupResumePlanOriginal), false},
		{"unknown description changed", nameDescription, unknownText, str(groupResumePlanEdited), true},
		{"known description edit", nameDescription, str(groupResumePlanEdited), str(groupResumePlanEdited), true},
		{"known display name edit", nameDisplayName, str(groupResumePlanEdited), str(groupResumePlanEdited), true},
		{"unknown permission denied", allowReplaceAttribute, unknownPermission, tftypes.NewValue(tftypes.Bool, false), false},
		{"unknown permission granted", allowReplaceAttribute, unknownPermission, tftypes.NewValue(tftypes.Bool, true), false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkGroupResumePlans(t, tc) })
	}
}

func checkGroupResumePlans(t *testing.T, tc groupResumePlanCase) {
	t.Helper()
	platform, run := groupResumePlanFixture(t, tc)
	first := interruptedGroupCreate(t, platform, run)
	uid := first.uid
	prior, private := run.read(first.state, first.private)
	checkPendingGroup(t, prior, private, uid, str(uid))
	groupResumePlanValue(t, prior, nameDescription, str(groupResumePlanOriginal))

	// Both plans start from the same refresh. Only the configuration resolves.
	initial := groupResumePlanPass(t, run, prior, private, tc.attribute, tc.initial)
	groupResumePlanBinding(t, initial, !tc.edit && tc.attribute == allowReplaceAttribute)
	final := groupResumePlanPass(t, run, prior, private, tc.attribute, tc.final)
	groupResumePlanBinding(t, final, !tc.edit)
	conforms(t, initial.state, final.state)
	if onlyResume(final.state, prior) == tc.edit {
		t.Fatal("the final plan classified the metadata change incorrectly")
	}

	platform.settle()
	got := run.apply(t.Context(), prior, final)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatalf("resume failed: %v", errs)
	}
	resumeBindingIdentity(t, got.state, got.private, uid)
	conforms(t, final.state, got.state)
	groupResumePlanCheckResult(t, tc, platform, got)
	refreshed, proof := run.read(got.state, got.private)
	resumeBindingIdentity(t, refreshed, proof, uid)
	if !refreshed.Equal(got.state) || r3Marker(t, proof) {
		t.Fatal("refresh changed the confirmed group or revived the unfinished create")
	}
	checkGroupConvergence(t, run, refreshed, proof)
}

func groupResumePlanPass(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte, name string, value tftypes.Value) protoPlan {
	t.Helper()
	run.config = withValues(t, run.config, map[string]tftypes.Value{name: value})
	plan := groupResumePlan(t, run, prior, private)
	groupResumePlanValue(t, plan.state, name, value)
	return plan
}

func groupResumePlan(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte) protoPlan {
	t.Helper()
	plan := run.plan(prior, private)
	if len(plan.replace) != 0 || recoveryValue(t, plan.state, nameState).IsKnown() {
		t.Fatal("expected an in-place wait with the final state unknown")
	}
	if !r3Marker(t, plan.private) || protocolPrivateUID(t, plan.private) != protocolPrivateUID(t, private) {
		t.Fatal("planning lost the unfinished create or its UID")
	}
	return plan
}

func groupResumePlanBinding(t *testing.T, plan protoPlan, known bool) {
	t.Helper()
	want := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	if known {
		want = str(resumeBindingURI)
	}
	groupResumePlanValue(t, plan.state, resumeBindingAttr, want)
}

func groupResumePlanValue(t *testing.T, state tftypes.Value, name string, want tftypes.Value) {
	t.Helper()
	if got := recoveryValue(t, state, name); !got.Equal(want) {
		t.Errorf("%s = %s, want %s", name, got, want)
	}
}

func groupResumePlanCheckResult(t *testing.T, tc groupResumePlanCase, platform *slowPlatform, got applied) {
	t.Helper()
	if r3Marker(t, got.private) || stateOf(t, got.state) != "active" {
		t.Fatal("the group didn't finish provisioning")
	}
	uri, patches := resumeBindingURI, 0
	if tc.edit {
		uri, patches = groupResumePlanFreshURI, 1
	}
	groupResumePlanValue(t, got.state, resumeBindingAttr, str(uri))
	groupResumePlanValue(t, got.state, tc.attribute, tc.final)
	if n := platform.sent(http.MethodPatch, ""); n != patches {
		t.Errorf("sent %d metadata updates, want %d", n, patches)
	}
	if platform.sent(http.MethodPost, "") != 1 || platform.sent(http.MethodDelete, "") != 0 {
		t.Error("resume repeated the create or deleted the group")
	}
}

func groupResumePlanFixture(t *testing.T, tc groupResumePlanCase) (*slowPlatform, *protocolRun) {
	t.Helper()
	const kind = "instance group"
	platform := hardwarePlatform(t, kind)
	platform.setField("clusterType", resumeBindingURI)
	platform.setField(nameDescription, groupResumePlanOriginal)
	upstream := platform.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			groupResumePlanPatch(t, platform, tc, r)
		}
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	// Only a read after the edit returns the new spelling of the same version.
	platform.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+platform.id) && platform.sent(http.MethodPatch, "") > 0 {
			body["clusterType"] = groupResumePlanFreshURI
		}
	})
	fixture := pendingKinds()[kind]
	set := fixture.plan(t, fixture.build(&Meta{}))
	set[nameDescription] = str(groupResumePlanOriginal)
	return platform, newProtocolRun(t, server.URL, instanceGroupResourceSuffix, set, nil)
}

func groupResumePlanPatch(t *testing.T, platform *slowPlatform, tc groupResumePlanCase, r *http.Request) {
	t.Helper()
	if !tc.edit || platformState(platform) != "active" || !strings.HasSuffix(r.URL.Path, "/"+platform.id) {
		t.Error("unexpected metadata update")
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read metadata update: %v", err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	field := nameDescription
	if tc.attribute == nameDisplayName {
		field = "displayName"
	}
	var patch map[string]any
	if json.Unmarshal(data, &patch) != nil || patch[field] != groupResumePlanEdited {
		t.Errorf("the update didn't send the planned %s", field)
		return
	}
	platform.setField(field, groupResumePlanEdited)
}
