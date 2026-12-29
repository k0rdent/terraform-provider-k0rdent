// Command sdkoperations emits typed SDK calls from the pinned contract and
// the generated wire client.
package main

import (
	"bytes"
	"fmt"
	"go/format"
	"log"
	"maps"
	"net/http"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/iam"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/organization"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/peering"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/project"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/quota"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/region"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/subnet"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook/history"
)

const module = "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
const attemptArgument = "attempt"
const (
	getClusterOperation          = "getCluster"
	listClustersOperation        = "listClusters"
	listVPCsOperation            = "listVPCs"
	clusterTypesOperation        = "listClusterTypes"
	clusterTypeVersionsOperation = "listClusterTypeVersions"
	shareTypesOperation          = "listShareTypes"
	createSecurityGroupOperation = "createSecurityGroup"
	listSecurityGroupsOperation  = "listSecurityGroups"
	updateSecurityGroupOperation = "updateSecurityGroup"
)

var pathParameter = regexp.MustCompile(`\{([^{}]+)\}`)

var wireClient = reflect.TypeFor[*k0rdent.Client]()
var responseClient = reflect.TypeFor[*k0rdent.ClientWithResponses]()

type sharedModel struct {
	target  reflect.Type
	alias   bool
	comment string
}

var sharedModels = map[string]sharedModel{
	"CredentialRecord":        {target: reflect.TypeFor[iam.CredentialRecord](), alias: true},
	"FileStore":               {target: reflect.TypeFor[filestore.FileStore](), alias: true},
	"FileStoreConsumerStatus": {target: reflect.TypeFor[filestore.ConsumerStatus](), alias: true},
	"FileStorePage":           {target: reflect.TypeFor[filestore.Page](), alias: true},
	"IncompleteWebhookHistory": {
		target: reflect.TypeFor[history.Incomplete](), alias: true,
		comment: "IncompleteWebhookHistory accompanies deliveries collected before cursor progress stopped.",
	},
	"Instance":                   {target: reflect.TypeFor[instance.Observation](), alias: true},
	"InstancePage":               {target: reflect.TypeFor[instance.Page]()},
	"EffectiveSecurityGroups":    {target: reflect.TypeFor[securitygroup.Effective](), alias: true},
	"EffectiveSecurityGroupsVPC": {target: reflect.TypeFor[securitygroup.EffectiveVPC](), alias: true},
	"EffectiveSecurityGroup":     {target: reflect.TypeFor[securitygroup.EffectiveGroup](), alias: true},
	"SecurityGroup":              {target: reflect.TypeFor[securitygroup.Group](), alias: true},
	"SecurityGroupPage":          {target: reflect.TypeFor[securitygroup.Page](), alias: true},
	"SecurityGroupAttachments":   {target: reflect.TypeFor[securitygroup.Attachments](), alias: true},
	"SecurityGroupRules": {
		target: reflect.TypeFor[securitygroup.Rules](), alias: true,
		comment: "SecurityGroupRules contains ordered rules for ingress and egress.",
	},
	"SecurityGroupCreateRequest":            {target: reflect.TypeFor[securitygroup.CreateRequest](), alias: true},
	"SecurityGroupUpdateRequest":            {target: reflect.TypeFor[securitygroup.UpdateRequest](), alias: true},
	"ServiceAccount":                        {target: reflect.TypeFor[iam.ServiceAccount](), alias: true},
	"ServiceAccountPage":                    {target: reflect.TypeFor[iam.ServiceAccountPage](), alias: true},
	"Subnet":                                {target: reflect.TypeFor[subnet.Subnet](), alias: true},
	"SubnetPage":                            {target: reflect.TypeFor[subnet.Page]()},
	"RotateWebhookSubscriptionSecretResult": {target: reflect.TypeFor[webhook.RotateWebhookSubscriptionSecretResult](), alias: true},
	"WebhookDelivery":                       {target: reflect.TypeFor[history.WebhookDelivery](), alias: true},
	"WebhookDeliveryPage":                   {target: reflect.TypeFor[history.WebhookDeliveryPage](), alias: true},
	"WebhookSubscription":                   {target: reflect.TypeFor[webhook.Subscription](), alias: true},
	"WebhookSubscriptionPage":               {target: reflect.TypeFor[webhook.SubscriptionPage](), alias: true},
}

