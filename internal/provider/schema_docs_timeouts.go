package provider

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemawalk"
)

func timeoutProse(hardware bool) schemaprose.Timeouts {
	return schemaprose.Timeouts{
		Default:              schemaprose.ShortDuration(DefaultOperationTimeout),
		LongDefault:          schemaprose.ShortDuration(DefaultLongOperationTimeout),
		ClusterUpdateDefault: schemaprose.ShortDuration(DefaultClusterUpdateTimeout),
		CreateOverrun:        schemaprose.ShortDuration(wholeWindowLimit(DefaultProvisionalFailureWindow)),
		Env:                  EnvVar(envOperationTimeout),
		Hardware:             hardware,
	}
}

func timeoutBlock(blocks reflect.Value) reflect.Value {
	if !blocks.IsValid() {
		return reflect.Value{}
	}
	return schemawalk.Concrete(blocks.MapIndex(reflect.ValueOf(nameTimeouts)))
}

func describeTimeouts(blocks reflect.Value, render func(string, any) string) {
	block := timeoutBlock(blocks)
	if !block.IsValid() {
		return
	}
	hardware, hasHardwareTimeouts := block.Interface().(hardwareTimeoutBlock)
	if hasHardwareTimeouts {
		block = reflect.ValueOf(hardware.Block)
	}
	attrs := block.FieldByName("Attributes")
	for it := attrs.MapRange(); it.Next(); {
		name := it.Key().String()
		defaultTemplate := "timeout-default"
		switch {
		case hardware.cluster && name == nameCreate:
			defaultTemplate = "timeout-cluster-create-default"
		case hasHardwareTimeouts && (name == nameCreate || name == nameDelete):
			defaultTemplate = "timeout-long-default"
		case hardware.cluster && name == "update":
			defaultTemplate = "timeout-cluster-update-default"
		}
		key := it.Key()
		attr := describeTimeout(name, schemawalk.Concrete(it.Value()), defaultTemplate, render)
		attrs.SetMapIndex(key, attr)
	}
	out := reflect.New(block.Type()).Elem()
	out.Set(block)
	prose := timeoutProse(hasHardwareTimeouts)
	prose.Cluster = hardware.cluster
	out.FieldByName("MarkdownDescription").SetString(render("timeouts", prose))
	blocks.SetMapIndex(reflect.ValueOf(nameTimeouts), out)
}

func describeTimeout(name string, attr reflect.Value, defaultTemplate string, render func(string, any) string) reflect.Value {
	out := reflect.New(attr.Type()).Elem()
	out.Set(attr)
	field := out.FieldByName("MarkdownDescription")
	field.SetString(strings.TrimSpace(render("timeout-operation", name) + " " +
		render(defaultTemplate, timeoutProse(false))))
	// The library accepts negative durations, which withTimeout would treat as the default.
	out.FieldByName("Validators").Set(reflect.ValueOf([]validator.String{positiveDuration}))
	return out
}

type hardwareTimeoutBlock struct {
	schema.Block

	cluster bool
}

// Building or freeing hardware can outlast the default operation timeout.
func hardwareTimeouts(ctx context.Context) schema.Block {
	return hardwareTimeoutBlock{Block: createUpdateDeleteTimeouts(ctx)}
}

// A cluster upgrade can replace every control plane node, one at a time.
func clusterTimeouts(ctx context.Context) schema.Block {
	return hardwareTimeoutBlock{Block: createUpdateDeleteTimeouts(ctx), cluster: true}
}

func shortDuration(d time.Duration) string {
	return schemaprose.ShortDuration(d)
}
