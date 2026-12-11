package payroll

import (
	"fmt"
	"sort"
	"strings"

	"github.com/shopspring/decimal"
)

// Formulas are data entered by a payroll admin. They are parsed into a small AST and evaluated
// with decimals; nothing is ever handed to a general-purpose interpreter.
//
//	compare := expr (('<' | '<=' | '>' | '>=' | '==' | '!=') expr)?
//	expr    := term (('+' | '-') term)*
//	term    := factor (('*' | '/') factor)*
//	factor  := NUMBER | IDENT | func '(' compare (',' compare)* ')' | '(' compare ')' | '-' factor
//
// Variables are upper case (BASIC, OT_HOURS). Functions are lower case:
// min, max, round, floor, ceil, abs, if, slab, prorate.

const (
	maxFormulaLen   = 500
	maxFormulaDepth = 32
)

// FormulaError is a parse or evaluation error in a formula.
type FormulaError struct {
	Formula string
	Pos     int
	Msg     string
}

func (e *FormulaError) Error() string {
	if e.Pos >= 0 {
		return fmt.Sprintf("formula %q: %s at position %d", e.Formula, e.Msg, e.Pos+1)
	}
	return fmt.Sprintf("formula %q: %s", e.Formula, e.Msg)
}

type nodeKind int

const (
	nodeNum nodeKind = iota
	nodeVar
	nodeNeg
	nodeBin
	nodeCall
)

type node struct {
	kind nodeKind
	num  decimal.Decimal
	name string // variable or function name, or binary operator
	args []*node
	pos  int
}

// Formula is a parsed formula.
type Formula struct {
	src  string
	root *node
	vars []string
}

// Source returns the formula text.
func (f *Formula) Source() string { return f.src }

// Vars returns the distinct variables the formula reads, sorted.
func (f *Formula) Vars() []string { return f.vars }

// VarPos returns the 0-based position of the first use of variable name in the formula, or -1.
func (f *Formula) VarPos(name string) int {
	pos := -1
	var walk func(n *node)
	walk = func(n *node) {
		if n == nil {
			return
		}
		if n.kind == nodeVar && n.name == name && (pos < 0 || n.pos < pos) {
			pos = n.pos
		}
		for _, a := range n.args {
			walk(a)
		}
	}
	walk(f.root)
	return pos
}

var funcArity = map[string][2]int{ // min and max number of arguments
	"min": {2, 8}, "max": {2, 8}, "round": {1, 2}, "floor": {1, 1}, "ceil": {1, 1},
	"abs": {1, 1}, "if": {3, 3}, "slab": {1, 1}, "prorate": {1, 1},
}

type token struct {
	kind string // num, ident, op, lparen, rparen, comma, eof
	text string
	pos  int
}

func lex(src string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c >= '0' && c <= '9' || c == '.':
			start, dots := i, 0
			for i < len(src) && (src[i] >= '0' && src[i] <= '9' || src[i] == '.') {
				if src[i] == '.' {
					dots++
				}
				i++
			}
			if dots > 1 || src[start:i] == "." {
				return nil, &FormulaError{src, start, "bad number"}
			}
			toks = append(toks, token{"num", src[start:i], start})
		case c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_':
			start := i
			for i < len(src) && (src[i] >= 'A' && src[i] <= 'Z' || src[i] >= 'a' && src[i] <= 'z' || src[i] >= '0' && src[i] <= '9' || src[i] == '_') {
				i++
			}
			toks = append(toks, token{"ident", src[start:i], start})
		case c == '(':
			toks = append(toks, token{"lparen", "(", i})
			i++
		case c == ')':
			toks = append(toks, token{"rparen", ")", i})
			i++
		case c == ',':
			toks = append(toks, token{"comma", ",", i})
			i++
		case c == '+' || c == '-' || c == '*' || c == '/':
			toks = append(toks, token{"op", string(c), i})
			i++
		case c == '<' || c == '>' || c == '=' || c == '!':
			if i+1 < len(src) && src[i+1] == '=' {
				toks = append(toks, token{"op", src[i : i+2], i})
				i += 2
			} else if c == '<' || c == '>' {
				toks = append(toks, token{"op", string(c), i})
				i++
			} else {
				return nil, &FormulaError{src, i, fmt.Sprintf("unexpected %q", string(c))}
			}
		default:
			return nil, &FormulaError{src, i, fmt.Sprintf("unexpected character %q", string(c))}
		}
	}
	toks = append(toks, token{"eof", "", len(src)})
	return toks, nil
}

