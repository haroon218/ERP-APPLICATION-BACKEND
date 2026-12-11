package payroll

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

func codes[T any](list []T, code func(T) string) []string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = code(x)
	}
	return out
}

func same(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestPayrollLists pages through components, structures, pay groups and loans and checks their
// permissions, self-service and the company boundary.
func TestPayrollLists(t *testing.T) {
	f := setup(t)
	st := f.simple() // components ARREARS, BASIC, LOAN, LOP, SETTLEMENT; structure SIMPLE
	compCode := func(x ComponentInfo) string { return x.Code }

	comps, err := f.svc.ListComponents(f.ctx, f.company, "", 2)
	f.ok(err)
	if got := codes(comps, compCode); !same(got, "ARREARS", "BASIC") {
		t.Fatalf("components page 1: %v", got)
	}
	comps, err = f.svc.ListComponents(f.ctx, f.company, "BASIC", 2)
	f.ok(err)
	if got := codes(comps, compCode); !same(got, "LOAN", "LOP") {
		t.Fatalf("components page 2: %v", got)
	}
	comps, err = f.svc.ListComponents(f.ctx, f.company, "LOP", 2)
	f.ok(err)
	if got := codes(comps, compCode); !same(got, "SETTLEMENT") || comps[0].Calc != CalcFormula || comps[0].Formula != "FINAL * 2000" {
		t.Fatalf("components page 3: %+v", comps)
	}

	structs, err := f.svc.ListStructures(f.ctx, f.company, "", 10)
	f.ok(err)
	if len(structs) != 1 || structs[0].ID != st || structs[0].Code != "SIMPLE" {
		t.Fatalf("structures: %+v", structs)
	}
	if got := codes(structs[0].Lines, func(l StructureLineInfo) string { return l.Code }); !same(got, "BASIC", "LOP", "SETTLEMENT", "ARREARS", "LOAN") {
		t.Fatalf("structure lines in sort order: %v", got)
	}
	groups, err := f.svc.ListPayGroups(f.ctx, f.company, "", 10)
	f.ok(err)
	if len(groups) != 1 || groups[0].ID != f.group || groups[0].Frequency != "monthly" {
		t.Fatalf("pay groups: %+v", groups)
	}

	// Permissions and the company boundary.
	_, nobody := f.user()
	_, compViewer := f.user(PermComponentView)
	_, err = f.svc.ListComponents(nobody, f.company, "", 10)
	f.fails(err, "forbidden")
	_, err = f.svc.ListComponents(compViewer, f.company, "", 10)
	f.ok(err)
	_, err = f.svc.ListStructures(compViewer, f.company, "", 10)
	f.fails(err, "forbidden")
	_, err = f.svc.ListPayGroups(compViewer, f.company, "", 10)
	f.fails(err, "forbidden")
	elsewhere := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: ids.New(), UserID: ids.New()})
	_, err = f.svc.ListComponents(elsewhere, f.company, "", 10)
	f.fails(err, "not_found")

	// Loans: two for a colleague, one advance for the self-service user.
	uid, staff := f.user()
	me, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: "Self", JoinDate: hr.Date(2025, 1, 1), PayGroupID: f.group, UserID: uid})
	f.ok(err)
	other := f.employee("Other", uuid.Nil, hr.Date(2025, 1, 1), "monthly")
	l1, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: other.ID, Principal: dd("12000"), Date: dec1(1), Method: "bank", InstallmentAmount: dd("4000"), StartPeriod: hr.Date(2027, 1, 1)})
	f.ok(err)
	l2, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: me.ID, Kind: "advance", Principal: dd("3000"), Date: dec1(2), Method: "cash", StartPeriod: hr.Date(2027, 1, 1)})
	f.ok(err)
	l3, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: other.ID, Kind: "advance", Principal: dd("2000"), Date: dec1(3), Method: "cash", StartPeriod: hr.Date(2027, 1, 1)})
	f.ok(err)

	loans, err := f.svc.ListLoans(f.ctx, LoanQuery{CompanyID: f.company, Limit: 2})
	f.ok(err)
	if len(loans) != 2 || loans[0].ID != l3.ID || loans[1].ID != l2.ID || loans[1].EmployeeName != "Self" || loans[1].Kind != "advance" {
		t.Fatalf("loans page 1: %+v", loans)
	}
	loans, err = f.svc.ListLoans(f.ctx, LoanQuery{CompanyID: f.company, BeforeID: loans[1].ID, Limit: 2})
	f.ok(err)
	if len(loans) != 1 || loans[0].ID != l1.ID || loans[0].Installments != 3 || !loans[0].DisbursedOn.Equal(dec1(1)) {
		t.Fatalf("loans page 2: %+v", loans)
	}
	eq(t, "loan installment", loans[0].InstallmentAmount, "4000")
	loans, err = f.svc.ListLoans(f.ctx, LoanQuery{CompanyID: f.company, Status: "active", EmployeeID: other.ID})
	f.ok(err)
	if len(loans) != 2 {
		t.Fatalf("active loans of the colleague: %+v", loans)
	}
	loans, err = f.svc.ListLoans(f.ctx, LoanQuery{CompanyID: f.company, Status: "settled"})
	f.ok(err)
	if len(loans) != 0 {
		t.Fatalf("settled loans: %+v", loans)
	}
	_, err = f.svc.ListLoans(f.ctx, LoanQuery{CompanyID: f.company, Status: "lost"})
	f.fails(err, "bad_status")
	loans, err = f.svc.ListLoans(staff, LoanQuery{CompanyID: f.company, EmployeeID: me.ID})
	f.ok(err)
	if len(loans) != 1 || loans[0].ID != l2.ID {
		t.Fatalf("own loans: %+v", loans)
	}
	_, err = f.svc.ListLoans(staff, LoanQuery{CompanyID: f.company})
	f.fails(err, "forbidden")
	_, err = f.svc.ListLoans(staff, LoanQuery{CompanyID: f.company, EmployeeID: other.ID})
	f.fails(err, "forbidden")

	// Over HTTP.
	h := f.svc.Routes()
	type page struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor string            `json:"next_cursor"`
	}
	get := func(ctx context.Context, path string, want int) page {
		t.Helper()
		w := f.serve(h, ctx, http.MethodGet, path, "")
		var p page
		if w.Code != want {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		if want == http.StatusOK {
			f.ok(json.Unmarshal(w.Body.Bytes(), &p))
		}
		return p
	}
	p := get(f.ctx, "/components?limit=2", http.StatusOK)
	if len(p.Items) != 2 || p.NextCursor == "" {
		t.Fatalf("components over HTTP: %+v", p)
	}
	p = get(f.ctx, "/components?limit=2&cursor="+p.NextCursor, http.StatusOK)
	var c ComponentInfo
	f.ok(json.Unmarshal(p.Items[0], &c))
	if len(p.Items) != 2 || c.Code != "LOAN" {
		t.Fatalf("components page 2 over HTTP: %+v", p)
	}
	get(nobody, "/components", http.StatusForbidden)
	get(f.ctx, "/structures", http.StatusOK)
	get(compViewer, "/structures", http.StatusForbidden)
	if p := get(f.ctx, "/pay-groups", http.StatusOK); len(p.Items) != 1 || p.NextCursor != "" {
		t.Fatalf("pay groups over HTTP: %+v", p)
	}
	if p := get(f.ctx, "/loans?limit=2", http.StatusOK); len(p.Items) != 2 || p.NextCursor == "" {
		t.Fatalf("loans over HTTP: %+v", p)
	}
	if p := get(staff, "/loans?employee_id="+me.ID.String(), http.StatusOK); len(p.Items) != 1 {
		t.Fatalf("own loans over HTTP: %+v", p)
	}
	get(staff, "/loans", http.StatusForbidden)
	get(f.ctx, "/loans?employee_id=nope", http.StatusUnprocessableEntity)
	get(f.ctx, "/components?cursor=garbage", http.StatusUnprocessableEntity)
}
