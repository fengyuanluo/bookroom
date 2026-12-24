package script

import (
	"errors"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
)

const maxASTRewriteDepth = 256

var errASTDepthExceeded = errors.New("script AST nesting depth limit exceeded")

type astRewriteKind uint8

const (
	astRewriteRegExp astRewriteKind = iota
	astRewritePlus
	astRewritePlusAssign
	astRewritePlusAssignDot
	astRewritePlusAssignBracket
	astRewriteTemplate
)

type astRewriteNode struct {
	kind     astRewriteKind
	start    int
	end      int
	lStart   int
	lEnd     int
	kStart   int
	kEnd     int
	rStart   int
	rEnd     int
	pattern  string
	flags    string
	ident    string
	quasis   []string
	exprs    [][2]int
	children []*astRewriteNode
}

func rewriteRegExpAndConcat(script string) string {
	out, err := rewriteRegExpAndConcatErr(script)
	if err != nil {
		return `throw new RangeError("script AST nesting depth limit exceeded");`
	}
	return out
}

func rewriteRegExpAndConcatErr(script string) (string, error) {
	if !strings.ContainsAny(script, "/+`") {
		return script, nil
	}
	if len(script) > maxScriptSourceBytes { // >2MiB hard-rejected at compile; never skip guards (F-04)
		return script, nil
	}
	program, err := parser.ParseFile(nil, "", script, 0)
	if err != nil {
		return script, nil
	}
	nodes, err := collectASTRewriteNodes(script, program)
	if err != nil {
		return "", err
	}
	if len(nodes) == 0 {
		return script, nil
	}
	roots := buildASTRewriteForest(nodes)
	if len(roots) == 0 {
		return script, nil
	}
	return renderASTRewriteRange(script, 0, len(script), roots, 0)
}

func isCompoundBlockOwner(v any) bool {
	switch v.(type) {
	case *ast.IfStatement, *ast.ForStatement, *ast.ForInStatement, *ast.ForOfStatement,
		*ast.WhileStatement, *ast.DoWhileStatement, *ast.WithStatement,
		*ast.TryStatement, *ast.CatchStatement, *ast.FunctionLiteral, *ast.ArrowFunctionLiteral:
		return true
	default:
		return false
	}
}

