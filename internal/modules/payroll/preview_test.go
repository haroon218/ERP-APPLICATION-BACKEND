package payroll

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/shared/apperr"
)

func issueOf(t *testing.T, res PreviewResult, component string) FormulaIssue {
	t.Helper()
	for _, e := range res.Errors {
		if e.Component == component {
			return e
		}
	}
	t.Fatalf("no issue for %s in %+v", component, res.Errors)
	return FormulaIssue{}
}

func vals(kv ...string) map[string]decimal.Decimal {
	m := map[string]decimal.Decimal{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = dd(kv[i+1])
	}
	return m
}

// TestStructurePreview is the salary structure formula tester (docs/12 §11): draft and saved
// structures are evaluated for sample values or for an employee's real period without saving
// anything, and every formula error comes back with its component and position.
func TestStructurePreview(t *testing.T) {
	k, f := kit(t)
	basic := ComponentInput{Code: "BASIC", Kind: KindEarning, Calc: CalcFixed, Taxable: true, Sort: 1}
	preview := func(in PreviewInput) PreviewResult {
		t.Helper()
		in.CompanyID = f.company
		res, err := f.svc.PreviewStructure(f.ctx, in)
		f.ok(err)
		return res
	}

	// Two broken formulas in one draft: both are reported, each with its position (1-based).
	res := preview(PreviewInput{Components: []ComponentInput{basic,
		{Code: "HRA", Kind: KindEarning, Calc: CalcFormula, Formula: "BASIC * * 2", Sort: 2},
		{Code: "BONUS", Kind: KindEarning, Calc: CalcFormula, Formula: "BASIC + BONUSS", Sort: 3},
	}, Values: vals("BASIC", "50000")})
	if res.Valid || len(res.Errors) != 2 || res.Slip != nil {
		t.Fatalf("broken draft: %+v", res)
	}
	if e := issueOf(t, res, "HRA"); e.Code != "bad_formula" || e.Position != 9 || e.Message != `unexpected "*"` || e.Formula != "BASIC * * 2" {
		t.Fatalf("syntax error: %+v", e)
	}
	if e := issueOf(t, res, "BONUS"); e.Code != "unknown_variable" || e.Position != 9 || e.Message != "unknown variable BONUSS" {
		t.Fatalf("unknown variable: %+v", e)
	}

	// A cycle names its path and points at the first use of the next component.
	res = preview(PreviewInput{Components: []ComponentInput{
		{Code: "A", Kind: KindEarning, Calc: CalcFormula, Formula: "10 + B", Sort: 1},
		{Code: "B", Kind: KindEarning, Calc: CalcFormula, Formula: "A * 2", Sort: 2},
	}})
	if res.Valid || len(res.Errors) != 1 {
		t.Fatalf("cycle: %+v", res)
	}
	if e := res.Errors[0]; e.Code != "formula_cycle" || strings.Join(e.Path, ",") != "A,B,A" || e.Component != "A" || e.Position != 6 {
		t.Fatalf("cycle issue: %+v", e)
	}

	// An evaluation error (division by zero) comes back with the operator's position.
	res = preview(PreviewInput{Components: []ComponentInput{basic,
		{Code: "DAILY", Kind: KindEarning, Calc: CalcFormula, Formula: "BASIC / LOP_DAYS", Sort: 2},
	}, Values: vals("BASIC", "30000")})
	if e := issueOf(t, res, "DAILY"); res.Valid || e.Code != "eval_error" || e.Position != 7 || e.Message != "division by zero" {
		t.Fatalf("evaluation error: %+v", res)
	}

	// A valid draft with sample values and variables: the payslip and the evaluation order.
	res = preview(PreviewInput{Components: []ComponentInput{
		{Code: "OT", Kind: KindEarning, Calc: CalcFormula, Formula: "round(BASIC / 240 * OT_HOURS * 2, 2)", Taxable: true, Sort: 3},
		{Code: "HRA", Kind: KindEarning, Calc: CalcFormula, Formula: "BASIC * 0.45", Sort: 2},
		basic,
		{Code: "BONUS", Kind: KindEarning, Calc: CalcInput, Sort: 4},
		{Code: "PF", Kind: KindDeduct, Calc: CalcFormula, Formula: "round(BASIC * 0.0833, 0)", AccountRole: "pf_payable", Sort: 5},
	}, Values: vals("BASIC", "50000"), Vars: vals("OT_HOURS", "10"), Inputs: vals("BONUS", "2500")})
	if !res.Valid || res.Slip == nil {
		t.Fatalf("valid draft: %+v", res)
	}
	if strings.Join(res.Order, ",") != "BASIC,HRA,OT,BONUS,PF" {
		t.Fatalf("order %v", res.Order)
	}
	eq(t, "draft gross", res.Slip.Gross, "79166.67") // 50,000 + 22,500 + 4,166.67 (50,000 / 240 × 10 × 2) + 2,500
	eq(t, "draft deductions", res.Slip.Deductions, "4165")
	eq(t, "draft net", res.Slip.Net, "75001.67")
	eq(t, "OT_HOURS echoed", res.Vars["OT_HOURS"], "10")

	// A saved structure with one formula edited in the draft: the edit is used, nothing is saved.
	f.components(c("BASIC", KindEarning, CalcFixed, "", true, "", 1), c("HRA", KindEarning, CalcFormula, "BASIC * 0.45", true, "", 2),
		c("LOP", KindDeduct, CalcFormula, "round(BASIC * LOP_DAYS / PERIOD_DAYS, 2)", true, acct.RoleSalaryExpense, 3))
	staff := f.structure("STAFF", c("BASIC", KindEarning, CalcFixed, "", true, "", 1), c("HRA", KindEarning, CalcFormula, "BASIC * 0.45", true, "", 2),
		c("LOP", KindDeduct, CalcFormula, "round(BASIC * LOP_DAYS / PERIOD_DAYS, 2)", true, acct.RoleSalaryExpense, 3))
	res = preview(PreviewInput{StructureID: staff, Components: []ComponentInput{{Code: "HRA", Kind: KindEarning, Calc: CalcFormula, Formula: "BASIC * 0.5", Taxable: true}},
		Values: vals("BASIC", "40000"), Vars: vals("PERIOD_DAYS", "30", "LOP_DAYS", "3")})
	if !res.Valid {
		t.Fatalf("saved structure with an edit: %+v", res)
	}
	eq(t, "edited HRA", res.Slip.Lines[1].Amount, "20000")
	eq(t, "LOP", res.Slip.Lines[2].Amount, "4000")
	eq(t, "net", res.Slip.Net, "56000")
	if got := f.count(`SELECT count(*) FROM payroll.components WHERE company_id = $1 AND code = 'HRA' AND formula = 'BASIC * 0.45'`, f.company); got != 1 {
		t.Fatalf("the saved HRA formula changed")
	}

	// Try with this employee: Sara's January (31 days, one absent) and her salary.
	group := f.payGroup("MONTHLY", "monthly", Calendar{})
	sara := f.employeeIn(group, "Sara Ahmed", "monthly")
	ali := f.employeeIn(group, "Ali New", "monthly")
	f.salary(sara.ID, staff, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "31000"})
	f.salary(ali.ID, staff, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "31000"})
	f.attendance(sara.ID, 2027, 1, map[int]string{15: "absent"}, nil, nil)
	res = preview(PreviewInput{StructureID: staff, EmployeeID: sara.ID, PeriodStart: jan(10)})
	if !res.Valid || res.PeriodStart == nil || !res.PeriodStart.Equal(jan(1)) || !res.PeriodEnd.Equal(jan(31)) {
		t.Fatalf("Sara's preview: %+v", res)
	}
	eq(t, "Sara PERIOD_DAYS", res.Vars["PERIOD_DAYS"], "31")
	eq(t, "Sara LOP_DAYS", res.Vars["LOP_DAYS"], "1")
	eq(t, "Sara HRA", res.Slip.Lines[1].Amount, "13950")
	eq(t, "Sara LOP", res.Slip.Lines[2].Amount, "1000")
	eq(t, "Sara net", res.Slip.Net, "43950")
	// Sample values replace hers.
	res = preview(PreviewInput{StructureID: staff, EmployeeID: sara.ID, PeriodStart: jan(10), Values: vals("BASIC", "62000")})
	eq(t, "Sara at 62,000", res.Slip.Net, "87900") // 62,000 + 27,900 − 2,000
	// Ali has no attendance yet: the preview computes it but keeps none of it.
	res = preview(PreviewInput{StructureID: staff, EmployeeID: ali.ID, PeriodStart: jan(10)})
	if !res.Valid {
		t.Fatalf("Ali's preview: %+v", res)
	}
	if n := f.count(`SELECT count(*) FROM hr.attendance_days WHERE employee_id = $1`, ali.ID); n != 0 {
		t.Fatalf("the preview kept %d attendance days", n)
	}
	if n := f.count(`SELECT count(*) FROM payroll.runs WHERE company_id = $1`, f.company); n != 0 {
		t.Fatalf("the preview made %d runs", n)
	}

	// Refusals: nothing to preview, an unknown structure, and an employee's salary without
	// payroll.salary.view.
	if _, err := f.svc.PreviewStructure(f.ctx, PreviewInput{CompanyID: f.company}); apperr.Code(err) != "structure_incomplete" {
		t.Fatalf("empty preview: got %v", err)
	}
	if _, err := f.svc.PreviewStructure(f.ctx, PreviewInput{CompanyID: f.company, StructureID: ali.ID}); apperr.Code(err) != "not_found" {
		t.Fatalf("unknown structure: got %v", err)
	}
	_, designer := f.user(PermStructureCreate)
	if _, err := f.svc.PreviewStructure(designer, PreviewInput{CompanyID: f.company, StructureID: staff, Values: vals("BASIC", "1000")}); err != nil {
		t.Fatalf("a structure designer previews sample values: %v", err)
	}
	if _, err := f.svc.PreviewStructure(designer, PreviewInput{CompanyID: f.company, StructureID: staff, EmployeeID: sara.ID}); apperr.Code(err) != "forbidden" {
		t.Fatalf("a designer reading Sara's salary: got %v", err)
	}
	_, viewer := f.user(PermStructureView)
	if _, err := f.svc.PreviewStructure(viewer, PreviewInput{CompanyID: f.company, StructureID: staff}); apperr.Code(err) != "forbidden" {
		t.Fatalf("a viewer previewing: got %v", err)
	}

	// Over HTTP: errors are a 200 with valid=false and the position.
	body, _ := json.Marshal(map[string]any{"components": []map[string]any{
		{"code": "BASIC", "kind": "earning", "calc": "fixed"},
		{"code": "HRA", "kind": "earning", "calc": "formula", "formula": "BASIC * (0.45"},
	}, "values": map[string]string{"BASIC": "50000"}})
	req := httptest.NewRequest(http.MethodPost, "/structures/preview", bytes.NewReader(body)).WithContext(f.ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.svc.Routes().ServeHTTP(rec, req)
	var out PreviewResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("POST preview: %d %s", rec.Code, rec.Body.String())
	}
	if out.Valid || len(out.Errors) != 1 || out.Errors[0].Component != "HRA" || out.Errors[0].Position != 14 {
		t.Fatalf("POST preview result %s", rec.Body.String())
	}
	k.AssertInvariants()
}
