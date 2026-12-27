package provider

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestInstanceGroupSparseRefresh(t *testing.T) {
	for _, proof := range []string{"public", "private", "both"} {
		for _, reply := range []string{"matching", "missing", "changed"} {
			t.Run(proof+"/"+reply, func(t *testing.T) {
				checkSparseGroupRefresh(t, proof, reply)
			})
		}
	}
}

func checkSparseGroupRefresh(t *testing.T, proof, reply string) {
	t.Helper()
	p, run, state, _ := legacyFixture(t, "instance group", "match")
	t.Cleanup(func() { checkStoppedCreateWrites(t, p) })
	null := tftypes.NewValue(tftypes.String, nil)
	fields := map[string]tftypes.Value{"cluster_type": null, "cluster_type_resolved": null, "uid": str(identityHeld)}
	if proof == "private" {
		fields["uid"] = null
	}
	prior := withValues(t, state, fields)
	var private []byte
	if proof != "public" {
		private = legacyUID(t, identityHeld)
	}

	// Omit the binding on the refresh GET only. The fake fills in a default UID
	// before this hook, so deleting it here also exercises a real omission.
	var observed atomic.Bool
	p.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+p.id) {
			return
		}
		if body["uid"] != identityHeld {
			t.Error("fixture lost the original UID")
		}
		delete(body, "clusterType")
		switch reply {
		case "missing":
			delete(body, "uid")
		case "changed":
			body["uid"] = identityOther
		}
		observed.Store(true)
	})
	resp, err := run.ps.ReadResource(t.Context(), &tfprotov6.ReadResourceRequest{
		TypeName: run.typeName, CurrentState: run.dynamic(prior), Private: private,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !observed.Load() {
		t.Fatal("refresh never read the group")
	}
	checkSparseGroupResult(t, reply, prior, private, run.value(resp.NewState), resp)
}

func checkSparseGroupResult(t *testing.T, reply string, prior tftypes.Value, private []byte, got tftypes.Value, resp *tfprotov6.ReadResourceResponse) {
	t.Helper()
	ds := resp.Diagnostics
	text := protoDiagText(ds)
	if reply == "changed" {
		if !got.IsNull() || len(diagnosticErrors(ds)) != 0 || !warned(ds, identityHeld) || !warned(ds, identityOther) {
			t.Errorf("expected refresh to drop the group and warn about both UIDs, got %s", text)
		}
		return
	}
	errors := strings.ToLower(strings.Join(diagnosticErrors(ds), " "))
	if !strings.Contains(errors, "clustertype") && !strings.Contains(errors, "cluster type") && !strings.Contains(errors, "cluster_type") {
		t.Errorf("expected an error about the missing clusterType, got %s", text)
	}
	if !got.Equal(prior) {
		t.Error("refresh changed public state without a clusterType")
	}
	if !maps.Equal(sparseGroupPrivate(t, private), sparseGroupPrivate(t, resp.Private)) {
		t.Error("refresh changed private fields without a clusterType")
	}
}

// An empty private state can arrive as either no bytes or an empty object.
func sparseGroupPrivate(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	var fields map[string]string
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
	}
	return fields
}
