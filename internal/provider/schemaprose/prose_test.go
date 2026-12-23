package schemaprose_test

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
)

func TestRenderTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		hardware   bool
	}{
		{"regular", "Each operation left out defaults", false},
		{"hardware", "By default, `create` and `delete` each wait up to `2h`. Every other operation defaults", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := schemaprose.Render("timeouts", schemaprose.Timeouts{
				Default: "20m", LongDefault: "2h", Env: "K0RDENT_OPERATION_TIMEOUT", Hardware: tc.hardware,
			})
			if err != nil {
				t.Fatal(err)
			}
			want := "How long each operation may take before it fails. " + tc.want +
				" to the provider's `operation_timeout`. That timeout is `20m` unless the provider block or `K0RDENT_OPERATION_TIMEOUT` sets it."
			if got != want {
				t.Errorf("timeout description = %q, want %q", got, want)
			}
		})
	}
}

func TestRenderReturnsAnErrorForInvalidTemplateData(t *testing.T) {
	got, err := schemaprose.Render("timeouts", struct{}{})
	if got != "" || err == nil || !strings.Contains(err.Error(), "Hardware") {
		t.Fatalf("Render with invalid timeout data = %q, %v", got, err)
	}
}
