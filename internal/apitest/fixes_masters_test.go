package apitest

import (
	"fmt"
	"net/http"
	"testing"
)

type versioned struct {
	ID       string  `json:"id"`
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	ParentID *string `json:"parent_id"`
	IsActive bool    `json:"is_active"`
	Version  int     `json:"version"`
}

func (s session) made(path string, body map[string]any) string {
	s.a.t.Helper()
	var out idBody
	s.post(path, body, &out)
	return out.ID
}

// find returns the row of a list with that id.
func (s session) find(path, id string) *versioned {
	s.a.t.Helper()
	var l page[versioned]
	s.get(path, &l)
	for i := range l.Items {
		if l.Items[i].ID == id {
			return &l.Items[i]
		}
	}
	return nil
}

// Every HR set-up list can be corrected and removed: a stale version is refused, one in use stays, a code can be
// used again after a removal, and another company cannot reach it.
func TestEditAndDeleteHRMasters(t *testing.T) {
	a := newAPI(t)
	s, _ := a.signUp("Masters")
	other, _ := a.signUp("Stranger")
	emp := func(field, id string) versioned {
		var e versioned
		s.post("/api/v1/hr/employees", map[string]any{"name": "Asma " + field, "join_date": at(1), field: id}, &e)
		return e
	}
	for _, c := range []struct {
		path, field string
		body        map[string]any
	}{
		{"/api/v1/hr/departments", "department_id", map[string]any{}},
		{"/api/v1/hr/designations", "designation_id", map[string]any{}},
		{"/api/v1/hr/grades", "grade_id", map[string]any{}},
		{"/api/v1/hr/shifts", "default_shift_id", map[string]any{"start_time": "08:00", "end_time": "16:00"}},
	} {
		with := func(code, name string, v int) map[string]any {
			b := map[string]any{"code": code, "name": name, "version": v}
			for k, x := range c.body {
				b[k] = x
			}
			return b
		}
		id := s.made(c.path, with("X1", "Frist", 0))
		row := s.find(c.path+"?limit=200", id)
		if row == nil || row.Version != 1 {
			t.Fatalf("%s: row = %+v", c.path, row)
		}
		expectProblem(t, other.do(http.MethodPut, c.path+"/"+id, with("X1", "Mine", 1)), http.StatusNotFound, "")
		expectProblem(t, other.do(http.MethodDelete, c.path+"/"+id, nil), http.StatusNotFound, "")
		var got versioned
		s.call(http.MethodPut, c.path+"/"+id, with("X1", "First", 1), http.StatusOK, &got)
		if got.Name != "First" || got.Version != 2 {
			t.Fatalf("%s: after change %+v", c.path, got)
		}
		expectProblem(t, s.do(http.MethodPut, c.path+"/"+id, with("X1", "Stale", 1)), http.StatusConflict, "version_conflict")
		second := s.made(c.path, with("X2", "Second", 0))
		expectProblem(t, s.do(http.MethodPut, c.path+"/"+second, with("X1", "Second", 1)), http.StatusConflict, "duplicate_code")
		emp(c.field, id)
		if r := s.do(http.MethodDelete, c.path+"/"+id, nil); r.status != http.StatusConflict {
			t.Fatalf("%s: delete in use: %d %s", c.path, r.status, r.body)
		}
		s.call(http.MethodDelete, c.path+"/"+second, nil, http.StatusNoContent, nil)
		if s.find(c.path+"?limit=200", second) != nil {
			t.Errorf("%s: the deleted row is still listed", c.path)
		}
		s.made(c.path, with("X2", "Again", 0)) // the code is free again
	}

	// Departments form a tree: no loops, and one with departments below it stays.
	top := s.made("/api/v1/hr/departments", map[string]any{"code": "T", "name": "Top"})
	low := s.made("/api/v1/hr/departments", map[string]any{"code": "L", "name": "Low", "parent_id": top})
	expectProblem(t, s.do(http.MethodPut, "/api/v1/hr/departments/"+top, map[string]any{"code": "T", "name": "Top", "parent_id": low, "version": 1}), http.StatusUnprocessableEntity, "department_loop")
	expectProblem(t, s.do(http.MethodDelete, "/api/v1/hr/departments/"+top, nil), http.StatusConflict, "department_in_use")
	strange := other.made("/api/v1/hr/departments", map[string]any{"code": "S", "name": "Strange"})
	expectProblem(t, s.do(http.MethodPost, "/api/v1/hr/departments", map[string]any{"code": "Q", "name": "Q", "parent_id": strange}), http.StatusNotFound, "")

	// Leave types: a used one can only be switched off.
	lt := func(v int, active bool, days string) map[string]any {
		return map[string]any{"code": "STUDY", "name": "Study leave", "is_paid": true, "is_active": active, "version": v,
			"policy": map[string]any{"accrual": "none", "days_per_year": days}}
	}
	id := s.made("/api/v1/hr/leave/types", lt(0, true, "5"))
	e := emp("department_id", low)
	var lr idBody
	s.post("/api/v1/hr/leave/requests", map[string]any{"employee_id": e.ID, "leave_type_id": id, "from_date": at(11), "to_date": at(11)}, &lr)
	expectProblem(t, s.do(http.MethodDelete, "/api/v1/hr/leave/types/"+id, nil), http.StatusConflict, "leave_type_in_use")
	var got versioned
	s.call(http.MethodPut, "/api/v1/hr/leave/types/"+id, lt(1, false, "6"), http.StatusOK, &got)
	if got.IsActive || got.Version != 2 {
		t.Errorf("leave type after switching off: %+v", got)
	}
	if s.find("/api/v1/hr/leave/types?limit=200", id) != nil {
		t.Errorf("a switched off leave type is still offered")
	}
	free := s.made("/api/v1/hr/leave/types", map[string]any{"code": "ODD", "name": "Odd", "policy": map[string]any{"accrual": "none"}})
	s.call(http.MethodDelete, "/api/v1/hr/leave/types/"+free, nil, http.StatusNoContent, nil)

	// Holidays.
	h := func(d int, name string, v int) map[string]any {
		return map[string]any{"holiday_date": at(d), "name": name, "pay_multiplier": "2", "version": v}
	}
	hid := s.made("/api/v1/hr/holidays", h(5, "Kashmir dya", 0))
	s.call(http.MethodPut, "/api/v1/hr/holidays/"+hid, h(6, "Kashmir day", 1), http.StatusOK, nil)
	expectProblem(t, s.do(http.MethodPut, "/api/v1/hr/holidays/"+hid, h(7, "x", 1)), http.StatusConflict, "version_conflict")
	two := s.made("/api/v1/hr/holidays", h(8, "Second", 0))
	expectProblem(t, s.do(http.MethodPut, "/api/v1/hr/holidays/"+two, h(6, "Second", 1)), http.StatusConflict, "duplicate_holiday")
	s.call(http.MethodDelete, "/api/v1/hr/holidays/"+hid, nil, http.StatusNoContent, nil)
	s.call(http.MethodPut, "/api/v1/hr/holidays/"+two, h(6, "Second", 1), http.StatusOK, nil)
}

