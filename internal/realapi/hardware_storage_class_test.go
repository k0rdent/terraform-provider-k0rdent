//go:build unix

package realapi

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	standInProvisionerImage = "registry.example.com/test/local-path:v0.0.32"
	standInHelperImage      = "registry.example.com/test/helper:1.36.1"
)

type standInStorage struct {
	noDefault, neverReady       bool
	classLists, workloadCreates int
	requestedClass              string
	ready                       bool
	objects                     map[string]attrs
	createdKinds                []string
}

func (s *standInStorage) admitClaim(rw http.ResponseWriter, spec attrs) bool {
	s.requestedClass = text(spec["storageClassName"])
	if !s.noDefault && (s.requestedClass == "" || s.requestedClass == "standard") {
		spec["storageClassName"] = "standard"
		return true
	}
	if s.ready && s.objects[storageClassesPath+"/"+s.requestedClass] != nil {
		return true
	}
	writeObject(rw, http.StatusUnprocessableEntity, attrs{"apiVersion": "v1", "kind": "Status", "status": "Failure",
		"reason": "Invalid", "code": http.StatusUnprocessableEntity, "message": "the claim has no available StorageClass"})
	return false
}

func (w *workloadStandIn) serveStorage(rw http.ResponseWriter, r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/clusters/")
	_, api, hasPath := strings.Cut(rest, "/")
	if !ok || !hasPath {
		return false
	}
	api = "/" + api
	switch api {
	case storageClassesPath, "/api/v1/namespaces", "/apis/rbac.authorization.k8s.io/v1/clusterroles",
		"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings", "/api/v1/persistentvolumes":
	default:
		if !strings.Contains(api, "/"+storageInstallPrefix) {
			return false
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	s := &w.storage
	switch {
	case r.Method == http.MethodGet && api == "/api/v1/persistentvolumes":
		items := []attrs{}
		for _, claim := range w.claims {
			if spec := object(claim["spec"]); text(spec["volumeName"]) != "" {
				items = append(items, attrs{"spec": attrs{"storageClassName": spec["storageClassName"]}})
			}
		}
		writeObject(rw, http.StatusOK, attrs{"apiVersion": "v1", "kind": "PersistentVolumeList", "items": items})
	case r.Method == http.MethodGet && api == storageClassesPath:
		s.classLists++
		items := []attrs{{"metadata": attrs{"name": "other"}}}
		if !s.noDefault {
			items = append(items, attrs{"metadata": attrs{"name": "standard",
				"annotations": attrs{"storageclass.kubernetes.io/is-default-class": "true"}}})
		}
		writeObject(rw, http.StatusOK, attrs{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClassList", "items": items})
	case r.Method == http.MethodPost:
		s.create(w.t, rw, r, api)
	case s.objects[api] == nil:
		notFound(rw, path.Base(api))
	case r.Method == http.MethodDelete:
		if len(w.claims)+len(w.pods) != 0 {
			w.t.Error("the test provisioner was removed before its claim and pod")
		}
		s.remove(rw, api)
	case r.Method == http.MethodGet:
		item := s.objects[api]
		if item["kind"] == "Deployment" && !s.neverReady {
			s.ready = true
			item["status"] = attrs{"availableReplicas": 1, "observedGeneration": 1}
		}
		writeObject(rw, http.StatusOK, item)
	default:
		rw.WriteHeader(http.StatusMethodNotAllowed)
	}
	return true
}

func (s *standInStorage) create(t *testing.T, rw http.ResponseWriter, r *http.Request, api string) {
	t.Helper()
	var item attrs
	if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
		t.Errorf("read test provisioner resource: %v", err)
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	if s.classLists == 0 || !s.noDefault {
		t.Error("the test provisioner was installed without first finding that there was no default class")
	}
	meta := object(item["metadata"])
	name := text(meta["name"])
	meta["generation"] = 1
	kind := text(item["kind"])
	s.createdKinds = append(s.createdKinds, kind)
	switch kind {
	case "StorageClass":
		if item["reclaimPolicy"] != "Delete" || item["volumeBindingMode"] != "WaitForFirstConsumer" ||
			item["provisioner"] != "walkthrough.example.com/"+name || len(object(meta["annotations"])) != 0 {
			t.Errorf("unusable test class: %v", item)
		}
	case "Deployment":
		template := object(object(item["spec"])["template"])
		containers := array(object(template["spec"])["containers"])
		if len(containers) != 1 || object(containers[0])["image"] != standInProvisionerImage {
			t.Errorf("test provisioner image was not passed: %v", containers)
			break
		}
		command := stringList(object(containers[0])["command"])
		for _, flag := range []string{"--configmap-name", "--service-account-name"} {
			at := slices.Index(command, flag)
			if at < 0 || at+1 == len(command) || command[at+1] != name {
				t.Errorf("the provisioner needs %s %s: %v", flag, name, command)
			}
		}
	case "ConfigMap":
		if helper := text(object(item["data"])["helperPod.yaml"]); !strings.Contains(helper, standInHelperImage) {
			t.Errorf("test provisioner helper image was not passed: %s", helper)
		}
	}
	if s.objects == nil {
		s.objects = make(map[string]attrs)
	}
	s.objects[api+"/"+name] = item
	writeObject(rw, http.StatusCreated, item)
}

func (s *standInStorage) remove(rw http.ResponseWriter, api string) {
	item := s.objects[api]
	delete(s.objects, api)
	if item["kind"] == "Namespace" {
		for p := range s.objects {
			if strings.Contains(p, "/namespaces/"+path.Base(api)+"/") {
				delete(s.objects, p)
			}
		}
	}
	writeObject(rw, http.StatusOK, attrs{"apiVersion": "v1", "kind": "Status", "status": "Success"})
}

func checkTestStorageClass(t *testing.T, sc *scenario, noDefault, neverReady bool) {
	t.Helper()
	w := newWorkloadStandIn(t, sc, func(w *workloadStandIn) {
		w.storage.noDefault, w.storage.neverReady = noDefault, neverReady
	})
	cmd := exec.Command(filepath.Join(sc.work, "realapi"), "storage", "run")
	cmd.Dir = sc.repo
	cmd.Env = env(map[string]string{envVar("ENDPOINT"): sc.landURL, envVar("REGION"): "us-texas-1", envVar("PROJECT"): "demo",
		envVar("CLIENT_ID"): sc.secrets["FAKE_CLIENT_ID"], envVar("CLIENT_SECRET"): sc.secrets["FAKE_CLIENT_SECRET"],
		envVar("POLL_INTERVAL"): "1s", "LIVE_CONFIRM": sc.host, "LIVE_MINT_PACE": "0", "TF_VAR_cluster_type_id": sc.clusterType,
		storageProvisionerImage: standInProvisionerImage, storageHelperImage: standInHelperImage, storageProvisionerWait: "2"},
		envVar("API_KEY"), "LIVE_KEEP", "LIVE_CLUSTER", "LIVE_WORKERS", "TF_VAR_storage_class_name", HardwareSweepNames)
	out, err := cmd.CombinedOutput()
	dir := filepath.Join(sc.repo, ".live", "storage")
	results := filepath.Join(dir, "results.txt")
	if neverReady {
		if err == nil {
			t.Fatal("a run whose storage provisioner never became ready passed")
		}
		sc.has(filepath.Join(dir, "apply.txt"), ".*the test storage provisioner never became ready")
		sc.has(results, `(?m)^FAIL +apply `)
		sc.has(results, `(?m)^PASS +destroy +on cleanup`)
	} else {
		if err != nil {
			t.Fatalf("make live-storage against the stand-in: %v\n%s\n%s", err, readText(results), out)
		}
		for _, step := range []string{"apply", "bound", "replan", "reclaim", "destroy"} {
			sc.has(results, `(?m)^PASS +`+step+`( |$)`)
		}
		for _, address := range []string{resourceName("kubernetes_cluster") + ".storage", claimAddress, podAddress} {
			sc.has(filepath.Join(dir, "apply.txt"), regexp.QuoteMeta(address)+": Creation complete")
		}
		source := `standard \(platform default\)`
		if noDefault {
			source = `release-storage-.* \(test-installed node-local provisioner\)`
		}
		sc.has(results, `(?m)^PASS +bound +.* through class `+source)
	}
	w.serversStayedWithin(t, 2)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.held != 0 {
		t.Errorf("the storage run left %d servers", w.held)
	}
	if !noDefault {
		if w.storage.classLists == 0 || len(w.storage.createdKinds) != 0 || w.storage.requestedClass != "" {
			t.Errorf("the platform default was overridden or never checked: %+v", w.storage)
		}
		return
	}
	want := []string{"ClusterRole", "ClusterRoleBinding", "ConfigMap", "Deployment", "Namespace", "Role", "RoleBinding", "ServiceAccount", "StorageClass"}
	slices.Sort(w.storage.createdKinds)
	if !slices.Equal(w.storage.createdKinds, want) || len(w.storage.objects) != 0 {
		t.Errorf("the provisioner did not get fully installed and removed. Created %v, still have %v", w.storage.createdKinds, w.storage.objects)
	}
	if neverReady && w.storage.workloadCreates != 0 {
		t.Errorf("Terraform tried %d workload creates before the provisioner was ready", w.storage.workloadCreates)
	}
	if !neverReady && !strings.HasPrefix(w.storage.requestedClass, storageInstallPrefix) {
		t.Errorf("the claim did not explicitly request the test class: %q", w.storage.requestedClass)
	}
}