func collectASTRewriteNodes(script string, program *ast.Program) ([]*astRewriteNode, error) {
	var exprNodes []ast.Expression
	var nodes []*astRewriteNode
	seen := make(map[[3]int]struct{})
	add := func(n *astRewriteNode) {
		k := [3]int{int(n.kind), n.start, n.end}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		nodes = append(nodes, n)
	}

	depthExceeded := false
	var walk func(v reflect.Value, depth int, parentCompound bool)
	walk = func(v reflect.Value, depth int, parentCompound bool) {
		if depthExceeded || !v.IsValid() {
			return
		}
		if depth > maxASTRewriteDepth {
			depthExceeded = true
			return
		}
		for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return
			}
			if v.Kind() == reflect.Pointer {
				if lit, ok := v.Interface().(*ast.RegExpLiteral); ok {
					s, e := int(lit.Idx0())-1, int(lit.Idx1())-1
					if s >= 0 && e <= len(script) && s < e && script[s:e] == lit.Literal {
						add(&astRewriteNode{kind: astRewriteRegExp, start: s, end: e, pattern: lit.Pattern, flags: lit.Flags})
					}
					return
				}
				if expr, ok := v.Interface().(ast.Expression); ok {
					exprNodes = append(exprNodes, expr)
				}
				// Count logical AST nesting depth: skip double-counting a BlockStatement
				// directly owned by a compound statement (if/for/while/try/function).
				_, isBlock := v.Interface().(*ast.BlockStatement)
				nextDepth := depth
				if !isBlock || !parentCompound {
					nextDepth = depth + 1
				}
				if nextDepth > maxASTRewriteDepth {
					depthExceeded = true
					return
				}
				compound := isCompoundBlockOwner(v.Interface())
				elem := v.Elem()
				if elem.Kind() == reflect.Struct {
					t := elem.Type()
					for i := 0; i < elem.NumField(); i++ {
						name := t.Field(i).Name
						if name == "DeclarationList" || name == "File" {
							continue
						}
						walk(elem.Field(i), nextDepth, compound)
						if depthExceeded {
							return
						}
					}
					return
				}
				v = elem
				continue
			}
			v = v.Elem()
		}
		switch v.Kind() {
		case reflect.Struct:
			t := v.Type()
			for i := 0; i < v.NumField(); i++ {
				name := t.Field(i).Name
				if name == "DeclarationList" || name == "File" {
					continue
				}
				walk(v.Field(i), depth+1, false)
				if depthExceeded {
					return
				}
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i), depth, false)
				if depthExceeded {
					return
				}
			}
		}
	}
	walk(reflect.ValueOf(program), 0, false)
	if depthExceeded {
		return nil, errASTDepthExceeded
	}

	// Expand post-order (children first because AST parent nodes were appended before children).
	bounds := make(map[ast.Expression][2]int, len(exprNodes))
	for i := len(exprNodes) - 1; i >= 0; i-- {
		expr := exprNodes[i]
		switch node := expr.(type) {
		case *ast.BinaryExpression:
			if node.Left == nil || node.Right == nil {
				continue
			}
			ls, le := exprSpan(bounds, node.Left)
			rs, re := exprSpan(bounds, node.Right)
			op := "+"
			if node.Operator != token.PLUS {
				op = ""
			}
			ols, ole, ors, ore, ok := expandBinaryOperandParens(script, ls, le, rs, re, op)
			if !ok {
				continue
			}
			bounds[expr] = [2]int{ols, ore}
			if node.Operator == token.PLUS {
				add(&astRewriteNode{
					kind: astRewritePlus, start: ols, end: ore,
					lStart: ols, lEnd: ole, rStart: ors, rEnd: ore,
				})
			}
		case *ast.AssignExpression:
			if node.Left == nil || node.Right == nil {
				continue
			}
			ls, le := exprSpan(bounds, node.Left)
			rs, re := exprSpan(bounds, node.Right)
			op := "+="
			if node.Operator != token.PLUS {
				op = ""
			}
			ols, _, ors, ore, ok := expandBinaryOperandParens(script, ls, le, rs, re, op)
			if !ok {
				continue
			}
			bounds[expr] = [2]int{ols, ore}
			if node.Operator == token.PLUS {
				switch lhs := node.Left.(type) {
				case *ast.Identifier:
					if lhs.Name != "" {
						add(&astRewriteNode{
							kind: astRewritePlusAssign, start: ols, end: ore,
							rStart: ors, rEnd: ore, ident: lhs.Name.String(),
						})
					}
				case *ast.DotExpression:
					if lhs.Identifier.Name != "" {
						dotPos := findDotBefore(script, ols, int(lhs.Identifier.Idx)-1)
						if dotPos > ols && dotPos < ors {
							add(&astRewriteNode{
								kind: astRewritePlusAssignDot, start: ols, end: ore,
								lStart: ols, lEnd: dotPos, rStart: ors, rEnd: ore,
								ident: lhs.Identifier.Name.String(),
							})
						}
					}
				case *ast.BracketExpression:
					lb := int(lhs.LeftBracket) - 1
					rb := int(lhs.RightBracket) - 1
					if lb > ols && lb+1 < rb && rb < ors && script[lb] == '[' && script[rb] == ']' {
						add(&astRewriteNode{
							kind: astRewritePlusAssignBracket, start: ols, end: ore,
							lStart: ols, lEnd: lb, kStart: lb + 1, kEnd: rb, rStart: ors, rEnd: ore,
						})
					}
				}
			}
		case *ast.TemplateLiteral:
			if node.Tag == nil && len(node.Expressions) > 0 && len(node.Elements) == len(node.Expressions)+1 {
				if tn := makeTemplateRewriteNode(script, bounds, node); tn != nil {
					bounds[expr] = [2]int{tn.start, tn.end}
					add(tn)
				}
			}
		default:
			s, e := int(expr.Idx0())-1, int(expr.Idx1())-1
			if s >= 0 && e <= len(script) && s <= e {
				bounds[expr] = [2]int{s, e}
			}
		}
	}
	return nodes, nil
}

