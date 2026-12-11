package payroll

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/hr"
)

// TestMakerChecker checks segregation of duties on runs: whoever computed a run cannot approve
// it, and whoever approved it cannot post it, unless they hold payroll.run.override_sod; each
// overridden step is audited.
func TestMakerChecker(t *testing.T) {
	f := setup(t)
	st := f.simple()
	e := f.employee("Maker", uuid.Nil, hr.Date(2025, 1, 1), "monthly")
	f.salary(e.ID, st, hr.Date(2025, 1, 1), "0", map[string]string{"BASIC": "31000"})
	f.attendance(e.ID, 2026, 12, nil, nil, nil)
	f.attendance(e.ID, 2027, 1, nil, nil, nil)
	f.attendance(e.ID, 2027, 2, nil, nil, nil)
	ops := []string{PermRunView, PermRunCompute, PermRunApprove, PermRunPost}
	clerkID, clerk := f.user(ops...)
	bossID, boss := f.user(ops...)
	_, admin := f.user(append(ops, PermRunOverrideSoD)...)
	overrides := func(run uuid.UUID) int {
		return f.count(`SELECT count(*) FROM audit.audit_log WHERE entity = 'payroll.run' AND entity_id = $1 AND action = 'override'`, run)
	}

	// December: the clerk computed, so the boss approves; the boss approved, so the clerk may post.
	dec := f.run(dec1(1), dec1(31))
	computed, err := f.svc.Compute(clerk, dec.ID)
	f.ok(err)
	if computed.ComputedBy != clerkID {
		t.Fatalf("computed_by %s, want the clerk", computed.ComputedBy)
	}
	f.fails(f.svc.Approve(clerk, dec.ID), "segregation_of_duties")
	f.ok(f.svc.Approve(boss, dec.ID))
	_, err = f.svc.Post(boss, dec.ID)
	f.fails(err, "segregation_of_duties")
	posted, err := f.svc.Post(clerk, dec.ID)
	f.ok(err)
	if posted.Status != StatusPosted || posted.ComputedBy != clerkID || posted.ApprovedBy != bossID || posted.PostedBy != clerkID {
		t.Fatalf("posted run: %+v", posted)
	}
	if n := overrides(dec.ID); n != 0 {
		t.Fatalf("%d override rows for a run done by separate people", n)
	}

	// January: unlocking clears who computed it, so after the boss recomputes the clerk may approve.
	jan := f.run(hr.Date(2027, 1, 1), hr.Date(2027, 1, 31))
	_, err = f.svc.Compute(clerk, jan.ID)
	f.ok(err)
	h := f.svc.Routes()
	if w := f.serve(h, clerk, http.MethodPost, "/runs/"+jan.ID.String()+"/approve", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "segregation_of_duties") {
		t.Fatalf("approve own computation over HTTP: %d %s", w.Code, w.Body)
	}
	f.ok(f.svc.Unlock(clerk, jan.ID))
	got, err := f.svc.GetRun(clerk, jan.ID)
	f.ok(err)
	if got.ComputedBy != uuid.Nil {
		t.Fatalf("computed_by after unlock: %s", got.ComputedBy)
	}
	_, err = f.svc.Compute(boss, jan.ID)
	f.ok(err)
	if w := f.serve(h, clerk, http.MethodPost, "/runs/"+jan.ID.String()+"/approve", ""); w.Code != http.StatusNoContent {
		t.Fatalf("approve over HTTP: %d %s", w.Code, w.Body)
	}
	_, err = f.svc.Post(admin, jan.ID) // the admin did not approve it: no override needed
	f.ok(err)
	if n := overrides(jan.ID); n != 0 {
		t.Fatalf("%d override rows for January", n)
	}

	// February: one person with payroll.run.override_sod does all three; both overridden steps are audited.
	feb := f.run(hr.Date(2027, 2, 1), hr.Date(2027, 2, 28))
	_, err = f.svc.Compute(admin, feb.ID)
	f.ok(err)
	f.ok(f.svc.Approve(admin, feb.ID))
	_, err = f.svc.Post(admin, feb.ID)
	f.ok(err)
	if n := overrides(feb.ID); n != 2 {
		t.Fatalf("%d override rows for February, want 2 (approve and post)", n)
	}
	for _, rule := range []string{"compute_approve", "approve_post"} {
		if n := f.count(`SELECT count(*) FROM audit.audit_log WHERE entity_id = $1 AND action = 'override' AND after->>'rule' = $2 AND after->>'permission' = $3`,
			feb.ID, rule, PermRunOverrideSoD); n != 1 {
			t.Fatalf("override rule %s audited %d times", rule, n)
		}
	}
}