var checkedReceivers = map[string]reflect.Type{
	"getAddressPool":                  reflect.TypeFor[addresspool.Operations](),
	"listAddressPools":                reflect.TypeFor[addresspool.Operations](),
	getClusterOperation:               reflect.TypeFor[cluster.Client](),
	listClustersOperation:             reflect.TypeFor[cluster.Client](),
	"getClusterType":                  reflect.TypeFor[template.Reader](),
	"getClusterTypeVersion":           reflect.TypeFor[template.Reader](),
	clusterTypesOperation:             reflect.TypeFor[template.Reader](),
	clusterTypeVersionsOperation:      reflect.TypeFor[template.Reader](),
	"getServiceAccount":               reflect.TypeFor[iam.Catalog](),
	"listServiceAccounts":             reflect.TypeFor[iam.Catalog](),
	"listServiceAccountCredentials":   reflect.TypeFor[iam.Catalog](),
	"getProjectCredential":            reflect.TypeFor[iam.Catalog](),
	"getOrganization":                 reflect.TypeFor[organization.Catalog](),
	"listOrganizations":               reflect.TypeFor[organization.Catalog](),
	"listRoles":                       reflect.TypeFor[iam.Catalog](),
	"getTenantQuota":                  reflect.TypeFor[quota.Catalog](),
	"getProjectQuota":                 reflect.TypeFor[quota.Catalog](),
	"listRegions":                     reflect.TypeFor[region.Catalog](),
	"getShareType":                    reflect.TypeFor[filestore.ShareTypeCatalog](),
	shareTypesOperation:               reflect.TypeFor[filestore.ShareTypeCatalog](),
	"getProjectInOrg":                 reflect.TypeFor[project.Client](),
	"listProjects":                    reflect.TypeFor[project.Client](),
	"createProjectInOrg":              reflect.TypeFor[project.Client](),
	"updateProjectInOrg":              reflect.TypeFor[project.Client](),
	"deleteProjectInOrg":              reflect.TypeFor[project.Client](),
	"listClusterRuntimeEvents":        reflect.TypeFor[cluster.RuntimeEventReader](),
	"getInstance":                     reflect.TypeFor[instance.Operations](),
	"listInstances":                   reflect.TypeFor[instance.Operations](),
	"listInstanceGroups":              reflect.TypeFor[instancegroup.Client](),
	"executeInstancePowerAction":      reflect.TypeFor[instance.Operations](),
	"createSubnet":                    reflect.TypeFor[subnet.Client](),
	"getSubnet":                       reflect.TypeFor[subnet.Client](),
	"listSubnets":                     reflect.TypeFor[subnet.Client](),
	"deleteSubnet":                    reflect.TypeFor[subnet.Client](),
	"createVPCPeering":                reflect.TypeFor[peering.Reader](),
	"getVPCPeering":                   reflect.TypeFor[peering.Reader](),
	"listVPCPeerings":                 reflect.TypeFor[peering.Reader](),
	createSecurityGroupOperation:      reflect.TypeFor[securitygroup.Client](),
	"deleteSecurityGroup":             reflect.TypeFor[securitygroup.Client](),
	"getSecurityGroup":                reflect.TypeFor[securitygroup.Client](),
	listSecurityGroupsOperation:       reflect.TypeFor[securitygroup.Client](),
	"listSecurityGroupAttachments":    reflect.TypeFor[securitygroup.Client](),
	"listSecurityGroupsEffective":     reflect.TypeFor[securitygroup.Client](),
	updateSecurityGroupOperation:      reflect.TypeFor[securitygroup.Client](),
	"getFileStore":                    reflect.TypeFor[filestore.Client](),
	"listFileStores":                  reflect.TypeFor[filestore.Client](),
	"createFileStore":                 reflect.TypeFor[filestore.Client](),
	"updateFileStore":                 reflect.TypeFor[filestore.Client](),
	"deleteFileStore":                 reflect.TypeFor[filestore.Client](),
	"createWebhookSubscription":       reflect.TypeFor[webhook.Writer](),
	"rotateWebhookSubscriptionSecret": reflect.TypeFor[webhook.Writer](),
	"deleteWebhookSubscription":       reflect.TypeFor[webhook.Writer](),
}

