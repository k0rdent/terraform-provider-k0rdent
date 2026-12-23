package main

import (
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"strings"
)

const (
	schema = 'a'
	crud   = 'b'
	wait   = 'c'
	guard  = 'd'
)

var (
	generated   = rx(`^// Code generated .* DO NOT EDIT\.?\s*$`)
	supportDir  = rx(`(^|/)(docsections|fakeapi|fakedrift|testmatrix|apiaudit|statebackend|testutil|acctest|vpcsweeper|acceptance|tmpl|testsupport|testtemplate|teste2e|testmux|tools|cmd|scripts|hack|repocheck|devtf|auth|k0rdent)/`)
	supportFile = rx(`schema_docs|docsections|docgen|gen_docs|(^|_)testing\.go$|^sweep\w*\.go$|` +
		`^(credential_gate|deprecation|main|provider|config|auth|auth_method|client|transport|token_source|access_token_source|` +
		`connect|loginterceptor|logging|names|environment_meta|s3)\.go$`)
	serve           = rx(`\b(providerserver|plugin|tf5server|tf6server)\.Serve\(`)
	crudName        = rx(`^(Create|Read|Update|Delete|ImportState|Metadata|Configure|Open|Renew|Close|Invoke|List)$`)
	guardName       = rx(`^(ModifyPlan|ValidateConfig|ConfigValidators|Description|MarkdownDescription|PlanModify\w+|Validate\w*)$`)
	schemaName      = rx(`(?i)schema|attrtype|attributetype|objecttype|upgrader|mover|migrate|convert|attributes$|^expand|^flatten|(to|from)(model|state|api|terraform|tf|proto|sdk|plan|config)|(model|state|plan|config)(to|from)|^upgradestate$|^movestate$`)
	schemaNameCase  = rx(`From([A-Z]|$)|To[A-Z]|ViewOf$|(Request|Body|Payload|Input|Params)$`)
	schemaSignature = rx(`\)\s*(\*schema\.Resource|map\[string\]\*schema\.Schema)\s*\{`)
	waitName        = rx(`(?i)wait|poll|retry|retries|settle|backoff|await|until|resume|timeout|deadline|sleep`)
	guardNamePart   = rx(`(?i)valid|planmodif|requiresreplace|replace|guard|refus|reject|check|ensure|require|admit|conflict|forbid|prevent|protect|verify|confirm|identity|allow|deny|precondition|mismatch|problem|violation`)
	crudFactory     = rx(`(?i)^new\w*(resource|datasource|ephemeralresource|action|listresource)s?$|^(resource|datasource|data_source)\w*(create|read|update|delete|import|exists)\w*$`)
	apiCall         = rx(`WithResponse\(|connect\.NewRequest\(|\w*[cC]lient\w*(\(\))?(\.\w+)+\(|Api\.\w+\(|\.Execute\(\)|\.[sS]end\w*\(|\.Do\(|http\.NewRequest`)
	waitCall        = rx(`(?i)time\.(Sleep|After|NewTicker|NewTimer|Tick)\b|\bretry\.\w+\(|backoff`)
	conversion      = rx(`types\.\w+(Value|Null|Unknown)\w*\(|basetypes\.|\.Value(String|Bool|Int64|Int32|Float64|BigFloat)(Pointer)?\(\)|ElementsAs\(|\.As\(ctx|attr\.Value|schema\.\w+Attribute\{|\bd\.(Set|Get|GetOk)\(`)
	diagnostic      = rx(`AddError\(|AddAttributeError\(|AddWarning\(|AddAttributeWarning\(|NewErrorDiagnostic|NewAttributeErrorDiagnostic|NewWarningDiagnostic|diag\.(Errorf|FromErr)`)
)

func rx(pattern string) *regexp.Regexp {
	return regexp.MustCompile(strings.ReplaceAll(pattern, `\w`, `[\pL\pN_]`))
}

type bucketRule struct {
	bucket byte
	match  *regexp.Regexp
}

var declaredRules = []bucketRule{{crud, crudName}, {guard, guardName}, {schema, schemaName}, {schema, schemaNameCase}}
var remainingNameRules = []bucketRule{{wait, waitName}, {guard, guardNamePart}, {crud, crudFactory}}

var fileRules = []bucketRule{
	{wait, rx(`wait|retry|settle|resume|poll|backoff`)},
	{guard, rx(`valid|guard|modifier|replace|identity|own_object|conflict|admit|check|limits|mismatch`)},
	{schema, rx(`model|schema|expand|flatten|convert|state_history|upgrade|move|tags|storage_size|version_type`)},
	{crud, rx(`apierr|error|pages|list_calls|metadata|kubeconfig|relay`)},
}

func providerSource(name string) bool {
	return strings.HasPrefix(name, "internal/provider/") && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// Every path-level bucket is excluded from CRUD and from owning shared code.
func isSupport(name string, raw []byte) bool {
	return supportDir.MatchString(name) || supportFile.MatchString(path.Base(name)) || serve.Match(raw)
}

func isGenerated(raw []byte) bool {
	file, err := parser.ParseFile(token.NewFileSet(), "", raw, parser.ParseComments|parser.PackageClauseOnly)
	if err != nil {
		return false
	}
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		for _, comment := range group.List {
			if generated.MatchString(comment.Text) {
				return true
			}
		}
	}
	return false
}

func (d *declaration) bucket(fallback byte) byte {
	if d.model {
		return schema
	}
	if d.kind != "func" {
		return 0
	}
	if bucket := firstBucket(declaredRules, d.name); bucket != 0 {
		return bucket
	}
	if schemaSignature.MatchString(d.head()) {
		return schema
	}
	if bucket := firstBucket(remainingNameRules, d.name); bucket != 0 {
		return bucket
	}
	return contentBucket(d.text.String(), fallback)
}

func contentBucket(body string, fallback byte) byte {
	switch {
	case apiCall.MatchString(body):
		return crud
	case waitCall.MatchString(body):
		return wait
	}
	nc, nd := len(conversion.FindAllStringIndex(body, -1)), len(diagnostic.FindAllStringIndex(body, -1))
	switch {
	case nc > 0 && nc >= nd:
		return schema
	case nd > 0:
		return guard
	default:
		return fallback
	}
}

func firstBucket(rules []bucketRule, name string) byte {
	for _, rule := range rules {
		if rule.match.MatchString(name) {
			return rule.bucket
		}
	}
	return 0
}