// TestSalaryMakerChecker checks that nobody sets or approves their own salary and that a revision
// is approved by someone other than the person who proposed it.
func TestSalaryMakerChecker(t *testing.T) {
	f := setup(t)
	st := f.simple()
	perms := []string{PermSalaryCreate, PermSalaryApprove, PermSalaryView}
	aliID, ali := f.user(perms...)
	bilalID, bilal := f.user(perms...)
	workerUID, workerCtx := f.user() // self-service only
	_, nobody := f.user()
	newEmp := func(name string, uid uuid.UUID) uuid.UUID {
		e, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: name, JoinDate: hr.Date(2025, 1, 1), PayGroupID: f.group, PayType: "monthly", UserID: uid})
		f.ok(err)
		return e.ID
	}
	eAli, eBilal, worker := newEmp("Ali", aliID), newEmp("Bilal", bilalID), newEmp("Worker", workerUID)
	salary := func(emp uuid.UUID, from time.Time, basic string) SalaryInput {
		return SalaryInput{CompanyID: f.company, EmployeeID: emp, StructureID: st, EffectiveFrom: from, Values: map[string]decimal.Decimal{"BASIC": dd(basic)}, Reason: "Annual increment"}
	}
	start := hr.Date(2025, 1, 1)

	// First salaries: nobody sets their own.
	_, err := f.svc.SetSalary(ali, salary(eAli, start, "40000"))
	f.fails(err, "own_salary")
	_, err = f.svc.SetSalary(bilal, salary(eAli, start, "40000"))
	f.ok(err)
	_, err = f.svc.SetSalary(ali, salary(eBilal, start, "40000"))
	f.ok(err)
	_, err = f.svc.SetSalary(ali, salary(worker, start, "30000"))
	f.ok(err)

	// Revisions: Ali cannot propose his own; Bilal proposes Ali's, and neither of them may approve it.
	_, err = f.svc.ProposeSalary(ali, salary(eAli, dec1(1), "90000"))
	f.fails(err, "own_salary")
	r1, err := f.svc.ProposeSalary(bilal, salary(eAli, dec1(1), "45000"))
	f.ok(err)
	_, err = f.svc.DecideSalary(ali, r1.ID, true, "")
	f.fails(err, "self_approval") // his own salary
	_, err = f.svc.DecideSalary(bilal, r1.ID, true, "")
	f.fails(err, "self_approval") // his own proposal
	_, err = f.svc.DecideSalary(nobody, r1.ID, true, "")
	f.fails(err, "forbidden")
	r1, err = f.svc.DecideSalary(f.checker, r1.ID, true, "")
	f.ok(err)
	if r1.Status != RevisionApproved {
		t.Fatalf("revision 1: %+v", r1)
	}

	// Ali proposes the worker's raise and Bilal approves it; Bilal's next proposal Ali rejects.
	r2, err := f.svc.ProposeSalary(ali, salary(worker, dec1(1), "33000"))
	f.ok(err)
	r2, err = f.svc.DecideSalary(bilal, r2.ID, true, "Within budget")
	f.ok(err)
	if r2.Status != RevisionApproved || r2.DecidedBy == nil || *r2.DecidedBy != bilalID || r2.Comment != "Within budget" || r2.Arrears == nil || !r2.Arrears.IsZero() {
		t.Fatalf("revision 2: %+v", r2)
	}
	r3, err := f.svc.ProposeSalary(bilal, salary(worker, hr.Date(2027, 1, 1), "99000"))
	f.ok(err)
	r3, err = f.svc.DecideSalary(ali, r3.ID, false, "Too high")
	f.ok(err)
	if r3.Status != RevisionRejected || r3.Arrears != nil || r3.Comment != "Too high" {
		t.Fatalf("revision 3: %+v", r3)
	}
	if n := f.count(`SELECT count(*) FROM core.outbox WHERE aggregate_id = $1 AND event_type = 'payroll.salary.rejected'`, r3.ID); n != 1 {
		t.Fatalf("%d rejection events", n)
	}

	// The worker reads their own salary history (the rejected raise is not in it), not a colleague's.
	hist, err := f.svc.SalaryHistory(workerCtx, f.company, worker, time.Time{}, 10)
	f.ok(err)
	if len(hist) != 2 || !hist[0].EffectiveFrom.Equal(dec1(1)) || hist[0].RevisionID == nil || *hist[0].RevisionID != r2.ID {
		t.Fatalf("worker history: %+v", hist)
	}
	eq(t, "worker basic", hist[0].Values["BASIC"], "33000")
	_, err = f.svc.SalaryHistory(workerCtx, f.company, eAli, time.Time{}, 10)
	f.fails(err, "forbidden")

	// Revision list: newest first, keyset on id, filters on status and employee.
	list, err := f.svc.ListSalaryRevisions(ali, RevisionQuery{CompanyID: f.company, Limit: 2})
	f.ok(err)
	if len(list) != 2 || list[0].ID != r3.ID || list[1].ID != r2.ID || list[0].EmployeeName != "Worker" {
		t.Fatalf("revisions page 1: %+v", list)
	}
	list, err = f.svc.ListSalaryRevisions(ali, RevisionQuery{CompanyID: f.company, BeforeID: list[1].ID, Limit: 2})
	f.ok(err)
	if len(list) != 1 || list[0].ID != r1.ID {
		t.Fatalf("revisions page 2: %+v", list)
	}
	list, err = f.svc.ListSalaryRevisions(ali, RevisionQuery{CompanyID: f.company, Status: RevisionApproved, EmployeeID: worker})
	f.ok(err)
	if len(list) != 1 || list[0].ID != r2.ID {
		t.Fatalf("approved revisions of the worker: %+v", list)
	}
	_, err = f.svc.ListSalaryRevisions(ali, RevisionQuery{CompanyID: f.company, Status: "maybe"})
	f.fails(err, "bad_status")
	_, err = f.svc.ListSalaryRevisions(workerCtx, RevisionQuery{CompanyID: f.company})
	f.fails(err, "forbidden")

	// Over HTTP: propose, refused self-approval, approval with an optional comment, lists.
	h := f.svc.Routes()
	body := `{"employee_id":"` + worker.String() + `","structure_id":"` + st.String() + `","effective_from":"2027-02-01T00:00:00Z","values":{"BASIC":"34000"},"reason":"Promotion"}`
	w := f.serve(h, ali, http.MethodPost, "/salary-revisions", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("propose over HTTP: %d %s", w.Code, w.Body)
	}
	var rev SalaryRevision
	f.ok(json.Unmarshal(w.Body.Bytes(), &rev))
	if rev.Status != RevisionPending || rev.EmployeeID != worker {
		t.Fatalf("proposed over HTTP: %s", w.Body)
	}
	if w := f.serve(h, ali, http.MethodPost, "/salary-revisions/"+rev.ID.String()+"/approve", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "self_approval") {
		t.Fatalf("self-approval over HTTP: %d %s", w.Code, w.Body)
	}
	if w := f.serve(h, workerCtx, http.MethodPost, "/salary-revisions/"+rev.ID.String()+"/approve", ""); w.Code != http.StatusForbidden {
		t.Fatalf("approval without permission: %d", w.Code)
	}
	w = f.serve(h, bilal, http.MethodPost, "/salary-revisions/"+rev.ID.String()+"/approve", `{"comment":"Approved"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"approved"`) {
		t.Fatalf("approve over HTTP: %d %s", w.Code, w.Body)
	}
	type page struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor string            `json:"next_cursor"`
	}
	var p1, p2 page
	w = f.serve(h, bilal, http.MethodGet, "/salary-revisions?status=approved&limit=2", "")
	f.ok(json.Unmarshal(w.Body.Bytes(), &p1))
	if w.Code != http.StatusOK || len(p1.Items) != 2 || p1.NextCursor == "" {
		t.Fatalf("revisions over HTTP: %d %s", w.Code, w.Body)
	}
	w = f.serve(h, bilal, http.MethodGet, "/salary-revisions?status=approved&limit=2&cursor="+p1.NextCursor, "")
	f.ok(json.Unmarshal(w.Body.Bytes(), &p2))
	if len(p2.Items) != 1 || p2.NextCursor != "" { // approved: r1, r2 and the HTTP one
		t.Fatalf("revisions page 2 over HTTP: %s", w.Body)
	}
	if w := f.serve(h, workerCtx, http.MethodGet, "/salary-revisions", ""); w.Code != http.StatusForbidden {
		t.Fatalf("revisions for self-service user: %d", w.Code)
	}
	w = f.serve(h, workerCtx, http.MethodGet, "/employees/"+worker.String()+"/salaries?limit=2", "")
	var hp page
	f.ok(json.Unmarshal(w.Body.Bytes(), &hp))
	if w.Code != http.StatusOK || len(hp.Items) != 2 || hp.NextCursor == "" {
		t.Fatalf("own salary history over HTTP: %d %s", w.Code, w.Body)
	}
	w = f.serve(h, workerCtx, http.MethodGet, "/employees/"+worker.String()+"/salaries?limit=2&cursor="+hp.NextCursor, "")
	hp = page{} // next_cursor is omitted on the last page: do not keep page 1's
	f.ok(json.Unmarshal(w.Body.Bytes(), &hp))
	if len(hp.Items) != 1 || hp.NextCursor != "" {
		t.Fatalf("own salary history page 2: %s", w.Body)
	}
	if w := f.serve(h, workerCtx, http.MethodGet, "/employees/"+eAli.String()+"/salaries", ""); w.Code != http.StatusForbidden {
		t.Fatalf("colleague's salary history: %d", w.Code)
	}
}
