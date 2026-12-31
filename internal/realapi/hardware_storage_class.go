package realapi

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"go.yaml.in/yaml/v3"
)

const (
	storageExampleMain      = "main.tf"
	storageClassesPath      = "/apis/storage.k8s.io/v1/storageclasses"
	storageNamespacesPath   = "/api/v1/namespaces"
	storageClassResult      = "hardware-storage-class.json"
	storageInstallFile      = "hardware-storage-install.json"
	storageProvisionerImage = "REAL_API_STORAGE_PROVISIONER_IMAGE"
	storageHelperImage      = "REAL_API_STORAGE_HELPER_IMAGE"
	storageProvisionerWait  = "REAL_API_STORAGE_PROVISIONER_WAIT"
)

// The gate lives in the hardware copy of the example. Terraform inputs are
// fixed before an apply, so the gate's result supplies the class only when
// storage_class_name was unset. Both workloads still use the kubeconfig
// provider handoff in the very apply that creates the cluster.
const storageClassGate = `
resource "terraform_data" "hardware_storage_class" {
  count            = var.storage_class_name == null ? 1 : 0
  input            = "${path.module}/hardware-storage-class.json"
  triggers_replace = k0rdent_kubernetes_cluster.storage.uid

  provisioner "local-exec" {
    command = "\"$REAL_API_STORAGE_EXECUTABLE\" storage hardware-class \"$STORAGE_REGION\" \"$STORAGE_PROJECT\" \"$STORAGE_CLUSTER\""
    environment = {
      STORAGE_REGION  = k0rdent_kubernetes_cluster.storage.region
      STORAGE_PROJECT = k0rdent_kubernetes_cluster.storage.project
      STORAGE_CLUSTER = k0rdent_kubernetes_cluster.storage.id
    }
  }
}
`

func (s *storage) prepareStorageExample() error {
	dir := filepath.Join(s.run, "example")
	if err := privateDir(dir); err != nil {
		return err
	}
	if err := requireNoState(dir); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, storageInstallFile)); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("there is an earlier test storage installation to clean up in %s", dir)
	}
	if err := os.Remove(filepath.Join(dir, storageClassResult)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := readTreeFile(s.dir, storageExampleMain)
	if err != nil {
		return err
	}
	config, err := hardwareStorageConfig(raw)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, storageExampleMain), config, 0o600); err != nil {
		return err
	}
	lock, err := readTreeFile(s.dir, terraformLockFile)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, terraformLockFile), lock, 0o600)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return err
	}
	s.executable, err = os.Executable()
	if err != nil {
		return err
	}
	s.dir = dir
	return nil
}

func hardwareStorageConfig(raw []byte) ([]byte, error) {
	config := string(raw)
	const class = "storage_class_name = var.storage_class_name"
	changed := errors.New("the storage example changed its claim or pod. Update the hardware storage setup")
	if strings.Count(config, class) != 1 {
		return nil, changed
	}
	config = strings.Replace(config, class, "storage_class_name = var.storage_class_name == null ? jsondecode(file(terraform_data.hardware_storage_class[0].output)) : var.storage_class_name", 1)
	file, diags := hclwrite.ParseConfig([]byte(config+storageClassGate), storageExampleMain, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}
	var pod *hclwrite.Block
	for _, block := range file.Body().Blocks() {
		if block.Type() == "resource" && slices.Equal(block.Labels(), []string{"kubernetes_pod_v1", "probe"}) {
			if pod != nil {
				return nil, changed
			}
			pod = block
		}
	}
	if pod == nil || pod.Body().GetAttribute("depends_on") != nil {
		return nil, changed
	}
	gate := hclwrite.TokensForTraversal(hcl.Traversal{
		hcl.TraverseRoot{Name: "terraform_data"},
		hcl.TraverseAttr{Name: "hardware_storage_class"},
	})
	pod.Body().SetAttributeRaw("depends_on", hclwrite.TokensForTuple([]hclwrite.Tokens{gate}))
	return file.Bytes(), nil
}

func storageClassSource(dir, bound string) (string, error) {
	raw, err := readTreeFile(dir, storageClassResult)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil // The caller chose the class.
	}
	if err != nil {
		return "", err
	}
	var selected *string
	if err := json.Unmarshal(raw, &selected); err != nil {
		return "", err
	}
	if selected == nil {
		return " (platform default)", nil
	}
	if bound != *selected {
		return "", fmt.Errorf("the claim bound through %q, but the test selected %q", bound, *selected)
	}
	return " (test-installed node-local provisioner)", nil
}

