package hr

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// ---------- pure computation: raw punches → one attendance day ----------

// Shift is a shift as the computation needs it. Minutes are counted from local midnight.
type Shift struct {
	ID             uuid.UUID
	Start, End     int // End <= Start means the shift ends on the next day
	GraceMinutes   int
	BreakMinutes   int
	HalfDayMinutes int // 0 = half of the shift length
	OT             OTRules
	Segments       [][2]int // split shift segments; empty for a normal shift
}

// Length returns the paid minutes of the shift.
func (s Shift) Length() int {
	if len(s.Segments) > 0 {
		n := 0
		for _, seg := range s.Segments {
			n += segLen(seg)
		}
		return n
	}
	return segLen([2]int{s.Start, s.End}) - s.BreakMinutes
}

func segLen(seg [2]int) int {
	if seg[1] <= seg[0] {
		return seg[1] + 1440 - seg[0]
	}
	return seg[1] - seg[0]
}

// Punch is one accepted punch.
type Punch struct {
	At      time.Time
	Flagged bool // e.g. outside the geofence, approved later
}

// DayInput is everything that decides one employee's attendance on one work date.
type DayInput struct {
	Date        time.Time      // the work date (any time on that date); night shifts belong to their start date
	Loc         *time.Location // company time zone
	Shift       *Shift         // nil = no shift assigned
	Punches     []Punch        // all punches inside the day's window
	Holiday     bool
	HolidayMult decimal.Decimal
	WeeklyOff   bool
	Leave       string // "", "paid" or "unpaid"
	LeaveHalf   bool
}

// DayResult is a computed attendance day.
type DayResult struct {
	FirstIn      *time.Time
	LastOut      *time.Time
	Worked       int
	Late         int
	Early        int
	OT           int
	OTMultiplier decimal.Decimal
	Status       string
	Flags        []string
}

// Window returns the time range whose punches belong to the work date: shift start − 4 h to
// shift end + 8 h, so a night shift stays on its start date. Without a shift it is the calendar day.
func Window(date time.Time, loc *time.Location, sh *Shift) (time.Time, time.Time) {
	day := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, loc)
	if sh == nil {
		return day, day.Add(24 * time.Hour)
	}
	start, end := shiftBounds(day, sh)
	return start.Add(-4 * time.Hour), end.Add(8 * time.Hour)
}

func shiftBounds(day time.Time, sh *Shift) (time.Time, time.Time) {
	first, last := sh.Start, sh.End
	if len(sh.Segments) > 0 {
		first, last = sh.Segments[0][0], sh.Segments[len(sh.Segments)-1][1]
	}
	start := day.Add(time.Duration(first) * time.Minute)
	end := day.Add(time.Duration(last) * time.Minute)
	if !end.After(start) {
		end = end.Add(24 * time.Hour)
	}
	return start, end
}

func rate(s string, def string) decimal.Decimal {
	if d, err := decimal.NewFromString(s); err == nil && d.IsPositive() {
		return d
	}
	return decimal.RequireFromString(def)
}

