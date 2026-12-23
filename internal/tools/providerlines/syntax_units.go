package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"
)

// The round 9 source has 54,975 raw CRUD units under this census and had
// 15,237 raw CRUD lines. Keep this scale fixed as the source changes.
const unitsPerLine = 54975.0 / 15237.0

type bodySpan struct{ start, end int }

type ownedUnits struct {
	raw    int
	owners shares
}

type syntaxMeasurement struct {
	code, comments int
	ownedUnits
}

type bodyMeasurement struct {
	units int
	share shares
}

func measureSyntax(set *token.FileSet, source *ast.File, reached []reachableBody) (syntaxMeasurement, error) {
	census := syntaxCensus{
		file:    set.File(source.Pos()),
		pending: spanOwnership(reached),
		owners:  make(map[ast.Node]*bodyMeasurement, len(reached)),
	}
	ast.PreorderStack(source, nil, census.count)
	if len(census.pending) != 0 {
		return syntaxMeasurement{}, fmt.Errorf("could not map %d reached bodies in %s", len(census.pending), census.file.Name())
	}
	return syntaxMeasurement{census.code, commentLines(source), census.owned()}, nil
}

type syntaxCensus struct {
	file    *token.File
	pending map[bodySpan]shares
	owners  map[ast.Node]*bodyMeasurement
	bodies  []*bodyMeasurement
	code    int
}

func (census *syntaxCensus) count(node ast.Node, ancestors []ast.Node) bool {
	if len(ancestors) > 0 && inferredType(node, ancestors[len(ancestors)-1]) {
		return false
	}
	if len(census.pending) != 0 {
		if body := functionBlock(node); body != nil {
			census.claim(node, body)
		}
	}
	units := syntaxUnits(node)
	census.code += units
	if units != 0 && len(census.owners) != 0 {
		if body := enclosingBody(node, ancestors, census.owners); body != nil {
			body.units += units
		}
	}
	return true
}

func (census *syntaxCensus) claim(node ast.Node, block *ast.BlockStmt) {
	span := sourceSpan(census.file, node)
	if share, found := census.pending[span]; found {
		body := &bodyMeasurement{share: share}
		// Signatures contribute to the file total. Only the body executes
		// under its lifecycle callers.
		census.owners[block] = body
		census.bodies = append(census.bodies, body)
		delete(census.pending, span)
	}
}

func (census *syntaxCensus) owned() ownedUnits {
	var total ownedUnits
	for _, body := range census.bodies {
		if body.share == (shares{}) {
			continue
		}
		total.raw += body.units
		for role, fraction := range body.share {
			total.owners[role] += float64(body.units) * fraction
		}
	}
	return total
}

func commentLines(source *ast.File) int {
	var count int
	for _, group := range source.Comments {
		for line := range strings.SplitSeq(group.Text(), "\n") {
			if strings.TrimSpace(line) != "" {
				count++
			}
		}
	}
	return count
}

func enclosingBody(node ast.Node, ancestors []ast.Node, owners map[ast.Node]*bodyMeasurement) *bodyMeasurement {
	body := owners[node]
	for i := len(ancestors) - 1; body == nil && i >= 0; i-- {
		body = owners[ancestors[i]]
	}
	return body
}

// A binding or a literal can spell out a type already implied by its context.
// Count its values and fields the same way with either spelling.
func inferredType(node, parent ast.Node) bool {
	switch parent := parent.(type) {
	case *ast.CompositeLit:
		return parent.Type == node
	case *ast.ValueSpec:
		return parent.Type == node
	default:
		return false
	}
}

// Count operations and operands, independent of where Go lets a statement
// start or end. A new binding gets its cost from its value, or from its slot
// when it has no separate value. An explicit write pays for each destination.
func syntaxUnits(node ast.Node) int {
	switch n := node.(type) {
	case *ast.AssignStmt:
		if n.Tok == token.DEFINE {
			return bindingSlots(len(n.Lhs), n.Rhs)
		}
		return len(n.Lhs) + bareValues(n.Rhs)
	case *ast.ValueSpec:
		return bindingSlots(len(n.Names), n.Values)
	case *ast.CallExpr:
		return 1 + len(n.Args)
	case *ast.CompositeLit:
		return 1 + len(n.Elts)
	case *ast.Field:
		return max(1, len(n.Names))
	case *ast.CaseClause:
		return 1 + len(n.List)
	case *ast.File, *ast.FuncDecl, *ast.FuncLit, *ast.TypeSpec, *ast.BasicLit,
		*ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.Ellipsis,
		*ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr, *ast.SliceExpr,
		*ast.StarExpr, *ast.TypeAssertExpr, *ast.UnaryExpr, *ast.BinaryExpr,
		*ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt,
		*ast.ForStmt, *ast.RangeStmt, *ast.CommClause, *ast.IncDecStmt,
		*ast.SendStmt, *ast.GoStmt, *ast.DeferStmt, *ast.BranchStmt, *ast.LabeledStmt, *ast.ReturnStmt:
		return 1
	default:
		return 0
	}
}

func bindingSlots(names int, values []ast.Expr) int {
	return max(0, names-len(values)) + bareValues(values)
}

func bareValues(values []ast.Expr) int {
	var count int
	for _, value := range values {
		if _, bare := ast.Unparen(value).(*ast.Ident); bare {
			count++
		}
	}
	return count
}

func spanOwnership(reached []reachableBody) map[bodySpan]shares {
	owners := make(map[bodySpan]shares, len(reached))
	for _, body := range reached {
		owners[bodySpan{body.start, body.end}] = body.owners
	}
	return owners
}

func sourceSpan(file *token.File, node ast.Node) bodySpan {
	return bodySpan{file.Offset(node.Pos()), file.Offset(node.End())}
}

func functionBlock(node ast.Node) *ast.BlockStmt {
	switch fn := node.(type) {
	case *ast.FuncDecl:
		return fn.Body
	case *ast.FuncLit:
		return fn.Body
	default:
		return nil
	}
}
