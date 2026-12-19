package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

// KubernetesEvents reads the core events used in the release failure record.
func KubernetesEvents(ctx context.Context, env []string, kubeContext string) ([]json.RawMessage, error) {
	// #nosec G204 -- Pin makes the selected kubectl path absolute and checks it is a regular file. The context occupies one --context=value argument and the events API path is fixed.
	cmd := exec.CommandContext(ctx, "kubectl", "--context="+kubeContext, "get", "--raw=/api/v1/events")
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Env = env
	cmd.WaitDelay = 100 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}
