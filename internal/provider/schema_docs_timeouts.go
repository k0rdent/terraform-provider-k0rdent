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
		Default:     schemaprose.ShortDuration(DefaultOperationTimeout),
		LongDefault: schemaprose.ShortDuration(DefaultLongOperationTimeout),
		Env:         EnvVar(envOperationTimeout),
		Hardware:    hardware,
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
		long := hasHardwareTimeouts && (name == nameCreate || name == nameDelete)
		key := it.Key()
		attr := describeTimeout(name, schemawalk.Concrete(it.Value()), long, render)
		attrs.SetMapIndex(key, attr)
	}
	out := reflect.New(block.Type()).Elem()
	out.Set(block)
	out.FieldByName("MarkdownDescription").SetString(render("timeouts", timeoutProse(hasHardwareTimeouts)))
	blocks.SetMapIndex(reflect.ValueOf(nameTimeouts), out)
}

func describeTimeout(name string, attr reflect.Value, long bool, render func(string, any) string) reflect.Value {
	out := reflect.New(attr.Type()).Elem()
	out.Set(attr)
	field := out.FieldByName("MarkdownDescription")
	defaultTemplate := "timeout-default"
	if long {
		defaultTemplate = "timeout-long-default"
	}
	field.SetString(strings.TrimSpace(render("timeout-operation", name) + " " +
		render(defaultTemplate, timeoutProse(long))))
	// The library accepts negative durations, which withTimeout would treat as the default.
	out.FieldByName("Validators").Set(reflect.ValueOf([]validator.String{positiveDuration}))
	return out
}

type hardwareTimeoutBlock struct{ schema.Block }

// Building or freeing hardware can outlast the default operation timeout.
func hardwareTimeouts(ctx context.Context) schema.Block {
	return hardwareTimeoutBlock{createUpdateDeleteTimeouts(ctx)}
}

func shortDuration(d time.Duration) string {
	return schemaprose.ShortDuration(d)
}
