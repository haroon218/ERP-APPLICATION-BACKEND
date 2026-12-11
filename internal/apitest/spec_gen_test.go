package apitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/httpx"
)

// The OpenAPI document in backend/api is generated from the route table in spec_routes_test.go and
// the real Go request and response types (their json tags, with encoding/json's rules for embedded
// fields). TestOpenAPIUpToDate fails when the committed openapi.json or openapi.yaml differ from
// what the table and the types produce; regenerate them with
//
//	APITEST_UPDATE=1 go test ./internal/apitest -run TestOpenAPIUpToDate
//
// TestOpenAPICoversRouter checks the committed document against the routes the real router mounts.

const specDir = "../../api"

// ---- ordered JSON values ----

type kv struct {
	k string
	v any
}

// obj is a JSON object that keeps its key order.
type obj []kv

func (o obj) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, p := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(p.k)
		b.Write(k)
		b.WriteByte(':')
		v, err := marshalNoEscape(p.v)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (o obj) get(k string) any {
	for _, p := range o {
		if p.k == k {
			return p.v
		}
	}
	return nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func renderJSON(doc obj) ([]byte, error) {
	raw, err := marshalNoEscape(doc)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// ---- YAML rendering (block style; every string scalar is double-quoted, which is valid YAML) ----

var plainKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\-]*$`)

func yamlKey(k string) string {
	switch strings.ToLower(k) {
	case "true", "false", "null", "yes", "no", "on", "off", "y", "n", "~":
		return yamlString(k)
	}
	if plainKey.MatchString(k) {
		return k
	}
	return yamlString(k)
}

func yamlString(s string) string {
	b, _ := marshalNoEscape(s)
	return string(b)
}

func yamlScalar(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "null", true
	case string:
		return yamlString(x), true
	case bool:
		return fmt.Sprint(x), true
	case int:
		return fmt.Sprint(x), true
	case obj:
		if len(x) == 0 {
			return "{}", true
		}
	case []any:
		if len(x) == 0 {
			return "[]", true
		}
	case []string:
		if len(x) == 0 {
			return "[]", true
		}
	}
	return "", false
}

func renderYAML(doc obj) []byte {
	var b strings.Builder
	b.WriteString("# Generated from backend/internal/apitest (spec_routes_test.go and the Go request/response types).\n")
	b.WriteString("# Do not edit by hand: APITEST_UPDATE=1 go test ./internal/apitest -run TestOpenAPIUpToDate\n")
	yamlObj(&b, doc, 0, false)
	return []byte(b.String())
}

// yamlObj writes the pairs of o at indent ind. When inline, the first pair continues a "- " already written.
func yamlObj(b *strings.Builder, o obj, ind int, inline bool) {
	for i, p := range o {
		if !(inline && i == 0) {
			b.WriteString(strings.Repeat(" ", ind))
		}
		b.WriteString(yamlKey(p.k))
		b.WriteByte(':')
		yamlAfterKey(b, p.v, ind)
	}
}

func yamlAfterKey(b *strings.Builder, v any, ind int) {
	if s, ok := yamlScalar(v); ok {
		b.WriteString(" " + s + "\n")
		return
	}
	b.WriteByte('\n')
	switch x := v.(type) {
	case obj:
		yamlObj(b, x, ind+2, false)
	case []any:
		yamlArr(b, x, ind+2)
	case []string:
		a := make([]any, len(x))
		for i, s := range x {
			a[i] = s
		}
		yamlArr(b, a, ind+2)
	default:
		panic(fmt.Sprintf("yaml: unsupported %T", v))
	}
}

func yamlArr(b *strings.Builder, a []any, ind int) {
	for _, e := range a {
		b.WriteString(strings.Repeat(" ", ind) + "-")
		if s, ok := yamlScalar(e); ok {
			b.WriteString(" " + s + "\n")
			continue
		}
		switch x := e.(type) {
		case obj:
			b.WriteByte(' ')
			yamlObj(b, x, ind+2, true)
		case []any:
			b.WriteByte('\n')
			yamlArr(b, x, ind+2)
		default:
			panic(fmt.Sprintf("yaml: unsupported %T", e))
		}
	}
}

// ---- schemas from Go types ----

var (
	tDecimal = reflect.TypeOf(decimal.Decimal{})
	tUUID    = reflect.TypeOf(uuid.UUID{})
	tTime    = reflect.TypeOf(time.Time{})
	tDate    = reflect.TypeOf(acct.Date{})
	tRaw     = reflect.TypeOf(json.RawMessage{})
	tBytes   = reflect.TypeOf([]byte{})
	tAny     = reflect.TypeOf((*any)(nil)).Elem()
	tMarsh   = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
)

const httpxPkg = "github.com/erp/erp/internal/platform/httpx"

type gen struct {
	comps    map[string]obj
	names    map[reflect.Type]string
	floats   map[string]bool // struct fields typed float (money and quantities must be decimals)
	unknowns map[string]bool // types with a custom MarshalJSON the generator does not know
}

func newGen() *gen {
	return &gen{comps: map[string]obj{}, names: map[reflect.Type]string{}, floats: map[string]bool{}, unknowns: map[string]bool{}}
}

func ref(name string) obj { return obj{{"$ref", "#/components/schemas/" + name}} }

var genericArg = regexp.MustCompile(`[\w./-]+/(\w+)\.`)

// compName is the component name of a named type: "<package>.<Type>". Types declared in this test
// package are mirrors of unexported request bodies, named like inventory_CreateItemRequest.
func compName(t reflect.Type) string {
	name := genericArg.ReplaceAllString(t.Name(), "$1.")
	name = strings.NewReplacer("[", "_", "]", "", ",", "_", "*", "").Replace(name)
	pkg := t.PkgPath()
	if strings.HasSuffix(pkg, "/apitest") {
		if i := strings.Index(name, "_"); i > 0 {
			return name[:i] + "." + name[i+1:]
		}
	}
	return pkg[strings.LastIndex(pkg, "/")+1:] + "." + name
}

func nullable(s obj) obj {
	if t, ok := s.get("type").(string); ok && len(s) <= 3 {
		out := obj{}
		for _, p := range s {
			if p.k == "type" {
				out = append(out, kv{"type", []any{t, "null"}})
			} else {
				out = append(out, p)
			}
		}
		return out
	}
	return obj{{"anyOf", []any{s, obj{{"type", "null"}}}}}
}

// schema returns the JSON schema of t, registering named structs as components.
func (g *gen) schema(t reflect.Type) obj {
	switch t {
	case tDecimal:
		return ref("Decimal")
	case tUUID:
		return ref("UUID")
	case tTime:
		return obj{{"type", "string"}, {"format", "date-time"}}
	case tDate:
		return obj{{"type", []any{"string", "null"}}, {"format", "date"}}
	case tRaw, tAny:
		return obj{}
	case tBytes:
		return obj{{"type", "string"}, {"contentEncoding", "base64"}}
	}
	if t.Kind() == reflect.Struct && t.PkgPath() == httpxPkg && strings.HasPrefix(t.Name(), "Page[") {
		f, _ := t.FieldByName("Items")
		return envelope(g.schema(f.Type.Elem()))
	}
	if t.Kind() != reflect.Pointer && t.Implements(tMarsh) {
		g.unknowns[t.String()] = true
		return obj{}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return nullable(g.schema(t.Elem()))
	case reflect.String:
		return obj{{"type", "string"}}
	case reflect.Bool:
		return obj{{"type", "boolean"}}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if t.Kind() == reflect.Int64 || t.Kind() == reflect.Uint64 {
			return obj{{"type", "integer"}, {"format", "int64"}}
		}
		return obj{{"type", "integer"}}
	case reflect.Float32, reflect.Float64:
		return obj{{"type", "number"}}
	case reflect.Slice, reflect.Array:
		return obj{{"type", "array"}, {"items", g.schema(t.Elem())}}
	case reflect.Map:
		return obj{{"type", "object"}, {"additionalProperties", g.schema(t.Elem())}}
	case reflect.Interface:
		return obj{}
	case reflect.Struct:
		if t.Name() == "" {
			return g.structSchema(t)
		}
		name, ok := g.names[t]
		if !ok {
			name = compName(t)
			g.names[t] = name
			g.comps[name] = nil // reserve: recursive types refer to it
			g.comps[name] = g.structSchema(t)
		}
		return ref(name)
	}
	panic(fmt.Sprintf("schema: unsupported type %s", t))
}

type jfield struct {
	name      string
	tagged    bool
	index     []int
	typ       reflect.Type
	omitEmpty bool
	asString  bool
	owner     reflect.Type
	goName    string
}

// fields lists the JSON fields of a struct the way encoding/json resolves them.
func fields(t reflect.Type) []jfield {
	type item struct {
		t     reflect.Type
		index []int
	}
	var all []jfield
	current, next := []item{}, []item{{t, nil}}
	visited := map[reflect.Type]bool{}
	for len(next) > 0 {
		current, next = next, nil
		count := map[string]int{}
		var level []jfield
		for _, it := range current {
			if visited[it.t] {
				continue
			}
			visited[it.t] = true
			for i := 0; i < it.t.NumField(); i++ {
				sf := it.t.Field(i)
				ft := sf.Type
				if sf.Anonymous {
					if ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					if !sf.IsExported() && ft.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, opts, _ := strings.Cut(tag, ",")
				index := append(append([]int{}, it.index...), i)
				if name == "" && sf.Anonymous && ft.Kind() == reflect.Struct && !(ft.PkgPath() == httpxPkg && strings.HasPrefix(ft.Name(), "Page[")) && !reflect.PointerTo(ft).Implements(tMarsh) && !ft.Implements(tMarsh) {
					next = append(next, item{ft, index})
					continue
				}
				f := jfield{name: name, tagged: name != "", index: index, typ: sf.Type, owner: it.t, goName: sf.Name,
					omitEmpty: strings.Contains(","+opts+",", ",omitempty,"), asString: strings.Contains(","+opts+",", ",string,")}
				if f.name == "" {
					f.name = sf.Name
				}
				level = append(level, f)
				count[f.name]++
			}
		}
		all = append(all, level...)
		_ = count
	}
	// Dominance: per name, the shallowest field wins; a tie is broken by a tag; a remaining tie drops the name.
	byName := map[string][]jfield{}
	var order []string
	for _, f := range all {
		if _, seen := byName[f.name]; !seen {
			order = append(order, f.name)
		}
		byName[f.name] = append(byName[f.name], f)
	}
	var out []jfield
	for _, n := range order {
		fs := byName[n]
		min := len(fs[0].index)
		for _, f := range fs {
			if len(f.index) < min {
				min = len(f.index)
			}
		}
		var top []jfield
		for _, f := range fs {
			if len(f.index) == min {
				top = append(top, f)
			}
		}
		if len(top) > 1 {
			var tagged []jfield
			for _, f := range top {
				if f.tagged {
					tagged = append(tagged, f)
				}
			}
			top = tagged
		}
		if len(top) == 1 {
			out = append(out, top[0])
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].index, out[j].index
		for k := 0; k < len(a) && k < len(b); k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return len(a) < len(b)
	})
	return out
}

func (g *gen) structSchema(t reflect.Type) obj {
	props := obj{}
	for _, f := range fields(t) {
		ft := f.typ
		base := ft
		for base.Kind() == reflect.Pointer || base.Kind() == reflect.Slice {
			base = base.Elem()
		}
		if base.Kind() == reflect.Float32 || base.Kind() == reflect.Float64 {
			g.floats[f.owner.String()+"."+f.goName] = true
		}
		s := g.schema(ft)
		if f.asString {
			s = obj{{"type", "string"}}
		}
		props = append(props, kv{f.name, s})
	}
	out := obj{{"type", "object"}}
	if len(props) > 0 {
		out = append(out, kv{"properties", props})
	}
	return out
}

// envelope is the list envelope {items, next_cursor} around the schema of one item.
func envelope(item obj) obj {
	return obj{{"type", "object"}, {"required", []any{"items"}}, {"properties", obj{
		{"items", obj{{"type", "array"}, {"items", item}}},
		{"next_cursor", ref("Cursor")},
	}}}
}

// ---- the document ----

func (g *gen) document() obj {
	paths := obj{}
	byPath := map[string]obj{}
	var pathOrder []string
	for _, grp := range routeGroups() {
		for _, o := range grp.ops {
			full := grp.prefix + o.p
			if full != "/" {
				full = strings.TrimSuffix(full, "/")
			}
			if _, ok := byPath[full]; !ok {
				pathOrder = append(pathOrder, full)
				byPath[full] = obj{}
			}
			byPath[full] = append(byPath[full], kv{strings.ToLower(o.m), g.operation(grp, o, full)})
		}
	}
	for _, p := range pathOrder {
		paths = append(paths, kv{p, byPath[p]})
	}

	schemas := obj{
		{"Decimal", obj{{"type", "string"}, {"format", "decimal"}, {"pattern", `^-?[0-9]+(\.[0-9]+)?$`},
			{"description", "An exact decimal sent as a JSON string, never a number. Money has up to 4 decimal places, quantities up to 6, rates up to 10."},
			{"examples", []any{"2500", "320.5", "0.125"}}}},
		{"UUID", obj{{"type", "string"}, {"format", "uuid"}, {"description", "A UUIDv7 identifier. The nil UUID (all zeros) means none."}}},
		{"Cursor", obj{{"type", "string"}, {"description", "Opaque keyset cursor. Send it back as ?cursor= for the next page; absent on the last page."}}},
		{"ListEnvelope", obj{{"type", "object"}, {"required", []any{"items"}}, {"description", "The envelope of every list response."},
			{"properties", obj{{"items", obj{{"type", "array"}, {"items", obj{}}}}, {"next_cursor", ref("Cursor")}}}}},
		{"Problem", g.problemSchema()},
	}
	names := make([]string, 0, len(g.comps))
	for n := range g.comps {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		schemas = append(schemas, kv{n, g.comps[n]})
	}

	var tags []any
	for _, grp := range routeGroups() {
		dup := false
		for _, t := range tags {
			if t.(obj).get("name") == grp.tag {
				dup = true
			}
		}
		if !dup {
			tags = append(tags, obj{{"name", grp.tag}, {"description", grp.tagDesc}})
		}
	}

	return obj{
		{"openapi", "3.1.0"},
		{"info", obj{
			{"title", "ERP API"},
			{"version", "1.0.0"},
			{"description", apiDescription},
		}},
		{"servers", []any{obj{{"url", "/"}, {"description", "This server. Business routes are under /api/v1."}}}},
		{"security", []any{obj{{"bearerAuth", []any{}}, {"companyId", []any{}}}}},
		{"tags", tags},
		{"paths", paths},
		{"components", obj{
			{"securitySchemes", obj{
				{"bearerAuth", obj{{"type", "http"}, {"scheme", "bearer"}, {"bearerFormat", "JWT"},
					{"description", "Access token from POST /api/v1/auth/login (or /auth/mfa/verify when two-factor sign-in is on) or /auth/refresh (15 minutes). Platform routes take an operator's access token from /platform/auth/mfa/verify instead."}}},
				{"companyId", obj{{"type", "apiKey"}, {"in", "header"}, {"name", "X-Company-Id"},
					{"description", "The company the request works in (UUID). Required by company-scoped routes; permissions are resolved for it."}}},
				{"platformToken", obj{{"type", "apiKey"}, {"in", "header"}, {"name", "X-Platform-Token"},
					{"description", "Static bootstrap token for platform routes (when the server has one configured). The alternative is an operator's bearer token."}}},
			}},
			{"parameters", obj{
				{"IdempotencyKey", obj{{"name", "Idempotency-Key"}, {"in", "header"}, {"required", false},
					{"description", "Any unique string. A repeated POST with the same key and body replays the stored response (with Idempotent-Replay: true) instead of running again; the same key with another body is refused (422 idempotency_key_reused). Keys are per tenant."},
					{"schema", obj{{"type", "string"}, {"maxLength", 255}}}}},
				{"Limit", obj{{"name", "limit"}, {"in", "query"}, {"required", false}, {"description", "Page size (default 50, capped per list)."},
					{"schema", obj{{"type", "integer"}, {"minimum", 1}}}}},
				{"Cursor", obj{{"name", "cursor"}, {"in", "query"}, {"required", false}, {"description", "next_cursor of the previous page."},
					{"schema", ref("Cursor")}}},
			}},
			{"headers", obj{
				{"IdempotentReplay", obj{{"description", "true when the response is a replay of an earlier request with the same Idempotency-Key."},
					{"schema", obj{{"type", "string"}, {"enum", []any{"true"}}}}}},
				{"RequestId", obj{{"description", "The id of this request; it is also in problem documents and logs."}, {"schema", obj{{"type", "string"}}}}},
			}},
			{"responses", obj{
				{"Problem", obj{{"description", "An error as an RFC 7807 problem document."},
					{"headers", obj{{"X-Request-Id", obj{{"$ref", "#/components/headers/RequestId"}}}}},
					{"content", obj{{"application/problem+json", obj{{"schema", ref("Problem")}}}}}}},
			}},
			{"schemas", schemas},
		}},
	}
}

const apiDescription = "Multi-tenant ERP API. Every business route is under /api/v1, needs a bearer access token and, " +
	"for company-scoped routes, the X-Company-Id header.\n\n" +
	"- Money and quantities are decimal strings (\"2500.0000\"), never JSON numbers.\n" +
	"- Errors are application/problem+json (RFC 7807) with code, request_id and, for validation errors, fields.\n" +
	"- Lists return {items, next_cursor}; pass ?cursor=<next_cursor> and ?limit= for the next page (keyset pagination).\n" +
	"- POST requests accept an Idempotency-Key header.\n" +
	"- Request bodies are strict: unknown fields are refused with 422 unknown_field."

func (g *gen) problemSchema() obj {
	g.schema(reflect.TypeOf(httpx.Problem{}))
	s := g.comps["httpx.Problem"]
	delete(g.comps, "httpx.Problem")
	return append(obj{{"description", "RFC 7807 problem document with the extensions code, request_id and fields (field name → message)."}},
		append(s, kv{"required", []any{"type", "title", "status", "code"}})...)
}

var pathParam = regexp.MustCompile(`\{([^}]+)\}`)

func operationID(method, path string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	path = strings.TrimPrefix(path, "/api/v1")
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			continue
		}
		by := strings.HasPrefix(seg, "{")
		seg = strings.Trim(seg, "{}")
		if by {
			b.WriteString("By")
		}
		up := true
		for _, r := range seg {
			if r == '-' || r == '_' || r == '.' {
				up = true
				continue
			}
			if up {
				r = unicode.ToUpper(r)
				up = false
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (g *gen) operation(grp group, o op, full string) obj {
	out := obj{{"tags", []any{grp.tag}}, {"summary", o.sum}, {"operationId", operationID(o.m, full)}}
	if o.desc != "" || o.perm != "" {
		d := o.desc
		if o.perm != "" {
			if d != "" {
				d += "\n\n"
			}
			d += "Permission: " + o.perm + "."
		}
		out = append(out, kv{"description", d})
	}
	if o.perm != "" {
		out = append(out, kv{"x-permission", o.perm})
	}

	sec := grp.sec
	if o.sec != "" {
		sec = o.sec
	}
	switch sec {
	case secPublic:
		out = append(out, kv{"security", []any{}})
	case secPlatform:
		// The static bootstrap token, or an operator's platform access token (two-factor sign-in).
		out = append(out, kv{"security", []any{obj{{"platformToken", []any{}}}, obj{{"bearerAuth", []any{}}}}})
	case secBearer:
		out = append(out, kv{"security", []any{obj{{"bearerAuth", []any{}}}}})
	}

	var params []any
	for _, m := range pathParam.FindAllStringSubmatch(full, -1) {
		name := m[1]
		s := obj{{"type", "string"}}
		if name == "id" || strings.HasSuffix(name, "_id") || strings.HasSuffix(name, "Id") {
			s = ref("UUID")
		}
		params = append(params, obj{{"name", name}, {"in", "path"}, {"required", true}, {"schema", s}})
	}
	for _, q := range o.q {
		if q == "limit" {
			params = append(params, obj{{"$ref", "#/components/parameters/Limit"}})
			continue
		}
		if q == "cursor" {
			params = append(params, obj{{"$ref", "#/components/parameters/Cursor"}})
			continue
		}
		name, typ, _ := strings.Cut(q, ":")
		req := strings.HasSuffix(typ, "!")
		typ = strings.TrimSuffix(typ, "!")
		var s obj
		switch typ {
		case "", "string":
			s = obj{{"type", "string"}}
		case "uuid":
			s = ref("UUID")
		case "int":
			s = obj{{"type", "integer"}}
		case "bool":
			s = obj{{"type", "boolean"}}
		case "date":
			s = obj{{"type", "string"}, {"format", "date"}}
		case "decimal":
			s = ref("Decimal")
		default:
			if strings.Contains(typ, "|") {
				var enum []any
				for _, e := range strings.Split(typ, "|") {
					enum = append(enum, e)
				}
				s = obj{{"type", "string"}, {"enum", enum}}
			} else {
				panic("unknown query type " + typ)
			}
		}
		params = append(params, obj{{"name", name}, {"in", "query"}, {"required", req}, {"schema", s}})
	}
	if o.m == "POST" && sec != secPublic && sec != secPlatform {
		params = append(params, obj{{"$ref", "#/components/parameters/IdempotencyKey"}})
	}
	if len(params) > 0 {
		out = append(out, kv{"parameters", params})
	}

	if o.in != nil || o.inCT != "" {
		content := obj{}
		if o.inCT != "" {
			for _, ct := range strings.Split(o.inCT, ",") {
				s := obj{{"type", "string"}}
				if ct == "multipart/form-data" {
					s = obj{{"type", "object"}, {"properties", obj{
						{"entity", obj{{"type", "string"}}},
						{"file", obj{{"type", "string"}, {"contentMediaType", "text/csv"}}},
					}}}
				}
				content = append(content, kv{ct, obj{{"schema", s}}})
			}
		} else {
			content = obj{{"application/json", obj{{"schema", g.schema(reflect.TypeOf(o.in))}}}}
		}
		out = append(out, kv{"requestBody", obj{{"required", !o.optBody}, {"content", content}}})
	}

	status := o.st
	if status == 0 {
		switch o.m {
		case "POST":
			status = 201
		case "DELETE":
			status = 204
		default:
			status = 200
		}
		if o.out == nil && o.outCT == "" {
			status = 204
		}
	}
	resp := obj{}
	if status == 204 {
		resp = append(resp, kv{"description", "Done; no body."})
	} else {
		resp = append(resp, kv{"description", okDescription(status)})
	}
	if o.m == "POST" && sec != secPublic && sec != secPlatform {
		resp = append(resp, kv{"headers", obj{{"Idempotent-Replay", obj{{"$ref", "#/components/headers/IdempotentReplay"}}}}})
	}
	if status != 204 {
		content := obj{}
		if o.out != nil {
			var s obj
			t := reflect.TypeOf(o.out)
			switch o.wrap {
			case wrapItems:
				s = envelope(g.schema(t))
			case wrapData:
				s = obj{{"type", "object"}, {"required", []any{"data"}}, {"properties", obj{{"data", obj{{"type", "array"}, {"items", g.schema(t)}}}}}}
			default:
				s = g.schema(t)
			}
			content = obj{{"application/json", obj{{"schema", s}}}}
		}
		// Other media types: files (CSV, PDF, ESC/POS) or the same list as CSV (?format=csv).
		for _, ct := range strings.Split(o.outCT, ",") {
			if ct != "" {
				content = append(content, kv{ct, obj{{"schema", obj{{"type", "string"}}}}})
			}
		}
		resp = append(resp, kv{"content", content})
	}
	out = append(out, kv{"responses", obj{{fmt.Sprint(status), resp}, {"default", obj{{"$ref", "#/components/responses/Problem"}}}}})
	return out
}

func okDescription(status int) string {
	switch status {
	case 201:
		return "Created."
	default:
		return "OK."
	}
}

// generateSpec builds openapi.json and openapi.yaml.
func generateSpec() (jsonDoc, yamlDoc []byte, g *gen, err error) {
	g = newGen()
	doc := g.document()
	jsonDoc, err = renderJSON(doc)
	if err != nil {
		return nil, nil, nil, err
	}
	return jsonDoc, renderYAML(doc), g, nil
}

var (
	specWriteOnce sync.Once
	specWriteErr  error
)

// updateSpec writes openapi.json and openapi.yaml when APITEST_UPDATE is set, once per test run.
// Every test that reads the committed files calls it first, so one run regenerates and then
// checks the files of the same build.
func updateSpec(t *testing.T) {
	t.Helper()
	if os.Getenv("APITEST_UPDATE") == "" {
		return
	}
	specWriteOnce.Do(func() {
		js, ym, _, err := generateSpec()
		if err == nil {
			err = os.MkdirAll(specDir, 0o755)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(specDir, "openapi.json"), js, 0o644)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(specDir, "openapi.yaml"), ym, 0o644)
		}
		specWriteErr = err
	})
	if specWriteErr != nil {
		t.Fatalf("write spec: %v", specWriteErr)
	}
}

func TestOpenAPIUpToDate(t *testing.T) {
	updateSpec(t)
	js, ym, g, err := generateSpec()
	if err != nil {
		t.Fatal(err)
	}
	jsonPath, yamlPath := filepath.Join(specDir, "openapi.json"), filepath.Join(specDir, "openapi.yaml")
	for _, f := range []struct {
		path string
		want []byte
	}{{jsonPath, js}, {yamlPath, ym}} {
		got, err := os.ReadFile(f.path)
		if err != nil {
			t.Fatalf("%v (generate it with APITEST_UPDATE=1)", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), f.want) {
			t.Errorf("%s is out of date with the route table or the Go types; regenerate with APITEST_UPDATE=1 go test ./internal/apitest -run TestOpenAPIUpToDate", f.path)
		}
	}
	// The coding rules forbid float64 for money and quantities; list any the API exposes.
	var floats []string
	for f := range g.floats {
		floats = append(floats, f)
	}
	sort.Strings(floats)
	for _, f := range floats {
		t.Logf("float field in the API: %s", f)
	}
	for u := range g.unknowns {
		t.Logf("type with a custom MarshalJSON documented as any value: %s", u)
	}
}

func TestYAMLRendererRoundTrip(t *testing.T) {
	doc := obj{{"a", "x: y"}, {"200", obj{{"b", []any{obj{{"c", 1}, {"d", true}}, "e"}}, {"empty", obj{}}, {"list", []any{}}}}}
	want := "a: \"x: y\"\n\"200\":\n  b:\n    - c: 1\n      d: true\n    - \"e\"\n  empty: {}\n  list: []\n"
	var b strings.Builder
	yamlObj(&b, doc, 0, false)
	if b.String() != want {
		t.Fatalf("yaml:\n%s\nwant:\n%s", b.String(), want)
	}
}