func findDotBefore(s string, minPos, idStart int) int {
	for i := idStart - 1; i >= minPos; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

func exprSpan(bounds map[ast.Expression][2]int, expr ast.Expression) (int, int) {
	if b, ok := bounds[expr]; ok {
		return b[0], b[1]
	}
	return int(expr.Idx0()) - 1, int(expr.Idx1()) - 1
}

// expandBinaryOperandParens absorbs grouping parentheses wrapping the left or right operand
// of an operator in script[ls:le] op script[rs:re] so replacements stay syntactically balanced.
func expandBinaryOperandParens(script string, ls, le, rs, re int, exactOp string) (int, int, int, int, bool) {
	if ls < 0 || le < ls || rs < le || re < rs || re > len(script) {
		return 0, 0, 0, 0, false
	}
	// Find ')' between le and rs while tracking paren depth; operator sits at depth 0.
	closeLeft := 0
	opPos := -1
	pos := le
	for pos < rs {
		pos = skipJSWSAndComments(script, pos, rs)
		if pos >= rs {
			break
		}
		if script[pos] == ')' {
			closeLeft++
			pos++
			continue
		}
		opPos = pos
		break
	}
	if opPos < 0 {
		return 0, 0, 0, 0, false
	}
	if exactOp != "" {
		if !strings.HasPrefix(script[opPos:rs], exactOp) {
			return 0, 0, 0, 0, false
		}
		pos = opPos + len(exactOp)
	} else {
		// Scan non-paren/non-ws operator token chars up to rs.
		pos = opPos
		for pos < rs && script[pos] != '(' && script[pos] != ')' && script[pos] != ' ' && script[pos] != '\t' && script[pos] != '\r' && script[pos] != '\n' && script[pos] != '/' {
			pos++
		}
	}
	openRight := 0
	for pos < rs {
		pos = skipJSWSAndComments(script, pos, rs)
		if pos >= rs {
			break
		}
		if script[pos] == '(' {
			openRight++
			pos++
			continue
		}
		return 0, 0, 0, 0, false
	}

	ols, ole := ls, le
	for i := 0; i < closeLeft; i++ {
		p := skipJSWSBackward(script, ols)
		if p <= 0 || script[p-1] != '(' {
			return 0, 0, 0, 0, false
		}
		ols = p - 1
		q := skipJSWSAndComments(script, ole, opPos)
		if q >= opPos || script[q] != ')' {
			return 0, 0, 0, 0, false
		}
		ole = q + 1
	}
	ors, ore := rs, re
	for i := 0; i < openRight; i++ {
		p := skipJSWSBackward(script, ors)
		if p <= opPos || script[p-1] != '(' {
			return 0, 0, 0, 0, false
		}
		ors = p - 1
		q := skipJSWSAndComments(script, ore, len(script))
		if q >= len(script) || script[q] != ')' {
			return 0, 0, 0, 0, false
		}
		ore = q + 1
	}
	return ols, ole, ors, ore, true
}

func skipJSWSAndComments(s string, pos, limit int) int {
	for pos < limit {
		c := s[pos]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			pos++
			continue
		}
		if c == '/' && pos+1 < limit {
			if s[pos+1] == '/' {
				pos += 2
				for pos < limit && s[pos] != '\n' && s[pos] != '\r' {
					pos++
				}
				continue
			}
			if s[pos+1] == '*' {
				if end := strings.Index(s[pos+2:limit], "*/"); end >= 0 {
					pos += 2 + end + 2
					continue
				}
				return limit
			}
		}
		break
	}
	return pos
}

func skipJSWSBackward(s string, pos int) int {
	for pos > 0 {
		c := s[pos-1]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			pos--
			continue
		}
		break
	}
	return pos
}

func makeTemplateRewriteNode(script string, bounds map[ast.Expression][2]int, tl *ast.TemplateLiteral) *astRewriteNode {
	s, e := int(tl.Idx0())-1, int(tl.Idx1())-1
	if s < 0 || e > len(script) || s >= e {
		return nil
	}
	quasis := make([]string, len(tl.Elements))
	for i, el := range tl.Elements {
		if el == nil || !el.Valid {
			return nil
		}
		quasis[i] = el.Parsed.String()
	}
	exprs := make([][2]int, len(tl.Expressions))
	prev := s
	for i, ex := range tl.Expressions {
		if ex == nil {
			return nil
		}
		es, ee := exprSpan(bounds, ex)
		if es < prev || es >= ee || ee > e {
			return nil
		}
		exprs[i] = [2]int{es, ee}
		prev = ee
	}
	return &astRewriteNode{
		kind: astRewriteTemplate, start: s, end: e,
		quasis: quasis, exprs: exprs,
	}
}

func buildASTRewriteForest(nodes []*astRewriteNode) []*astRewriteNode {
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].start != nodes[j].start {
			return nodes[i].start < nodes[j].start
		}
		if nodes[i].end != nodes[j].end {
			return nodes[i].end > nodes[j].end
		}
		return nodes[i].kind < nodes[j].kind
	})
	var roots []*astRewriteNode
	var stack []*astRewriteNode
	for _, n := range nodes {
		for len(stack) > 0 && n.start >= stack[len(stack)-1].end {
			stack = stack[:len(stack)-1]
		}
		if len(stack) > 0 && n.end > stack[len(stack)-1].end {
			continue
		}
		if len(stack) > 0 {
			p := stack[len(stack)-1]
			p.children = append(p.children, n)
		} else {
			roots = append(roots, n)
		}
		stack = append(stack, n)
	}
	return roots
}

