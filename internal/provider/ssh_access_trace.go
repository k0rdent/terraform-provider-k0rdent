package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/go-hclog"
)

func hideSSHTracePaths(ctx context.Context, typeName string) context.Context {
	switch typeName {
	case ResourceName(clusterResourceSuffix), ResourceName(instanceGroupResourceSuffix):
		return sshTraceContext{Context: ctx}
	default:
		return ctx
	}
}

// The framework creates its subsystem logger at RPC entry by copying the SDK
// root logger's options from the context. Filter the fields before hclog
// formats them since the framework logs the full set element before validation.
type sshTraceContext struct{ context.Context }

func (ctx sshTraceContext) Value(key any) any {
	value := ctx.Context.Value(key)
	options, ok := value.(*hclog.LoggerOptions)
	if !ok || options == nil {
		return value
	}
	filtered := *options
	filtered.Exclude = func(level hclog.Level, message string, fields ...any) bool {
		return options.Exclude != nil && options.Exclude(level, message, fields...) || redactSSHTraceFields(message, fields)
	}
	return &filtered
}

func redactSSHTraceFields(message string, fields []any) bool {
	if hasSSHTracePath(message) {
		return true
	}
	for i := 0; i+1 < len(fields); i += 2 {
		var value string
		switch field := fields[i+1].(type) {
		case string:
			value = field
		case fmt.Stringer:
			value = field.String()
		}
		if !hasSSHTracePath(value) {
			continue
		}
		if fields[i] != "tf_attribute_path" {
			return true
		}
		// tfsdklog builds a fresh argument slice for each record. hclog
		// formats that same slice after Exclude returns.
		fields[i+1] = nameSSHAccess
	}
	return false
}

func hasSSHTracePath(value string) bool {
	return strings.Contains(value, nameSSHAccess+"[Value(") ||
		strings.Contains(value, `AttributeName("`+nameSSHAccess+`").ElementKeyValue(`)
}
