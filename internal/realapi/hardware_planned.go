package realapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const plannedFile = "planned.json"

type plannedObject struct {
	Type    string            `json:"type"`
	Address string            `json:"address"`
	Name    string            `json:"name"`
	Parent  map[string]string `json:"parent"`
}

type createPlan struct {
	FormatVersion string `json:"format_version"`
	Changes       []struct {
		Mode, Type, Address string
		Change              struct {
			Actions []string
			After   map[string]any
		}
	} `json:"resource_changes"`
}

func (w walkthroughRun) apply(ctx context.Context, step, dir string) error {
	if err := w.recordPlanned(ctx, step, dir); err != nil {
		if errors.Is(err, errStopped) {
			w.runner.result("STOP", filepath.Base(w.runner.dir)+"/"+step, "interrupted before apply")
			return errStopped
		}
		w.runner.failStep(step, err)
		return err
	}
	return w.runner.step(ctx, step, dir, tfAction{operation: tfApply})
}

func (w walkthroughRun) recordPlanned(ctx context.Context, step, dir string) (err error) {
	quiet := *w.runner
	quiet.dir, quiet.results, quiet.heartbeat = filepath.Join(quiet.dir, step+"-planned"), "", 0
	if err = os.MkdirAll(quiet.dir, 0o700); err != nil {
		return err
	}
	const plan = "planned.tfplan"
	defer func() { err = errors.Join(err, removePlannedFile(filepath.Join(dir, plan))) }()
	if err = quiet.step(ctx, "plan", dir, tfAction{operation: tfPlan, file: plan}); err != nil {
		return err
	}
	raw, err := quiet.output(dir, tfAction{operation: tfShow, file: plan})
	if err != nil {
		return fail("could not read the plan before apply: %v. Log: %s", err, filepath.Join(quiet.dir, "plan.log"))
	}
	objects, err := plannedCreates(raw, w.pick.Region, w.pick.Project)
	if err != nil {
		return err
	}
	return addPlannedObjects(w.runner.dir, filepath.Base(dir), objects)
}

func plannedCreates(raw []byte, region, project string) ([]plannedObject, error) {
	var plan createPlan
	if err := json.Unmarshal(raw, &plan); err != nil || plan.FormatVersion == "" {
		return nil, errors.New("could not read Terraform's plan JSON before apply")
	}
	var objects []plannedObject
	for _, resource := range plan.Changes {
		if resource.Mode != "managed" || !slices.Contains(resource.Change.Actions, "create") {
			continue
		}
		parent := map[string]string{"region": region, "project": project}
		for _, key := range []string{"region", "project", "network", "vpc", "remote_vpc"} {
			if value := plannedString(resource.Change.After, key); value != "" {
				parent[key] = value
			}
		}
		name := cmp.Or(plannedString(resource.Change.After, "id"), plannedString(resource.Change.After, "create_token"))
		objects = append(objects, plannedObject{Type: resource.Type, Address: resource.Address, Name: name, Parent: parent})
	}
	return objects, nil
}

func plannedString(values map[string]any, key string) string {
	if value, ok := values[key].(string); ok {
		return value
	}
	return ""
}

func readPlannedObjects(dir string) (map[string][]plannedObject, error) {
	objects := map[string][]plannedObject{}
	raw, err := readTreeFile(dir, plannedFile)
	if errors.Is(err, os.ErrNotExist) {
		return objects, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &objects)
	}
	if err == nil && objects == nil {
		err = errors.New("want a map of example directories")
	}
	if err != nil {
		return nil, fail("could not read %s: %v", filepath.Join(dir, plannedFile), err)
	}
	for example := range objects {
		if example == "." || !filepath.IsLocal(example) || filepath.Base(example) != example {
			return nil, fail("invalid example directory in %s: %q", filepath.Join(dir, plannedFile), example)
		}
	}
	return objects, nil
}

func addPlannedObjects(dir, example string, add []plannedObject) error {
	objects, err := readPlannedObjects(dir)
	if err != nil {
		return err
	}
	for _, object := range add {
		if !slices.ContainsFunc(objects[example], func(old plannedObject) bool {
			return old.Address == object.Address && old.Type == object.Type && old.Name == object.Name && maps.Equal(old.Parent, object.Parent)
		}) {
			objects[example] = append(objects[example], object)
		}
	}
	if err := writePlannedObjects(dir, objects); err != nil {
		return fail("could not write %s: %v", filepath.Join(dir, plannedFile), err)
	}
	return nil
}

func writePlannedObjects(dir string, objects map[string][]plannedObject) error {
	f, err := os.CreateTemp(dir, "planned-*.json")
	if err != nil {
		return err
	}
	if err = errors.Join(json.NewEncoder(f).Encode(objects), f.Sync(), f.Close()); err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, plannedFile))
	}
	if err != nil {
		return errors.Join(err, removePlannedFile(f.Name()))
	}
	return nil
}

func removePlannedFile(path string) error {
	if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (hw *hwRun) reportPlannedLeftovers() error {
	if hw.r == nil {
		return nil
	}
	dir := filepath.Join(hw.dir, "real")
	planned, err := readPlannedObjects(dir)
	if err != nil {
		hw.r.result("FAIL", "left over real", err.Error())
		return err
	}
	var unread []string
	for _, example := range slices.Sorted(maps.Keys(planned)) {
		path := filepath.Join(dir, example)
		objects := planned[example]
		if len(objects) == 0 || !hw.r.lost[path] && stateReadable(path) {
			continue
		}
		label := "real/" + example
		hw.r.result("FAIL", "left over "+label, "state can't tell which exist: "+listPlannedObjects(objects))
		unread = append(unread, label)
	}
	if len(unread) > 0 {
		return fail("state can't tell which planned objects exist in %s", strings.Join(unread, ", "))
	}
	return nil
}

func listPlannedObjects(objects []plannedObject) string {
	var names []string
	for _, object := range objects {
		var parent []string
		for _, key := range slices.Sorted(maps.Keys(object.Parent)) {
			parent = append(parent, key+"="+object.Parent[key])
		}
		name := object.Name
		if name == "" {
			name = "unknown at " + object.Address
		}
		names = append(names, object.Type+" "+name+" ("+strings.Join(parent, ", ")+")")
	}
	return strings.Join(names, " | ")
}
