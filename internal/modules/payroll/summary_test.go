package payroll

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// serve sends one request to h as the caller in ctx.
func (f *fixture) serve(h http.Handler, ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req.WithContext(ctx))
	return w
}

// checkSummary checks the run summary of TestMixedGroupRun: Sara in Admin; the daily, hourly and
// piece-rate workers in Production.
func (f *fixture) checkSummary(t *testing.T, runID, admin, prod uuid.UUID) {
	t.Helper()
	_, nobody := f.user()
	_, err := f.svc.RunSummary(nobody, runID)
	f.fails(err, "forbidden")

	_, viewer := f.user(PermRunView)
	s, err := f.svc.RunSummary(viewer, runID)
	f.ok(err)
	if s.Run.ID != runID || s.Headcount != 4 || s.ErrorCount != 0 || len(s.Departments) != 2 {
		t.Fatalf("summary: %+v", s)
	}
	eq(t, "summary gross", s.Totals.Gross, "175730.77")
	eq(t, "summary deductions", s.Totals.Deductions, "14074")
	eq(t, "summary employer contributions", s.Totals.EmployerContributions, "6015")
	eq(t, "summary net", s.Totals.Net, "161656.77")

	a, p := s.Departments[0], s.Departments[1] // by name: Admin, then Production
	if a.DepartmentID == nil || *a.DepartmentID != admin || a.Code != "ADM" || a.Name != "Admin" || a.Headcount != 1 || a.Errors != 0 {
		t.Fatalf("Admin: %+v", a)
	}
	if p.DepartmentID == nil || *p.DepartmentID != prod || p.Code != "PRD" || p.Headcount != 3 {
		t.Fatalf("Production: %+v", p)
	}
	eq(t, "Admin gross", a.Gross, "81105.77")
	eq(t, "Admin deductions", a.Deductions, "14074")
	eq(t, "Admin employer contributions", a.EmployerContributions, "6015")
	eq(t, "Admin net", a.Net, "67031.77")
	eq(t, "Production gross", p.Gross, "94625") // 35,000 + 40,125 + 19,500
	eq(t, "Production deductions", p.Deductions, "0")
	eq(t, "Production net", p.Net, "94625")

	// Company-wide component totals: by kind they give the run totals.
	byKind := map[string]decimal.Decimal{}
	all := map[string]ComponentTotal{}
	for _, c := range s.Components {
		byKind[c.Kind] = byKind[c.Kind].Add(c.Amount)
		all[c.Code] = c
	}
	eq(t, "earning components", byKind[KindEarning], "175730.77")
	eq(t, "deduction components", byKind[KindDeduct], "14074")
	eq(t, "employer components", byKind[KindEmployer], "6015")
	for code, want := range map[string]string{"BASIC": "50000", "HRA": "22500", "OT": "3605.77", "LOP": "2500", "TAX": "2039", "LOAN": "5000",
		"PF_ER": "4165", "WAGE_DAILY": "33000", "BONUS": "2000", "WAGE_HOURLY": "40125", "PIECE_PAY": "19500"} {
		c, ok := all[code]
		if !ok || c.Employees != 1 {
			t.Fatalf("component %s: %+v", code, c)
		}
		eq(t, "component "+code, c.Amount, want)
	}

	// Department component totals add up to the company's, code by code.
	sum := map[string]decimal.Decimal{}
	for _, d := range s.Departments {
		dk := decimal.Zero
		for _, c := range d.Components {
			sum[c.Code] = sum[c.Code].Add(c.Amount)
			if c.Kind == KindEarning {
				dk = dk.Add(c.Amount)
			}
		}
		if !dk.Equal(d.Gross) {
			t.Fatalf("department %s: earning components %s, gross %s", d.Code, dk, d.Gross)
		}
	}
	for code, c := range all {
		if !sum[code].Equal(c.Amount) {
			t.Fatalf("component %s: departments add to %s, company total %s", code, sum[code], c.Amount)
		}
	}
	if len(p.Components) != 4 {
		t.Fatalf("Production components: %+v", p.Components)
	}

	// Over HTTP.
	h := f.svc.Routes()
	if w := f.serve(h, nobody, http.MethodGet, "/runs/"+runID.String()+"/summary", ""); w.Code != http.StatusForbidden {
		t.Fatalf("summary without permission: %d", w.Code)
	}
	w := f.serve(h, viewer, http.MethodGet, "/runs/"+runID.String()+"/summary", "")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("summary over HTTP: %d %s", w.Code, w.Body)
	}
	var got struct {
		Headcount   int `json:"headcount"`
		Departments []struct {
			Code      string          `json:"code"`
			Headcount int             `json:"headcount"`
			Gross     decimal.Decimal `json:"gross"`
		} `json:"departments"`
		Totals struct {
			Net decimal.Decimal `json:"net"`
		} `json:"totals"`
	}
	f.ok(json.Unmarshal(w.Body.Bytes(), &got))
	if got.Headcount != 4 || len(got.Departments) != 2 || got.Departments[1].Code != "PRD" || got.Departments[1].Headcount != 3 {
		t.Fatalf("summary JSON: %s", w.Body)
	}
	eq(t, "summary JSON net", got.Totals.Net, "161656.77")
	eq(t, "summary JSON Admin gross", got.Departments[0].Gross, "81105.77")
}
