package realapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"
)

const (
	HardwarePeeringProof = fullEverything + "-peering-connectivity"
	peeringProbePods     = "/api/v1/namespaces/default/pods"
	peeringProbeName     = "release-peering-probe"
	peeringPodDeadline   = 600
	peeringProbeWait     = 11 * time.Minute
	probeImageVariable   = "TF_VAR_probe_image"
)

// This changes only the release run's disposable security group. The SSH
// listener requires the walkthrough's key and is never opened to public IPs.
func preparePeeringProbe(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const main = "main.tf"
	raw, err := root.ReadFile(main)
	if err != nil {
		return err
	}
	cfg := string(raw)
	const ingress = "  ingress_rules = flatten(["
	const egress = "  egress_rules = concat(local.egress_out, local.egress_replies)"
	const destination = `destination_prefix     = "0.0.0.0/0"
      source_port_range      = try(egress.value.source_port, null)`
	if strings.Count(cfg, ingress) != 1 || strings.Count(cfg, egress) != 1 || strings.Count(cfg, destination) != 1 {
		return errors.New("could not add private SSH traffic to the release run's security group")
	}
	cfg = strings.Replace(cfg, ingress, `  ingress_rules = concat(local.service_ingress_rules, [
    for cidr in local.release_peering_private : {
      name = "release SSH from ${cidr}"
      protocol = "tcp"
      port = "22"
      source = cidr
    }
  ])
  service_ingress_rules = flatten([`, 1)
	// RFC 1918 networks for the two sides of the SSH probe.
	privateNetworks := []netip.Prefix{
		netip.PrefixFrom(netip.AddrFrom4([4]byte{10}), 8),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 16}), 12),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168}), 16),
	}
	cfg = strings.Replace(cfg, egress, fmt.Sprintf(`  release_peering_private = [%q, %q, %q]
  egress_rules = concat(local.egress_out, local.egress_replies, [
    for cidr in local.release_peering_private : {
      name = "release SSH to ${cidr}"
      protocol = "tcp"
      port = "22"
      destination = cidr
    }
  ])`, privateNetworks[0], privateNetworks[1], privateNetworks[2]), 1)
	cfg = strings.Replace(cfg, destination,
		`destination_prefix     = try(egress.value.destination, "0.0.0.0/0")
      source_port_range      = try(egress.value.source_port, null)`, 1)
	return root.WriteFile(main, []byte(cfg), 0o600)
}

func (w walkthroughRun) provePeering(ctx context.Context, dir string, plan savedPlan) (string, error) {
	l := lateValues{plan: plan}
	cluster := text(l.current(resourceName(clusterAddress))["id"])
	hosts := array(l.current("data." + resourceName("instances.hosts[0]"))["instances"])
	target := privateHostAddress(hosts)
	if cluster == "" || !target.IsValid() {
		return "", errors.New("peering connectivity needs a cluster and a private IPv4 address on an instance group's Ethernet interface")
	}
	n := walkthroughNodes{dir: dir, runner: w.runner, pick: w.pick}
	if err := n.withConfig(ctx, cluster, func(config string) error {
		return runPeeringPod(ctx, config, target.String())
	}); err != nil {
		return "", err
	}
	return "an existing cluster node reached the instance group's private SSH port and read its banner", nil
}

func privateHostAddress(hosts []any) netip.Addr {
	for _, row := range hosts {
		for _, row := range array(object(row)["network_interfaces"]) {
			if iface := object(row); text(iface["type"]) == "ethernet" {
				for _, address := range stringList(iface["ip_addresses"]) {
					if ip, err := netip.ParseAddr(address); err == nil && ip.Is4() && ip.IsPrivate() {
						return ip
					}
				}
			}
		}
	}
	return netip.Addr{}
}