// ComputeDay turns punches into an attendance day. It is a pure function of its input, so a day can
// be recomputed whenever logs, roster, shift, holidays or leave change (docs/12 §2.2).
func ComputeDay(in DayInput) DayResult {
	res := DayResult{OTMultiplier: decimal.NewFromInt(1)}
	loc := in.Loc
	if loc == nil {
		loc = time.UTC
	}
	from, to := Window(in.Date, loc, in.Shift)
	var punches []Punch
	for _, p := range in.Punches {
		if !p.At.Before(from) && p.At.Before(to) {
			punches = append(punches, p)
		}
	}
	sort.Slice(punches, func(a, b int) bool { return punches[a].At.Before(punches[b].At) })
	// Duplicate punches within 60 seconds are one punch.
	dedup := punches[:0]
	for _, p := range punches {
		if n := len(dedup); n > 0 && p.At.Sub(dedup[n-1].At) < 60*time.Second {
			dedup[n-1].Flagged = dedup[n-1].Flagged || p.Flagged
			continue
		}
		dedup = append(dedup, p)
	}
	punches = dedup
	for _, p := range punches {
		if p.Flagged {
			res.Flags = appendFlag(res.Flags, "outside_geofence")
		}
	}

	offDay := in.Holiday || in.WeeklyOff
	if len(punches) == 0 {
		switch {
		case in.Holiday:
			res.Status = "holiday"
		case in.WeeklyOff:
			res.Status = "weekly_off"
		case in.Leave == "paid":
			res.Status = "leave"
		case in.Leave == "unpaid":
			res.Status = "unpaid_leave"
		default:
			res.Status = "absent"
		}
		return res
	}

	first := punches[0].At
	res.FirstIn = &first
	if len(punches) == 1 {
		// A missing out-punch: present, nothing counted, flagged for HR.
		res.Status = "present"
		if offDay {
			res.Status = map[bool]string{true: "holiday", false: "weekly_off"}[in.Holiday]
		}
		res.Flags = appendFlag(res.Flags, "missing_punch")
		return res
	}
	last := punches[len(punches)-1].At
	res.LastOut = &last

	split := in.Shift != nil && len(in.Shift.Segments) > 0
	if split {
		// Punches pair up in order: in, out, in, out. An unpaired last punch is ignored and flagged.
		for i := 0; i+1 < len(punches); i += 2 {
			res.Worked += int(punches[i+1].At.Sub(punches[i].At) / time.Minute)
		}
		if len(punches)%2 == 1 {
			res.Flags = appendFlag(res.Flags, "missing_punch")
		}
	} else {
		res.Worked = int(last.Sub(first) / time.Minute)
		if in.Shift != nil {
			res.Worked -= in.Shift.BreakMinutes
		}
		if res.Worked < 0 {
			res.Worked = 0
		}
	}

	shiftLen := 480
	var ot OTRules
	if in.Shift != nil {
		shiftLen = in.Shift.Length()
		ot = in.Shift.OT
		day := time.Date(in.Date.Year(), in.Date.Month(), in.Date.Day(), 0, 0, 0, 0, loc)
		start, end := shiftBounds(day, in.Shift)
		if !offDay {
			if late := int(first.Sub(start)/time.Minute) - in.Shift.GraceMinutes; late > 0 {
				res.Late = late
			}
			if early := int(end.Sub(last)/time.Minute) - in.Shift.GraceMinutes; early > 0 {
				res.Early = early
			}
		}
	}

	roundOT := func(m int) int {
		if m < ot.MinMinutes || m <= 0 {
			return 0
		}
		if ot.RoundTo > 1 {
			m -= m % ot.RoundTo
		}
		if ot.MaxPerDay > 0 && m > ot.MaxPerDay {
			m = ot.MaxPerDay
		}
		return m
	}
	switch {
	case in.Holiday:
		// Work on a holiday is all overtime at the holiday rate.
		res.Status = "holiday"
		if ot.Allowed {
			res.OT = roundOT(res.Worked)
			res.OTMultiplier = rate(ot.RateHoliday, "2")
			if in.HolidayMult.IsPositive() {
				res.OTMultiplier = in.HolidayMult
			}
		}
	case in.WeeklyOff:
		res.Status = "weekly_off"
		if ot.Allowed {
			res.OT = roundOT(res.Worked)
			res.OTMultiplier = rate(ot.RateWeeklyOff, "2")
		}
	default:
		if ot.Allowed {
			if res.OT = roundOT(res.Worked - shiftLen); res.OT > 0 {
				res.OTMultiplier = rate(ot.RateNormal, "1.5")
			}
		}
		half := shiftLen / 2
		if in.Shift != nil && in.Shift.HalfDayMinutes > 0 {
			half = in.Shift.HalfDayMinutes
		}
		if res.Worked < half {
			res.Status = "half_day"
		} else {
			res.Status = "present"
		}
		if in.Leave != "" && in.LeaveHalf {
			res.Status = "present" // half-day leave plus half a day worked is a full paid day
			res.Flags = appendFlag(res.Flags, "half_day_leave")
		}
	}
	return res
}

func appendFlag(flags []string, f string) []string {
	for _, x := range flags {
		if x == f {
			return flags
		}
	}
	return append(flags, f)
}

// ---------- ingestion ----------

// PunchInput is one punch from any source.
type PunchInput struct {
	CompanyID  uuid.UUID `json:"company_id"`
	EmployeeID uuid.UUID `json:"employee_id"`
	At         time.Time `json:"punched_at"`
	Direction  string    `json:"direction"` // "", in or out
	Source     string    `json:"source"`    // biometric, mobile, web, manual, kiosk
	Lat        *float64  `json:"lat"`
	Lng        *float64  `json:"lng"`
	SelfieFile uuid.UUID `json:"selfie_file_id"`
	DeviceID   string    `json:"device_id"`
	IP         string    `json:"ip"`
	Reason     string    `json:"reason"`
}

// PunchResult says what happened to a punch.
type PunchResult struct {
	ID            uuid.UUID `json:"id"`
	NeedsApproval bool      `json:"needs_approval"`
	Flags         []string  `json:"flags"`
	Duplicate     bool      `json:"duplicate"`
}

type geofence struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	RadiusM float64 `json:"radius_m"`
}

