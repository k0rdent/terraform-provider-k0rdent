package provider

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAccWebhook_TakeoverExplainsDisabledSubscriptionCleanup(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	w := adoptableWebhook(t)
	w.cli = cli
	disableWebhookAfterTakeoverRotation(w)
	c := w.onTheCLI()
	done := c.apply(t.Context(), nil)
	if len(done.applyErrs) == 0 || done.row != nil || w.sent() != "rotate" {
		t.Fatalf("takeover reported %q %q and sent %q", done.planErrs, done.applyErrs, w.sent())
	}
	containsAll(t, "cleanup advice", strings.Join(done.applyErrs, "\n"), "temporary", "terraform import", w.uid, "terraform destroy -target")

	w.set(map[string]any{adoptUIDAttribute: nil, nameSecretWO: nil, "secret_wo_version": nil})
	c.configure()
	w.p.forget()
	address := ResourceName(w.kind.suffix) + ".it"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "import", "-input=false", address, w.uid)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "TF_REATTACH_PROVIDERS="+c.serve(ctx), "CHECKPOINT_DISABLE=1", "TF_IN_AUTOMATION=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("import the disabled subscription: %v\n%s", err, out)
	}
	errs, _, _ := c.run(t.Context(), "destroy", "-auto-approve", "-target="+address)
	if row, _ := c.rows(); len(errs) != 0 || row != nil || w.sent() != "delete" || len(w.liveObjects()) != 0 {
		t.Fatalf("targeted destroy reported %q and sent %q", errs, w.sent())
	}
}

func disableWebhookAfterTakeoverRotation(w *ownedWorld) {
	w.p.reshaped = map[string]func(map[string]any){w.kind.collection: func(page map[string]any) {
		for _, item := range recoveryArray(page["subscriptions"]) {
			row := recoveryObject(item)
			if row["id"] == w.uid && row["rotated_at"] != nil {
				row["is_active"] = false
				row["disabled_at"] = row["rotated_at"]
			}
		}
	}}
}
