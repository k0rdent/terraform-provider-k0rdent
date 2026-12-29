package provider

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// later is a value that the configuration only knows at apply.
type later struct{ value any }

// configNow is the configuration as the running command knows it.
func (w *ownedWorld) configNow() map[string]any {
	out := maps.Clone(w.config)
	for name, v := range w.config {
		if l, ok := v.(later); ok {
			out[name] = any(tftypes.UnknownValue)
			if w.applying {
				out[name] = l.value
			}
		}
	}
	return out
}

// configOnTheCLI is the configuration for the CLI, and the resources that its
// later values come from. The output of one is unknown until the apply makes it.
func (w *ownedWorld) configOnTheCLI() (config, sources map[string]any) {
	w.t.Helper()
	config, sources = maps.Clone(w.config), map[string]any{"it": map[string]any{}}
	for name, v := range w.config {
		l, ok := v.(later)
		if !ok {
			continue
		}
		raw, err := json.Marshal(l.value)
		if err != nil {
			w.t.Fatal(err)
		}
		sources[name] = map[string]any{"input": string(raw)}
		config[name] = fmt.Sprintf("${jsondecode(%s.%s.output)}", bystander, name)
	}
	return config, sources
}

// giveDefaults configures the provider again, with the world's default tags.
func (w *ownedWorld) giveDefaults(run *protocolRun) {
	w.t.Helper()
	if w.defaults == nil {
		return
	}
	_, obj := providerSchema(w.t)
	config := configWith(w.t, obj, map[string]tftypes.Value{
		"endpoint": str(w.p.url), "region": str("test"), "project": str("test"), "poll_interval": str("5ms"),
		defaultTagsAttribute: tfValue(w.t, defaultTagsAttribute, tftypes.Map{ElementType: tftypes.String}, w.defaults),
	})
	sent, err := tfprotov6.NewDynamicValue(obj, config.Raw)
	if err != nil {
		w.t.Fatal(err)
	}
	run.configureWith(func() {
		w.t.Helper()
		resp, err := run.ps.ConfigureProvider(w.t.Context(), &tfprotov6.ConfigureProviderRequest{Config: &sent})
		if err != nil {
			w.t.Fatal(err)
		}
		if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
			w.t.Fatalf("configure: %q", errs)
		}
	})
}
