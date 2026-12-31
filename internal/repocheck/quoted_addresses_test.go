package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// unquotedAddress finds a command that prints an address without single quotes.
// zsh reads the brackets of an address such as k0rdent_network.n[0] as a pattern
// and then doesn't run the command, and double quotes end at the key of n["a"].
const addressCommand = `((terraform|tofu)( -chdir=\S+)? (state (rm|show|mv)|import|untaint|taint)( -[a-z-]+(=('[^'\n]*'|[^\s'<]\S*))?)* |state mv( -\S+)* '[^'\n]+' |-(target|replace)[= ])`

var unquotedAddress = regexp.MustCompile(addressCommand +
	`(<|ADDRESS|%[sq]|\\?"|[a-z][a-z0-9_]*\.[a-z_<%])`)
var posixAddress = regexp.MustCompile(addressCommand + "'")

var windowsInlineCommand = regexp.MustCompile("(?i)in Windows cmd\\.exe, use `([^`]+)`")
var windowsQuotedArg = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)

func TestPrintedCommandsQuoteTheAddress(t *testing.T) {
	t.Parallel()
	for command, unquoted := range map[string]bool{
		"terraform state rm <address>":                                                           true,
		"terraform state rm '<address>'":                                                         false,
		"terraform state mv '<a>' <b>":                                                           true,
		"terraform state mv '<a>' '<b>'":                                                         false,
		"terraform apply -replace=<address>":                                                     true,
		"terraform apply -replace='<address>'":                                                   false,
		"terraform import k0rdent_network.a x":                                                   true,
		"terraform import 'k0rdent_network.a' x":                                                 false,
		"terraform import module.a.k0rdent_network.a x":                                          true,
		"terraform state show data.k0rdent_region.a":                                             true,
		"terraform state rm -dry-run <address>":                                                  true,
		"terraform state rm -dry-run '<address>'":                                                false,
		"terraform import -var-file=a.tfvars module.a.b.c x":                                     true,
		"terraform import -var-file=a.tfvars 'module.a.b.c' x":                                   false,
		"terraform plan -target <address>":                                                       true,
		"terraform plan -target '<address>'":                                                     false,
		"terraform plan -target=module.a":                                                        true,
		"tofu state rm <address>":                                                                true,
		"terraform -chdir=a untaint k0rdent_network.a":                                           true,
		"terraform untaint %s":                                                                   true,
		"terraform untaint %q":                                                                   true,
		"terraform untaint '%s'":                                                                 false,
		`terraform untaint "k0rdent_network.a"`:                                                  true,
		"terraform state mv 'a' k0rdent_network.b":                                               true,
		"`terraform import` is for existing objects":                                             false,
		"with `-target` or `-replace`":                                                           false,
		"in Windows cmd.exe, use `terraform untaint \"<address>\"`":                              false,
		"in Windows cmd.exe, use `terraform untaint <address>`":                                  true,
		"in Windows cmd.exe, use `terraform untaint '<address>'`":                                true,
		"in Windows cmd.exe, use `terraform untaint \"<address>`":                                true,
		"in Windows cmd.exe, use `terraform state mv \"<a>\" <b>`":                               true,
		"in Windows cmd.exe, use `terraform state mv \"<a>\" '<b>'`":                             true,
		"in Windows cmd.exe, use `terraform state mv \"<a>\" \"<b>\"`":                           false,
		"in Windows cmd.exe, use `terraform state rm \"k0rdent_network.example[\"blue\"]\"`":     true,
		"in Windows cmd.exe, use `terraform state rm \"k0rdent_network.example[\\\"blue\\\"]\"`": false,
		"terraform untaint <address>. In Windows cmd.exe, use `terraform untaint \"<address>\"`": true,
	} {
		if got := addressQuoteProblem(command) != ""; got != unquoted {
			t.Errorf("%s: unquoted = %t, want %t", command, got, unquoted)
		}
	}
	root := repoRoot(t)
	for _, dir := range []string{"internal/provider", "templates", "examples", "docs"} {
		read := 0
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || strings.HasSuffix(path, "_test.go") {
				return err
			}
			switch filepath.Ext(path) {
			case ".go", ".tmpl", ".sh", ".tf", ".md":
			default:
				return nil
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			read++
			if dir == "internal/provider" && filepath.Ext(path) == ".go" {
				checkProviderCommandForms(t, path, text)
			}
			for i, line := range strings.Split(string(text), "\n") {
				if found := addressQuoteProblem(line); found != "" {
					t.Errorf("%s:%d prints %q without a quote before the address", path, i+1, found)
				}
			}
			return nil
		})
		if err != nil || read == 0 {
			t.Fatalf("%s: read %d files, %v", dir, read, err)
		}
	}
}

// A Windows variant is labeled in the rendered prose. Check its double
// quotes independently, then apply the POSIX rule to the surrounding text.
func addressQuoteProblem(line string) string {
	var problem string
	posix := windowsInlineCommand.ReplaceAllStringFunc(line, func(variant string) string {
		command := windowsInlineCommand.FindStringSubmatch(variant)[1]
		if windowsAddressQuoteProblem(command) {
			problem = command
		}
		return ""
	})
	if problem != "" {
		return problem
	}
	return unquotedAddress.FindString(posix)
}

// Mask each complete cmd.exe argument for the POSIX address matcher, but
// first reject single quotes or adjacent fragments outside argument quotes.
func windowsAddressQuoteProblem(command string) bool {
	for _, quote := range windowsQuotedArg.FindAllStringIndex(command, -1) {
		end := quote[1]
		if end < len(command) && command[end] != ' ' && command[end] != '\t' {
			return true
		}
	}
	masked := windowsQuotedArg.ReplaceAllString(command, "windows-argument")
	if strings.ContainsAny(masked, "\"'") {
		return true
	}
	return unquotedAddress.MatchString(windowsQuotedArg.ReplaceAllString(command, "'address'"))
}

// Require provider command literals with a single-quoted address to also
// render a cmd.exe form. The POSIX quote check still scans every source line.
func checkProviderCommandForms(t *testing.T, path string, source []byte) {
	t.Helper()
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, path, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if name, ok := n.Fun.(*ast.Ident); ok && name.Name == "shellCommands" {
				return false
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				value, err := strconv.Unquote(n.Value)
				if err != nil {
					t.Fatal(err)
				}
				if posixAddress.MatchString(value) {
					t.Errorf("%s prints a POSIX-only address. Use shellCommands to include the Windows cmd.exe form", files.Position(n.Pos()))
				}
			}
		}
		return true
	})
}
