package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
)

// The lifecycle policy is explicit because some operations expose a state
// that describes only a credential, an action, or a caller's view of a resource.
var resourceLifecycles = map[string]lifecycle{
	getClusterOperation: {resource: "cluster", customWait: true},
	"getNetwork":        {resource: "network", customWait: true},
	"getSecurityGroup":  {resource: "security group"},
	"getSubnet":         {resource: "subnet", waitForVisibility: true},
	"getVPCPeering":     {resource: "VPC peering"},
}

type lifecycle struct {
	resource          string
	customWait        bool
	waitForVisibility bool
}

func (l lifecycle) write(out *bytes.Buffer, operation binding) error {
	if operation.method != http.MethodGet || operation.page == nil || operation.page.Kind() != reflect.Struct {
		return errors.New("expected a resource read with a typed response")
	}
	if !l.customWait {
		state, ok := operation.page.FieldByName("State")
		if !ok || state.Type.Kind() != reflect.Pointer || state.Type.Elem().Kind() != reflect.String {
			return errors.New("expected a pointer to the resource lifecycle state")
		}
	}
	args := operation.arguments[:len(operation.arguments)-1] // Waiters use the endpoint's default request options.
	decl := operation.declaration[:len(operation.declaration)-1]
	identity := args[len(args)-1]
	if identity == "params" {
		identity = args[len(args)-2]
		decl = decl[:len(decl)-1]
		args = slices.Clone(args)
		args[len(args)-1] = "nil"
	}
	if identity != "id" {
		return fmt.Errorf("expected an id parameter, got %s", identity)
	}

	resource := strings.TrimPrefix(operation.name, "Get")
	public := "WaitFor" + resource
	private := "waitFor" + resource
	signature := strings.Join(decl, ", ") + ", interval time.Duration"
	call := strings.Join(args[:len(decl)], ", ") + ", interval"
	fmt.Fprintf(out, "// %s polls the %s until it becomes active or its lifecycle fails.\n", public, l.resource)
	if l.waitForVisibility {
		out.WriteString("// An initial service 404 is retried until the subnet becomes visible or the context ends.\n")
	}
	fmt.Fprintf(out, "func(c *Client) %s(%s) (%s, error) { return c.%s(%s, false) }\n\n", public, signature, operation.output, private, call)
	fmt.Fprintf(out, "// %sDeletion waits until the service reports that the %s is absent.\n", public, l.resource)
	fmt.Fprintf(out, "func(c *Client) %sDeletion(%s) error { _, err := c.%s(%s, true); return err }\n\n", public, signature, private, call)
	if l.customWait {
		return nil
	}
	fmt.Fprintf(out, "func(c *Client) %s(%s, deleting bool) (%s, error) {\n", private, signature, operation.output)
	options := "behavior.WaitOptions{Interval: interval, Deleting: deleting"
	if l.waitForVisibility {
		options += ", WaitForVisibility: !deleting"
	}
	fmt.Fprintf(out, "return waitForResource(ctx, id, %s}, \"\", func(ctx context.Context) (%s, string, error) {\n", options, operation.output)
	fmt.Fprintf(out, "result, err := c.%s(%s)\n", operation.name, strings.Join(args, ", "))
	out.WriteString("return result, stateValue(result.State), err\n")
	out.WriteString("})\n}\n\n")
	return nil
}
