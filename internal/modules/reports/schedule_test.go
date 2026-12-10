package reports

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func newRoot(f *testkit.Fixture) http.Handler {
	r := chi.NewRouter()
	Mount(r, httpx.Deps{Pool: f.Pool})
	return r
}

func TestCron(t *testing.T) {
	at := time.Date(2027, 1, 15, 10, 30, 0, 0, time.UTC) // a Friday
	cases := []struct{ expr, want string }{
		{"0 7 * * *", "2027-01-16 07:00"},
		{"*/15 * * * *", "2027-01-15 10:45"},
		{"30 10 * * *", "2027-01-16 10:30"}, // strictly after
		{"0 7 * * 1", "2027-01-18 07:00"},   // Monday
		{"0 7 * * 7", "2027-01-17 07:00"},   // 7 = Sunday
		{"0 0 1 * *", "2027-02-01 00:00"},
		{"0 9 1,15 * *", "2027-02-01 09:00"},
		{"0 9-17/4 * * 1-5", "2027-01-15 13:00"},
		{"@monthly", "2027-02-01 00:00"},
		{"0 0 29 2 *", "2028-02-29 00:00"},
		{"0 0 13 * 5", "2027-01-22 00:00"}, // day 13 or any Friday
	}
	for _, c := range cases {
		spec, err := parseCron(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := spec.next(at, time.UTC).Format("2006-01-02 15:04"); got != c.want {
			t.Errorf("%s: next %s, want %s", c.expr, got, c.want)
		}
	}
	karachi, _ := time.LoadLocation("Asia/Karachi")
	spec, _ := parseCron("0 7 * * *")
	if got := spec.next(at, karachi).UTC().Format("2006-01-02 15:04"); got != "2027-01-16 02:00" {
		t.Errorf("Karachi 07:00 = %s UTC", got)
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "*/0 * * * *", "a * * * *", "5-1 * * * *"} {
		if _, err := parseCron(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if never, _ := parseCron("0 0 31 2 *"); !never.next(at, time.UTC).IsZero() {
		t.Errorf("Feb 31 has a next run")
	}
}

// giveOwnerRole gives the fixture's user a role with the permissions (scheduled runs use the
// owner's real roles, not the unrestricted test identity).
func giveOwnerRole(f *testkit.Fixture, perms ...string) {
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		role := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, 'rep', 'Reports')`, role, f.TenantID); err != nil {
			return err
		}
		for _, p := range perms {
			if _, err := tx.Exec(ctx, `INSERT INTO core.role_permissions (tenant_id, role_id, permission) VALUES ($1, $2, $3)`, f.TenantID, role, p); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO core.user_roles (id, tenant_id, user_id, role_id, company_id) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), f.TenantID, f.UserID, role, f.CompanyID)
		return err
	})
}

func TestSchedulesRunDue(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}
	giveOwnerRole(f, PermInventory, PermSales, PermExport, PermSchedule, PermCostView)

	if _, err := s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Bad", ReportID: "stock.on_hand", Cron: "61 * * * *"}); err == nil {
		t.Fatal("bad cron accepted")
	}
	if _, err := s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Bad", ReportID: "nope", Cron: "0 7 * * *"}); err == nil {
		t.Fatal("unknown report accepted")
	}
	if _, err := s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Bad", ReportID: "stock.on_hand", Cron: "0 7 * * *",
		Params: Params{"warehouse_id": "nope"}}); err == nil {
		t.Fatal("bad filter accepted")
	}
	stock := must(s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Morning stock", ReportID: "stock.on_hand", Cron: "0 7 * * *",
		Timezone: "Asia/Karachi", Recipients: []string{"owner@example.com"}}))
	salesSch := must(s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Last month sales", ReportID: "sales.by_item", Cron: "0 8 1 * *",
		Params: Params{"range": "last_month"}}))
	profit := must(s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Profit", ReportID: "profit.by_product", Cron: "0 8 * * *"}))
	if !stock.NextRunAt.After(time.Now()) || stock.Version != 1 || !stock.IsActive {
		t.Fatalf("schedule %+v", stock)
	}
	list := must(s.ListSchedules(f.Ctx, f.CompanyID, PageReq{Limit: 2}))
	if len(list.Items) != 2 || list.Items[0].Name != "Last month sales" || list.NextCursor == "" {
		t.Fatalf("schedules page %+v", list.Items)
	}

	// Make all three due.
	runAt := time.Date(2027, 2, 1, 3, 0, 0, 0, time.UTC)
	if _, err := f.Owner.Exec(context.Background(), `UPDATE core.report_schedules SET next_run_at = $2 WHERE tenant_id = $1`, f.TenantID, runAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	n, err := RunDue(context.Background(), f.Pool, runAt)
	if err != nil {
		t.Fatal(err)
	}
	if n < 3 {
		t.Fatalf("ran %d schedules", n)
	}
	if again, _ := RunDue(context.Background(), f.Pool, runAt); again != 0 {
		t.Errorf("second RunDue ran %d", again)
	}

	runs := must(s.ListRuns(f.Ctx, stock.ID, PageReq{}))
	if len(runs.Items) != 1 || runs.Items[0].Status != "done" || runs.Items[0].RowCount != 2 || len(runs.Items[0].DeliveredTo) != 1 {
		t.Fatalf("stock runs %+v", runs.Items)
	}
	_, out, err := s.RunOutput(f.Ctx, runs.Items[0].ID)
	if err != nil || !strings.HasPrefix(out, "\xEF\xBB\xBFItem code,") || !strings.Contains(out, "Shampoo 200ml") || !strings.Contains(out, "17500") {
		t.Fatalf("output %q %v", out, err)
	}
	after := must(s.GetSchedule(f.Ctx, stock.ID))
	if after.LastRunAt == nil || !after.NextRunAt.Equal(time.Date(2027, 2, 2, 2, 0, 0, 0, time.UTC)) { // 07:00 Karachi
		t.Errorf("next run %v last %v", after.NextRunAt, after.LastRunAt)
	}

	// The relative range was pinned to January.
	sr := must(s.ListRuns(f.Ctx, salesSch.ID, PageReq{}))
	if len(sr.Items) != 1 || sr.Items[0].Status != "done" || sr.Items[0].Params["from"] != "2027-01-01" || sr.Items[0].Params["to"] != "2027-01-31" {
		t.Fatalf("sales run %+v", sr.Items)
	}
	if sr.Items[0].RowCount != 3 {
		t.Errorf("sales rows %d", sr.Items[0].RowCount)
	}

	// The owner lacks reports.profit.view: the run fails and says why.
	pr := must(s.ListRuns(f.Ctx, profit.ID, PageReq{}))
	if len(pr.Items) != 1 || pr.Items[0].Status != "failed" || pr.Items[0].Error == nil {
		t.Fatalf("profit run %+v", pr.Items)
	}

	// Update with the version, then delete; the runs stay as history.
	in := ScheduleInput{Name: "Morning stock (all)", ReportID: "stock.on_hand", Cron: "30 6 * * *", Params: Params{"show_zero": "true"}, Version: after.Version}
	upd := must(s.UpdateSchedule(f.Ctx, stock.ID, in))
	if upd.Version != after.Version+1 || upd.Cron != "30 6 * * *" {
		t.Errorf("updated %+v", upd)
	}
	if _, err := s.UpdateSchedule(f.Ctx, stock.ID, in); err == nil {
		t.Errorf("stale version accepted")
	}
	if err := s.DeleteSchedule(f.Ctx, stock.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSchedule(f.Ctx, stock.ID); err == nil {
		t.Errorf("deleted schedule still readable")
	}
	if n := countRows(t, f, `SELECT count(*) FROM core.report_runs WHERE report_id = 'stock.on_hand'`); n != 1 {
		t.Errorf("runs after delete %d", n)
	}

	// HTTP: create through the API, then forbidden without reports.schedule.
	h := s.Routes()
	body := `{"name":"API","report_id":"stock.reorder","cron":"@daily"}`
	req := httptest.NewRequest(http.MethodPost, "/schedules", bytes.NewBufferString(body)).WithContext(f.Ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create via API: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, h, as(f, PermInventory), "/schedules"); rec.Code != http.StatusForbidden {
		t.Errorf("schedules without permission: %d", rec.Code)
	}
}