var checkedMethodNames = map[string]string{
	getClusterOperation:         "GetClusterWithEditors",
	listClustersOperation:       "ListClustersWithEditors",
	"createVPCPeering":          "CreateChecked",
	"listVPCPeerings":           "ListPage",
	listSecurityGroupsOperation: "ListPage",
}

func main() {
	doc, err := spec.Load()
	if err != nil {
		log.Fatal(err)
	}
	code, err := render(doc)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("sdk/operations.gen.go", code, 0o600); err != nil {
		log.Fatal(err)
	}
}

type binding struct {
	id           string
	name         string
	method       string
	declaration  []string
	arguments    []string
	bodyOptional bool
	typedBody    bool
	output       string
	success      string
	params       reflect.Type
	page         reflect.Type
}

func renderModels(imports map[string]string) []byte {
	var models bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(sharedModels)) {
		model := sharedModels[name]
		assignment := ""
		if model.alias {
			assignment = "= "
		}
		if model.comment != "" {
			fmt.Fprintf(&models, "// %s\n", model.comment)
		}
		fmt.Fprintf(&models, "type %s %s%s\n\n", name, assignment, goName(model.target, imports))
	}
	return models.Bytes()
}

type facadeMode uint8

const (
	generateFacade facadeMode = iota
	generateCompanions
	handwrittenOperation
)

var facadeModes = map[string]facadeMode{
	// These handwritten methods own credential handling, cursor walks or binding receipt checks.
	"getClusterKubeconfig": handwrittenOperation,
	"mintToken":            handwrittenOperation,
	"listKubeconfigs":      handwrittenOperation,
	"getVPC":               handwrittenOperation,
	"setVPCSecurityGroups": handwrittenOperation,
	// These handwritten calls still share generated iterators or waiters.
	"createNetwork":        generateCompanions,
	"getNetwork":           generateCompanions,
	"listNetworks":         generateCompanions,
	"updateNetwork":        generateCompanions,
	listVPCsOperation:      generateCompanions,
	"listClusterSshAccess": generateCompanions,
}

type methodSource struct {
	code                            bytes.Buffer
	iterators, typedBodies, waiters bool
}

func renderMethods(doc *openapi3.T, imports map[string]string) (*methodSource, error) {
	var methods methodSource
	for _, id := range slices.Sorted(maps.Keys(k0rdent.Operations)) {
		mode := facadeModes[id]
		if mode == handwrittenOperation {
			continue
		}
		bound, err := bind(doc, id, k0rdent.Operations[id], imports)
		if err != nil {
			return nil, fmt.Errorf("bind %s: %w", id, err)
		}
		paging, err := bindPagination(bound, imports)
		if err != nil {
			return nil, fmt.Errorf("bind %s pagination: %w", id, err)
		}
		if err := methods.writeOperation(bound, paging, mode, imports); err != nil {
			return nil, err
		}
	}
	return &methods, nil
}

func (m *methodSource) writeOperation(bound binding, paging *pagination, mode facadeMode, imports map[string]string) error {
	if mode == generateFacade {
		receiver := checkedReceivers[bound.id]
		if receiver == nil {
			bound.write(&m.code, paging)
			m.typedBodies = m.typedBodies || bound.typedBody
		} else if err := bound.writeCheckedCall(&m.code, receiver, paging, imports); err != nil {
			return fmt.Errorf("bind %s checked client: %w", bound.id, err)
		}
	}
	if paging != nil {
		m.iterators = true
		paging.write(&m.code, bound)
	}
	if bound.id == "listWebhookDeliveries" {
		if err := bound.writeWebhookHistory(&m.code); err != nil {
			return fmt.Errorf("bind %s history: %w", bound.id, err)
		}
	}
	if lifecycle, ok := resourceLifecycles[bound.id]; ok {
		if err := lifecycle.write(&m.code, bound); err != nil {
			return fmt.Errorf("bind %s waiter: %w", bound.id, err)
		}
		m.waiters = true
	}
	return nil
}

