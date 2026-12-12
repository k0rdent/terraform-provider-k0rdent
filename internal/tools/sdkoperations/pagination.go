package main

import (
	"bytes"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
)

type pagination struct {
	element       string
	items         string
	itemsPointer  bool
	requiredArray string
	offset        bool
	queryCursor   string
	nextCursor    string
}

func bindPagination(b binding, imports map[string]string) (*pagination, error) {
	if b.method != http.MethodGet || !strings.HasPrefix(b.name, "List") {
		return nil, nil
	}
	p := queryPagination(b.params)
	if b.page == nil {
		return nil, fmt.Errorf("list operation has no response model")
	}
	if b.page.Kind() == reflect.Slice && !p.offset && p.queryCursor == "" {
		p.element = modelName(b.page.Elem(), imports)
		return &p, nil
	}
	if err := p.bindItemArray(b.page, imports); err != nil {
		return nil, err
	}
	if err := p.checkFields(b); err != nil {
		return nil, err
	}
	return &p, nil
}

func queryPagination(params reflect.Type) pagination {
	var p pagination
	if params == nil {
		return p
	}
	_, p.offset = params.FieldByName("Offset")
	for _, pair := range [][2]string{{"PageToken", "NextPageToken"}, {"After", "Cursor"}, {"Cursor", "NextCursor"}} {
		if _, ok := params.FieldByName(pair[0]); ok {
			p.queryCursor, p.nextCursor = pair[0], pair[1]
			break
		}
	}
	return p
}

func (p *pagination) bindItemArray(page reflect.Type, imports map[string]string) error {
	if page.Kind() != reflect.Struct {
		return fmt.Errorf("expected a collection response")
	}
	for field := range page.Fields() {
		if !field.IsExported() {
			continue
		}
		t := field.Type
		pointer := t.Kind() == reflect.Pointer
		if pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Slice {
			continue
		}
		if p.items != "" {
			return fmt.Errorf("ambiguous item arrays %s and %s", p.items, field.Name)
		}
		p.items, p.itemsPointer, p.element = field.Name, pointer, modelName(t.Elem(), imports)
		// The pinned model generator uses a pointer for optional arrays.
		if !pointer {
			p.requiredArray, _, _ = strings.Cut(field.Tag.Get("json"), ",")
		}
	}
	if p.items == "" {
		return fmt.Errorf("collection response has no item array")
	}
	return nil
}

func (p pagination) checkFields(b binding) error {
	if p.offset {
		next := []string{"Offset", "Limit"}
		if !fieldsHaveType(b.params, reflect.TypeFor[*int32](), next...) ||
			!fieldsHaveType(b.page, reflect.TypeFor[*int32](), next...) ||
			!fieldsHaveType(b.page, reflect.TypeFor[*int64](), "TotalCount") {
			return fmt.Errorf("unsupported offset paging fields")
		}
		if p.queryCursor != "" && (p.queryCursor != "PageToken" || !fieldsHaveType(b.params, reflect.TypeFor[*int](), "PageSize")) {
			return fmt.Errorf("unsupported combined offset and cursor paging fields")
		}
	}
	if p.queryCursor != "" && (!fieldsHaveType(b.params, reflect.TypeFor[*string](), p.queryCursor) ||
		!fieldsHaveType(b.page, reflect.TypeFor[*string](), p.nextCursor)) {
		return fmt.Errorf("unsupported cursor paging fields")
	}
	return nil
}

func fieldsHaveType(model, fieldType reflect.Type, names ...string) bool {
	for _, name := range names {
		field, ok := model.FieldByName(name)
		if !ok || field.Type != fieldType {
			return false
		}
	}
	return true
}

func (p pagination) writePageCall(out *bytes.Buffer, b binding) {
	fmt.Fprintf(out, "return behavior.CallPage(ctx, c.policy, %q, %q,\nfunc(page %s) bool { return page.%s != nil },\n",
		b.id, p.requiredArray, b.output, p.items)
}