type parser struct {
	src   string
	toks  []token
	i     int
	depth int
	vars  map[string]bool
}

// ParseFormula parses and validates the syntax of a formula.
func ParseFormula(src string) (*Formula, error) {
	if strings.TrimSpace(src) == "" {
		return nil, &FormulaError{src, -1, "formula is empty"}
	}
	if len(src) > maxFormulaLen {
		return nil, &FormulaError{src[:40] + "…", -1, fmt.Sprintf("formula is longer than %d characters", maxFormulaLen)}
	}
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: src, toks: toks, vars: map[string]bool{}}
	root, err := p.compare()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != "eof" {
		return nil, &FormulaError{src, t.pos, fmt.Sprintf("unexpected %q", t.text)}
	}
	f := &Formula{src: src, root: root}
	for v := range p.vars {
		f.vars = append(f.vars, v)
	}
	sort.Strings(f.vars)
	return f, nil
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) next() token { t := p.toks[p.i]; p.i++; return t }

func (p *parser) enter(pos int) error {
	p.depth++
	if p.depth > maxFormulaDepth {
		return &FormulaError{p.src, pos, fmt.Sprintf("formula is nested deeper than %d levels", maxFormulaDepth)}
	}
	return nil
}

func (p *parser) compare() (*node, error) {
	left, err := p.expr()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind == "op" {
		switch t.text {
		case "<", "<=", ">", ">=", "==", "!=":
			p.next()
			right, err := p.expr()
			if err != nil {
				return nil, err
			}
			return &node{kind: nodeBin, name: t.text, args: []*node{left, right}, pos: t.pos}, nil
		}
	}
	return left, nil
}

func (p *parser) expr() (*node, error) {
	left, err := p.term()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != "op" || (t.text != "+" && t.text != "-") {
			return left, nil
		}
		p.next()
		right, err := p.term()
		if err != nil {
			return nil, err
		}
		left = &node{kind: nodeBin, name: t.text, args: []*node{left, right}, pos: t.pos}
	}
}

func (p *parser) term() (*node, error) {
	left, err := p.factor()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != "op" || (t.text != "*" && t.text != "/") {
			return left, nil
		}
		p.next()
		right, err := p.factor()
		if err != nil {
			return nil, err
		}
		left = &node{kind: nodeBin, name: t.text, args: []*node{left, right}, pos: t.pos}
	}
}

func (p *parser) factor() (*node, error) {
	t := p.next()
	if err := p.enter(t.pos); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	switch {
	case t.kind == "num":
		d, err := decimal.NewFromString(t.text)
		if err != nil {
			return nil, &FormulaError{p.src, t.pos, "bad number"}
		}
		return &node{kind: nodeNum, num: d, pos: t.pos}, nil
	case t.kind == "op" && t.text == "-":
		inner, err := p.factor()
		if err != nil {
			return nil, err
		}
		return &node{kind: nodeNeg, args: []*node{inner}, pos: t.pos}, nil
	case t.kind == "lparen":
		inner, err := p.compare()
		if err != nil {
			return nil, err
		}
		if c := p.next(); c.kind != "rparen" {
			return nil, &FormulaError{p.src, c.pos, "missing )"}
		}
		return inner, nil
	case t.kind == "ident":
		if p.peek().kind == "lparen" {
			name := strings.ToLower(t.text)
			arity, ok := funcArity[name]
			if !ok {
				return nil, &FormulaError{p.src, t.pos, fmt.Sprintf("unknown function %q", t.text)}
			}
			p.next()
			var args []*node
			if p.peek().kind != "rparen" {
				for {
					a, err := p.compare()
					if err != nil {
						return nil, err
					}
					args = append(args, a)
					if p.peek().kind != "comma" {
						break
					}
					p.next()
				}
			}
			if c := p.next(); c.kind != "rparen" {
				return nil, &FormulaError{p.src, c.pos, "missing )"}
			}
			if len(args) < arity[0] || len(args) > arity[1] {
				return nil, &FormulaError{p.src, t.pos, fmt.Sprintf("%s takes %d to %d arguments, got %d", name, arity[0], arity[1], len(args))}
			}
			return &node{kind: nodeCall, name: name, args: args, pos: t.pos}, nil
		}
		if t.text != strings.ToUpper(t.text) {
			return nil, &FormulaError{p.src, t.pos, fmt.Sprintf("variable %q must be upper case", t.text)}
		}
		p.vars[t.text] = true
		return &node{kind: nodeVar, name: t.text, pos: t.pos}, nil
	case t.kind == "eof":
		return nil, &FormulaError{p.src, t.pos, "formula ends unexpectedly"}
	}
	return nil, &FormulaError{p.src, t.pos, fmt.Sprintf("unexpected %q", t.text)}
}

