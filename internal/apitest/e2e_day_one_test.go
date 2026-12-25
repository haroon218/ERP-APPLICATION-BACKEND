package apitest

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Any business in one click (ADR-0057): every business type the operator can pick gives a company that works on its
// first day with nothing set up by hand. The owner signs in, sells on the register that is there, serves a table,
// puts goods on the shelf, makes a product, pays an employee; and can never open a module it was not given.
func TestE2EDayOneOfEveryBusinessType(t *testing.T) {
	a := newAPI(t)
	plat := map[string]string{"X-Platform-Token": platformToken}
	var types struct {
		Items []struct {
			Code, Name, Description, Group, Family string
			Modules                                []string
		} `json:"items"`
	}
	a.do(http.MethodGet, "/api/v1/platform/industry-templates", nil, plat).decode(t, &types)
	if len(types.Items) < 25 {
		t.Fatalf("%d business types", len(types.Items))
	}
	groups := []string{"shops", "food", "trade", "making", "services"}
	for _, bt := range types.Items {
		t.Run(bt.Code, func(t *testing.T) {
			if !slices.Contains(groups, bt.Group) || bt.Family == "" || bt.Description == "" {
				t.Errorf("not presentable: %+v", bt)
			}
			has := func(m string) bool { return slices.Contains(bt.Modules, m) }
			a := &api{t: t, h: a.h}
			s, p := a.signUpAs(bt.Code)
			co := p.CompanyID.String()

			var mods struct{ Modules, Allowed []string }
			s.get("/api/v1/company/modules", &mods)
			if strings.Join(mods.Modules, " ") != strings.Join(mods.Allowed, " ") || len(mods.Modules) != len(bt.Modules) {
				t.Fatalf("modules %v, allowed %v, type has %v", mods.Modules, mods.Allowed, bt.Modules)
			}
			for _, m := range []string{"pos", "wms", "manufacturing", "projects", "hr"} {
				if !has(m) {
					expectProblem(t, s.do(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": append([]string{m}, bt.Modules...)}),
						http.StatusUnprocessableEntity, "module_not_allowed")
				}
			}

			// Goods to sell, bought today.
			it := s.item(map[string]any{"name": "First item", "unit": "pcs", "sale_price": "150"})
			var full struct {
				Features map[string]any `json:"features"`
			}
			s.get("/api/v1/inventory/items/"+it.ID, &full)
			buy := buyLine(it.ID, "10", "100")
			line := map[string]any{"item_id": it.ID, "qty": "2", "unit_price": "150"}
			if full.Features["lot"] == true || full.Features["expiry"] == true {
				buy["lot_no"] = "L1"
			}
			if full.Features["expiry"] == true {
				buy["expiry_date"] = "2028-06-30"
			}
			if full.Features["serial"] == true {
				sn := []string{"S1", "S2", "S3", "S4", "S5", "S6", "S7", "S8", "S9", "S10"}
				buy["serials"], line["serials"] = sn, sn[:2]
			}
			s.quickPurchase(p, s.vendor("Supplier", 30), 1, map[string]any{"method": "cash"}, buy)

			if has("pos") {
				var tills page[struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				}]
				s.get("/api/v1/pos/terminals", &tills)
				if len(tills.Items) != 1 {
					t.Fatalf("registers = %+v", tills.Items)
				}
				var shift idBody
				s.post("/api/v1/pos/shifts", map[string]any{"terminal_id": tills.Items[0].ID, "opening_float": "1000", "business_date": day(2)}, &shift)
				s.post("/api/v1/pos/sales", map[string]any{"shift_id": shift.ID, "lines": []map[string]any{line},
					"tenders": []map[string]any{{"method": "cash"}}}, nil)
			} else {
				s.post("/api/v1/sales/quick-sales", map[string]any{"warehouse_id": p.WarehouseID, "date": day(2), "lines": []map[string]any{line},
					"payments": []map[string]any{{"method": "cash", "amount": "300"}}}, nil)
			}
			qty, _ := s.stock(t, it.ID)
			eq(t, "stock after the first sale", qty, "8")

			count := func(path string) int {
				var l page[map[string]any]
				s.get(path, &l)
				return len(l.Items)
			}
			if has("restaurant") && (count("/api/v1/pos/tables") != 8 || count("/api/v1/pos/kitchen-stations") != 1) {
				t.Error("no tables or no kitchen")
			}
			if has("wms") {
				var bins struct{ Data []idBody }
				s.get("/api/v1/wms/bins?warehouse_id="+p.WarehouseID.String(), &bins)
				if len(bins.Data) != 5 {
					t.Errorf("the main warehouse has %d locations", len(bins.Data))
				}
			}
			if has("manufacturing") && count("/api/v1/mfg/work-centers") != 1 {
				t.Error("no work center")
			}
			if has("manufacturing") { // nothing ordered yet: an empty plan, as a list
				if r := s.do(http.MethodPost, "/api/v1/mfg/mrp-runs", map[string]any{"date": at(2), "horizon_days": 30}); r.status != http.StatusCreated || !strings.Contains(string(r.body), `"suggestions":[]`) {
					t.Errorf("planning with nothing to plan: %d %s", r.status, r.body)
				}
			}
			if has("hr") && (count("/api/v1/hr/departments") != 3 || count("/api/v1/hr/shifts") != 1 || count("/api/v1/hr/leave/types") != 4) {
				t.Error("HR is empty")
			}
			if has("payroll") {
				first := func(path string) string {
					var l page[idBody]
					s.get(path, &l)
					if len(l.Items) != 1 {
						t.Fatalf("%s: %d", path, len(l.Items))
					}
					return l.Items[0].ID
				}
				group, st := first("/api/v1/payroll/pay-groups"), first("/api/v1/payroll/structures")
				var emp idBody
				s.post("/api/v1/hr/employees", map[string]any{"company_id": co, "name": "Sana", "join_date": "2026-12-01T00:00:00Z", "pay_group_id": group, "pay_type": "monthly"}, &emp)
				s.call(http.MethodPost, "/api/v1/payroll/salaries", map[string]any{"company_id": co, "employee_id": emp.ID, "structure_id": st,
					"effective_from": "2026-12-01T00:00:00Z", "values": map[string]string{"BASIC": "40000", "ALLOWANCE": "5000"}}, http.StatusOK, nil)
				s.post("/api/v1/payroll/loans", map[string]any{"company_id": co, "employee_id": emp.ID, "kind": "advance", "principal": "3000",
					"disbursed_on": at(1), "method": "cash", "installment_amount": "1000", "start_period": at(1)}, nil)
				var run payrollRunBody
				s.post("/api/v1/payroll/runs", map[string]any{"company_id": co, "pay_group_id": group, "period_start": at(1), "period_end": at(31)}, &run)
				for _, step := range []string{"compute", "approve", "post"} {
					if r := s.do(http.MethodPost, "/api/v1/payroll/runs/"+run.ID+"/"+step, nil); r.status >= 300 {
						t.Fatalf("payroll %s: %d %s", step, r.status, r.body)
					}
				}
				if r := s.do(http.MethodGet, "/api/v1/payroll/runs/"+run.ID, nil); !strings.Contains(string(r.body), `"deductions":"1000"`) {
					t.Errorf("the advance is not taken back from the salary: %s", r.body)
				}
			}

			// Home knows what is left to do, and only for the modules there are.
			var setup struct {
				Items []struct {
					Key  string
					Done bool
				}
			}
			s.get("/api/v1/company/setup", &setup)
			steps := map[string]bool{}
			for _, i := range setup.Items {
				steps[i.Key] = i.Done
			}
			if !steps["items"] || !steps["stock"] || !steps["sale"] || steps["company"] || (has("pos") && !steps["till"]) {
				t.Errorf("steps = %v", steps)
			}
			for key, m := range map[string]string{"till": "pos", "bins": "wms", "project": "projects", "employees": "hr", "work_order": "manufacturing"} {
				if _, shown := steps[key]; shown != has(m) {
					t.Errorf("step %s shown = %v, module on = %v", key, shown, has(m))
				}
			}
		})
	}
}

