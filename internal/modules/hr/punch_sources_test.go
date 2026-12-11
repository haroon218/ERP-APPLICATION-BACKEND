package hr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/ids"
)

// TestPunchChecksBySource follows each attendance source of docs/12 §2.1 through its check and,
// where a punch waits for approval, through the review into the computed day:
//
//   - mobile: a location is required; inside the branch geofence the punch counts at once, outside
//     it is stored, flagged outside_geofence and counts only once approved (the day keeps the flag);
//     an employee whose branch has no geofence is not checked;
//   - kiosk: the tablet must be a registered, active kiosk of the company;
//   - manual: a reason is required, every manual punch waits for approval, its author cannot approve
//     it, a rejected punch never counts and a punch is reviewed once;
//   - web: the branch's optional IP allow-list (addresses and networks) refuses other networks, and
//     over HTTP the address is the connection's, not one sent in the body.
func TestPunchChecksBySource(t *testing.T) {
	f := setup(t)
	shift := f.shift()
	officeBranch, bareBranch := ids.New(), ids.New()
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name, settings) VALUES ($1, $2, $3, 'OFF', 'Office',
			'{"ip_allow_list":["203.0.113.0/24","198.51.100.7"]}')`, officeBranch, f.tenant, f.company); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'BARE', 'No settings')`, bareBranch, f.tenant, f.company)
		return err
	})
	fenced := f.employee("Fenced", Date(2026, 1, 1), shift, "") // head office: 200 m geofence
	office, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Office", JoinDate: Date(2026, 1, 1), BranchID: officeBranch, DefaultShiftID: shift})
	f.ok(err)
	bare, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Bare", JoinDate: Date(2026, 1, 1), BranchID: bareBranch, DefaultShiftID: shift})
	f.ok(err)
	roaming, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Roaming", JoinDate: Date(2026, 1, 1), DefaultShiftID: shift})
	f.ok(err)
	punch := func(ctx context.Context, emp uuid.UUID, in PunchInput) (PunchResult, error) {
		in.CompanyID, in.EmployeeID = f.company, emp
		return f.svc.Punch(ctx, in)
	}
	compute := func(day int) {
		t.Helper()
		_, err := f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, day), Date(2026, 12, day), nil)
		f.ok(err)
	}
	stored := func(id uuid.UUID) (needs bool, flags []string, source string) {
		t.Helper()
		f.tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT needs_approval, flags, source FROM hr.attendance_logs WHERE id = $1`, id).Scan(&needs, &flags, &source)
		})
		return
	}

	// ---- mobile, Monday 7 December ----
	// The geofence centre is 24.8607, 67.0011 with a 200 m radius. 0.0015° of latitude is 167 m,
	// 0.0020° is 222 m; the employee without a branch and the branch without settings are not checked.
	in1, out1, out2 := 24.8622, 24.8627, 24.9500
	lng := 67.0011
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "mobile", At: at(7, 9, 0)})
	f.fails(err, "location_required")
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "mobile", At: at(7, 9, 0), Lat: &in1})
	f.fails(err, "location_required") // both coordinates are needed
	inside, err := punch(f.ctx, fenced.ID, PunchInput{Source: "mobile", At: at(7, 9, 0), Lat: &in1, Lng: &lng})
	f.ok(err)
	if inside.NeedsApproval || len(inside.Flags) != 0 {
		t.Fatalf("167 m from the office is inside the geofence: %+v", inside)
	}
	outside, err := punch(f.ctx, fenced.ID, PunchInput{Source: "mobile", At: at(7, 18, 0), Lat: &out1, Lng: &lng})
	f.ok(err)
	if !outside.NeedsApproval || len(outside.Flags) != 1 || outside.Flags[0] != "outside_geofence" {
		t.Fatalf("222 m from the office is outside the geofence: %+v", outside)
	}
	if needs, flags, src := stored(outside.ID); !needs || len(flags) != 1 || flags[0] != "outside_geofence" || src != "mobile" {
		t.Fatalf("stored punch: needs=%v flags=%v source=%s", needs, flags, src)
	}
	for _, e := range []Employee{roaming, bare} {
		r, err := punch(f.ctx, e.ID, PunchInput{Source: "mobile", At: at(7, 9, 0), Lat: &out2, Lng: &lng})
		f.ok(err)
		if r.NeedsApproval || len(r.Flags) != 0 {
			t.Fatalf("%s has no geofence to check: %+v", e.Name, r)
		}
	}
	// Until approved, the punch outside the geofence does not count: the day has one punch.
	compute(7)
	if d := f.day(fenced.ID, Date(2026, 12, 7)); d.Worked != 0 || len(d.Flags) != 1 || d.Flags[0] != "missing_punch" {
		t.Fatalf("7 December before approval: %+v", d)
	}
	f.fails(f.svc.ReviewPunch(f.ctx, outside.ID, true, ""), "self_approval") // entered by f.ctx's user
	f.ok(f.svc.ReviewPunch(f.hrCtx, outside.ID, true, "client visit"))
	compute(7)
	// 09:00 → 18:00 = 540 − 60 break = 480; the approved punch keeps its flag on the day.
	if d := f.day(fenced.ID, Date(2026, 12, 7)); d.Worked != 480 || d.Status != "present" || len(d.Flags) != 1 || d.Flags[0] != "outside_geofence" {
		t.Fatalf("7 December after approval: %+v", d)
	}

	// ---- kiosk, Tuesday 8 December ----
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "kiosk", At: at(8, 9, 0), DeviceID: "GATE-1"})
	f.fails(err, "device_not_registered")
	f.ok(f.svc.RegisterDevice(f.ctx, f.company, f.branch, "ZK-9", "biometric", "Fingerprint reader"))
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "kiosk", At: at(8, 9, 0), DeviceID: "ZK-9"})
	f.fails(err, "device_not_registered") // a biometric terminal is not a kiosk
	f.ok(f.svc.RegisterDevice(f.ctx, f.company, f.branch, "GATE-1", "kiosk", "Gate tablet"))
	k1, err := punch(f.ctx, fenced.ID, PunchInput{Source: "kiosk", At: at(8, 9, 0), DeviceID: "GATE-1"})
	f.ok(err)
	if k1.NeedsApproval || k1.Duplicate {
		t.Fatalf("a registered kiosk punch counts at once: %+v", k1)
	}
	if _, err := f.db.Owner.Exec(context.Background(), `UPDATE hr.devices SET is_active = false WHERE tenant_id = $1 AND device_id = 'GATE-1'`, f.tenant); err != nil {
		t.Fatal(err)
	}
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "kiosk", At: at(8, 18, 0), DeviceID: "GATE-1"})
	f.fails(err, "device_not_registered")                                                    // switched off
	f.ok(f.svc.RegisterDevice(f.ctx, f.company, f.branch, "GATE-1", "kiosk", "Gate tablet")) // registering again switches it on
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "kiosk", At: at(8, 18, 0), DeviceID: "GATE-1"})
	f.ok(err)
	compute(8)
	if d := f.day(fenced.ID, Date(2026, 12, 8)); d.Worked != 480 || len(d.Flags) != 0 {
		t.Fatalf("8 December from the kiosk: %+v", d)
	}

	// ---- manual, Wednesday 9 December ----
	_, err = punch(f.ctx, bare.ID, PunchInput{Source: "manual", At: at(9, 9, 0)})
	f.fails(err, "reason_required")
	mIn, err := punch(f.ctx, bare.ID, PunchInput{Source: "manual", At: at(9, 9, 0), Reason: "device down"})
	f.ok(err)
	mOut, err := punch(f.ctx, bare.ID, PunchInput{Source: "manual", At: at(9, 18, 0), Reason: "device down"})
	f.ok(err)
	mLate, err := punch(f.ctx, bare.ID, PunchInput{Source: "manual", At: at(9, 22, 0), Reason: "stayed late"})
	f.ok(err)
	for _, r := range []PunchResult{mIn, mOut, mLate} {
		if !r.NeedsApproval {
			t.Fatalf("a manual punch always waits for approval: %+v", r)
		}
	}
	list, err := f.svc.ListPendingPunches(f.hrCtx, f.company, time.Time{}, uuid.Nil, 100)
	f.ok(err)
	waiting := map[uuid.UUID]PendingPunch{}
	for _, p := range list {
		waiting[p.ID] = p
	}
	for _, id := range []uuid.UUID{outside.ID, mIn.ID, mOut.ID, mLate.ID} {
		_, ok := waiting[id]
		if id == outside.ID && ok {
			t.Fatal("a reviewed punch is still listed as pending")
		}
		if id != outside.ID && (!ok || waiting[id].Source != "manual" || waiting[id].Reason == "") {
			t.Fatalf("manual punch %s not listed as pending: %+v", id, waiting[id])
		}
	}
	compute(9)
	if d := f.day(bare.ID, Date(2026, 12, 9)); d.Status != "absent" || d.Worked != 0 {
		t.Fatalf("9 December before any approval: %+v", d)
	}
	f.fails(f.svc.ReviewPunch(f.ctx, mIn.ID, true, ""), "self_approval")
	f.ok(f.svc.ReviewPunch(f.hrCtx, mIn.ID, true, ""))
	f.ok(f.svc.ReviewPunch(f.hrCtx, mOut.ID, true, ""))
	f.ok(f.svc.ReviewPunch(f.hrCtx, mLate.ID, false, "not authorised"))
	f.fails(f.svc.ReviewPunch(f.hrCtx, mLate.ID, true, "changed my mind"), "already_reviewed")
	f.fails(f.svc.ReviewPunch(f.hrCtx, k1.ID, true, ""), "no_review_needed")
	compute(9)
	// The rejected 22:00 punch is ignored: 09:00 → 18:00 only.
	if d := f.day(bare.ID, Date(2026, 12, 9)); d.Worked != 480 || d.OT != 0 || d.Status != "present" {
		t.Fatalf("9 December after review: %+v", d)
	}
	var events int
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.outbox WHERE event_type = 'hr.attendance.manual_punch' AND aggregate_id = ANY($1)`,
			[]uuid.UUID{mIn.ID, mOut.ID, mLate.ID}).Scan(&events)
	})
	if events != 3 {
		t.Fatalf("%d manual punch events, want 3", events)
	}

	// ---- web, Thursday 10 December: the office branch accepts 203.0.113.0/24 and 198.51.100.7 ----
	for _, ip := range []string{"192.0.2.10", "198.51.100.8", "", "not-an-ip"} {
		_, err = punch(f.ctx, office.ID, PunchInput{Source: "web", At: at(10, 9, 0), IP: ip})
		f.fails(err, "ip_not_allowed")
	}
	w1, err := punch(f.ctx, office.ID, PunchInput{Source: "web", At: at(10, 9, 0), IP: "203.0.113.77"})
	f.ok(err)
	w2, err := punch(f.ctx, office.ID, PunchInput{Source: "web", At: at(10, 18, 0), IP: "198.51.100.7"})
	f.ok(err)
	if w1.NeedsApproval || w2.NeedsApproval {
		t.Fatalf("web punches from the allowed networks: %+v %+v", w1, w2)
	}
	// A branch without a list takes a web punch from anywhere.
	_, err = punch(f.ctx, fenced.ID, PunchInput{Source: "web", At: at(10, 9, 0), IP: "192.0.2.10"})
	f.ok(err)
	compute(10)
	if d := f.day(office.ID, Date(2026, 12, 10)); d.Worked != 480 {
		t.Fatalf("10 December for the office employee: %+v", d)
	}

	// Over HTTP the address is the connection's: an allowed address in the body does not help.
	h := f.svc.Routes()
	post := func(remote, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/attendance/punches", strings.NewReader(body)).WithContext(f.ctx)
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	body := `{"employee_id":"` + office.ID.String() + `","source":"web","punched_at":"2026-12-11T04:00:00Z","ip":"203.0.113.5"}`
	if w := post("192.0.2.10:51000", body); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "ip_not_allowed") {
		t.Fatalf("web punch from outside the office network: %d %s", w.Code, w.Body)
	}
	if w := post("203.0.113.9:51000", body); w.Code != http.StatusCreated {
		t.Fatalf("web punch from the office network: %d %s", w.Code, w.Body)
	}
	var ip string
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT ip FROM hr.attendance_logs WHERE employee_id = $1 AND source = 'web' ORDER BY punched_at DESC LIMIT 1`, office.ID).Scan(&ip)
	})
	if ip != "203.0.113.9" {
		t.Fatalf("stored address %q, want the connection's 203.0.113.9", ip)
	}
}
