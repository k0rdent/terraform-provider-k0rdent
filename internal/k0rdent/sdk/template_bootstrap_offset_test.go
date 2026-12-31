package sdk_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestClusterTemplateReportsK0sConfigOffsetInResponse(t *testing.T) {
	t.Parallel()
	for _, value := range []string{`"wrong shape"`, `42`, `true`, `[1]`} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			prefix := `{"id":"legacy","k8s":{"controlPlane":{"bootstrapConfig":{"k0sConfig": `
			body := prefix + value + `}}}}`
			client := legacyTemplateClient(t, body)
			_, err := client.GetClusterType(t.Context(), "r", "legacy")
			got, ok := errors.AsType[*k0rdent.ResponseDecodeError](err)
			end := len(value)
			if strings.HasPrefix(value, "[") {
				end = 1
			}
			want := k0rdent.ResponseDecodeError{
				Kind: k0rdent.DecodeJSONType, ExpectedKind: reflect.Struct, Offset: int64(len(prefix) + end),
			}
			if !ok || *got != want {
				t.Fatalf("read error = %v, want %v", err, &want)
			}
		})
	}
}
