// Package templates is the print template engine: a safe handlebars-style language, built-in
// templates for receipts, invoices, statements, payslips and labels, barcode and QR rendering,
// ESC/POS encoding for thermal printers, and storage of per-company templates.
//
// The language has no code execution: a template can only read the data it is given and call the
// fixed set of helpers in helpers.go. See docs/14-templates-and-printing.md.
package templates

import (
	"fmt"
	"strings"
)

// Limits protect the server from hostile or broken templates.
const (
	MaxTemplateBytes = 512 << 10 // source size
	MaxOutputBytes   = 8 << 20   // rendered size
	MaxDepth         = 32        // nested blocks + partials
	MaxNodes         = 50000     // parsed nodes
)

// ParseError is a syntax error with its position in the template source.
type ParseError struct {
	Name string
	Line int
	Col  int
	Msg  string
}

func (e *ParseError) Error() string {
	if e.Name != "" {
		return fmt.Sprintf("%s:%d:%d: %s", e.Name, e.Line, e.Col, e.Msg)
	}
	return fmt.Sprintf("%d:%d: %s", e.Line, e.Col, e.Msg)
}

type pos struct{ line, col int }

// ---- AST ----

type node interface{}

type textNode struct{ text string }

// exprNode is one value: a literal, a path lookup, or a helper call (possibly nested in parens).
type exprNode struct {
	pos     pos
	literal any // string, decimal-literal (numLit) or bool when isLit
	isLit   bool
	path    []string // a.b.c  → ["a","b","c"]; "this" → []
	up      int      // number of ../ prefixes
	special string   // @index, @first, @last, @key
	helper  string   // helper name when this is a call
	args    []*exprNode
	hash    map[string]*exprNode
}

type numLit string

type outputNode struct {
	expr *exprNode
	raw  bool
}

type blockNode struct {
	pos   pos
	kind  string // each, if, unless, with
	expr  *exprNode
	body  []node
	other []node // {{else}} branch
}

type partialNode struct {
	pos  pos
	name string
}

// Template is a parsed template, safe for concurrent rendering.
type Template struct {
	name  string
	nodes []node
}

// ---- lexer ----

type token struct {
	kind string // text or tag
	text string // for a tag: what is between the braces
	raw  bool   // {{{ … }}}
	pos  pos
}

// base is the column of the first character inside the braces.
func (t token) base() int {
	if t.raw {
		return t.pos.col + 3
	}
	return t.pos.col + 2
}

// lex splits source into text and tag tokens. Tags are {{ … }} and {{{ … }}}; {{! … }} is a comment.
func lex(name, src string) ([]token, error) {
	var out []token
	line, col := 1, 1
	advance := func(s string) {
		for _, r := range s {
			if r == '\n' {
				line++
				col = 1
			} else {
				col++
			}
		}
	}
	for len(src) > 0 {
		i := strings.Index(src, "{{")
		if i < 0 {
			out = append(out, token{kind: "text", text: src, pos: pos{line, col}})
			break
		}
		if i > 0 {
			out = append(out, token{kind: "text", text: src[:i], pos: pos{line, col}})
			advance(src[:i])
			src = src[i:]
		}
		start := pos{line, col}
		if strings.HasPrefix(src, "{{!--") { // block comment: may contain }} and tags
			j := strings.Index(src[5:], "--}}")
			if j < 0 {
				return nil, &ParseError{name, start.line, start.col, "comment is not closed: missing --}}"}
			}
			whole := src[:5+j+4]
			advance(whole)
			src = src[len(whole):]
			continue
		}
		raw := strings.HasPrefix(src, "{{{")
		open, closeTag := "{{", "}}"
		if raw {
			open, closeTag = "{{{", "}}}"
		}
		j := strings.Index(src[len(open):], closeTag)
		if j < 0 {
			return nil, &ParseError{name, start.line, start.col, "tag is not closed: missing " + closeTag}
		}
		inner := src[len(open) : len(open)+j]
		whole := src[:len(open)+j+len(closeTag)]
		if strings.Contains(inner, "{{") {
			return nil, &ParseError{name, start.line, start.col, "tag is not closed: found {{ inside a tag"}
		}
		if !strings.HasPrefix(strings.TrimSpace(inner), "!") {
			out = append(out, token{kind: "tag", text: inner, raw: raw, pos: start})
		}
		advance(whole)
		src = src[len(whole):]
	}
	return out, nil
}

// ---- tag tokenizer ----

type tagTok struct {
	kind string // ident, str, num, lparen, rparen, eq
	text string
	col  int // offset inside the tag
}