// branchPunchSettings are the attendance settings of a branch (core.branches.settings): the
// geofence for mobile check-ins and the networks web punches may come from.
type branchPunchSettings struct {
	Geofence    *geofence `json:"geofence"`
	IPAllowList []string  `json:"ip_allow_list"` // addresses ("198.51.100.7") or networks ("203.0.113.0/24")
}

func loadBranchPunchSettings(ctx context.Context, tx pgx.Tx, branchID *uuid.UUID) (branchPunchSettings, error) {
	var st branchPunchSettings
	if branchID == nil {
		return st, nil
	}
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT settings FROM core.branches WHERE id = $1`, *branchID).Scan(&raw); err != nil && err != pgx.ErrNoRows {
		return st, err
	}
	_ = json.Unmarshal(raw, &st)
	return st, nil
}

// ipAllowed reports whether ip is one of the listed addresses or inside one of the listed networks.
// An empty or malformed address is never allowed.
func ipAllowed(ip string, list []string) bool {
	addr := net.ParseIP(strings.TrimSpace(ip))
	if addr == nil {
		return false
	}
	for _, entry := range list {
		entry = strings.TrimSpace(entry)
		if strings.Contains(entry, "/") {
			if _, network, err := net.ParseCIDR(entry); err == nil && network.Contains(addr) {
				return true
			}
			continue
		}
		if allowed := net.ParseIP(entry); allowed != nil && allowed.Equal(addr) {
			return true
		}
	}
	return false
}

// distanceMeters is the great-circle distance between two points. Floats are fine here: this is
// geometry, not money or quantity.
func distanceMeters(lat1, lng1, lat2, lng2 float64) float64 {
	const r = 6371000.0
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat, dLng := rad(lat2-lat1), rad(lng2-lng1)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(rad(lat1))*math.Cos(rad(lat2))*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

// Punch records one punch after the checks for its source:
// mobile → inside the branch geofence, else stored and flagged for approval; kiosk → the device must
// be registered; manual → a reason is required and it always needs approval. A punch within 60 seconds
// of the employee's previous punch is dropped as a duplicate.
//
// Who may punch: an employee for themselves (web, mobile, manual), or anyone holding
// hr.attendance.create for any employee and for kiosk and biometric sources. A self-service web or
// mobile punch always takes the server's clock, so it cannot be back-dated; a self-service manual
// punch keeps its time but waits for approval.
func (s *Service) Punch(ctx context.Context, in PunchInput) (PunchResult, error) {
	var out PunchResult
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		switch in.Source {
		case "web", "mobile", "manual":
			if err := SelfOrTx(ctx, tx, in.EmployeeID, PermAttendanceCreate); err != nil {
				return err
			}
			if !id.Can(PermAttendanceCreate) && in.Source != "manual" {
				in.At = time.Now()
			}
		default:
			if err := auth.Check(ctx, PermAttendanceCreate); err != nil {
				return err
			}
		}
		var err error
		if out, err = punchTx(ctx, tx, id, in); err != nil || out.Duplicate || in.Source != "manual" {
			return err
		}
		return record(ctx, tx, "hr.attendance_log", out.ID, audit.ActionCreate, nil, in, "hr.attendance.manual_punch", map[string]any{"employee_id": in.EmployeeID})
	})
	return out, err
}

func punchTx(ctx context.Context, tx pgx.Tx, id tenancy.Identity, in PunchInput) (PunchResult, error) {
	var out PunchResult
	if in.At.IsZero() {
		in.At = time.Now()
	}
	if in.Direction != "" && in.Direction != "in" && in.Direction != "out" {
		return out, apperr.Validation("bad_direction", "direction must be in or out")
	}
	var branchID *uuid.UUID
	var status string
	if err := tx.QueryRow(ctx, `SELECT branch_id, status FROM hr.employees WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`, in.EmployeeID, in.CompanyID).Scan(&branchID, &status); err != nil {
		if err == pgx.ErrNoRows {
			return out, apperr.NotFound("employee")
		}
		return out, err
	}
	if status == "exited" {
		return out, apperr.Validation("employee_exited", "this employee has left and cannot punch")
	}
	switch in.Source {
	case "biometric":
	case "web":
		// Optional IP allow-list of the employee's branch (docs/12 §2.1): a web punch from any other
		// network is refused. The address is the server's view of the caller, never the body's.
		st, err := loadBranchPunchSettings(ctx, tx, branchID)
		if err != nil {
			return out, err
		}
		if len(st.IPAllowList) > 0 && !ipAllowed(in.IP, st.IPAllowList) {
			return out, apperr.Forbidden("ip_not_allowed", "web punches for this branch are accepted only from the branch's own network")
		}
	case "mobile":
		if in.Lat == nil || in.Lng == nil {
			return out, apperr.Validation("location_required", "a mobile check-in needs a location")
		}
		// Outside the branch geofence the punch is stored but waits for approval (docs/12 §2.1).
		st, err := loadBranchPunchSettings(ctx, tx, branchID)
		if err != nil {
			return out, err
		}
		if st.Geofence != nil && st.Geofence.RadiusM > 0 &&
			distanceMeters(*in.Lat, *in.Lng, st.Geofence.Lat, st.Geofence.Lng) > st.Geofence.RadiusM {
			out.NeedsApproval = true
			out.Flags = append(out.Flags, "outside_geofence")
		}
	case "kiosk":
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.devices WHERE company_id = $1 AND device_id = $2 AND kind = 'kiosk' AND is_active)`, in.CompanyID, in.DeviceID).Scan(&ok); err != nil {
			return out, err
		}
		if !ok {
			return out, apperr.Forbidden("device_not_registered", "kiosk %q is not registered", in.DeviceID)
		}
	case "manual":
		if in.Reason == "" {
			return out, apperr.Validation("reason_required", "a manual punch needs a reason")
		}
		out.NeedsApproval = true
	default:
		return out, apperr.Validation("bad_source", "unknown attendance source %q", in.Source)
	}
	var dup bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM hr.attendance_logs WHERE employee_id = $1 AND punched_at > $2::timestamptz - interval '60 seconds' AND punched_at < $2::timestamptz + interval '60 seconds')`,
		in.EmployeeID, in.At).Scan(&dup); err != nil {
		return out, err
	}
	if dup {
		out.Duplicate = true
		return out, nil
	}
	out.ID = ids.New()
	flags := out.Flags
	if flags == nil {
		flags = []string{}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO hr.attendance_logs (id, tenant_id, company_id, employee_id, punched_at, direction, source, lat, lng, selfie_file_id, device_id, ip, needs_approval, flags, reason, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		out.ID, id.TenantID, in.CompanyID, in.EmployeeID, in.At, nullStr(in.Direction), in.Source, in.Lat, in.Lng, nullUUID(in.SelfieFile),
		nullStr(in.DeviceID), nullStr(in.IP), out.NeedsApproval, flags, nullStr(in.Reason), nullUUID(id.UserID))
	return out, err
}

// BiometricRow is one line of a device export, addressed by the device's own user id.
type BiometricRow struct {
	DeviceUserID string    `json:"device_user_id"`
	At           time.Time `json:"punched_at"`
	Direction    string    `json:"direction"`
}

// ImportResult summarises a biometric import.
type ImportResult struct {
	Imported     int      `json:"imported"`
	Duplicates   int      `json:"duplicates"`
	UnknownUsers []string `json:"unknown_users"`
}

// ImportBiometric loads device rows, mapping device user ids to employees. Unknown users are
// reported, not guessed; duplicates are skipped, so a file can be imported twice safely.
func (s *Service) ImportBiometric(ctx context.Context, companyID uuid.UUID, deviceID string, rows []BiometricRow) (ImportResult, error) {
	var out ImportResult
	err := s.tx(ctx, PermAttendanceCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if len(rows) > 50000 {
			return apperr.Validation("too_many_rows", "import at most 50,000 punches at a time")
		}
		byUser := map[string]uuid.UUID{}
		rs, err := tx.Query(ctx, `SELECT device_user_id, id FROM hr.employees WHERE company_id = $1 AND device_user_id IS NOT NULL AND deleted_at IS NULL`, companyID)
		if err != nil {
			return err
		}
		for rs.Next() {
			var u string
			var e uuid.UUID
			if err := rs.Scan(&u, &e); err != nil {
				rs.Close()
				return err
			}
			byUser[u] = e
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return err
		}
		sort.SliceStable(rows, func(a, b int) bool { return rows[a].At.Before(rows[b].At) })
		unknown := map[string]bool{}
		for _, r := range rows {
			emp, ok := byUser[r.DeviceUserID]
			if !ok {
				if !unknown[r.DeviceUserID] {
					unknown[r.DeviceUserID] = true
					out.UnknownUsers = append(out.UnknownUsers, r.DeviceUserID)
				}
				continue
			}
			res, err := punchTx(ctx, tx, id, PunchInput{CompanyID: companyID, EmployeeID: emp, At: r.At, Direction: r.Direction, Source: "biometric", DeviceID: deviceID})
			if err != nil {
				return err
			}
			if res.Duplicate {
				out.Duplicates++
			} else {
				out.Imported++
			}
		}
		return record(ctx, tx, "hr.attendance_import", uuid.Nil, audit.ActionCreate, nil,
			map[string]any{"company_id": companyID, "device_id": deviceID, "rows": len(rows), "result": out}, "", nil)
	})
	return out, err
}

// ReviewPunch approves or rejects a punch that needs approval (manual, or outside the geofence).
func (s *Service) ReviewPunch(ctx context.Context, logID uuid.UUID, approve bool, comment string) error {
	return s.tx(ctx, PermAttendanceApprove, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		var companyID uuid.UUID
		var needs bool
		var createdBy *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT company_id, needs_approval, created_by FROM hr.attendance_logs WHERE id = $1`, logID).Scan(&companyID, &needs, &createdBy); err != nil {
			if err == pgx.ErrNoRows {
				return apperr.NotFound("punch")
			}
			return err
		}
		if err := CheckCompany(ctx, companyID, "punch"); err != nil {
			return err
		}
		if !needs {
			return apperr.Conflict("no_review_needed", "this punch does not need approval")
		}
		if id.UserID != uuid.Nil && createdBy != nil && *createdBy == id.UserID {
			return apperr.Forbidden("self_approval", "a punch cannot be approved by the person who entered it")
		}
		decision := "rejected"
		if approve {
			decision = "approved"
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO hr.attendance_log_reviews (log_id, tenant_id, company_id, decision, comment, decided_by) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (log_id) DO NOTHING`, logID, id.TenantID, companyID, decision, nullStr(comment), nullUUID(id.UserID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("already_reviewed", "this punch was already reviewed")
		}
		return record(ctx, tx, "hr.attendance_log", logID, audit.ActionApprove, nil, map[string]any{"decision": decision, "comment": comment}, "", nil)
	})
}

// ---------- raw logs → attendance_days ----------

func loadLocation(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (*time.Location, error) {
	var tz string
	if err := tx.QueryRow(ctx, `SELECT timezone FROM core.companies WHERE id = $1`, companyID).Scan(&tz); err != nil {
		if err == pgx.ErrNoRows {
			return nil, apperr.NotFound("company")
		}
		return nil, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC, nil
	}
	return loc, nil
}

func loadShifts(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (map[uuid.UUID]*Shift, error) {
	out := map[uuid.UUID]*Shift{}
	rows, err := tx.Query(ctx, `
		SELECT id, extract(hour FROM start_time)::int * 60 + extract(minute FROM start_time)::int,
		       extract(hour FROM end_time)::int * 60 + extract(minute FROM end_time)::int,
		       grace_minutes, break_minutes, coalesce(half_day_minutes, 0), ot_rules
		FROM hr.shifts WHERE company_id = $1`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		sh := &Shift{}
		var raw []byte
		if err := rows.Scan(&sh.ID, &sh.Start, &sh.End, &sh.GraceMinutes, &sh.BreakMinutes, &sh.HalfDayMinutes, &raw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &sh.OT)
		for _, seg := range sh.OT.Segments {
			a, err1 := parseHM(seg[0])
			b, err2 := parseHM(seg[1])
			if err1 == nil && err2 == nil {
				sh.Segments = append(sh.Segments, [2]int{a, b})
			}
		}
		out[sh.ID] = sh
	}
	return out, rows.Err()
}

// ComputeRange recomputes attendance days for a company between two dates (inclusive), for the given
// employees or for everyone when employeeIDs is empty. Locked days are left untouched.
// It returns the number of days written.
func (s *Service) ComputeRange(ctx context.Context, companyID uuid.UUID, from, to time.Time, employeeIDs []uuid.UUID) (int, error) {
	n := 0
	err := s.tx(ctx, PermAttendanceEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		var err error
		n, err = ComputeRangeTx(ctx, tx, companyID, from, to, employeeIDs)
		return err
	})
	return n, err
}

type empRow struct {
	id, branch, defaultShift uuid.UUID
	join                     time.Time
	exit                     *time.Time
	weeklyOff                map[time.Weekday]bool
}

// ComputeRangeTx is ComputeRange inside the caller's transaction.
func ComputeRangeTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, from, to time.Time, employeeIDs []uuid.UUID) (int, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return 0, tenancy.ErrNoIdentity
	}
	from, to = DateOf(from), DateOf(to)
	if to.Before(from) || to.Sub(from) > 100*24*time.Hour {
		return 0, apperr.Validation("bad_range", "the attendance range must be between 1 and 100 days")
	}
	loc, err := loadLocation(ctx, tx, companyID)
	if err != nil {
		return 0, err
	}
	shifts, err := loadShifts(ctx, tx, companyID)
	if err != nil {
		return 0, err
	}
	if employeeIDs == nil {
		employeeIDs = []uuid.UUID{}
	}
	all := len(employeeIDs) == 0

	// Employees.
	var emps []empRow
	rows, err := tx.Query(ctx, `
		SELECT id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(default_shift_id, '00000000-0000-0000-0000-000000000000'::uuid),
		       join_date, exit_date, weekly_off
		FROM hr.employees
		WHERE company_id = $1 AND deleted_at IS NULL AND ($2 OR id = ANY($3)) AND join_date <= $5 AND (exit_date IS NULL OR exit_date >= $4)`,
		companyID, all, employeeIDs, from, to)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var e empRow
		var offs []int32
		if err := rows.Scan(&e.id, &e.branch, &e.defaultShift, &e.join, &e.exit, &offs); err != nil {
			rows.Close()
			return 0, err
		}
		e.weeklyOff = map[time.Weekday]bool{}
		for _, d := range offs {
			e.weeklyOff[time.Weekday(d)] = true
		}
		emps = append(emps, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(emps) == 0 {
		return 0, nil
	}
	empIDs := make([]uuid.UUID, len(emps))
	for i, e := range emps {
		empIDs[i] = e.id
	}
	type key struct {
		emp uuid.UUID
		day time.Time
	}

	// Roster.
	type rosterRow struct {
		shift uuid.UUID
		off   bool
	}
	roster := map[key]rosterRow{}
	rows, err = tx.Query(ctx, `SELECT employee_id, work_date, coalesce(shift_id, '00000000-0000-0000-0000-000000000000'::uuid), is_off FROM hr.rosters WHERE company_id = $1 AND employee_id = ANY($2) AND work_date BETWEEN $3 AND $4`,
		companyID, empIDs, from, to)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var k key
		var r rosterRow
		if err := rows.Scan(&k.emp, &k.day, &r.shift, &r.off); err != nil {
			rows.Close()
			return 0, err
		}
		k.day = DateOf(k.day)
		roster[k] = r
	}
	rows.Close()

	// Holidays: company-wide (zero branch) or per branch.
	type holKey struct {
		branch uuid.UUID
		day    time.Time
	}
	holidays := map[holKey]decimal.Decimal{}
	rows, err = tx.Query(ctx, `SELECT coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), holiday_date, pay_multiplier FROM hr.holidays WHERE company_id = $1 AND holiday_date BETWEEN $2 AND $3 AND deleted_at IS NULL`, companyID, from, to)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var k holKey
		var m decimal.Decimal
		if err := rows.Scan(&k.branch, &k.day, &m); err != nil {
			rows.Close()
			return 0, err
		}
		k.day = DateOf(k.day)
		holidays[k] = m
	}
	rows.Close()

	// Approved leave.
	type leaveRow struct {
		paid, half bool
	}
	leave := map[key]leaveRow{}
	rows, err = tx.Query(ctx, `
		SELECT r.employee_id, r.from_date, r.to_date, t.is_paid, r.half_day
		FROM hr.leave_requests r JOIN hr.leave_types t ON t.id = r.leave_type_id
		WHERE r.company_id = $1 AND r.employee_id = ANY($2) AND r.status = 'approved' AND r.from_date <= $4 AND r.to_date >= $3`,
		companyID, empIDs, from, to)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var emp uuid.UUID
		var f, t time.Time
		var lr leaveRow
		if err := rows.Scan(&emp, &f, &t, &lr.paid, &lr.half); err != nil {
			rows.Close()
			return 0, err
		}
		for d := DateOf(f); !d.After(DateOf(t)); d = d.AddDate(0, 0, 1) {
			leave[key{emp, d}] = lr
		}
	}
	rows.Close()

	// Accepted punches: no approval needed, or approved. The range is widened for night shifts.
	punches := map[uuid.UUID][]Punch{}
	lo := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc).Add(-6 * time.Hour)
	hi := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, loc).Add(56 * time.Hour)
	rows, err = tx.Query(ctx, `
		SELECT l.employee_id, l.punched_at, 'outside_geofence' = ANY(l.flags)
		FROM hr.attendance_logs l
		LEFT JOIN hr.attendance_log_reviews r ON r.log_id = l.id
		WHERE l.company_id = $1 AND l.employee_id = ANY($2) AND l.punched_at >= $3 AND l.punched_at < $4
		  AND (NOT l.needs_approval OR r.decision = 'approved')
		ORDER BY l.employee_id, l.punched_at`, companyID, empIDs, lo, hi)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var emp uuid.UUID
		var p Punch
		if err := rows.Scan(&emp, &p.At, &p.Flagged); err != nil {
			rows.Close()
			return 0, err
		}
		punches[emp] = append(punches[emp], p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	written := 0
	batch := &pgx.Batch{}
	for _, e := range emps {
		for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
			if d.Before(DateOf(e.join)) || (e.exit != nil && d.After(DateOf(*e.exit))) {
				continue
			}
			in := DayInput{Date: d, Loc: loc, Punches: punches[e.id]}
			shiftID := e.defaultShift
			in.WeeklyOff = e.weeklyOff[d.Weekday()]
			if r, ok := roster[key{e.id, d}]; ok { // the roster decides both the shift and the day off
				in.WeeklyOff = r.off
				if r.shift != uuid.Nil {
					shiftID = r.shift
				}
			}
			in.Shift = shifts[shiftID]
			if m, ok := holidays[holKey{uuid.Nil, d}]; ok {
				in.Holiday, in.HolidayMult = true, m
			}
			if m, ok := holidays[holKey{e.branch, d}]; ok && e.branch != uuid.Nil {
				in.Holiday, in.HolidayMult = true, m
			}
			if l, ok := leave[key{e.id, d}]; ok {
				in.Leave, in.LeaveHalf = "unpaid", l.half
				if l.paid {
					in.Leave = "paid"
				}
			}
			res := ComputeDay(in)
			flags := res.Flags
			if flags == nil {
				flags = []string{}
			}
			batch.Queue(`
				INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, shift_id, first_in, last_out, worked_minutes, late_minutes, early_minutes, ot_minutes, ot_multiplier, status, flags)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
				ON CONFLICT (tenant_id, employee_id, work_date) DO UPDATE SET
					shift_id = EXCLUDED.shift_id, first_in = EXCLUDED.first_in, last_out = EXCLUDED.last_out, worked_minutes = EXCLUDED.worked_minutes,
					late_minutes = EXCLUDED.late_minutes, early_minutes = EXCLUDED.early_minutes, ot_minutes = EXCLUDED.ot_minutes,
					ot_multiplier = EXCLUDED.ot_multiplier, status = EXCLUDED.status, flags = EXCLUDED.flags, updated_at = now()
				WHERE NOT hr.attendance_days.locked AND NOT ('manual' = ANY(hr.attendance_days.flags))`,
				id.TenantID, companyID, e.id, d, nullUUID(shiftID), res.FirstIn, res.LastOut, res.Worked, res.Late, res.Early, res.OT, res.OTMultiplier, res.Status, flags)
			written++
		}
	}
	if written == 0 {
		return 0, nil
	}
	br := tx.SendBatch(ctx, batch)
	for i := 0; i < written; i++ {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return 0, err
		}
	}
	return written, br.Close()
}

// DayOverride is a manual correction of one attendance day by HR, with a reason.
type DayOverride struct {
	CompanyID  uuid.UUID `json:"company_id"`
	EmployeeID uuid.UUID `json:"employee_id"`
	Date       time.Time `json:"work_date"`
	Status     string    `json:"status"`
	Worked     int       `json:"worked_minutes"`
	OT         int       `json:"ot_minutes"`
	Reason     string    `json:"reason"`
}

// OverrideDay sets a day's status and minutes directly (for example a day worked without punches).
// The day is flagged "manual" and is refused when it is locked by payroll.
func (s *Service) OverrideDay(ctx context.Context, in DayOverride) error {
	return s.tx(ctx, PermAttendanceManual, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if in.Reason == "" {
			return apperr.Validation("reason_required", "a correction needs a reason")
		}
		switch in.Status {
		case "present", "absent", "leave", "unpaid_leave", "holiday", "weekly_off", "half_day":
		default:
			return apperr.Validation("bad_status", "status %q is not a valid attendance status", in.Status)
		}
		if in.Worked < 0 || in.OT < 0 || in.Worked > 1440 || in.OT > in.Worked {
			return apperr.Validation("bad_minutes", "minutes must be between 0 and 1440, and overtime cannot exceed time worked")
		}
		mult := "1"
		if in.OT > 0 {
			mult = "1.5"
		}
		var before *AttendanceDay
		var b AttendanceDay
		err := tx.QueryRow(ctx, `SELECT employee_id, work_date, worked_minutes, ot_minutes, status, flags, locked FROM hr.attendance_days WHERE employee_id = $1 AND work_date = $2`,
			in.EmployeeID, DateOf(in.Date)).Scan(&b.EmployeeID, &b.Date, &b.Worked, &b.OT, &b.Status, &b.Flags, &b.Locked)
		if err == nil {
			before = &b
		} else if err != pgx.ErrNoRows {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, worked_minutes, ot_minutes, ot_multiplier, status, flags)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8, ARRAY['manual'])
			ON CONFLICT (tenant_id, employee_id, work_date) DO UPDATE SET worked_minutes = EXCLUDED.worked_minutes, ot_minutes = EXCLUDED.ot_minutes,
				ot_multiplier = EXCLUDED.ot_multiplier, status = EXCLUDED.status, flags = ARRAY['manual'], updated_at = now()
			WHERE NOT hr.attendance_days.locked`,
			id.TenantID, in.CompanyID, in.EmployeeID, DateOf(in.Date), in.Worked, in.OT, mult, in.Status)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("attendance_locked", "this day is locked by a payroll run")
		}
		if _, err = tx.Exec(ctx, `INSERT INTO core.notes (id, tenant_id, entity, entity_id, body, is_system, created_by) VALUES ($1, $2, 'hr.attendance_day', $3, $4, true, $5)`,
			ids.New(), id.TenantID, in.EmployeeID, "Attendance on "+DateOf(in.Date).Format("2006-01-02")+" set to "+in.Status+": "+in.Reason, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, "hr.attendance_day", in.EmployeeID, audit.ActionOverride, before, in, "hr.attendance.corrected",
			map[string]any{"work_date": DateOf(in.Date), "status": in.Status})
	})
}