func prepareHardwareStorageClass(ctx context.Context, o *output, dir string, scope []string) error {
	if len(scope) != 3 {
		return errors.New("hardware storage setup needs the workload region, project and cluster")
	}
	cred, _, err := credential()
	if err != nil {
		return err
	}
	api, err := client(getenv("ENDPOINT"), cred)
	if err != nil {
		return err
	}
	install := storageInstall{Region: scope[0], Project: scope[1], Cluster: scope[2]}
	return withReclaimConfig(ctx, dir, api, install.Region, install.Project, install.Cluster, func(config string) error {
		class, err := install.selectClass(ctx, dir, config)
		if err != nil {
			return err
		}
		if err = writeStorageSetupFile(dir, storageClassResult, class); err != nil {
			return err
		}
		if class == nil {
			o.good("StorageClass: using the platform default")
		} else {
			o.good("StorageClass %s: installed by this test (node-local)", *class)
		}
		return nil
	})
}

func writeStorageSetupFile(dir, name string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), body, 0o600)
}

func hasDefaultStorageClass(ctx context.Context, config string) (bool, error) {
	raw, err := storageKubectl(ctx, config, "get", storageClassesPath, nil)
	if err != nil {
		return false, err
	}
	var classes struct {
		Kind  string
		Items []struct {
			Metadata struct{ Annotations map[string]string }
		}
	}
	if json.Unmarshal(raw, &classes) != nil || classes.Kind != "StorageClassList" {
		return false, errors.New("the workload API returned an unexpected StorageClass list")
	}
	for _, class := range classes.Items {
		a := class.Metadata.Annotations
		if a["storageclass.kubernetes.io/is-default-class"] == "true" || a["storageclass.beta.kubernetes.io/is-default-class"] == "true" {
			return true, nil
		}
	}
	return false, nil
}

type storageInstall struct {
	Name, Region, Project, Cluster string
}

const storageInstallPrefix = "release-storage-"

func (i storageInstall) selectClass(ctx context.Context, dir, config string) (_ *string, err error) {
	found, err := hasDefaultStorageClass(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("look up the workload cluster's default StorageClass: %w", err)
	}
	if found {
		return nil, nil // Kubernetes sets its own default on an unqualified claim.
	}
	wait, err := seconds(storageProvisionerWait, 180)
	if err != nil {
		return nil, err
	}
	i.Name = storageInstallPrefix + uuid.NewString()
	if err = writeStorageSetupFile(dir, storageInstallFile, i); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, i.remove(ctx, dir, config))
		}
	}()
	if err = i.create(ctx, config); err != nil {
		return nil, err
	}
	if err = i.waitReady(ctx, config, wait); err != nil {
		return nil, err
	}
	return &i.Name, nil
}

//go:embed hardware_storage_provisioner.yaml
var storageManifest string

var errStorageObjectGone = errors.New("workload storage object is gone")

func storageKubectl(ctx context.Context, config, verb, path string, body []byte) ([]byte, error) {
	return workloadKubectlWithErrors(ctx, config, verb, path, body, func(stderr []byte) error {
		message := strings.TrimSpace(string(stderr))
		switch {
		case strings.HasPrefix(message, "Error from server (NotFound):"):
			return errStorageObjectGone
		case strings.Contains(strings.ToLower(message), "forbidden"):
			return errors.New("the workload API refused access. Check the workload kubeconfig's permissions to manage storage")
		default:
			return workloadCommandError(verb, stderr)
		}
	})
}

func (i storageInstall) deploysPath() string {
	return "/apis/apps/v1/namespaces/" + i.Name + "/deployments"
}

func (i storageInstall) create(ctx context.Context, config string) error {
	ns := storageNamespacesPath + "/" + i.Name
	routes := map[string]string{
		"Namespace":          storageNamespacesPath,
		"ServiceAccount":     ns + "/serviceaccounts",
		"ConfigMap":          ns + "/configmaps",
		"Role":               "/apis/rbac.authorization.k8s.io/v1/namespaces/" + i.Name + "/roles",
		"RoleBinding":        "/apis/rbac.authorization.k8s.io/v1/namespaces/" + i.Name + "/rolebindings",
		"ClusterRole":        "/apis/rbac.authorization.k8s.io/v1/clusterroles",
		"ClusterRoleBinding": "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings",
		"Deployment":         i.deploysPath(),
		"StorageClass":       storageClassesPath,
	}
	// The ConfigMap includes helper Pod YAML, so quote the image for both
	// levels. JSON strings are also YAML scalars.
	provisioner := cmp.Or(os.Getenv(storageProvisionerImage), "rancher/local-path-provisioner:v0.0.32")
	helper := cmp.Or(os.Getenv(storageHelperImage), "busybox:1.36.1")
	manifest := strings.NewReplacer("PROVISIONER_IMAGE", fmt.Sprintf("%q", provisioner), "HELPER_IMAGE", fmt.Sprintf("%q", helper), "INSTALL_NAME", i.Name).Replace(storageManifest)
	for doc := range strings.SplitSeq(manifest, "\n---\n") {
		var resource map[string]any
		if err := yaml.Unmarshal([]byte(doc), &resource); err != nil {
			return fmt.Errorf("read the local-path provisioner manifest: %w", err)
		}
		kind := text(resource["kind"])
		path := routes[kind]
		if path == "" {
			return fmt.Errorf("unexpected local-path provisioner resource %q", kind)
		}
		body, err := json.Marshal(resource)
		if err != nil {
			return err
		}
		if _, err = storageKubectl(ctx, config, "create", path, body); err != nil {
			return fmt.Errorf("install the test storage provisioner (%s): %w", kind, err)
		}
	}
	return nil
}

