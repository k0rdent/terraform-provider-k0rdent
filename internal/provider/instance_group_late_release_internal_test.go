package provider

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestUnansweredRelease_CompetesWith(t *testing.T) {
	t.Parallel()
	late := unansweredRelease{Hosts: map[string]string{"a": "gpu", "b": "gpu"}}
	for name, tc := range map[string]struct {
		release releasedHosts
		want    bool
	}{
		"other hosts of the same pool": {releasedHosts{"c": {pool: "gpu"}}, true},
		"the same hosts":               {releasedHosts{"a": {pool: "gpu"}, "b": {pool: "gpu"}}, false},
		"one shared host":              {releasedHosts{"a": {pool: "gpu"}, "c": {pool: "gpu"}}, false},
		"another pool":                 {releasedHosts{"c": {pool: "cpu"}}, false},
	} {
		if got := late.competesWith(tc.release); got != tc.want {
			t.Errorf("%s: competes %t, want %t", name, got, tc.want)
		}
	}
}

func TestLoadUnansweredReleases_DropsOldOnes(t *testing.T) {
	t.Parallel()
	private := memPrivate{}
	now := time.Now()
	saved := []unansweredRelease{
		{Hosts: map[string]string{"old": "gpu"}, At: now.Add(-lateReleaseWindow - time.Second)},
		{Hosts: map[string]string{"new": "gpu"}, At: now.Add(-lateReleaseWindow + time.Minute)},
	}
	if diags := unansweredReleasesKey.set(t.Context(), private, saved); diags.HasError() {
		t.Fatal(diags)
	}
	got := loadUnansweredReleases(t.Context(), private)
	if len(got) != 1 || got[0].Hosts["new"] != "gpu" {
		t.Fatalf("got %v, want only the new release", got)
	}
}

func TestScaleUnanswered(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		code int
		err  error
		want bool
	}{
		"gateway timeout":       {code: http.StatusGatewayTimeout, want: true},
		"bad gateway":           {code: http.StatusBadGateway, want: true},
		"connection lost":       {err: errors.New("EOF"), want: true},
		"accepted":              {code: http.StatusOK},
		"conflict":              {code: http.StatusConflict},
		"not ready":             {code: http.StatusServiceUnavailable},
		"stopped before a send": {err: sendRefused{errors.New("the group changed")}},
		"group busy":            {err: sendRefused{errAdmissionBusy}},
		"no token":              {err: k0rdent.ErrTokenMint},
	} {
		var resp *http.Response
		if tc.err == nil {
			resp = &http.Response{StatusCode: tc.code}
		}
		if got := scaleUnanswered(resp, tc.err); got != tc.want {
			t.Errorf("%s: unanswered %t, want %t", name, got, tc.want)
		}
	}
}
