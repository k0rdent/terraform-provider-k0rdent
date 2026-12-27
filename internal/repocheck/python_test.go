package repocheck

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

var (
	pythonSuffix  = regexp.MustCompile(`^\.(?:py[iwxz]?|ipynb)$`)
	pythonCommand = regexp.MustCompile(`^(?:py|(?:i?pythonw?|pypy)(?:[0-9]+(?:\.[0-9]+)*[a-z]?)?(?:[-_][a-z0-9][a-z0-9_-]*)?)$`)
	commandToken  = regexp.MustCompile(`[0-9]*(?:>>|<<|<>|>|<)|(?:"[^"\\]*(?:\\.[^"\\]*)*"|'[^']*'|\\.|[^[:space:]"'\\<>();|&\x60])+`)
	shellBoundary = regexp.MustCompile(`"[^"\\]*(?:\\.[^"\\]*)*"|'[^']*'|\\.|(?:^|[ \t])#.*|\$\(|[;&|()\x60]`)
	shellAssign   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*=`)
	shellRedirect = regexp.MustCompile(`^[0-9]*[<>]`)
)

func isPythonFile(name string) bool {
	return pythonSuffix.MatchString(strings.ToLower(filepath.Ext(name)))
}

func runsPython(command string) bool {
	return pythonInCommand(commandToken.FindAllString(command, -1))
}

func pythonInCommand(words []string) bool {
	for len(words) > 0 {
		word, rest := words[0], words[1:]
		if shellRedirect.MatchString(word) {
			words = rest[min(1, len(rest)):]
			continue
		}
		if shellAssign.MatchString(word) {
			words = rest
			continue
		}
		switch word {
		case "if", "then", "elif", "else", "while", "until", "do", "!", "{", "time":
			words = rest
			continue
		}
		switch filepath.Base(strings.ToLower(strings.Trim(word, `"'`))) {
		case "env":
			return envRunsPython(rest)
		case "sh", "bash", "dash", "ash", "ksh", "zsh":
			return pythonShellCommand(rest)
		case "uv":
			return len(rest) > 0 && rest[0] == "run" && uvRunsPython(rest[1:])
		case "uvx":
			return uvRunsPython(rest)
		case "timeout":
			args := afterShellOptions(rest, "-k", "--kill-after", "-s", "--signal")
			return len(args) > 1 && pythonInCommand(args[1:]) // Skip the duration.
		case "exec":
			words = afterShellOptions(rest, "-a")
		case "sudo":
			words = afterShellOptions(rest, "-u", "--user", "-g", "--group", "-h", "--host", "-C", "--close-from", "-D", "--chdir")
		case "nice":
			words = afterShellOptions(rest, "-n", "--adjustment")
		case "xargs":
			words = afterShellOptions(rest, "-a", "--arg-file", "-d", "--delimiter", "-E", "-e", "-I", "-i", "-L", "-l", "-n", "-P", "-s")
		case "nohup":
			words = afterShellOptions(rest)
		case "command":
			if len(rest) > 0 && (rest[0] == "-v" || rest[0] == "-V") {
				return false
			}
			words = afterShellOptions(rest)
		default:
			return pythonInterpreter(word)
		}
	}
	return false
}

func pythonInterpreter(word string) bool {
	return pythonCommand.MatchString(filepath.Base(strings.ToLower(strings.Trim(word, `"'`))))
}

func afterShellOptions(args []string, optionsWithValue ...string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		option := args[0]
		args = args[1:]
		if option == "--" {
			break
		}
		if slices.Contains(optionsWithValue, option) && len(args) > 0 {
			args = args[1:]
		}
	}
	return args
}

func uvRunsPython(args []string) bool {
	for len(args) > 0 {
		arg, rest := args[0], args[1:]
		switch arg {
		case "-m", "--module", "-s", "--script", "--gui-script", "-":
			return true
		case "--":
			return len(rest) > 0 && uvPythonCommand(rest)
		case "-p", "--python", "-w", "--with", "--with-editable", "--with-requirements",
			"--env-file", "--directory", "--project", "--package", "--extra", "--no-extra",
			"--group", "--no-group", "--only-group", "--python-platform", "--no-editable-package", "--from":
			// These options consume a separate value when used without '='.
			rest = rest[min(1, len(rest)):]
		default:
			if !strings.HasPrefix(arg, "-") {
				return uvPythonCommand(args)
			}
		}
		args = rest
	}
	return false
}