func (i storageInstall) waitReady(ctx context.Context, config string, wait time.Duration) error {
	deadline, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	path := i.deploysPath() + "/" + i.Name
	for deadline.Err() == nil {
		raw, err := storageKubectl(deadline, config, "get", path, nil)
		if err != nil && deadline.Err() == nil {
			return fmt.Errorf("check the test storage provisioner's readiness: %w", err)
		}
		if err != nil {
			break
		}
		var rollout struct {
			Metadata struct{ Generation int64 }
			Status   struct{ ObservedGeneration, AvailableReplicas int64 }
		}
		if err = json.Unmarshal(raw, &rollout); err != nil {
			return fmt.Errorf("read the test storage provisioner's Deployment: %w", err)
		}
		if rollout.Status.AvailableReplicas > 0 && rollout.Status.ObservedGeneration >= rollout.Metadata.Generation {
			return nil
		}
		if sleep(deadline, 2*time.Second) != nil {
			break
		}
	}
	return fmt.Errorf("the test storage provisioner never became ready within %s. Check its Deployment, image pull and scheduling", wait)
}

func (s *storage) removeHardwareStorage(ctx context.Context, log io.Writer) error {
	raw, err := readTreeFile(s.dir, storageInstallFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var install storageInstall
	if err = json.Unmarshal(raw, &install); err != nil {
		return err
	}
	suffix, named := strings.CutPrefix(install.Name, storageInstallPrefix)
	if !named || uuid.Validate(suffix) != nil {
		return errors.New("the test storage install record has an invalid name")
	}

	// A failed create can leave a claim in state. Give Terraform a chance
	// to delete it while the provisioner still runs.
	var claimErr error
	if len(s.storageAddresses()) != 0 {
		action := claimDestroyAction()
		action.vars = s.vars
		if code := s.tf(log, action); code != 0 {
			claimErr = fmt.Errorf("deleting the claim and pod before removing the provisioner exited %d", code)
		}
	}
	api, err := s.creates.api()
	if err == nil {
		cleanup := context.WithoutCancel(ctx)
		err = withReclaimConfig(cleanup, s.run, api, install.Region, install.Project, install.Cluster, func(config string) error {
			reclaimErr := install.waitVolumesGone(cleanup, config)
			return errors.Join(reclaimErr, install.remove(cleanup, s.dir, config))
		})
	}
	return errors.Join(claimErr, err)
}

func (i storageInstall) waitVolumesGone(ctx context.Context, config string) error {
	wait, err := seconds("REAL_API_STORAGE_RECLAIM_WAIT", 300)
	if err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		raw, err := storageKubectl(deadline, config, "get", strings.TrimSuffix(reclaimVolumePath, "/"), nil)
		if err != nil {
			return fmt.Errorf("check for test storage volumes before removing the provisioner: %w", err)
		}
		var list struct {
			Kind  string
			Items []struct {
				Spec struct{ StorageClassName string }
			}
		}
		if json.Unmarshal(raw, &list) != nil || list.Kind != "PersistentVolumeList" {
			return errors.New("the workload API returned an unexpected list of persistent volumes")
		}
		left := false
		for _, volume := range list.Items {
			if volume.Spec.StorageClassName == i.Name {
				left = true
				break
			}
		}
		if !left {
			return nil
		}
		if sleep(deadline, 2*time.Second) != nil {
			return fmt.Errorf("persistent volumes for %s remain before removing the test provisioner: %w", i.Name, deadline.Err())
		}
	}
}

func (i storageInstall) remove(ctx context.Context, dir, config string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	ns := storageNamespacesPath + "/" + i.Name
	var removeErr error
	for _, path := range []string{
		storageClassesPath + "/" + i.Name,
		ns,
		"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/" + i.Name,
		"/apis/rbac.authorization.k8s.io/v1/clusterroles/" + i.Name,
	} {
		if _, err := storageKubectl(cleanup, config, "delete", path, nil); err != nil && !errors.Is(err, errStorageObjectGone) {
			removeErr = errors.Join(removeErr, fmt.Errorf("delete test storage resource %s: %w", path, err))
		}
	}
	if removeErr != nil {
		return removeErr
	}
	for {
		_, err := storageKubectl(cleanup, config, "get", ns, nil)
		if errors.Is(err, errStorageObjectGone) {
			return os.Remove(filepath.Join(dir, storageInstallFile))
		}
		if err != nil {
			return fmt.Errorf("confirm the test storage namespace is gone: %w", err)
		}
		if err = sleep(cleanup, 2*time.Second); err != nil {
			return fmt.Errorf("the test storage namespace is still terminating: %w", err)
		}
	}
}