func renderASTRewriteRange(script string, start, end int, children []*astRewriteNode, depth int) (string, error) {
	if depth > maxASTRewriteDepth {
		return "", errASTDepthExceeded
	}
	if len(children) == 0 {
		return script[start:end], nil
	}
	var b strings.Builder
	b.Grow(end - start + len(children)*12)
	pos := start
	for _, c := range children {
		if c.start < pos || c.end > end {
			return script[start:end], nil
		}
		b.WriteString(script[pos:c.start])
		rendered, err := renderASTRewriteNode(script, c, depth+1)
		if err != nil {
			return "", err
		}
		b.WriteString(rendered)
		pos = c.end
	}
	b.WriteString(script[pos:end])
	return b.String(), nil
}

func renderASTRewriteNode(script string, n *astRewriteNode, depth int) (string, error) {
	if depth > maxASTRewriteDepth {
		return "", errASTDepthExceeded
	}
	switch n.kind {
	case astRewriteRegExp:
		return "(new RegExp(" + strconv.Quote(n.pattern) + "," + strconv.Quote(n.flags) + "))", nil
	case astRewritePlus:
		leftChildren, rightChildren := splitASTChildren(n.children, n.lStart, n.lEnd, n.rStart, n.rEnd)
		lStr, err := renderASTRewriteRange(script, n.lStart, n.lEnd, leftChildren, depth+1)
		if err != nil {
			return "", err
		}
		rStr, err := renderASTRewriteRange(script, n.rStart, n.rEnd, rightChildren, depth+1)
		if err != nil {
			return "", err
		}
		return "__brsAdd(" + lStr + "," + rStr + ")", nil
	case astRewritePlusAssign:
		_, rightChildren := splitASTChildren(n.children, n.start, n.start, n.rStart, n.rEnd)
		rStr, err := renderASTRewriteRange(script, n.rStart, n.rEnd, rightChildren, depth+1)
		if err != nil {
			return "", err
		}
		return n.ident + "=__brsAdd(" + n.ident + "," + rStr + ")", nil
	case astRewritePlusAssignDot:
		leftChildren, rightChildren := splitASTChildren(n.children, n.lStart, n.lEnd, n.rStart, n.rEnd)
		lStr, err := renderASTRewriteRange(script, n.lStart, n.lEnd, leftChildren, depth+1)
		if err != nil {
			return "", err
		}
		rStr, err := renderASTRewriteRange(script, n.rStart, n.rEnd, rightChildren, depth+1)
		if err != nil {
			return "", err
		}
		return "__brsAddProp(" + lStr + "," + strconv.Quote(n.ident) + "," + rStr + ")", nil
	case astRewritePlusAssignBracket:
		var leftChildren, keyChildren, rightChildren []*astRewriteNode
		for _, c := range n.children {
			if c.start >= n.lStart && c.end <= n.lEnd {
				leftChildren = append(leftChildren, c)
			} else if c.start >= n.kStart && c.end <= n.kEnd {
				keyChildren = append(keyChildren, c)
			} else if c.start >= n.rStart && c.end <= n.rEnd {
				rightChildren = append(rightChildren, c)
			}
		}
		lStr, err := renderASTRewriteRange(script, n.lStart, n.lEnd, leftChildren, depth+1)
		if err != nil {
			return "", err
		}
		kStr, err := renderASTRewriteRange(script, n.kStart, n.kEnd, keyChildren, depth+1)
		if err != nil {
			return "", err
		}
		rStr, err := renderASTRewriteRange(script, n.rStart, n.rEnd, rightChildren, depth+1)
		if err != nil {
			return "", err
		}
		return "__brsAddProp(" + lStr + "," + kStr + "," + rStr + ")", nil
	case astRewriteTemplate:
		var parts []string
		childIdx := 0
		for i, q := range n.quasis {
			if q != "" {
				parts = append(parts, strconv.Quote(q))
			}
			if i < len(n.exprs) {
				es, ee := n.exprs[i][0], n.exprs[i][1]
				var sub []*astRewriteNode
				for childIdx < len(n.children) && n.children[childIdx].end <= es {
					childIdx++
				}
				for childIdx < len(n.children) && n.children[childIdx].start >= es && n.children[childIdx].end <= ee {
					sub = append(sub, n.children[childIdx])
					childIdx++
				}
				subStr, err := renderASTRewriteRange(script, es, ee, sub, depth+1)
				if err != nil {
					return "", err
				}
				parts = append(parts, subStr)
			}
		}
		if len(parts) == 0 {
			return `""`, nil
		}
		return "__brsCat(" + strings.Join(parts, ",") + ")", nil
	default:
		return script[n.start:n.end], nil
	}
}

func splitASTChildren(children []*astRewriteNode, lStart, lEnd, rStart, rEnd int) (left, right []*astRewriteNode) {
	for _, c := range children {
		if c.start >= lStart && c.end <= lEnd {
			left = append(left, c)
		} else if c.start >= rStart && c.end <= rEnd {
			right = append(right, c)
		}
	}
	return left, right
}
