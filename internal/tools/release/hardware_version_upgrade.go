package main

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const (
	notShown                       = "not shown: "
	clusterTypeUpgradeNotShown     = notShown + realapi.HardwareVersionUpgradeOmitted
	clusterTypeUpgradeIncompatible = notShown + realapi.HardwareVersionUpgradeIncompatible
)

func loggedClusterTypeUpgrade(log io.ReadSeeker) (string, error) {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	var verdict, detail string
	var catalog upgradeCatalogEvidence
	for lines.Scan() {
		line := lines.Text()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[1] != "real/"+realapi.HardwareVersionUpgradeStep {
			if err := catalog.record(fields); err != nil {
				return "", err
			}
			continue
		}
		if verdict != "" {
			return "", fmt.Errorf("rest recorded two cluster type upgrade results")
		}
		detail = strings.Join(fields[2:], " ")
		verdict = clusterTypeUpgradeVerdict(fields[0], detail)
		if verdict == "" {
			return "", fmt.Errorf("rest did not prove the cluster type upgrade: %s", line)
		}
	}
	if err := lines.Err(); err != nil {
		return "", err
	}
	if verdict == "" {
		return "", fmt.Errorf("rest lacks a cluster type upgrade result")
	}
	if !upgradeMatchesCatalog(verdict, detail, catalog.versions) {
		return "", fmt.Errorf("rest's cluster type upgrade result %q conflicts with its available versions %v", detail, catalog.versions)
	}
	if catalog.walkthroughType != catalog.upgradeType {
		return "", fmt.Errorf("rest recorded cluster type %q in the walkthrough catalog and %q in the upgrade catalog", catalog.walkthroughType, catalog.upgradeType)
	}
	return verdict, nil
}

type upgradeCatalogEvidence struct {
	walkthroughType, upgradeType string
	versions                     []string
}

func (c *upgradeCatalogEvidence) record(fields []string) error {
	if fields[0] != "PASS" {
		return nil
	}
	switch fields[1] {
	case "real/" + realapi.HardwareCatalogProof:
		if c.walkthroughType != "" || len(fields) < 3 {
			return fmt.Errorf("rest recorded invalid walkthrough catalog evidence: %s", strings.Join(fields, " "))
		}
		c.walkthroughType = fields[2]
	case "real/" + realapi.HardwareVersionUpgradeCatalog:
		if c.upgradeType != "" || !validUpgradeCatalog(fields[2:]) {
			return fmt.Errorf("rest recorded invalid cluster type upgrade catalog evidence: %s", strings.Join(fields, " "))
		}
		c.upgradeType, c.versions = fields[2], fields[5:]
	}
	return nil
}

func clusterTypeUpgradeVerdict(status, detail string) string {
	if status == "PASS" && strings.Contains(detail, "one accepted provider upgrade request") &&
		strings.Contains(detail, "same cluster UID") && strings.Contains(detail, "Ready Node, empty plan") {
		return proofPassed
	}
	if status == "SKIP" {
		verdict := notShown + detail
		if clusterTypeUpgradeSkipped(verdict) {
			return verdict
		}
	}
	return ""
}

func validUpgradeCatalog(detail []string) bool {
	if len(detail) < 4 || detail[1] != "available" || detail[2] != "versions" {
		return false
	}
	seen := map[uuid.UUID]bool{}
	for _, version := range detail[3:] {
		id, err := uuid.Parse(version)
		if err != nil || id == uuid.Nil || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func upgradeMatchesCatalog(verdict, detail string, versions []string) bool {
	switch verdict {
	case clusterTypeUpgradeNotShown:
		return len(versions) == 1
	case clusterTypeUpgradeIncompatible:
		return len(versions) > 1
	}
	pair := strings.Fields(strings.SplitN(detail, ",", 2)[0])
	if len(pair) != 3 || pair[1] != "to" {
		return false
	}
	i := slices.Index(versions, pair[0])
	return i >= 0 && i+1 < len(versions) && versions[i+1] == pair[2]
}

func clusterTypeUpgradeSkipped(verdict string) bool {
	return verdict == clusterTypeUpgradeNotShown || verdict == clusterTypeUpgradeIncompatible
}

func (r releaseProofRow) verifyClusterTypeUpgrade() error {
	if r.ClusterTypeUpgrade == proofPassed || clusterTypeUpgradeSkipped(r.ClusterTypeUpgrade) {
		return nil
	}
	return fmt.Errorf("hardware receipt lacks a cluster type upgrade result for rest")
}

func (r releaseReceipt) clusterTypeUpgradeNotes() string {
	for _, row := range r.Steps {
		if row.Step == stepRest && clusterTypeUpgradeSkipped(row.ClusterTypeUpgrade) {
			return "## Cluster type version upgrade on hardware\n\n" +
				"The in-place cluster type version upgrade was not shown on hardware (" + strings.TrimPrefix(row.ClusterTypeUpgrade, notShown) + ").\n\n"
		}
	}
	return ""
}