func uvPythonCommand(args []string) bool {
	ext := filepath.Ext(strings.Trim(args[0], `"'`))
	return ext == ".py" || ext == ".pyw" || pythonInCommand(args)
}

func pythonShellCommand(tokens []string) bool {
	for i, flag := range tokens {
		if !strings.HasPrefix(flag, "-") || flag == "--" {
			return false
		}
		if !strings.HasPrefix(flag, "--") && strings.Contains(flag, "c") && i+1 < len(tokens) {
			return pythonShellLine(strings.Trim(tokens[i+1], `"'`)) != 0
		}
	}
	return false
}

func envRunsPython(tokens []string) bool {
	for len(tokens) > 0 {
		token := tokens[0]
		rest := tokens[1:]
		switch {
		case token == "--":
			return pythonInCommand(rest)
		case token == "-u" || token == "--unset" || token == "-C" || token == "--chdir" || token == "-a" || token == "--argv0":
			rest = rest[min(1, len(rest)):]
		case token == "-S" || token == "--split-string":
			return len(rest) > 0 && runsPython(strings.Trim(rest[0], `"'`))
		case strings.HasPrefix(token, "--split-string="):
			return runsPython(strings.Trim(strings.TrimPrefix(token, "--split-string="), `"'`))
		case strings.HasPrefix(token, "-S"):
			return runsPython(strings.Trim(strings.TrimPrefix(token, "-S"), `"'`))
		case !strings.HasPrefix(token, "-") && !shellAssign.MatchString(token):
			return pythonInCommand(tokens)
		}
		tokens = rest
	}
	return false
}

func exampleRunsPython(line string) bool {
	start := 0
	for _, match := range shellBoundary.FindAllStringIndex(line, -1) {
		marker := strings.TrimSpace(line[match[0]:match[1]])
		switch marker[0] {
		case '"', '\'', '\\':
			continue
		}
		if runsPython(line[start:match[0]]) {
			return true
		}
		if marker[0] == '#' {
			return false
		}
		start = match[1]
	}
	return runsPython(line[start:])
}

func TestExamplesDoNotRunPython(t *testing.T) {
	t.Parallel()
	dir := repoRoot(t)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name := range strings.SplitSeq(gitIn(t, dir, "ls-files", "-z", "--", "examples/"), "\x00") {
		if name == "" {
			continue
		}
		if isPythonFile(name) {
			t.Errorf("%s: Python files are not allowed in examples", name)
			continue
		}
		line, err := pythonExample(root, name)
		if err != nil {
			t.Fatal(err)
		}
		if line != 0 {
			t.Errorf("%s:%d: example runs Python", name, line)
		}
	}
}

func pythonExample(root *os.Root, name string) (int, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return 0, err
	}
	raw, err := root.ReadFile(name)
	if err != nil {
		return 0, err
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	shebang, script := strings.CutPrefix(first, "#!")
	if script && runsPython(shebang) {
		return 1, nil
	}
	if strings.HasSuffix(name, ".tf.json") || strings.HasSuffix(name, ".tofu.json") {
		file, diags := hclparse.NewParser().ParseJSON(raw, name)
		return checkPythonLocalExec(file, diags)
	}
	switch filepath.Ext(name) {
	case ".tf", ".tofu":
		file, diags := hclparse.NewParser().ParseHCL(raw, name)
		return checkPythonLocalExec(file, diags)
	case ".sh", ".bash", ".zsh":
		script = true
	}
	if script {
		return pythonShellLine(string(raw)), nil
	}
	return 0, nil
}

func pythonShellLine(source string) int {
	line := 0
	for text := range strings.SplitSeq(source, "\n") {
		line++
		if exampleRunsPython(text) {
			return line
		}
	}
	return 0
}

func checkPythonLocalExec(file *hcl.File, diags hcl.Diagnostics) (int, error) {
	if diags.HasErrors() {
		return 0, diags
	}
	resources, _, diags := file.Body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "resource", LabelNames: []string{"type", "name"}},
	}})
	if diags.HasErrors() {
		return 0, diags
	}
	for _, resource := range resources.Blocks {
		provisioners, _, diags := resource.Body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
			{Type: "provisioner", LabelNames: []string{"type"}},
		}})
		if diags.HasErrors() {
			return 0, diags
		}
		for _, block := range provisioners.Blocks {
			if block.Labels[0] == "local-exec" {
				runs, err := pythonProvisioner(block.Body)
				if runs || err != nil {
					return block.DefRange.Start.Line, err
				}
			}
		}
	}
	return 0, nil
}