// A company uses what the super admin gave it: its own admin can hide a module and bring it back, not add one; and a
// module that cannot work alone is refused.
func TestE2EModulesStayWithTheSuperAdmin(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUpAs("retail") // pos, credit
	plat := map[string]string{"X-Platform-Token": platformToken}
	own := func(m ...string) resp {
		return s.do(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": append([]string{}, m...)})
	}
	expectProblem(t, own("pos", "credit", "hr"), http.StatusUnprocessableEntity, "module_not_allowed")
	expectProblem(t, s.do(http.MethodGet, "/api/v1/hr/departments", nil), http.StatusForbidden, "forbidden")
	for _, m := range [][]string{{"credit"}, {"pos", "credit"}} { // off, and on again
		if r := own(m...); r.status != http.StatusOK {
			t.Fatalf("own modules %v: %d %s", m, r.status, r.body)
		}
	}
	// Saving the company's details changes nothing about it.
	var c map[string]any
	s.get("/api/v1/companies/"+p.CompanyID.String(), &c)
	c["settings"] = map[string]any{"modules": map[string]bool{"hr": true}}
	c["allowed_modules"] = []string{"hr"}
	s.do(http.MethodPut, "/api/v1/companies/"+p.CompanyID.String(), c)
	expectProblem(t, own("pos", "credit", "hr"), http.StatusUnprocessableEntity, "module_not_allowed")

	op := func(m ...string) resp {
		return a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules", map[string]any{"modules": m}, plat)
	}
	expectProblem(t, op("restaurant"), http.StatusUnprocessableEntity, "module_needs")
	expectProblem(t, op("payroll"), http.StatusUnprocessableEntity, "module_needs")
	if r := op("pos", "hr"); r.status != http.StatusOK {
		t.Fatalf("operator: %d %s", r.status, r.body)
	}
	s.do(http.MethodGet, "/api/v1/hr/departments", nil)
	expectProblem(t, own("pos", "hr", "credit"), http.StatusUnprocessableEntity, "module_not_allowed") // taken away again
}