func (p pagination) write(out *bytes.Buffer, b binding) {
	list := strings.ReplaceAll(b.name, "Ssh", "SSH")
	name := "All" + strings.TrimPrefix(list, "List")
	if b.id == "listSecurityGroupsEffective" {
		fmt.Fprintf(out, "// %s visits each VPC's effective security group block.\n", name)
	} else {
		fmt.Fprintf(out, "// %s visits each matching item until exhaustion or the first error.\n", name)
	}
	if b.id == clusterTypesOperation {
		out.WriteString("// It uses offset paging and accepts a standalone PageSize as a Limit.\n")
	}
	if b.id == clusterTypeVersionsOperation {
		out.WriteString("// Without paging options, it requests the whole version history at once.\n")
	}
	if b.id == shareTypesOperation {
		out.WriteString("// Offset paging requires totals because unreadable catalog entries can leave short pages.\n")
	}
	fmt.Fprintf(out, "func (c *Client) %s(%s) iter.Seq2[%s, error] {\n", name, strings.Join(b.declaration, ", "), p.element)
	switch b.id {
	case listClustersOperation:
		fmt.Fprintf(out, "return (cluster.Client{Wire: c.wire, Policy: c.policy}).AllClustersWithEditors(%s)\n}\n\n", strings.Join(b.arguments, ", "))
		return
	case listVPCsOperation:
		out.WriteString("return c.vpcCatalog(region, project, reqEditors...).Items(ctx, params)\n}\n\n")
		return
	case "listFileStores":
		fmt.Fprintf(out, "return (filestore.Client{Wire: c.wire, Policy: c.policy}).AllFileStores(%s)\n}\n\n", strings.Join(b.arguments, ", "))
		return
	}
	args := slices.Clone(b.arguments)
	args[0] = attemptArgument
	if !p.offset && p.queryCursor == "" {
		fmt.Fprintf(out, "return behavior.SinglePageItems(ctx, func(attempt context.Context) ([]%s, error) {\n", p.element)
		fmt.Fprintf(out, "page, err := c.%s(%s)\n", list, strings.Join(args, ", "))
		fmt.Fprintf(out, "return %s, err\n})\n}\n\n", p.writeItems(out))
		return
	}
	fmt.Fprintf(out, "var query k0rdent.%s\nif params != nil { query = *params }\n", b.params.Name())
	paramsIndex := slices.Index(args, "params")
	if b.id == clusterTypeVersionsOperation {
		args[paramsIndex] = "&query"
		out.WriteString("if query.Offset == nil && query.Limit == nil && query.IncludeTotal == nil {\n")
		fmt.Fprintf(out, "return behavior.SinglePageItems(ctx, func(attempt context.Context) ([]%s, error) {\n", p.element)
		fmt.Fprintf(out, "page, err := c.%s(%s)\nreturn %s, err\n})\n}\n", list, strings.Join(args, ", "), p.writeItems(out))
	}
	if b.id == clusterTypesOperation {
		fmt.Fprintf(out, "if err := clusterTypeOffsets(&query); err != nil {\nreturn behavior.SinglePageItems(ctx, func(context.Context) ([]%s, error) { return nil, err })\n}\n", p.element)
		p.queryCursor = ""
	}
	args[paramsIndex] = "&next"
	call := fmt.Sprintf("page, err := c.%s(%s)\n", list, strings.Join(args, ", "))
	if p.offset {
		p.writeOffset(out, call, b.id)
	} else {
		p.writeCursor(out, call)
	}
	out.WriteString("}\n\n")
}

func (b binding) writeWebhookHistory(out *bytes.Buffer) error {
	paramsIndex := slices.Index(b.arguments, "params")
	if b.params == nil || paramsIndex < 0 {
		return fmt.Errorf("delivery history requires list parameters")
	}
	declaration, arguments := slices.Clone(b.declaration), slices.Clone(b.arguments)
	declaration[paramsIndex], arguments[paramsIndex] = "limit int", "&params"
	out.WriteString("// NewestWebhookDeliveries reads up to limit distinct deliveries in service order.\n")
	out.WriteString("// If cursor progress stops, it returns the collected deliveries and an\n")
	out.WriteString("// IncompleteWebhookHistory error. A failed page returns no deliveries.\n")
	fmt.Fprintf(out, "func (c *Client) NewestWebhookDeliveries(%s) ([]WebhookDelivery, error) {\n", strings.Join(declaration, ", "))
	fmt.Fprintf(out, "return history.NewestDeliveries(ctx, limit, func(ctx context.Context, params k0rdent.%s) (%s, error) {\n", b.params.Name(), b.output)
	fmt.Fprintf(out, "return c.%s(%s)\n})\n}\n\n", b.name, strings.Join(arguments, ", "))
	return nil
}

func (p pagination) writeOffset(out *bytes.Buffer, call, operation string) {
	out.WriteString("paging := behavior.Paging{Offset: query.Offset, Limit: query.Limit}\n")
	if p.queryCursor != "" {
		out.WriteString("paging.PageToken, paging.PageSize = query.PageToken, query.PageSize\n")
	}
	switch operation {
	case shareTypesOperation:
		out.WriteString("return behavior.PageItemsByLimit(ctx, paging, query.IncludeTotal, ")
	case "listInstances":
		fmt.Fprintf(out, "walk := behavior.PageItemsWithBudget[%s]\n", p.element)
		out.WriteString("if query.Offset == nil && query.Limit == nil && query.IncludeTotal == nil {\n")
		fmt.Fprintf(out, "walk = behavior.CursorPageItemsWithBudget[%s]\n}\nreturn walk(ctx, paging, 0, ", p.element)
	default:
		out.WriteString("return behavior.PageItems(ctx, paging, ")
	}
	fmt.Fprintf(out, "func(attempt context.Context, position behavior.Paging) (behavior.Page[%s], error) {\nnext := query\nnext.Offset = position.Offset\n", p.element)
	if p.queryCursor != "" {
		out.WriteString("next.PageToken = position.PageToken\n")
	}
	out.WriteString(call)
	items := p.writeItems(out)
	fmt.Fprintf(out, "return behavior.Page[%s]{Items: %s, Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount", p.element, items)
	if p.nextCursor != "" {
		fmt.Fprintf(out, ", NextToken: page.%s", p.nextCursor)
	}
	out.WriteString("}, err\n})\n")
}

func (p pagination) writeCursor(out *bytes.Buffer, call string) {
	fmt.Fprintf(out, "start := cursorValue(query.%s)\n", p.queryCursor)
	fmt.Fprintf(out, "return behavior.CursorItems(ctx, start, func(attempt context.Context, cursor string) ([]%s, string, error) {\n", p.element)
	out.WriteString("next := query\n")
	fmt.Fprintf(out, "if cursor != start || query.%s != nil { next.%s = &cursor }\n", p.queryCursor, p.queryCursor)
	out.WriteString(call)
	items := p.writeItems(out)
	fmt.Fprintf(out, "return %s, cursorValue(page.%s), err\n", items, p.nextCursor)
	out.WriteString("})\n")
}

func (p pagination) writeItems(out *bytes.Buffer) string {
	if p.items == "" {
		return "page"
	}
	if !p.itemsPointer {
		return "page." + p.items
	}
	fmt.Fprintf(out, "var items []%s\nif page.%s != nil { items = *page.%s }\n", p.element, p.items, p.items)
	return "items"
}