func tokenizeTag(name string, t token, s string) ([]tagTok, error) {
	var out []tagTok
	fail := func(i int, msg string) error {
		return &ParseError{name, t.pos.line, t.base() + i, msg}
	}
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '(':
			out = append(out, tagTok{"lparen", "(", i})
			i++
		case c == ')':
			out = append(out, tagTok{"rparen", ")", i})
			i++
		case c == '=':
			out = append(out, tagTok{"eq", "=", i})
			i++
		case c == '"' || c == '\'':
			j := i + 1
			var sb strings.Builder
			for j < len(s) && s[j] != c {
				if s[j] == '\\' && j+1 < len(s) {
					j++
				}
				sb.WriteByte(s[j])
				j++
			}
			if j >= len(s) {
				return nil, fail(i, "string is not closed")
			}
			out = append(out, tagTok{"str", sb.String(), i})
			i = j + 1
		case (c >= '0' && c <= '9') || (c == '-' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9'):
			j := i + 1
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == '.') {
				j++
			}
			out = append(out, tagTok{"num", s[i:j], i})
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(s) && isIdentPart(s[j]) {
				j++
			}
			out = append(out, tagTok{"ident", s[i:j], i})
			i = j
		default:
			return nil, fail(i, fmt.Sprintf("unexpected character %q", string(c)))
		}
	}
	return out, nil
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '@' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || c == '/' || c == '-' || (c >= '0' && c <= '9')
}

// ---- parser ----

type parser struct {
	name  string
	toks  []token
	i     int
	count int
}

// Parse compiles template source. name is used in error messages.
func Parse(name, src string) (*Template, error) {
	if len(src) > MaxTemplateBytes {
		return nil, &ParseError{name, 1, 1, fmt.Sprintf("template is larger than %d bytes", MaxTemplateBytes)}
	}
	toks, err := lex(name, src)
	if err != nil {
		return nil, err
	}
	p := &parser{name: name, toks: toks}
	nodes, end, err := p.parseUntil(0)
	if err != nil {
		return nil, err
	}
	if end != nil {
		return nil, p.errAt(end.pos, "unexpected {{"+strings.TrimSpace(end.text)+"}}: no block is open")
	}
	return &Template{name: name, nodes: nodes}, nil
}

func (p *parser) errAt(ps pos, msg string) error {
	return &ParseError{p.name, ps.line, ps.col, msg}
}

// parseUntil parses nodes until a closing tag ({{/x}}) or {{else}}, which it returns unconsumed-by-caller.
func (p *parser) parseUntil(depth int) ([]node, *token, error) {
	if depth > MaxDepth {
		return nil, nil, p.errAt(p.toks[p.i-1].pos, "blocks are nested too deeply")
	}
	var nodes []node
	for p.i < len(p.toks) {
		t := p.toks[p.i]
		p.i++
		p.count++
		if p.count > MaxNodes {
			return nil, nil, p.errAt(t.pos, "template is too large")
		}
		if t.kind == "text" {
			nodes = append(nodes, textNode{t.text})
			continue
		}
		inner := strings.TrimSpace(t.text)
		switch {
		case inner == "":
			return nil, nil, p.errAt(t.pos, "empty tag")
		case strings.HasPrefix(inner, "/") || inner == "else":
			tt := t
			return nodes, &tt, nil
		case strings.HasPrefix(inner, ">"):
			name := strings.TrimSpace(inner[1:])
			if name == "" || strings.ContainsAny(name, " \t(){}") {
				return nil, nil, p.errAt(t.pos, "partial needs one name: {{> header}}")
			}
			nodes = append(nodes, partialNode{t.pos, strings.Trim(name, `"'`)})
		case strings.HasPrefix(inner, "#"):
			fields := strings.Fields(inner[1:])
			if len(fields) == 0 || !strings.HasPrefix(inner[1:], fields[0]) {
				return nil, nil, p.errAt(t.pos, "block needs a name: {{#each lines}}")
			}
			kind := fields[0]
			if kind != "each" && kind != "if" && kind != "unless" && kind != "with" {
				return nil, nil, p.errAt(t.pos, "unknown block {{#"+kind+"}}")
			}
			// The expression follows the block name; offset is where it starts inside the tag.
			offset := len(t.text) - len(strings.TrimLeft(t.text, " \t\n\r")) + 1 + len(kind)
			expr, err := p.parseExpr(t, t.text[offset:], offset)
			if err != nil {
				return nil, nil, err
			}
			if expr == nil {
				return nil, nil, p.errAt(t.pos, "{{#"+kind+"}} needs a value")
			}
			b := blockNode{pos: t.pos, kind: kind, expr: expr}
			body, end, err := p.parseUntil(depth + 1)
			if err != nil {
				return nil, nil, err
			}
			b.body = body
			if end != nil && strings.TrimSpace(end.text) == "else" {
				if kind == "with" {
					return nil, nil, p.errAt(end.pos, "{{else}} is not allowed in {{#with}}")
				}
				other, end2, err := p.parseUntil(depth + 1)
				if err != nil {
					return nil, nil, err
				}
				b.other, end = other, end2
			}
			if end == nil {
				return nil, nil, p.errAt(t.pos, "{{#"+kind+"}} is not closed: missing {{/"+kind+"}}")
			}
			if got := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(end.text), "/")); got != kind {
				return nil, nil, p.errAt(end.pos, "expected {{/"+kind+"}} but found {{"+strings.TrimSpace(end.text)+"}}")
			}
			nodes = append(nodes, b)
		default:
			expr, err := p.parseExpr(t, t.text, 0)
			if err != nil {
				return nil, nil, err
			}
			nodes = append(nodes, outputNode{expr: expr, raw: t.raw})
		}
	}
	return nodes, nil, nil
}