// SetLockedTx locks or unlocks attendance days for employees in a period. Payroll calls it.
func SetLockedTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, employeeIDs []uuid.UUID, from, to time.Time, locked bool) error {
	_, err := tx.Exec(ctx, `UPDATE hr.attendance_days SET locked = $5 WHERE company_id = $1 AND employee_id = ANY($2) AND work_date BETWEEN $3 AND $4 AND locked <> $5`,
		companyID, employeeIDs, DateOf(from), DateOf(to), locked)
	return err
}

// AttendanceDay is a row of the attendance grid.
type AttendanceDay struct {
	EmployeeID uuid.UUID  `json:"employee_id"`
	Date       time.Time  `json:"work_date"`
	FirstIn    *time.Time `json:"first_in"`
	LastOut    *time.Time `json:"last_out"`
	Worked     int        `json:"worked_minutes"`
	Late       int        `json:"late_minutes"`
	Early      int        `json:"early_minutes"`
	OT         int        `json:"ot_minutes"`
	Status     string     `json:"status"`
	Flags      []string   `json:"flags"`
	Locked     bool       `json:"locked"`
}

// DayQuery selects attendance days. EmployeeID is optional; AfterDate and AfterEmployee are the
// keyset position of the last row of the previous page.
type DayQuery struct {
	CompanyID     uuid.UUID
	From, To      time.Time
	EmployeeID    uuid.UUID
	AfterDate     time.Time
	AfterEmployee uuid.UUID
	Limit         int
}

