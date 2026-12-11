package apitest

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// specOperations reads the committed openapi.json (the YAML file is rendered from the same
// document, and TestOpenAPIUpToDate keeps the two byte-identical) and returns "METHOD path".
func specOperations(t *testing.T) map[string]bool {
	t.Helper()
	updateSpec(t)
	raw, err := os.ReadFile(filepath.Join(specDir, "openapi.json"))
	if err != nil {
		t.Fatalf("read spec: %v (generate it with APITEST_UPDATE=1 go test ./internal/apitest/)", err)
	}
	var doc struct {
		OpenAPI string                                `json:"openapi"`
		Paths   map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	if doc.OpenAPI != "3.1.0" {
		t.Fatalf("openapi = %q, want 3.1.0", doc.OpenAPI)
	}
	ops := map[string]bool{}
	for path, item := range doc.Paths {
		for method := range item {
			switch method {
			case "get", "put", "post", "delete", "patch", "head", "options", "trace":
				ops[strings.ToUpper(method)+" "+path] = true
			}
		}
	}
	return ops
}

// routerOperations walks the real server handler. chi reports the root of a mounted
// sub-router with a trailing slash ("/api/v1/users/"); the handler answers on the path
// without it, which is what the spec lists.
func routerOperations(t *testing.T, h http.Handler) map[string]bool {
	t.Helper()
	routes, ok := h.(chi.Routes)
	if !ok {
		t.Fatalf("server handler %T is not a chi router", h)
	}
	ops := map[string]bool{}
	err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if len(route) > 1 {
			route = strings.TrimSuffix(route, "/")
		}
		ops[method+" "+route] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk router: %v", err)
	}
	return ops
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestOpenAPICoversRouter fails when a mounted route is missing from backend/api/openapi.json
// or when the spec lists an operation the server does not route.
func TestOpenAPICoversRouter(t *testing.T) {
	spec := specOperations(t)
	mounted := routerOperations(t, newAPI(t).h)

	var missing, extra []string
	for _, k := range sortedKeys(mounted) {
		if !spec[k] {
			missing = append(missing, k)
		}
	}
	for _, k := range sortedKeys(spec) {
		if !mounted[k] {
			extra = append(extra, k)
		}
	}
	if len(missing) > 0 {
		t.Errorf("%d mounted route(s) missing from the spec (add them to routeGroups in spec_routes_test.go, then regenerate):\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}
	if len(extra) > 0 {
		t.Errorf("%d spec operation(s) with no mounted route:\n  %s", len(extra), strings.Join(extra, "\n  "))
	}
	t.Logf("router: %d operations, spec: %d operations; pending modules not yet mounted: %s",
		len(mounted), len(spec), strings.Join(pendingModules, ", "))
}

// TestSpecRefsResolve checks that every $ref in openapi.json points at a component that exists,
// and that every path parameter in a path template is declared on its operations.
func TestSpecRefsResolve(t *testing.T) {
	updateSpec(t)
	raw, err := os.ReadFile(filepath.Join(specDir, "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	components, _ := doc["components"].(map[string]any)
	var walk func(v any, at string)
	refs := 0
	walk = func(v any, at string) {
		switch x := v.(type) {
		case map[string]any:
			if r, ok := x["$ref"].(string); ok {
				refs++
				parts := strings.Split(strings.TrimPrefix(r, "#/components/"), "/")
				if !strings.HasPrefix(r, "#/components/") || len(parts) != 2 {
					t.Errorf("%s: unsupported $ref %q", at, r)
				} else if kind, _ := components[parts[0]].(map[string]any); kind == nil || kind[parts[1]] == nil {
					t.Errorf("%s: $ref %q does not resolve", at, r)
				}
			}
			for k, c := range x {
				walk(c, at+"/"+k)
			}
		case []any:
			for _, c := range x {
				walk(c, at+"[]")
			}
		}
	}
	walk(doc, "#")
	if refs == 0 {
		t.Fatal("no $ref found; the spec is not what this test expects")
	}

	paths, _ := doc["paths"].(map[string]any)
	for p, item := range paths {
		want := pathParam.FindAllStringSubmatch(p, -1)
		for method, raw := range item.(map[string]any) {
			op, _ := raw.(map[string]any)
			declared := map[string]bool{}
			params, _ := op["parameters"].([]any)
			for _, prm := range params {
				pm, _ := prm.(map[string]any)
				if pm["in"] == "path" {
					declared[pm["name"].(string)] = true
				}
			}
			for _, w := range want {
				if !declared[w[1]] {
					t.Errorf("%s %s: path parameter %q is not declared", strings.ToUpper(method), p, w[1])
				}
			}
		}
	}
}

// TestRouteTableHasNoDuplicates guards the hand-written route table itself: a duplicate
// would silently overwrite an operation in the generated document.
func TestRouteTableHasNoDuplicates(t *testing.T) {
	seen := map[string]string{}
	ids := map[string]string{}
	for _, grp := range routeGroups() {
		for _, o := range grp.ops {
			full := strings.TrimSuffix(grp.prefix+o.p, "/")
			key := o.m + " " + full
			if prev, ok := seen[key]; ok {
				t.Errorf("duplicate operation %s (groups %s and %s)", key, prev, grp.tag)
			}
			seen[key] = grp.tag
			id := operationID(o.m, full)
			if prev, ok := ids[id]; ok {
				t.Errorf("operationId %s used by %s and %s", id, prev, key)
			}
			ids[id] = key
			if o.sum == "" {
				t.Errorf("%s has no summary", key)
			}
		}
	}
}
