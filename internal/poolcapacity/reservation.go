package poolcapacity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const (
	SourceSetting     = "REAL_API_CAPACITY_SOURCE"
	QuotaPrometheus   = "quota-prometheus"
	OrgMachines       = "org-machines"
	MaxReleaseServers = 3
	machineAPI        = "nico.mirantis.com/v1alpha1"
	reservationLabel  = "k0rdent.io/org_pool"
	nodeBudgetSetting = "REAL_API_NODE_BUDGET"
)

// ErrReservationUnread marks a reading that failed or couldn't be used. It says
// nothing about the servers, and a later one can succeed. Any other error from
// ReadReservation is a wrong setting.
var ErrReservationUnread = errors.New("the reserved Machines are unknown")

// ReadReservation reads the one declared pool backed by the organization's
// reservation. The Kubernetes list is cluster-wide, with the default most
// recent read semantics. The reservation label is in spec, so filtering is local.
func ReadReservation(ctx context.Context, get func(string) string, env []string) (Pool, int64, error) {
	if get(SourceSetting) != OrgMachines {
		return Pool{}, 0, fmt.Errorf("set %s to %s or leave it unset", SourceSetting, OrgMachines)
	}
	org, kube := get("REAL_API_ORGANIZATION_ID"), get("REAL_API_KUBE_CONTEXT")
	if !poolLabel.MatchString(org) || kube == "" {
		return Pool{}, 0, errors.New("reserved capacity needs REAL_API_ORGANIZATION_ID and REAL_API_KUBE_CONTEXT")
	}
	ceiling, err := strconv.ParseInt(get(nodeBudgetSetting), 10, 64)
	if err != nil || ceiling < 2 || ceiling > MaxReleaseServers {
		return Pool{}, 0, fmt.Errorf("%s must be between 2 and %d for reserved capacity", nodeBudgetSetting, MaxReleaseServers)
	}
	pools, err := ParsePools(get("K0RDENT_REGION"), get("REAL_API_CAPACITY_POOLS"))
	if err != nil {
		return Pool{}, 0, err
	}
	if len(pools) != 1 {
		return Pool{}, 0, errors.New("reserved Machines require one capacity pool")
	}
	var total, free int64
	data, err := readMachines(ctx, kube, env)
	if err == nil {
		total, free, err = countReservation(data, org)
	}
	if err != nil {
		return Pool{}, 0, fmt.Errorf("%w: %w", ErrReservationUnread, err)
	}
	if total > ceiling {
		return Pool{}, 0, fmt.Errorf("the reservation has %d Machines, above %s=%d", total, nodeBudgetSetting, ceiling)
	}
	pool := pools[0]
	pool.Free = free
	return pool, total, nil
}

func readMachines(ctx context.Context, kube string, env []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	// #nosec G204 -- Pin checks the kubectl path. The context is a single flag and the API path is fixed.
	cmd := exec.CommandContext(ctx, "kubectl", "--context="+kube, "get", "--raw=/apis/"+machineAPI+"/machines")
	if err := execpath.Pin(cmd); err != nil {
		return nil, errors.New("read reserved Machines: kubectl is unavailable")
	}
	cmd.Env, cmd.WaitDelay = env, 100*time.Millisecond
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("could not read reserved Machines through kubectl; check the observation context and Machine list permission")
	}
	return data, nil
}

// machineOwner is all that's read of a Machine before its reservation is known.
// Other organizations' Machines are in the list too, in any state.
type machineOwner struct {
	Spec struct{ Labels map[string]*string }
}

type reservedMachine struct {
	Kind, APIVersion string
	Metadata         struct {
		Name              string
		DeletionTimestamp *time.Time
	}
	Spec struct {
		Phase          string
		InstanceTypeID json.RawMessage
		InstanceID     json.RawMessage
	}
}

// machineItems returns the entries in a complete Machine list. It errors if
// the response is invalid or includes a continuation token.
func machineItems(data []byte) ([]json.RawMessage, error) {
	var list struct {
		Kind, APIVersion string
		Metadata         struct {
			ResourceVersion string
			Continue        string
		}
		Items []json.RawMessage
	}
	if err := json.Unmarshal(data, &list); err != nil || list.Kind != "MachineList" || list.APIVersion != machineAPI ||
		list.Metadata.ResourceVersion == "" || list.Metadata.ResourceVersion == "0" || list.Metadata.Continue != "" || list.Items == nil {
		return nil, errors.New("unexpected reserved Machine list shape")
	}
	return list.Items, nil
}

func (m reservedMachine) wellFormed() bool {
	return m.Metadata.Name != "" && (m.Kind == "" || m.Kind == "Machine") && (m.APIVersion == "" || m.APIVersion == machineAPI) &&
		optionalMachineID(m.Spec.InstanceTypeID) && optionalMachineID(m.Spec.InstanceID)
}

func (m reservedMachine) free() bool {
	return m.Spec.Phase == "Ready" && m.Spec.InstanceTypeID == nil && m.Spec.InstanceID == nil && m.Metadata.DeletionTimestamp == nil
}

// countReservation counts the organization's Machines and how many are free.
// A Machine with an unrecognized phase can't count as free.
func countReservation(data []byte, org string) (int64, int64, error) {
	items, err := machineItems(data)
	if err != nil {
		return 0, 0, err
	}
	var total, free int64
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		var owner machineOwner
		if json.Unmarshal(item, &owner) != nil {
			return 0, 0, errors.New("unexpected Machine shape, so its reservation is unknown")
		}
		if label := owner.Spec.Labels[reservationLabel]; label == nil || *label != org {
			continue
		}
		var machine reservedMachine
		if json.Unmarshal(item, &machine) != nil || !machine.wellFormed() || seen[machine.Metadata.Name] {
			return 0, 0, errors.New("unexpected reserved Machine shape")
		}
		seen[machine.Metadata.Name] = true
		total++
		if machine.free() {
			free++
		}
	}
	if total == 0 {
		return 0, 0, errors.New("the organization has no Machines in its reservation")
	}
	return total, free, nil
}

func optionalMachineID(raw json.RawMessage) bool {
	// Unmarshal has already checked JSON syntax. Presence requires a string.
	return len(raw) == 0 || raw[0] == '"'
}
