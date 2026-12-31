package provider

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestFileStoreTakeoverOmissionAdvice(t *testing.T) {
	t.Parallel()
	consumers := func(grant map[string]any) map[string]any {
		return map[string]any{nameConsumers: map[string]any{"10.0.0.4": grant}}
	}
	had, want := consumers(map[string]any{nameMountPath: "/mnt/work"}), consumers(map[string]any{})
	w := foundAgain(t, ownership.FileStore, ownership.DerivedProof, had, want)
	out := w.apply()
	advice := strings.Join(out.applyErrs, "\n")
	containsAll(t, "apply error", advice, "Copy the current value", "terraform apply", "After the takeover succeeds", "terraform plan")
	if strings.Contains(advice, "terraform import") {
		t.Errorf("the error advises an import even when the address is already managed: %s", advice)
	}
	w.set(had)
	w.applies()
	w.holds(w.uid)
	w.set(want)
	w.applies()
	if w.sent() != "update" {
		t.Fatalf("clearing the mount path after takeover sent %q", w.sent())
	}
}