// Pay components, pay groups, work centers and routings can be corrected.
func TestEditPayrollAndShopFloorSetup(t *testing.T) {
	a := newAPI(t)
	s, _ := a.signUp("Setup")
	other, _ := a.signUp("Nosy")
	comp := s.made("/api/v1/payroll/components", map[string]any{"code": "FUEL", "name": "Fuel", "kind": "earning", "calc": "formula", "formula": "BASE * 0.1", "taxable": true})
	base := s.made("/api/v1/payroll/components", map[string]any{"code": "BASE", "name": "Base", "kind": "earning", "calc": "fixed", "taxable": true})
	_ = base
	s.made("/api/v1/payroll/structures", map[string]any{"code": "S1", "name": "Std", "lines": []map[string]any{{"component": "BASE", "default_value": "1000"}, {"component": "FUEL"}}})
	put := func(formula string, v int) resp {
		return s.do(http.MethodPut, "/api/v1/payroll/components/"+comp, map[string]any{"name": "Fuel money", "formula": formula, "taxable": false, "is_active": true, "version": v})
	}
	expectProblem(t, put("BASE *", 1), http.StatusUnprocessableEntity, "bad_formula")
	expectProblem(t, put("NOTHERE * 2", 1), http.StatusUnprocessableEntity, "breaks_structure")
	if r := put("BASE * 0.2", 1); r.status != http.StatusOK {
		t.Fatalf("change component: %d %s", r.status, r.body)
	}
	expectProblem(t, put("BASE * 0.3", 1), http.StatusConflict, "version_conflict")
	expectProblem(t, other.do(http.MethodPut, "/api/v1/payroll/components/"+comp, map[string]any{"name": "x", "formula": "1", "version": 2}), http.StatusNotFound, "")

	pg := func(active bool, v int) map[string]any {
		return map[string]any{"code": "WK", "name": "Weekly staff", "frequency": "weekly", "is_active": active, "version": v}
	}
	g := s.made("/api/v1/payroll/pay-groups", pg(true, 0))
	var e idBody
	s.post("/api/v1/hr/employees", map[string]any{"name": "Bilal", "join_date": at(1), "pay_group_id": g}, &e)
	expectProblem(t, s.do(http.MethodPut, "/api/v1/payroll/pay-groups/"+g, pg(false, 1)), http.StatusConflict, "pay_group_in_use")
	s.call(http.MethodPut, "/api/v1/payroll/pay-groups/"+g, pg(true, 1), http.StatusOK, nil)

	wc := func(code string, active bool, v int) map[string]any {
		return map[string]any{"code": code, "name": "Oven " + code, "capacity_per_day": "480", "labor_rate": "100", "is_active": active, "version": v}
	}
	oven, spare := s.made("/api/v1/mfg/work-centers", wc("OV1", true, 0)), s.made("/api/v1/mfg/work-centers", wc("OV2", true, 0))
	bread := s.item(map[string]any{"code": "BRD", "name": "Bread", "unit": "pcs", "sale_price": "100"})
	rt := func(ops, v int) map[string]any {
		var l []map[string]any
		for i := 0; i < ops; i++ {
			l = append(l, map[string]any{"seq": (i + 1) * 10, "work_center_id": oven, "description": fmt.Sprint("Step ", i+1), "run_minutes_per_unit": "2"})
		}
		return map[string]any{"item_id": bread.ID, "code": "BAKE", "name": "Bake", "operations": l, "version": v}
	}
	r := s.made("/api/v1/mfg/routings", rt(1, 0))
	var after struct {
		Version    int   `json:"version"`
		Operations []any `json:"operations"`
	}
	s.call(http.MethodPut, "/api/v1/mfg/routings/"+r, rt(3, 1), http.StatusOK, &after)
	if after.Version != 2 || len(after.Operations) != 3 {
		t.Errorf("routing after = %+v", after)
	}
	expectProblem(t, s.do(http.MethodPut, "/api/v1/mfg/routings/"+r, rt(2, 1)), http.StatusConflict, "version_conflict")
	expectProblem(t, other.do(http.MethodPut, "/api/v1/mfg/routings/"+r, rt(2, 2)), http.StatusNotFound, "")
	expectProblem(t, s.do(http.MethodPut, "/api/v1/mfg/work-centers/"+oven, wc("OV1", false, 1)), http.StatusConflict, "work_center_in_use")
	s.call(http.MethodPut, "/api/v1/mfg/work-centers/"+spare, wc("OV9", false, 1), http.StatusOK, nil)
	if got := s.find("/api/v1/mfg/work-centers", spare); got == nil || got.Code != "OV9" || got.IsActive || got.Version != 2 {
		t.Errorf("work center after = %+v", got)
	}
	expectProblem(t, other.do(http.MethodPut, "/api/v1/mfg/work-centers/"+oven, wc("OV1", true, 1)), http.StatusNotFound, "")
}