// ListDays returns the attendance grid for a company and date range (at most 62 days), ordered by
// date then employee, one page at a time. Staff may read their own days without hr.attendance.view.
func (s *Service) ListDays(ctx context.Context, q DayQuery) ([]AttendanceDay, error) {
	if q.Limit <= 0 || q.Limit > 1000 {
		q.Limit = 500
	}
	var out []AttendanceDay
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if q.EmployeeID == uuid.Nil {
			if err := auth.Check(ctx, PermAttendanceView); err != nil {
				return err
			}
		} else if err := SelfOrTx(ctx, tx, q.EmployeeID, PermAttendanceView); err != nil {
			return err
		}
		if DateOf(q.To).Before(DateOf(q.From)) || DateOf(q.To).Sub(DateOf(q.From)) > 62*24*time.Hour {
			return apperr.Validation("bad_range", "the range must be between 1 and 63 days")
		}
		var afterDate *time.Time
		if !q.AfterDate.IsZero() {
			d := DateOf(q.AfterDate)
			afterDate = &d
		}
		rows, err := tx.Query(ctx, `
			SELECT employee_id, work_date, first_in, last_out, worked_minutes, late_minutes, early_minutes, ot_minutes, status, flags, locked
			FROM hr.attendance_days
			WHERE company_id = $1 AND work_date BETWEEN $2 AND $3 AND ($4::uuid IS NULL OR employee_id = $4)
			  AND ($5::date IS NULL OR (work_date, employee_id) > ($5::date, $6::uuid))
			ORDER BY work_date, employee_id LIMIT $7`, q.CompanyID, DateOf(q.From), DateOf(q.To), nullUUID(q.EmployeeID), afterDate, q.AfterEmployee, q.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d AttendanceDay
			if err := rows.Scan(&d.EmployeeID, &d.Date, &d.FirstIn, &d.LastOut, &d.Worked, &d.Late, &d.Early, &d.OT, &d.Status, &d.Flags, &d.Locked); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}
