package templates

import (
	"fmt"
	"html"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// RenderOptions control formatting. The zero value is usable: English, two money decimals.
type RenderOptions struct {
	Locale         string // en, ur, ar, … selects labels and number separators
	Currency       string // ISO code shown by {{money x currency=true}}
	CurrencySymbol string // shown by {{money x symbol=true}}
	MoneyDecimals  int    // default 2; use -1 for zero decimals
	QtyDecimals    int    // maximum decimals of {{qty}}, default 3
	DateFormat     string // tokens yyyy MM dd …, default "dd MMM yyyy"
	NativeDigits   bool   // Arabic-Indic digits for ar, Extended Arabic-Indic for ur/fa
	Location       *time.Location
	// Partials finds a partial by name for {{> name}}.
	Partials func(name string) (*Template, bool)
	// Labels overrides the built-in dictionary of {{t "key"}}.
	Labels map[string]string
}

func (o *RenderOptions) moneyDecimals() int32 {
	switch {
	case o.MoneyDecimals < 0:
		return 0
	case o.MoneyDecimals == 0:
		return 2
	case o.MoneyDecimals > 6:
		return 6
	}
	return int32(o.MoneyDecimals)
}

func (o *RenderOptions) qtyDecimals() int32 {
	if o.QtyDecimals <= 0 {
		return 3
	}
	if o.QtyDecimals > 6 {
		return 6
	}
	return int32(o.QtyDecimals)
}

// RenderError is a failure while rendering, with the position of the tag that failed.
type RenderError struct {
	Name string
	Line int
	Col  int
	Msg  string
}

func (e *RenderError) Error() string {
	return fmt.Sprintf("%s:%d:%d: %s", e.Name, e.Line, e.Col, e.Msg)
}

// safeHTML is helper output that must not be escaped again (SVG from barcode and qr).
type safeHTML string

type frame struct {
	this   any
	parent *frame
	loop   bool
	index  int
	last   bool
	key    string
}

type renderer struct {
	opt   *RenderOptions
	out   strings.Builder
	depth int
	name  string
}

// Render executes the template against data. data may be a map, a struct (json tags name the
// fields) or anything Normalize accepts.
func (t *Template) Render(data any, opt *RenderOptions) (string, error) {
	if opt == nil {
		opt = &RenderOptions{}
	}
	r := &renderer{opt: opt, name: t.name}
	if err := r.nodes(t.nodes, &frame{this: Normalize(data)}); err != nil {
		return "", err
	}
	return r.out.String(), nil
}

func (r *renderer) fail(p pos, format string, args ...any) error {
	return &RenderError{r.name, p.line, p.col, fmt.Sprintf(format, args...)}
}

func (r *renderer) write(p pos, s string) error {
	if r.out.Len()+len(s) > MaxOutputBytes {
		return r.fail(p, "output is larger than %d bytes", MaxOutputBytes)
	}
	r.out.WriteString(s)
	return nil
}

func (r *renderer) nodes(ns []node, f *frame) error {
	for _, n := range ns {
		switch n := n.(type) {
		case textNode:
			if err := r.write(pos{}, n.text); err != nil {
				return err
			}
		case outputNode:
			v, err := r.eval(n.expr, f)
			if err != nil {
				return err
			}
			var s string
			if sh, ok := v.(safeHTML); ok {
				s = string(sh)
			} else if n.raw {
				s = r.str(v)
			} else {
				s = html.EscapeString(r.str(v))
			}
			if err := r.write(n.expr.pos, s); err != nil {
				return err
			}
		case blockNode:
			if err := r.block(n, f); err != nil {
				return err
			}
		case partialNode:
			if r.opt.Partials == nil {
				return r.fail(n.pos, "partial %q was not found", n.name)
			}
			pt, ok := r.opt.Partials(n.name)
			if !ok {
				return r.fail(n.pos, "partial %q was not found", n.name)
			}
			if r.depth >= MaxDepth {
				return r.fail(n.pos, "partials are nested too deeply (does %q include itself?)", n.name)
			}
			r.depth++
			outer := r.name
			r.name = pt.name
			err := r.nodes(pt.nodes, f)
			r.name = outer
			r.depth--
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *renderer) block(b blockNode, f *frame) error {
	v, err := r.eval(b.expr, f)
	if err != nil {
		return err
	}
	if r.depth >= MaxDepth {
		return r.fail(b.pos, "blocks are nested too deeply")
	}
	r.depth++
	defer func() { r.depth-- }()
	switch b.kind {
	case "if":
		if truthy(v) {
			return r.nodes(b.body, f)
		}
		return r.nodes(b.other, f)
	case "unless":
		if !truthy(v) {
			return r.nodes(b.body, f)
		}
		return r.nodes(b.other, f)
	case "with":
		if !truthy(v) {
			return nil
		}
		return r.nodes(b.body, &frame{this: v, parent: f})
	case "each":
		switch list := v.(type) {
		case []any:
			if len(list) == 0 {
				return r.nodes(b.other, f)
			}
			for i, item := range list {
				if err := r.nodes(b.body, &frame{this: item, parent: f, loop: true, index: i, last: i == len(list)-1}); err != nil {
					return err
				}
			}
			return nil
		case map[string]any:
			if len(list) == 0 {
				return r.nodes(b.other, f)
			}
			keys := make([]string, 0, len(list))
			for k := range list {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for i, k := range keys {
				if err := r.nodes(b.body, &frame{this: list[k], parent: f, loop: true, index: i, last: i == len(keys)-1, key: k}); err != nil {
					return err
				}
			}
			return nil
		case nil:
			return r.nodes(b.other, f)
		}
		return r.fail(b.expr.pos, "{{#each}} needs a list")
	}
	return nil
}

func (r *renderer) eval(e *exprNode, f *frame) (any, error) {
	switch {
	case e.isLit:
		if n, ok := e.literal.(numLit); ok {
			d, err := decimal.NewFromString(string(n))
			if err != nil {
				return nil, r.fail(e.pos, "bad number %s", string(n))
			}
			return d, nil
		}
		return e.literal, nil
	case e.helper != "":
		args := make([]any, len(e.args))
		for i, a := range e.args {
			v, err := r.eval(a, f)
			if err != nil {
				return nil, err
			}
			args[i] = v
		}
		var hash map[string]any
		if len(e.hash) > 0 {
			hash = make(map[string]any, len(e.hash))
			for k, a := range e.hash {
				v, err := r.eval(a, f)
				if err != nil {
					return nil, err
				}
				hash[k] = v
			}
		}
		v, err := helpers[e.helper](r, args, hash)
		if err != nil {
			return nil, r.fail(e.pos, "%s: %s", e.helper, err.Error())
		}
		return v, nil
	case e.special != "":
		lf := f
		for lf != nil && !lf.loop {
			lf = lf.parent
		}
		if lf == nil {
			return nil, nil
		}
		switch e.special {
		case "@index":
			return decimal.NewFromInt(int64(lf.index)), nil
		case "@number":
			return decimal.NewFromInt(int64(lf.index + 1)), nil
		case "@first":
			return lf.index == 0, nil
		case "@last":
			return lf.last, nil
		case "@key":
			return lf.key, nil
		}
		return nil, nil
	}
	// path lookup
	for i := 0; i < e.up && f.parent != nil; i++ {
		f = f.parent
	}
	if len(e.path) == 0 {
		return f.this, nil
	}
	var cur any
	found := false
	// The first segment is searched from the current scope outwards, so {{company.name}} works
	// inside {{#each lines}}. "../" skips scopes explicitly.
	for s := f; s != nil; s = s.parent {
		if m, ok := s.this.(map[string]any); ok {
			if v, ok := m[e.path[0]]; ok {
				cur, found = v, true
				break
			}
		}
		if e.up > 0 {
			break
		}
	}
	if !found {
		return nil, nil
	}
	for _, seg := range e.path[1:] {
		switch c := cur.(type) {
		case map[string]any:
			cur = c[seg]
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(c) {
				return nil, nil
			}
			cur = c[i]
		default:
			return nil, nil
		}
	}
	return cur, nil
}

// str is the default text form of a value.
func (r *renderer) str(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case safeHTML:
		return string(v)
	case bool:
		if v {
			return "true"
		}
		return "false"
	case decimal.Decimal:
		return localizeDigits(v.String(), r.opt)
	case time.Time:
		return formatTime(v, r.opt.DateFormat, "dd MMM yyyy", r.opt)
	case []any, map[string]any:
		return ""
	}
	return fmt.Sprint(v)
}

func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case safeHTML:
		return v != ""
	case decimal.Decimal:
		return !v.IsZero()
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case time.Time:
		return !v.IsZero()
	}
	return true
}

// ---- data normalisation ----

var (
	decimalType = reflect.TypeOf(decimal.Decimal{})
	timeType    = reflect.TypeOf(time.Time{})
	uuidType    = reflect.TypeOf(uuid.UUID{})
)

// Normalize turns any Go value into the engine's data model: map[string]any, []any, string, bool,
// decimal.Decimal, time.Time or nil. Struct fields are named by their json tag. Floats are
// converted to decimals; pass decimals for money.
func Normalize(v any) any {
	switch v := v.(type) {
	case nil:
		return nil
	case string, bool, decimal.Decimal, time.Time, safeHTML:
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[k] = Normalize(x)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = Normalize(x)
		}
		return out
	}
	return normalizeValue(reflect.ValueOf(v), 0)
}