func (m *methodSource) writeImports(code *bytes.Buffer, imports map[string]string) {
	code.WriteString("import (\n\"context\"\n")
	if m.typedBodies {
		code.WriteString("\"io\"\n")
	}
	if m.iterators {
		code.WriteString("\"iter\"\n")
	}
	code.WriteString("\"net/http\"\n")
	if m.waiters {
		code.WriteString("\"time\"\n")
	}
	code.WriteByte('\n')
	delete(imports, "context")
	importPaths := slices.Sorted(maps.Keys(imports))
	var sdkImports bytes.Buffer
	var hasExternalImports bool
	for _, importPath := range importPaths {
		if strings.HasPrefix(importPath, module) {
			fmt.Fprintf(&sdkImports, "%s %q\n", imports[importPath], importPath)
		} else {
			fmt.Fprintf(code, "%s %q\n", imports[importPath], importPath)
			hasExternalImports = true
		}
	}
	if hasExternalImports {
		code.WriteByte('\n')
	}
	code.Write(sdkImports.Bytes())
	code.WriteString(")\n\n")
}

func render(doc *openapi3.T) ([]byte, error) {
	imports := map[string]string{module: "", module + "/behavior": ""}
	models := renderModels(imports)
	methods, err := renderMethods(doc, imports)
	if err != nil {
		return nil, err
	}
	var code bytes.Buffer
	code.WriteString("// Code generated by sdkoperations. DO NOT EDIT.\n")
	code.WriteString("// Regenerate this file from the pinned contract with make client-generate.\n\npackage sdk\n\n")
	methods.writeImports(&code, imports)
	code.Write(models)
	code.Write(methods.code.Bytes())
	return format.Source(code.Bytes())
}

func bind(doc *openapi3.T, id string, info k0rdent.OperationInfo, imports map[string]string) (binding, error) {
	name := strings.ToUpper(id[:1]) + id[1:]
	method, ok := wireClient.MethodByName(name)
	if !ok {
		return binding{}, fmt.Errorf("no generated request method %s", name)
	}
	response, ok := responseClient.MethodByName(name + "WithResponse")
	if !ok {
		return binding{}, fmt.Errorf("no generated response method %sWithResponse", name)
	}
	specPath := doc.Paths.Find(info.Path)
	if specPath == nil || specPath.GetOperation(info.Method) == nil {
		return binding{}, fmt.Errorf("no contract operation for %s %s", info.Method, info.Path)
	}
	operation := specPath.GetOperation(info.Method)
	b := binding{id: id, name: name, method: info.Method,
		bodyOptional: operation.RequestBody != nil && !operation.RequestBody.Value.Required}
	switch id {
	case "createCluster", "updateCluster", "scaleCluster",
		"createInstanceGroup", "updateInstanceGroup", "scaleInstanceGroup",
		"createNetwork", "updateNetwork", createSecurityGroupOperation, updateSecurityGroupOperation:
		b.typedBody = true
	}
	names := requestParameterNames(info.Path)
	if err := b.bindArguments(method.Type, names, operation.RequestBody != nil, imports); err != nil {
		return binding{}, err
	}
	if err := b.result(response.Type.Out(0).Elem(), info, imports); err != nil {
		return binding{}, err
	}
	return b, nil
}

func requestParameterNames(requestPath string) []string {
	names := []string{"ctx"}
	for _, part := range pathParameter.FindAllStringSubmatch(requestPath, -1) {
		name := part[1]
		if prefix, ok := strings.CutSuffix(name, "Id"); ok {
			name = prefix + "ID"
		}
		names = append(names, name)
	}
	return names
}

func (b *binding) bindArguments(method reflect.Type, names []string, hasBody bool, imports map[string]string) error {
	if !method.IsVariadic() || method.NumIn() < len(names)+2 {
		return fmt.Errorf("unexpected generated signature %s", method)
	}
	for i := 1; i < method.NumIn()-1; i++ {
		arg := method.In(i)
		argType := goName(arg, imports)
		var argName string
		switch {
		case i <= len(names):
			argName = names[i-1]
		case hasBody && i == method.NumIn()-2:
			argName = "body"
			if b.typedBody {
				argType = arg.Name()
			}
			if b.bodyOptional {
				argType = "*" + argType
			}
		case b.id == "getClusterType" && arg == reflect.TypeFor[*k0rdent.GetClusterTypeParams]():
			// The SDK already exposes this query through request editors.
			continue
		case strings.HasSuffix(argType, "Params"):
			argName = "params"
			b.params = arg.Elem()
		default:
			return fmt.Errorf("unrecognized parameter %s", arg)
		}
		b.declaration = append(b.declaration, argName+" "+argType)
		b.arguments = append(b.arguments, argName)
	}
	b.declaration = append(b.declaration, "reqEditors ...k0rdent.RequestEditorFn")
	b.arguments = append(b.arguments, "reqEditors...")
	return nil
}

