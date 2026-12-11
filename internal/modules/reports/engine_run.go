package reports

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/google/uuid"
)

// The run side of the report engine (doc 13 §1.6, §4): every page of a catalog report run says
// where each row drills to (Page.Drill), and the first page carries the report's reconciliation
// checks (Page.Checks). See ADR-0026.

// Drill is the resolved drill target of one row: a report with its filters, the source document,
// or both (the viewer opens the report on click and offers the document as a second link).
type Drill struct {
	Report  string            `json:"report,omitempty"`
	Params  map[string]string `json:"params,omitempty"`
	DocType string            `json:"doc_type,omitempty"`
	DocID   string            `json:"doc_id,omitempty"`
}

// decorator is a page that can add drill targets and checks to itself (every Page[T]).
type decorator interface {
	decorate(ctx context.Context, s *Service, id string, p Params, first bool) (any, error)
}

// contextFilters are the run's own filters a drill carries to its target when the target reads
// them: the period and the place.
var contextFilters = []string{"range", "from", "to", "as_of", "warehouse_id", "branch_id"}

func (pg Page[T]) decorate(ctx context.Context, s *Service, id string, p Params, first bool) (any, error) {
	if m := metas[id]; m != nil && m.drill != nil && len(pg.Items) > 0 {
		drills := make([]*Drill, len(pg.Items))
		found := false
		for i := range pg.Items {
			fields, err := rowFields(pg.Items[i])
			if err != nil {
				return nil, err
			}
			if drills[i] = resolveDrill(m.drill, p, fields); drills[i] != nil {
				found = true
			}
		}
		if found {
			pg.Drill = drills
		}
	}
	if first {
		checks, err := s.checksOf(ctx, id, p, pg.Totals)
		if err != nil {
			return nil, err
		}
		pg.Checks = checks
	}
	return pg, nil
}

// rowFields reads a row's JSON fields as text: strings unquoted, numbers and booleans as written.
// Null, empty and nil-UUID values are left out (they lead nowhere).
func rowFields(row any) (map[string]string, error) {
	b, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		var sv string
		switch {
		case len(v) == 0 || string(v) == "null":
			continue
		case v[0] == '"':
			if err := json.Unmarshal(v, &sv); err != nil {
				return nil, err
			}
		case v[0] == '{' || v[0] == '[':
			continue
		default:
			sv = string(v)
		}
		if sv = strings.TrimSpace(sv); sv == "" || sv == uuid.Nil.String() {
			continue
		}
		out[k] = sv
	}
	return out, nil
}

// resolveDrill builds one row's target from the report's drill definition, or nil when the row
// lacks a field the target needs (a walk-in customer, a line without a lot, a total row).
func resolveDrill(d *DrillDown, p Params, row map[string]string) *Drill {
	var out Drill
	if d.Report != "" {
		params := map[string]string{}
		ok := true
		for filter, field := range d.Params {
			name, optional := strings.CutSuffix(field, "?")
			v, has := row[name]
			if !has {
				if optional {
					continue
				}
				ok = false
				break
			}
			params[filter] = v
		}
		if ok {
			_, rowFrom := params["from"]
			_, rowTo := params["to"]
			for _, k := range contextFilters {
				if _, set := params[k]; set || !filterAccepted(d.Report, k) {
					continue
				}
				if k == "range" && (rowFrom || rowTo) {
					continue
				}
				if v := p.str(k); v != "" {
					params[k] = v
				}
			}
			out.Report = d.Report
			if len(params) > 0 {
				out.Params = params
			}
		}
	}
	docType := d.DocType
	if d.DocTypeField != "" {
		docType = row[d.DocTypeField]
	}
	if docID := row[d.DocIDField]; docType != "" && d.DocIDField != "" && docID != "" {
		out.DocType, out.DocID = docType, docID
	}
	if out.Report == "" && out.DocType == "" {
		return nil
	}
	return &out
}

// totalsChecks returns the checks a report's totals already carry (a Checks []Check field).
func totalsChecks(totals any) []Check {
	v := reflect.ValueOf(totals)
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return nil
	}
	f := v.FieldByName("Checks")
	if !f.IsValid() || f.Type() != reflect.TypeOf([]Check(nil)) {
		return nil
	}
	return f.Interface().([]Check)
}
