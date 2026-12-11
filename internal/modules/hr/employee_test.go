package hr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// formOf is what the web employee form sends back: every field as it was read.
func formOf(e Employee) EmployeeInput {
	in := EmployeeInput{CompanyID: e.CompanyID, EmployeeNo: e.EmployeeNo, Name: e.Name, Phone: e.Phone, Email: e.Email,
		DepartmentID: e.DepartmentID, DesignationID: e.DesignationID, GradeID: e.GradeID, BranchID: e.BranchID, ManagerID: e.ManagerID,
		JoinDate: e.JoinDate, ContractType: e.ContractType, PayType: e.PayType, PayGroupID: e.PayGroupID, DefaultShiftID: e.DefaultShiftID,
		WeeklyOff: e.WeeklyOff, DeviceUserID: e.DeviceUserID, UserID: e.UserID, Bank: e.Bank, Version: e.Version}
	if e.NationalID != nil {
		in.NationalID = *e.NationalID
	}
	return in
}

// TestEmployeeEmailAndNationalID checks that GET /employees/{id} returns the email to anyone who
// may read the employee and the national id only with hr.employee.view_sensitive, and that saving
// the form as it was read never wipes either.
func TestEmployeeEmailAndNationalID(t *testing.T) {
	f := setup(t)
	_, clerk := f.user(PermEmployeeView, PermEmployeeEdit) // no view_sensitive
	_, officer := f.user(PermEmployeeView, PermEmployeeEdit, PermEmployeeSensitive)
	const cnic = "42101-1234567-1"
	created, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Ayesha Khan", Phone: "0300-1234567",
		Email: " ayesha@example.test ", NationalID: cnic, JoinDate: Date(2026, 1, 1)})
	f.ok(err)
	if created.Email != "ayesha@example.test" || created.NationalID == nil || *created.NationalID != cnic {
		t.Fatalf("created: email %q national id %v", created.Email, created.NationalID)
	}

	// The clerk sees the email but not the national id.
	got, err := f.svc.GetEmployee(clerk, created.ID)
	f.ok(err)
	if got.Email != "ayesha@example.test" || got.NationalID != nil || got.Bank != nil {
		t.Fatalf("clerk reads: email %q national id %v bank %s", got.Email, got.NationalID, got.Bank)
	}
	list, err := f.svc.ListEmployees(clerk, f.company, "", "", 10)
	f.ok(err)
	if len(list) != 1 || list[0].Email != "ayesha@example.test" || list[0].NationalID != nil {
		t.Fatalf("clerk lists: %+v", list)
	}

	// The clerk saves the form as read (national id blank): nothing is wiped.
	in := formOf(got)
	in.Phone = "0300-7654321"
	upd, err := f.svc.UpdateEmployee(clerk, created.ID, in)
	f.ok(err)
	if upd.Phone != "0300-7654321" || upd.Email != "ayesha@example.test" || upd.NationalID != nil {
		t.Fatalf("clerk update: %+v", upd)
	}
	full, err := f.svc.GetEmployee(officer, created.ID)
	f.ok(err)
	if full.NationalID == nil || *full.NationalID != cnic || full.Email != "ayesha@example.test" {
		t.Fatalf("after the clerk's save: email %q national id %v", full.Email, full.NationalID)
	}
	// Nor can the clerk change it.
	in = formOf(upd)
	in.NationalID = "99999-9999999-9"
	upd, err = f.svc.UpdateEmployee(clerk, created.ID, in)
	f.ok(err)
	if full, err = f.svc.GetEmployee(officer, created.ID); err != nil || *full.NationalID != cnic {
		t.Fatalf("the clerk changed the national id: %v %v", full.NationalID, err)
	}

	// The officer changes both; an email sent empty is cleared, as the form asked.
	in = formOf(full)
	in.NationalID, in.Email = "42101-7654321-9", "a.khan@example.test"
	upd, err = f.svc.UpdateEmployee(officer, created.ID, in)
	f.ok(err)
	if upd.Email != "a.khan@example.test" || upd.NationalID == nil || *upd.NationalID != "42101-7654321-9" {
		t.Fatalf("officer update: email %q national id %v", upd.Email, upd.NationalID)
	}

	// Over HTTP: email for both, national_id null for the clerk.
	h := f.svc.Routes()
	read := func(ctx context.Context) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/employees/"+created.ID.String(), nil).WithContext(ctx))
		if w.Code != http.StatusOK {
			t.Fatalf("GET employee: %d %s", w.Code, w.Body)
		}
		var m map[string]any
		f.ok(json.Unmarshal(w.Body.Bytes(), &m))
		return m
	}
	if m := read(clerk); m["email"] != "a.khan@example.test" || m["national_id"] != nil {
		t.Fatalf("clerk JSON: email %v national_id %v", m["email"], m["national_id"])
	}
	if m, ok := read(clerk)["national_id"]; !ok || m != nil {
		t.Fatal("national_id must be present as null for the clerk, so the form knows it is hidden")
	}
	if m := read(officer); m["national_id"] != "42101-7654321-9" {
		t.Fatalf("officer JSON: national_id %v", m["national_id"])
	}

	// Clearing the email through the form.
	in = formOf(upd)
	in.Email = ""
	upd, err = f.svc.UpdateEmployee(officer, created.ID, in)
	f.ok(err)
	if upd.Email != "" || *upd.NationalID != "42101-7654321-9" {
		t.Fatalf("cleared email: %+v", upd)
	}
}