func pythonProvisioner(body hcl.Body) (bool, error) {
	attrs, diags := body.JustAttributes()
	if diags.HasErrors() {
		return false, diags
	}
	if attr := attrs["interpreter"]; attr != nil {
		words, diags := hcl.ExprList(attr.Expr)
		if diags.HasErrors() {
			// Terraform may obtain interpreter arguments from an expression.
			words = nil
		}
		command := make([]string, 0, len(words))
		for _, word := range words {
			value := literalCommand(word)
			if value == "" {
				break
			}
			command = append(command, value)
		}
		if pythonInCommand(command) {
			return true, nil
		}
	}
	attr := attrs["command"]
	return attr != nil && pythonShellLine(commandText(attr.Expr)) != 0, nil
}

// Replace unknown interpolations with one shell word and keep the rest of the template.
func commandText(expr hcl.Expression) string {
	if template, ok := expr.(*hclsyntax.TemplateExpr); ok {
		var command strings.Builder
		for _, part := range template.Parts {
			text := literalCommand(part)
			if text == "" {
				text = "__interpolation__"
			}
			command.WriteString(text)
		}
		return command.String()
	}
	return literalCommand(expr)
}

func literalCommand(expr hcl.Expression) string {
	value, diags := expr.Value(nil)
	if diags.HasErrors() || value.Type() != cty.String || value.IsNull() || !value.IsKnown() {
		return ""
	}
	return value.AsString()
}

func TestPythonExampleCommands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		command string
		runs    bool
	}{
		{`/usr/bin/env -u LANGUAGE python3.13t -V`, true},
		{`env -S "ipython3 --version"`, true},
		{`exec /usr/bin/pypy3 -V`, true},
		{`py -3 -V`, true},
		{`uv run demo.py`, true},
		{`uv run --python 3.12 -- "demo script.py"`, true},
		{`uv run --offline -m http.server`, true},
		{`uv run --script demo`, true},
		{`if python3 -V; then printf hello; fi`, true},
		{`echo "Sample command; python3 -V"`, false},
		{`echo python3 -V`, false},
		{`mkdir build/py && ls build/py`, false},
		{`terraform output -raw py`, false},
		{`echo hello # ; python3 -V`, false},
		{`>py echo hello`, false},
		{`echo $(python3 -V)`, true},
		{`VAR="with spaces" python3 -V`, true},
		{`timeout 60 python3 -V`, true},
		{`timeout -k 3 60 echo python3`, false},
		{`env -u py echo python3`, false},
		{`sudo -u py -- python3 -V`, true},
		{`command -v python3`, false},
		{`nohup python3 -V`, true},
		{`xargs python3 < list`, true},
		{`nice -n 5 python3 -V`, true},
		{`custom-wrapper /usr/bin/python3 -V`, false},
		{`sh -c "python3 -V"`, true},
		{`bash -ec "echo hello && python3 -V"`, true},
		{`python3-details.txt`, false},
		{`uv run terraform`, false},
		{`uv run terraform output -raw py`, false},
		{`uv run --python 3.12 -- python3 -V`, true},
		{`uvx python -V`, true},
		{`uv run --env-file config.py terraform plan demo.py`, false},
		{`PY=python3; "$PY" -V`, false},
	} {
		if got := exampleRunsPython(tc.command); got != tc.runs {
			t.Errorf("%q: detected Python = %t, want %t", tc.command, got, tc.runs)
		}
	}
	for _, src := range []string{
		`interpreter = ["/usr/bin/env", "python3", "-c"]`,
		`command = "python3 -c '${var.program}'"`,
	} {
		raw := []byte("res" + "ource \"terraform_data\" \"sample\" {\n provisioner \"local-exec\" {\n" + src + "\n}\n}\n")
		file, diags := hclparse.NewParser().ParseHCL(raw, "example.tf")
		if line, err := checkPythonLocalExec(file, diags); err != nil || line == 0 {
			t.Errorf("%q: interpreter was missed: %v", src, err)
		}
	}
}