func goName(t reflect.Type, imports map[string]string) string {
	if t.PkgPath() != "" {
		alias, _, _ := strings.Cut(t.String(), ".")
		if path.Base(t.PkgPath()) == alias {
			alias = ""
		}
		imports[t.PkgPath()] = alias
		return t.String()
	}
	switch t.Kind() {
	case reflect.Pointer:
		return "*" + goName(t.Elem(), imports)
	case reflect.Slice:
		return "[]" + goName(t.Elem(), imports)
	default:
		return t.String()
	}
}

func modelName(t reflect.Type, imports map[string]string) string {
	if t.PkgPath() == module && sharedModels[t.Name()].target != nil {
		return t.Name()
	}
	switch t {
	case reflect.TypeFor[k0rdent.Cluster](), reflect.TypeFor[k0rdent.ClusterPage](), reflect.TypeFor[k0rdent.ClusterType](),
		reflect.TypeFor[k0rdent.InstanceGroup](), reflect.TypeFor[k0rdent.InstanceGroupPage](),
		reflect.TypeFor[k0rdent.Network](), reflect.TypeFor[k0rdent.NetworkPage](),
		reflect.TypeFor[k0rdent.SecurityGroup](), reflect.TypeFor[k0rdent.SecurityGroupPage](),
		reflect.TypeFor[k0rdent.SecurityGroupAttachments](),
		reflect.TypeFor[k0rdent.EffectiveSecurityGroups](), reflect.TypeFor[k0rdent.EffectiveSecurityGroupsVPC](),
		reflect.TypeFor[k0rdent.WebhookDelivery](), reflect.TypeFor[k0rdent.WebhookDeliveryPage](),
		reflect.TypeFor[k0rdent.WebhookSubscription](), reflect.TypeFor[k0rdent.WebhookSubscriptionPage](),
		reflect.TypeFor[k0rdent.RotateWebhookSubscriptionSecretResult]():
		return t.Name()
	default:
		return goName(t, imports)
	}
}

func (b *binding) result(response reflect.Type, info k0rdent.OperationInfo, imports map[string]string) error {
	var statuses []string
	for _, status := range slices.Sorted(maps.Keys(info.Responses)) {
		if status/100 != 2 {
			continue
		}
		code := strconv.Itoa(status)
		statuses = append(statuses, code)
		if status == http.StatusNoContent {
			continue
		}
		field, ok := response.FieldByName("JSON" + code)
		if !ok || field.Type.Kind() != reflect.Pointer {
			return fmt.Errorf("no typed JSON response for success %s", code)
		}
		name := modelName(field.Type.Elem(), imports)
		if b.output != "" && b.output != name {
			return fmt.Errorf("different success response types %s and %s", b.output, name)
		}
		b.output = name
		b.page = field.Type.Elem()
	}
	if len(statuses) == 0 || len(statuses) > 1 && slices.Contains(statuses, "204") {
		return fmt.Errorf("unsupported combination of success statuses %v", statuses)
	}
	b.success = strings.Join(statuses, ", ")
	return nil
}

func (b binding) writeDeclaration(out *bytes.Buffer) {
	result := "error"
	if b.output != "" {
		result = "(" + b.output + ", error)"
	}
	name := strings.ReplaceAll(b.name, "Ssh", "SSH")
	switch b.id {
	case createSecurityGroupOperation:
		out.WriteString("// CreateSecurityGroup requests a group and checks its ID when the caller supplied a name.\n")
	case "createWebhookSubscription":
		out.WriteString("// CreateWebhookSubscription creates a subscription and returns its signing secret.\n")
	case updateSecurityGroupOperation:
		out.WriteString("// UpdateSecurityGroup applies the supplied fields and checks the returned group.\n")
	default:
		fmt.Fprintf(out, "// %s calls the %s operation.\n", name, b.id)
	}
	fmt.Fprintf(out, "func (c *Client) %s(%s) %s {\n", name, strings.Join(b.declaration, ", "), result)
}