func peeringPod(target string) ([]byte, error) {
	const script = `while true; do
  banner=$(nc -w 4 "$1" 22 </dev/null | head -n 1)
  case "$banner" in SSH-*) exit 0 ;; esac
  sleep 2
done`
	return json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": map[string]string{"name": peeringProbeName},
		"spec": map[string]any{
			"hostNetwork": true, "restartPolicy": "Never", "activeDeadlineSeconds": peeringPodDeadline,
			"automountServiceAccountToken": false,
			"tolerations":                  []map[string]string{{"operator": "Exists"}},
			"containers": []map[string]any{{
				"name": "probe", "image": cmp.Or(os.Getenv(probeImageVariable), "busybox:1.36"),
				"command": []string{"sh", "-c", script, "ssh-probe", target},
			}},
		},
	})
}

func runPeeringPod(ctx context.Context, config, target string) (err error) {
	body, err := peeringPod(target)
	if err != nil {
		return err
	}
	path := peeringProbePods + "/" + peeringProbeName
	if _, createErr := workloadKubectl(ctx, config, "create", peeringProbePods, body); createErr != nil {
		return createErr
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		defer cancel()
		_, removed := workloadKubectl(cleanup, config, "delete", path, nil)
		err = errors.Join(err, removed)
	}()
	return awaitPeeringPod(ctx, config, path)
}

func awaitPeeringPod(ctx context.Context, config, path string) error {
	ctx, cancel := context.WithTimeout(ctx, peeringProbeWait)
	defer cancel()
	var blocker string
	var ran bool
	for {
		raw, err := workloadKubectl(ctx, config, "get", path, nil)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		var pod struct{ Status peeringPodStatus }
		if err := json.Unmarshal(raw, &pod); err != nil {
			return errors.New("the workload API returned an unreadable peering probe pod")
		}
		status := pod.Status
		ran = ran || status.probeStarted()
		if reason := status.startBlocker(); reason != "" || ran {
			blocker = reason
		}
		switch status.Phase {
		case "Succeeded":
			return nil
		case "Failed":
			if status.Reason == "DeadlineExceeded" || blocker != "" {
				return peeringProbeFailure(blocker, ran)
			}
			return errors.New("peering connectivity not proven. The probe pod failed before it read an SSH banner")
		}
		// Scheduling and pulls can recover. Keep polling while the pod has time to finish.
		if sleep(ctx, 2*time.Second) != nil {
			break
		}
	}
	return peeringProbeFailure(blocker, ran)
}

func peeringProbeFailure(blocker string, ran bool) error {
	if blocker == "" && ran {
		blocker = "The host did not return an SSH banner before the probe deadline"
	}
	return fail("peering connectivity not proven. %s", cmp.Or(blocker, "The probe pod did not finish"))
}

type peeringPodStatus struct {
	Phase, Reason     string
	Conditions        []struct{ Type, Status, Reason string }
	ContainerStatuses []struct {
		Name  string
		State struct {
			Waiting    *struct{ Reason string }
			Running    *struct{}
			Terminated *struct{ StartedAt string }
		}
	}
}

func (s peeringPodStatus) probeStarted() bool {
	if s.Phase == "Running" {
		return true
	}
	for _, c := range s.ContainerStatuses {
		if c.Name == "probe" && (c.State.Running != nil || c.State.Terminated != nil && c.State.Terminated.StartedAt != "") {
			return true
		}
	}
	return false
}

func (s peeringPodStatus) startBlocker() string {
	for _, c := range s.Conditions {
		if c.Type == "PodScheduled" && c.Status == "False" && c.Reason == "Unschedulable" {
			return "The probe pod could not be scheduled (Unschedulable)"
		}
	}
	for _, c := range s.ContainerStatuses {
		if c.Name != "probe" || c.State.Waiting == nil {
			continue
		}
		switch reason := c.State.Waiting.Reason; reason {
		case "ErrImagePull", "ImagePullBackOff", "ErrImageNeverPull", "InvalidImageName":
			return "The probe pod could not pull its image (" + reason + ")"
		}
	}
	return ""
}