// Env supplies variables and context functions to an evaluation.
type Env struct {
	Vars map[string]decimal.Decimal
	// Slab returns the annual income tax for an annual taxable income.
	Slab func(annual decimal.Decimal) (decimal.Decimal, error)
}

var one = decimal.NewFromInt(1)

// Eval evaluates the formula. Unknown variables and division by zero are errors, never zero.
func (f *Formula) Eval(env Env) (decimal.Decimal, error) {
	return f.eval(f.root, env)
}

func (f *Formula) fail(n *node, format string, args ...any) error {
	return &FormulaError{f.src, n.pos, fmt.Sprintf(format, args...)}
}

func (f *Formula) eval(n *node, env Env) (decimal.Decimal, error) {
	switch n.kind {
	case nodeNum:
		return n.num, nil
	case nodeVar:
		v, ok := env.Vars[n.name]
		if !ok {
			return decimal.Zero, f.fail(n, "unknown variable %s", n.name)
		}
		return v, nil
	case nodeNeg:
		v, err := f.eval(n.args[0], env)
		return v.Neg(), err
	case nodeBin:
		a, err := f.eval(n.args[0], env)
		if err != nil {
			return decimal.Zero, err
		}
		b, err := f.eval(n.args[1], env)
		if err != nil {
			return decimal.Zero, err
		}
		switch n.name {
		case "+":
			return a.Add(b), nil
		case "-":
			return a.Sub(b), nil
		case "*":
			return a.Mul(b), nil
		case "/":
			if b.IsZero() {
				return decimal.Zero, f.fail(n, "division by zero")
			}
			return a.DivRound(b, 16), nil
		}
		var truth bool
		switch n.name {
		case "<":
			truth = a.LessThan(b)
		case "<=":
			truth = a.LessThanOrEqual(b)
		case ">":
			truth = a.GreaterThan(b)
		case ">=":
			truth = a.GreaterThanOrEqual(b)
		case "==":
			truth = a.Equal(b)
		case "!=":
			truth = !a.Equal(b)
		}
		if truth {
			return one, nil
		}
		return decimal.Zero, nil
	case nodeCall:
		if n.name == "if" { // lazy: only the chosen branch is evaluated
			cond, err := f.eval(n.args[0], env)
			if err != nil {
				return decimal.Zero, err
			}
			if !cond.IsZero() {
				return f.eval(n.args[1], env)
			}
			return f.eval(n.args[2], env)
		}
		args := make([]decimal.Decimal, len(n.args))
		for i, a := range n.args {
			v, err := f.eval(a, env)
			if err != nil {
				return decimal.Zero, err
			}
			args[i] = v
		}
		switch n.name {
		case "min":
			m := args[0]
			for _, a := range args[1:] {
				if a.LessThan(m) {
					m = a
				}
			}
			return m, nil
		case "max":
			m := args[0]
			for _, a := range args[1:] {
				if a.GreaterThan(m) {
					m = a
				}
			}
			return m, nil
		case "round":
			places := int32(0)
			if len(args) == 2 {
				if !args[1].IsInteger() || args[1].LessThan(decimal.NewFromInt(-6)) || args[1].GreaterThan(decimal.NewFromInt(6)) {
					return decimal.Zero, f.fail(n, "round places must be a whole number between -6 and 6")
				}
				places = int32(args[1].IntPart())
			}
			return args[0].Round(places), nil
		case "floor":
			return args[0].Floor(), nil
		case "ceil":
			return args[0].Ceil(), nil
		case "abs":
			return args[0].Abs(), nil
		case "slab":
			if env.Slab == nil {
				return decimal.Zero, f.fail(n, "no tax slabs are configured")
			}
			v, err := env.Slab(args[0])
			if err != nil {
				return decimal.Zero, f.fail(n, "%v", err)
			}
			return v, nil
		case "prorate":
			paid, ok1 := env.Vars["PAID_DAYS"]
			period, ok2 := env.Vars["PERIOD_DAYS"]
			if !ok1 || !ok2 {
				return decimal.Zero, f.fail(n, "prorate needs PAID_DAYS and PERIOD_DAYS")
			}
			if period.IsZero() {
				return decimal.Zero, f.fail(n, "division by zero")
			}
			return args[0].Mul(paid).DivRound(period, 16), nil
		}
	}
	return decimal.Zero, f.fail(n, "cannot evaluate")
}