func (b binding) writeCheckedCall(out *bytes.Buffer, receiver reflect.Type, paging *pagination, imports map[string]string) error {
	name := b.name
	if checkedName := checkedMethodNames[b.id]; checkedName != "" {
		name = checkedName
	}
	method, ok := receiver.MethodByName(name)
	if !ok {
		return fmt.Errorf("%s has no method %s", receiver, name)
	}
	signature := method.Type
	results := signature.NumOut()
	if results < 2 || signature.Out(results-1) != reflect.TypeFor[error]() {
		return fmt.Errorf("unexpected result for %s: %s", b.name, signature)
	}
	arguments, err := b.checkedArguments(signature, imports)
	if err != nil {
		return err
	}
	b.writeDeclaration(out)
	client := checkedClientExpression(receiver, imports)
	call := fmt.Sprintf("%s.%s(%s)", client, name, strings.Join(arguments, ", "))
	if err := b.writeCheckedResult(out, signature, paging, call); err != nil {
		return err
	}
	out.WriteString("}\n\n")
	return nil
}

func checkedClientExpression(receiver reflect.Type, imports map[string]string) string {
	name := goName(receiver, imports)
	switch receiver {
	case reflect.TypeFor[project.Client]():
		return "project.FromClient(c.wire, c.policy)"
	case reflect.TypeFor[subnet.Client]():
		return "subnet.FromClient(c.wire, c.policy)"
	case reflect.TypeFor[securitygroup.Client]():
		return "securitygroup.FromClient(c.wire, c.policy)"
	case reflect.TypeFor[webhook.Writer]():
		return "webhook.WritesFromClient(c.wire, c.policy)"
	default:
		return fmt.Sprintf("(%s{Wire: c.wire, Policy: c.policy})", name)
	}
}

func (b binding) writeCheckedResult(out *bytes.Buffer, signature reflect.Type, paging *pagination, call string) error {
	if signature.NumOut() == 2 {
		return b.writeCheckedValue(out, signature.Out(0), paging, call)
	}
	if signature.NumOut() != 3 || signature.Out(1) != reflect.TypeFor[behavior.Response]() {
		return fmt.Errorf("unexpected result for %s: %s", b.name, signature)
	}
	if signature.Out(0).Kind() == reflect.Pointer {
		fmt.Fprintf(out, "value, _, err := %s\nif err != nil {\nreturn %s{}, err\n}\nreturn *value, nil\n", call, b.output)
	} else {
		fmt.Fprintf(out, "value, _, err := %s\nreturn value, err\n", call)
	}
	return nil
}

func (b binding) writeCheckedValue(out *bytes.Buffer, value reflect.Type, paging *pagination, call string) error {
	switch value {
	case reflect.TypeFor[project.Receipt]():
		fmt.Fprintf(out, "receipt, err := %s\nreturn receipt.Project, err\n", call)
		return nil
	case reflect.TypeFor[behavior.Result[cluster.Observation]](), reflect.TypeFor[behavior.Result[cluster.Page]](),
		reflect.TypeFor[subnet.Receipt[subnet.Subnet]](), reflect.TypeFor[webhook.CreateReceipt](), reflect.TypeFor[webhook.RotationReceipt]():
		fmt.Fprintf(out, "receipt, err := %s\nreturn receipt.Value, err\n", call)
		return nil
	case reflect.TypeFor[subnet.Receipt[subnet.Page]]():
		if paging == nil || paging.requiredArray == "" {
			return fmt.Errorf("checked %s receipt requires an item array", b.name)
		}
		b.writePageReceipt(out, call, *paging)
		return nil
	case reflect.TypeFor[securitygroup.Receipt]():
		fmt.Fprintf(out, "receipt, err := %s\nif err != nil {\nreturn %s{}, err\n}\n", call, b.output)
		fmt.Fprintf(out, "if err := receipt.Group.CheckRuleLists(receipt.Answer.HTTP, receipt.Answer.Body, %q); err != nil {\nreturn %s{}, err\n}\n", b.id, b.output)
		out.WriteString("return receipt.Group, nil\n")
		return nil
	}
	model := sharedModels[b.output]
	switch {
	case value == reflect.TypeFor[behavior.Response]() && b.output == "":
		fmt.Fprintf(out, "answer, err := %s\nif err != nil {\nreturn err\n}\nreturn behavior.ExpectStatus(answer, %q, %s)\n", call, b.id, b.success)
	case value == model.target && !model.alias:
		fmt.Fprintf(out, "value, err := %s\nreturn %s(value), err\n", call, b.output)
	default:
		fmt.Fprintf(out, "return %s\n", call)
	}
	return nil
}

