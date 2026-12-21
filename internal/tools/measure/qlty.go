package main

import (
	"bytes"
	"go/ast"
	"go/token"
	"slices"
	"sort"
	"strings"
)

const qltyVersion = "v0.677.0"

func qltySource(name string) bool {
	return !strings.Contains("/"+name, "/testdata/")
}

const (
	functionParameters = iota
	booleanLogic
	fileComplexity
)

var qltyMeasures = [...]string{functionParameters: "function-parameters", booleanLogic: "boolean-logic", fileComplexity: "file-complexity"}

type qltyThresholds [len(qltyMeasures)]int

func defaultQltyThresholds() qltyThresholds {
	return qltyThresholds{functionParameters: 6, booleanLogic: 4, fileComplexity: 50}
}

type qltyFinding struct {
	start, end token.Position
	count      int
}

type qltyFindings [len(qltyMeasures)][]qltyFinding

func (thresholds qltyThresholds) scan(file *ast.File, positions *token.File, body []byte) qltyFindings {
	var findings qltyFindings
	visitor := qltyExpressions{thresholds: thresholds, file: positions, comments: file.Comments, findings: &findings}
	ast.Walk(visitor, file)
	complexity := qltyComplexity{}
	ast.Walk(qltyScope{complexity: &complexity}, file)
	if complexity.count >= thresholds[fileComplexity] {
		start := positions.PositionFor(positions.Pos(len(body)-len(bytes.TrimLeft(body, " \t\r\n\v\f"))), false)
		end := positions.PositionFor(positions.Pos(len(body)), false)
		if len(body) > 0 && body[len(body)-1] == '\n' {
			end.Line++
			end.Column = 1
		}
		findings[fileComplexity] = []qltyFinding{{start, end, complexity.count}}
	}
	return findings
}

type qltyExpressions struct {
	thresholds qltyThresholds
	file       *token.File
	comments   []*ast.CommentGroup
	findings   *qltyFindings
	depth      int
}

func (v qltyExpressions) Visit(node ast.Node) ast.Visitor {
	switch n := node.(type) {
	case *ast.FuncDecl:
		if count := v.parameterCount(n.Type.Params); count >= v.thresholds[functionParameters] {
			v.record(functionParameters, n.Type.Params, count)
		}
	case *ast.BinaryExpr:
		if logicalOperator(n.Op) {
			v.depth++
			if v.depth == v.thresholds[booleanLogic] {
				v.record(booleanLogic, n, v.depth)
			}
		}
	}
	return v
}

func (v qltyExpressions) parameterCount(params *ast.FieldList) int {
	// Qlty counts named children of the parameter list: fields and comments
	// between fields. A comment inside a field belongs to that field's subtree.
	count := len(params.List)
	first := sort.Search(len(v.comments), func(i int) bool {
		return v.comments[i].End() > params.Opening
	})
	for _, group := range v.comments[first:] {
		if group.Pos() >= params.Closing {
			break
		}
		for _, comment := range group.List {
			if comment.Pos() > params.Opening && comment.Pos() < params.Closing &&
				!slices.ContainsFunc(params.List, func(field *ast.Field) bool {
					return field.Pos() < comment.Pos() && comment.Pos() < field.End()
				}) {
				count++
			}
		}
	}
	return count
}

func (v qltyExpressions) record(measure int, node ast.Node, count int) {
	start := v.file.PositionFor(node.Pos(), false)
	end := v.file.PositionFor(node.End(), false)
	v.findings[measure] = append(v.findings[measure], qltyFinding{start, end, count})
}

func logicalOperator(op token.Token) bool {
	return op == token.LAND || op == token.LOR
}
