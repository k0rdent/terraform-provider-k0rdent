package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
)

var (
	topLevel  = rx(`^(func|type|var|const|import|package)\b`)
	funcHead  = rx(`^func\s*(?:\(\s*(?:\w+\s+)?\*?\s*(\w+)[^)]*\)\s*)?(\w+)`)
	declHead  = rx(`^(?:type|var|const)\s+([A-Za-z_]\w*)`)
	groupName = rx(`^\s*([A-Za-z_]\w*(?:\s*,\s*[A-Za-z_]\w*)*)`)
)

type declaration struct {
	kind, name, receiver string
	identity             string
	text                 strings.Builder
	model                bool
	names                []string
	lines, depth         int
}

func parseSource(name string, raw []byte) ([]*declaration, int, error) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, raw, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, 0, err
	}
	code, text := sourceMasks(set, file, raw)
	identities := make(map[int]string, len(file.Decls))
	for _, decl := range file.Decls {
		identities[set.PositionFor(decl.Pos(), false).Offset] = rewriteDeclarationIdentity(decl)
	}
	decls, comments := splitDeclarations(raw, code, text, identities)
	return decls, comments, nil
}

func rewriteDeclarationIdentity(decl ast.Decl) string {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if decl.Recv != nil && len(decl.Recv.List) > 0 {
			if receiver := receiverTypeName(decl.Recv.List[0].Type); receiver != "" {
				return receiver + "." + decl.Name.Name
			}
		}
		return decl.Name.Name
	case *ast.GenDecl:
		if decl.Tok != token.VAR && decl.Tok != token.CONST && decl.Tok != token.TYPE {
			return ""
		}
		var names []string
		for _, spec := range decl.Specs {
			switch spec := spec.(type) {
			case *ast.ValueSpec:
				for _, name := range spec.Names {
					names = append(names, name.Name)
				}
			case *ast.TypeSpec:
				names = append(names, spec.Name.Name)
			}
		}
		return decl.Tok.String() + "." + strings.Join(names, ",")
	default:
		return ""
	}
}

func receiverTypeName(expr ast.Expr) string {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return expr.Name
	case *ast.StarExpr:
		return receiverTypeName(expr.X)
	case *ast.IndexExpr:
		return receiverTypeName(expr.X)
	case *ast.IndexListExpr:
		return receiverTypeName(expr.X)
	default:
		return ""
	}
}

// The classifier sees punctuation at the opening quote and blanks the rest.
func sourceMasks(set *token.FileSet, file *ast.File, raw []byte) ([]byte, []byte) {
	code := bytes.Clone(raw)
	for _, group := range file.Comments {
		for _, comment := range group.List {
			start := set.PositionFor(comment.Pos(), false).Offset
			blank(code[start:commentEnd(raw, start)])
		}
	}
	text := bytes.Clone(code)
	for node := range ast.Preorder(file) {
		lit, ok := node.(*ast.BasicLit)
		if ok && (lit.Kind == token.STRING || lit.Kind == token.CHAR) {
			start := set.PositionFor(lit.Pos(), false).Offset
			blank(text[start+1 : literalEnd(raw, start, lit.Value)])
		}
	}
	return code, text
}

func commentEnd(raw []byte, start int) int {
	if raw[start+1] == '/' {
		if newline := bytes.IndexByte(raw[start:], '\n'); newline >= 0 {
			return start + newline
		}
		return len(raw)
	}
	return start + bytes.Index(raw[start+2:], []byte("*/")) + 4
}

func literalEnd(raw []byte, start int, value string) int {
	if raw[start] == '`' {
		return start + bytes.IndexByte(raw[start+1:], '`') + 2
	}
	return start + len(value)
}

func blank(source []byte) {
	for i, b := range source {
		if b != '\n' {
			source[i] = ' '
		}
	}
}

func splitDeclarations(raw, code, text []byte, identities map[int]string) ([]*declaration, int) {
	var decls []*declaration
	var current *declaration
	comments, offset := 0, 0
	for line := range strings.SplitSeq(string(code), "\n") {
		n := len(line)
		if strings.TrimSpace(line) != "" {
			lexical := string(text[:n])
			if kind := newDeclaration(current, lexical); kind != "" {
				current = &declaration{kind: kind, identity: identities[offset]}
				decls = append(decls, current)
			}
			current.addLine(line, lexical)
		} else if len(bytes.TrimSpace(raw[:n])) != 0 {
			comments++
		}
		step := min(n+1, len(text))
		text, raw = text[step:], raw[step:]
		offset += step
	}
	for _, decl := range decls {
		decl.findNames()
	}
	return decls, comments
}

func newDeclaration(current *declaration, line string) string {
	if current == nil {
		return "package"
	}
	if current.depth != 0 {
		return ""
	}
	return topLevel.FindString(line)
}

func (d *declaration) addLine(code, text string) {
	if d.depth == 1 && (d.kind == "type" || d.kind == "var" || d.kind == "const") {
		if match := groupName.FindStringSubmatch(text); match != nil {
			for _, name := range strings.Split(match[1], ",") {
				d.names = append(d.names, strings.TrimSpace(name))
			}
		}
	}
	d.depth += strings.Count(text, "(") + strings.Count(text, "[") + strings.Count(text, "{")
	d.depth -= strings.Count(text, ")") + strings.Count(text, "]") + strings.Count(text, "}")
	d.model = d.model || d.kind == "type" && strings.Contains(code, `tfsdk:"`)
	d.text.WriteString(text + "\n")
	d.lines++
}

func (d *declaration) head() string {
	lines := strings.SplitN(strings.TrimSuffix(d.text.String(), "\n"), "\n", 7)
	return strings.Join(lines[:min(6, len(lines))], " ")
}

func (d *declaration) findNames() {
	if d.kind == "func" {
		if match := funcHead.FindStringSubmatch(d.head()); match != nil {
			d.receiver, d.name = match[1], match[2]
			if d.receiver == "" {
				d.names = append(d.names, d.name)
			}
		}
	} else if match := declHead.FindStringSubmatch(d.head()); match != nil {
		d.name = match[1]
		d.names = append(d.names, d.name)
	}
}

// The prefix captures the previous rune when it is outside the legacy word alphabet.
var reference = rx(`(?:^|([^\pL\pN_]))(?:([a-z_]\w*)\.([A-Z]\w*)|([A-Za-z_]\w*))`)
