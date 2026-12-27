package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// A tag write replaces the whole map, so the token isn't written over tags that
// moved since the read it was built from. The provider's own tags don't count.
func TestTheTokenWriteKeepsNewerTags(t *testing.T) {
	t.Parallel()
	sent := map[string]string{"team": "a", createTokenTag(): "new"}
	ctx := context.WithValue(t.Context(), clusterTokenPatchKey{}, sent)
	for name, tc := range map[string]struct {
		live  map[string]string
		stale bool
	}{
		"the same tags": {map[string]string{"team": "a", createTokenTag(): "old"}, false},
		"a changed tag": {map[string]string{"team": "b", createTokenTag(): "old"}, true},
		"an added tag":  {map[string]string{"team": "a", "cost": "1"}, true},
		"a removed tag": {map[string]string{createTokenTag(): "old"}, true},
	} {
		var live cluster.Observation
		live.Tags = tc.live
		if err := (&clusterUpdate{}).checkWriteBase(ctx, live); (err != nil) != tc.stale {
			t.Errorf("%s: got %v, want a refusal %t", name, err, tc.stale)
		}
	}
}

// Private data comes first, and the row stands in for it only with a UID.
func TestTheRowStandsInForLostPrivateData(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		record      createRecord
		uid, digest string
		want        createRecord
	}{
		"private data kept": {createRecord{UID: "u", TagDigest: "private"}, "row-u", "row", createRecord{UID: "u", TagDigest: "private"}},
		"private data lost": {createRecord{}, "row-u", "row", createRecord{UID: "row-u", TagDigest: "row"}},
		"no UID anywhere":   {createRecord{}, "", "row", createRecord{}},
		"no digest":         {createRecord{}, "row-u", "", createRecord{UID: "row-u"}},
	} {
		if got := tc.record.withRow(types.StringValue(tc.uid), types.StringValue(tc.digest)); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

// A live token counts as this update's only while its write can have landed.
func TestATokenWriteThatNeverLanded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sends, status int
		err           error
		want          bool
	}{
		"never sent":                   {0, 0, errMissingProof, true},
		"refused":                      {1, http.StatusForbidden, nil, true},
		"a version conflict":           {1, http.StatusConflict, nil, true},
		"refused after a resend":       {2, http.StatusForbidden, nil, false},
		"no answer":                    {1, 0, io.EOF, false},
		"refused, then a dropped body": {1, http.StatusForbidden, io.EOF, false},
		"a gateway error":              {1, http.StatusBadGateway, nil, false},
		"a server error":               {1, http.StatusInternalServerError, nil, false},
		"too many requests":            {1, http.StatusTooManyRequests, nil, false},
		"a request timeout":            {1, http.StatusRequestTimeout, nil, false},
		"an answer without a body":     {1, http.StatusOK, nil, false},
	} {
		var answer *http.Response
		if tc.status != 0 {
			answer = &http.Response{StatusCode: tc.status}
		}
		if got := neverLanded(tc.sends, answer, tc.err); got != tc.want {
			t.Errorf("%s: got %t, want %t", name, got, tc.want)
		}
	}
}

func TestTheWritePermitCountsSends(t *testing.T) {
	t.Parallel()
	type key struct{}
	var allow error
	ctx, sends := countSends(withPermit(t.Context(), func(ctx context.Context) error {
		if ctx.Value(key{}) != "write" {
			t.Error("the permit didn't get the write's own context")
		}
		return allow
	}))
	ctx = context.WithValue(ctx, key{}, "write")
	for _, refused := range []error{nil, errMissingProof, nil} {
		allow = refused
		if err := ownershipGate(ctx); !errors.Is(err, refused) {
			t.Errorf("the permit gave %v, want %v", err, refused)
		}
	}
	if *sends != 2 {
		t.Errorf("counted %d sends, want 2", *sends)
	}
}

// The first error says that the token wasn't changed, once, and keeps its
// attribute. A warning before it stays as it is.
func TestAnUnwrittenTokenIsNamedOnce(t *testing.T) {
	t.Parallel()
	var diags diag.Diagnostics
	diags.AddWarning("warning", "first")
	diags.AddAttributeError(path.Root(nameClusterType), "refused", "second")
	diags.AddError("another", "third")
	nameUnwrittenToken(diags)
	var advised []string
	for _, d := range diags {
		if strings.Contains(d.Detail(), unwrittenToken) {
			advised = append(advised, d.Summary())
		}
	}
	if !slices.Equal(advised, []string{"refused"}) {
		t.Errorf("%q name the token, want only the first error", advised)
	}
	if at, ok := diags[1].(diag.DiagnosticWithPath); !ok || !at.Path().Equal(path.Root(nameClusterType)) {
		t.Error("the error lost its attribute")
	}
}

// A cluster that starts going away during the update won't take the token from
// the next apply, so the error doesn't promise it.
func TestNoTokenAdviceForAClusterThatIsGoingAway(t *testing.T) {
	t.Parallel()
	for state, advised := range map[string]bool{settledState: true, stateDeleting: false, deletedState: false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "state": state})
		}))
		t.Cleanup(server.Close)
		r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
		u := &clusterUpdate{r: r, h: heldTestCluster(r, identityHeld), retag: true, token: "new", resp: &resource.UpdateResponse{}}
		u.resp.Diagnostics.AddError("refused", "first")
		u.adviseUnwrittenToken(t.Context())
		if got := strings.Contains(diagText(u.resp.Diagnostics), unwrittenToken); got != advised {
			t.Errorf("a cluster read %q: advice %t, want %t", state, got, advised)
		}
	}
}