func normalizeValue(rv reflect.Value, depth int) any {
	if depth > 64 || !rv.IsValid() {
		return nil
	}
	switch rv.Type() {
	case decimalType:
		return rv.Interface().(decimal.Decimal)
	case timeType:
		return rv.Interface().(time.Time)
	case uuidType:
		id := rv.Interface().(uuid.UUID)
		if id == uuid.Nil {
			return ""
		}
		return id.String()
	}
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return normalizeValue(rv.Elem(), depth+1)
	case reflect.String:
		return rv.String()
	case reflect.Bool:
		return rv.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return decimal.NewFromInt(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return decimal.NewFromUint64(rv.Uint())
	case reflect.Float32, reflect.Float64:
		return decimal.NewFromFloat(rv.Float())
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return []any{}
		}
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = normalizeValue(rv.Index(i), depth+1)
		}
		return out
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		it := rv.MapRange()
		for it.Next() {
			out[fmt.Sprint(it.Key().Interface())] = normalizeValue(it.Value(), depth+1)
		}
		return out
	case reflect.Struct:
		out := make(map[string]any, rv.NumField())
		rt := rv.Type()
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if name == "" {
				if sf.Anonymous {
					if m, ok := normalizeValue(rv.Field(i), depth+1).(map[string]any); ok {
						for k, x := range m {
							out[k] = x
						}
						continue
					}
				}
				name = sf.Name
			}
			out[name] = normalizeValue(rv.Field(i), depth+1)
		}
		return out
	}
	return nil
}

// ToMap converts a data contract struct into the map a template is rendered against.
func ToMap(v any) map[string]any {
	m, _ := Normalize(v).(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}
