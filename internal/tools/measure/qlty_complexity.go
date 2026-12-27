package main

import (
	"go/ast"
	"go/token"
)

// Qlty's file check runs its cognitive visitor once at the file root.
// Both the score and the last logical operator persist across declarations.
type qltyComplexity struct {
	count    int
	operator token.Token
}

type qltyScope struct {
	complexity  *qltyComplexity
	function    string
	level       int
	alternative ast.Stmt
}

func (v qltyScope) Visit(node ast.Node) ast.Visitor {
	switch n := node.(type) {
	case *ast.FuncDecl:
		v.function = n.Name.Name
	case *ast.FuncLit:
		v.level++
	case *ast.IfStmt:
		if n == v.alternative {
			v.complexity.count++
		} else {
			v.nest()
		}
		v.alternative = n.Else
	case *ast.BlockStmt:
		if n == v.alternative {
			v.complexity.count++
		}
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		v.nest()
	case *ast.BranchStmt:
		if n.Label != nil {
			v.complexity.count++
		}
	case *ast.CallExpr:
		if v.callsCurrentFunction(n.Fun) {
			v.complexity.count++
		}
	case *ast.BinaryExpr:
		// Logical operator runs are scored in source order.
		ast.Walk(v, n.X)
		if logicalOperator(n.Op) && n.Op != v.complexity.operator {
			v.complexity.count++
			v.complexity.operator = n.Op
		}
		ast.Walk(v, n.Y)
		return nil
	}
	return v
}

func (v *qltyScope) nest() {
	v.level++
	v.complexity.count += v.level
}

func (v qltyScope) callsCurrentFunction(fun ast.Expr) bool {
	switch indexed := fun.(type) {
	case *ast.IndexExpr:
		fun = indexed.X
	case *ast.IndexListExpr:
		fun = indexed.X
	}
	name, ok := fun.(*ast.Ident)
	return ok && name.Name == v.function
}