func (b binding) checkedArguments(signature reflect.Type, imports map[string]string) ([]string, error) {
	if b.id == listSecurityGroupsOperation {
		if signature.NumIn() < 3 || signature.In(2).Kind() != reflect.Bool {
			return nil, fmt.Errorf("checked %s requires a completeness argument", b.name)
		}
		return append([]string{b.arguments[0], "true"}, b.arguments[1:]...), nil
	}
	scopeType := reflect.TypeFor[vpcref.Reference]()
	if signature.NumIn() < 3 || signature.In(2) != scopeType {
		return b.arguments, nil
	}
	if len(b.arguments) < 4 || !slices.Equal(b.arguments[1:4], []string{"region", "project", "vpcID"}) {
		return nil, fmt.Errorf("checked %s requires region, project and VPC path parameters", b.name)
	}
	local := fmt.Sprintf("%s{Region: region, Project: project, ID: vpcID}", goName(scopeType, imports))
	return append([]string{b.arguments[0], local}, b.arguments[4:]...), nil
}

func (b binding) writePageReceipt(out *bytes.Buffer, call string, paging pagination) {
	fmt.Fprintf(out, "receipt, err := %s\nif err != nil {\nreturn %s{}, err\n}\n", call, b.output)
	fmt.Fprintf(out, "if receipt.Value.%s == nil {\nreturn %s{}, k0rdent.NewAPIErrorWithMessage(receipt.Answer.HTTP, receipt.Answer.Body, %q, %q)\n}\n",
		paging.items, b.output, b.id, "response is missing required array "+paging.requiredArray)
	fmt.Fprintf(out, "return %s(receipt.Value), nil\n", b.output)
}

func (b binding) write(out *bytes.Buffer, paging *pagination) {
	b.writeDeclaration(out)
	if b.typedBody {
		b.writeTypedBodyCall(out)
		return
	}
	switch {
	case b.output == "":
		fmt.Fprintf(out, "return c.noContent(ctx, %q, %q, ", b.method, b.id)
	case paging != nil && paging.requiredArray != "":
		paging.writePageCall(out, b)
	default:
		fmt.Fprintf(out, "return behavior.Call[%s](ctx, c.policy, %q, %q, ", b.output, b.method, b.id)
	}
	out.WriteString("func(attempt context.Context) (*http.Response, error) {\n")
	arguments := slices.Clone(b.arguments)
	arguments[0] = attemptArgument
	if b.bodyOptional {
		var withoutBody []string
		for i, name := range arguments {
			switch name {
			case "body":
				withoutBody = append(withoutBody, `"application/json"`, "nil")
				arguments[i] = "*body"
			case "reqEditors...":
				withoutBody = append(withoutBody, "behavior.WithoutBody(reqEditors)...")
			default:
				withoutBody = append(withoutBody, name)
			}
		}
		fmt.Fprintf(out, "if body == nil { return c.wire.%sWithBody(%s) }\n", b.name, strings.Join(withoutBody, ", "))
	}
	fmt.Fprintf(out, "return c.wire.%s(%s)\n}, %s)\n}\n\n", b.name, strings.Join(arguments, ", "), b.success)
}

func (b binding) writeTypedBodyCall(out *bytes.Buffer) {
	fmt.Fprintf(out, "return behavior.CallJSON[%s](ctx, c.policy, %q, %q, body, ", b.output, b.method, b.id)
	out.WriteString("func(attempt context.Context, payload io.Reader) (*http.Response, error) {\n")
	arguments := []string{attemptArgument}
	for _, arg := range b.arguments[1:] {
		if arg == "body" {
			arguments = append(arguments, `"application/json"`, "payload")
		} else {
			arguments = append(arguments, arg)
		}
	}
	fmt.Fprintf(out, "return c.wire.%sWithBody(%s)\n}, %s)\n}\n\n", b.name, strings.Join(arguments, ", "), b.success)
}