// parseExpr parses the inside of a tag: "path", "literal" or "helper arg… key=value…".
func (p *parser) parseExpr(t token, s string, offset int) (*exprNode, error) {
	toks, err := tokenizeTag(p.name, t, s)
	if err != nil {
		if pe, ok := err.(*ParseError); ok {
			pe.Col += offset
		}
		return nil, err
	}
	if len(toks) == 0 {
		return nil, nil
	}
	ep := &exprParser{p: p, t: t, toks: toks, offset: offset}
	e, err := ep.call(false)
	if err != nil {
		return nil, err
	}
	if ep.i < len(ep.toks) {
		return nil, ep.fail(ep.toks[ep.i], "unexpected "+ep.toks[ep.i].text)
	}
	return e, nil
}

type exprParser struct {
	p      *parser
	t      token
	toks   []tagTok
	i      int
	offset int
}

func (ep *exprParser) fail(tk tagTok, msg string) error {
	return &ParseError{ep.p.name, ep.t.pos.line, ep.t.base() + ep.offset + tk.col, msg}
}

// call parses "name args… hash…" (a helper call) or a single value.
func (ep *exprParser) call(inParens bool) (*exprNode, error) {
	first := ep.toks[ep.i]
	ps := pos{ep.t.pos.line, ep.t.base() + ep.offset + first.col}
	end := func() bool { return ep.i >= len(ep.toks) || (inParens && ep.toks[ep.i].kind == "rparen") }
	// A helper name with no arguments is a plain field: {{date}} prints the field, {{date date}} formats it.
	hasArgs := ep.i+1 < len(ep.toks) && !(inParens && ep.toks[ep.i+1].kind == "rparen")
	if first.kind == "ident" && isHelper(first.text) && hasArgs {
		ep.i++
		e := &exprNode{pos: ps, helper: first.text}
		for !end() {
			// key=value?
			if ep.toks[ep.i].kind == "ident" && ep.i+1 < len(ep.toks) && ep.toks[ep.i+1].kind == "eq" {
				key := ep.toks[ep.i].text
				ep.i += 2
				if end() {
					return nil, ep.fail(ep.toks[ep.i-1], "missing value after "+key+"=")
				}
				v, err := ep.value()
				if err != nil {
					return nil, err
				}
				if e.hash == nil {
					e.hash = map[string]*exprNode{}
				}
				e.hash[key] = v
				continue
			}
			v, err := ep.value()
			if err != nil {
				return nil, err
			}
			e.args = append(e.args, v)
		}
		return e, nil
	}
	v, err := ep.value()
	if err != nil {
		return nil, err
	}
	if !end() {
		tk := ep.toks[ep.i]
		if first.kind == "ident" {
			return nil, ep.fail(first, "unknown helper "+first.text)
		}
		return nil, ep.fail(tk, "unexpected "+tk.text)
	}
	return v, nil
}

func (ep *exprParser) value() (*exprNode, error) {
	tk := ep.toks[ep.i]
	ps := pos{ep.t.pos.line, ep.t.base() + ep.offset + tk.col}
	ep.i++
	switch tk.kind {
	case "str":
		return &exprNode{pos: ps, isLit: true, literal: tk.text}, nil
	case "num":
		return &exprNode{pos: ps, isLit: true, literal: numLit(tk.text)}, nil
	case "lparen":
		if ep.i >= len(ep.toks) {
			return nil, ep.fail(tk, "( is not closed")
		}
		e, err := ep.call(true)
		if err != nil {
			return nil, err
		}
		if ep.i >= len(ep.toks) || ep.toks[ep.i].kind != "rparen" {
			return nil, ep.fail(tk, "( is not closed")
		}
		ep.i++
		return e, nil
	case "ident":
		switch tk.text {
		case "true":
			return &exprNode{pos: ps, isLit: true, literal: true}, nil
		case "false":
			return &exprNode{pos: ps, isLit: true, literal: false}, nil
		}
		return parsePath(ps, tk.text, func(msg string) error { return ep.fail(tk, msg) })
	}
	return nil, ep.fail(tk, "unexpected "+tk.text)
}

func parsePath(ps pos, s string, fail func(string) error) (*exprNode, error) {
	e := &exprNode{pos: ps}
	for strings.HasPrefix(s, "../") {
		e.up++
		s = s[3:]
	}
	if strings.HasPrefix(s, "@") {
		switch s {
		case "@index", "@first", "@last", "@key", "@number":
			e.special = s
			return e, nil
		}
		return nil, fail("unknown variable " + s)
	}
	if s == "this" || s == "." {
		return e, nil
	}
	s = strings.TrimPrefix(s, "this.")
	for _, part := range strings.Split(s, ".") {
		if part == "" || strings.ContainsAny(part, "/@") {
			return nil, fail("bad path " + s)
		}
		e.path = append(e.path, part)
	}
	return e, nil
}
