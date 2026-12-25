package hr

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Mount registers the HR routes under /hr. Every route works on the company in X-Company-Id.
// Admin routes carry auth.Require; self-service routes (punch, own leave, own attendance, own
// balances) are open to any signed-in user and the service allows them for the caller's own
// employee record or with the permission. Dates in JSON bodies are RFC 3339; in query strings
// they are YYYY-MM-DD.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/hr", (&Service{Pool: d.Pool}).Routes())
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

// post builds a handler that decodes a JSON body into T, runs fn and writes the result
// (204 when fn returns nil).
func post[T any](status int, fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		out, err := fn(r, in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if out == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httpx.JSON(w, status, out)
	}
}

// get builds a handler without a body.
func get(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if out == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	}
}

// withID builds a handler for a route with an {id} and no body.
func withID(fn func(r *http.Request, id uuid.UUID) (any, error)) http.HandlerFunc {
	return get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return fn(r, id)
	})
}

// putID builds a handler for a route with an {id} and a JSON body.
func putID[T any](fn func(r *http.Request, id uuid.UUID, in T) (any, error)) http.HandlerFunc {
	return post(http.StatusOK, func(r *http.Request, in T) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return fn(r, id, in)
	})
}

func queryDate(r *http.Request, name string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", r.URL.Query().Get(name))
	if err != nil {
		return t, apperr.Validation("invalid_query", "Query parameter %q must be a date (YYYY-MM-DD).", name)
	}
	return t, nil
}

type idOut struct {
	ID uuid.UUID `json:"id"`
}

// page builds a keyset-paginated GET: it reads ?limit= (def, max) and ?cursor= into C, calls list
// and, when the page is full, returns next(last row) as the cursor of the next page. max must match
// the service's own cap, so a full page always means there may be more.
func page[T, C any](def, max int, list func(r *http.Request, cur C, limit int) ([]T, error), next func(last T) C) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit, err := httpx.Limit(r, def, max)
		var cur C
		if err == nil {
			_, err = httpx.DecodeCursor(r, &cur)
		}
		var items []T
		if err == nil {
			items, err = list(r, cur, limit)
		}
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		p := httpx.Page[T]{Items: items}
		if len(items) == limit {
			p.NextCursor = httpx.EncodeCursor(next(items[len(items)-1]))
		}
		httpx.JSON(w, http.StatusOK, p)
	}
}

// optionalDate reads an optional YYYY-MM-DD query parameter (zero when absent).
func optionalDate(r *http.Request, name string) (time.Time, error) {
	if r.URL.Query().Get(name) == "" {
		return time.Time{}, nil
	}
	return queryDate(r, name)
}

type idCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

type dayCursor struct {
	Date time.Time `json:"d"`
	Emp  uuid.UUID `json:"e"`
}

// Routes returns the HR router.
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)
	need := func(perm string) chi.Router { return r.With(auth.Require(perm)) }

	// Organisation, shifts, rosters, holidays, devices.
	unit := func(create func(*http.Request, OrgUnitInput) (uuid.UUID, error)) http.HandlerFunc {
		return post(http.StatusCreated, func(r *http.Request, in OrgUnitInput) (any, error) {
			in.CompanyID = companyOf(r)
			id, err := create(r, in)
			return idOut{id}, err
		})
	}
	need(PermOrgCreate).Post("/departments", unit(func(r *http.Request, in OrgUnitInput) (uuid.UUID, error) { return s.CreateDepartment(r.Context(), in) }))
	need(PermOrgCreate).Post("/designations", unit(func(r *http.Request, in OrgUnitInput) (uuid.UUID, error) { return s.CreateDesignation(r.Context(), in) }))
	need(PermOrgCreate).Post("/grades", unit(func(r *http.Request, in OrgUnitInput) (uuid.UUID, error) { return s.CreateGrade(r.Context(), in) }))
	for _, kind := range []string{"departments", "designations", "grades"} {
		need(PermOrgEdit).Put("/"+kind+"/{id}", putID(func(r *http.Request, id uuid.UUID, in OrgUnitInput) (any, error) {
			in.CompanyID = companyOf(r)
			return s.UpdateOrgUnit(r.Context(), kind, id, in)
		}))
		need(PermOrgDelete).Delete("/"+kind+"/{id}", withID(func(r *http.Request, id uuid.UUID) (any, error) {
			return nil, s.DeleteOrgUnit(r.Context(), companyOf(r), kind, id)
		}))
	}
	orgList := func(kind string) http.HandlerFunc {
		return page(100, 500, func(r *http.Request, after string, limit int) ([]OrgUnit, error) {
			return s.ListOrgUnits(r.Context(), companyOf(r), kind, after, limit)
		}, func(x OrgUnit) string { return x.Code })
	}
	need(PermOrgView).Get("/departments", orgList("departments"))
	need(PermOrgView).Get("/designations", orgList("designations"))
	need(PermOrgView).Get("/grades", orgList("grades"))
	need(PermShiftView).Get("/shifts", page(100, 500, func(r *http.Request, after string, limit int) ([]ShiftRow, error) {
		return s.ListShifts(r.Context(), companyOf(r), after, limit)
	}, func(x ShiftRow) string { return x.Code }))
	// Holidays are reference data for any signed-in user of the company. ?from=&to= (YYYY-MM-DD).
	r.With(auth.Authenticated).Get("/holidays", page(100, 500, func(r *http.Request, cur idCursor, limit int) ([]Holiday, error) {
		q := HolidayQuery{CompanyID: companyOf(r), AfterDate: cur.At, AfterID: cur.ID, Limit: limit}
		var err error
		if q.From, err = optionalDate(r, "from"); err != nil {
			return nil, err
		}
		if q.To, err = optionalDate(r, "to"); err != nil {
			return nil, err
		}
		return s.ListHolidays(r.Context(), q)
	}, func(x Holiday) idCursor { return idCursor{x.Date, x.ID} }))
	need(PermShiftCreate).Post("/shifts", post(http.StatusCreated, func(r *http.Request, in ShiftInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreateShift(r.Context(), in)
		return idOut{id}, err
	}))
	need(PermShiftEdit).Put("/shifts/{id}", putID(func(r *http.Request, id uuid.UUID, in ShiftInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.UpdateShift(r.Context(), id, in)
	}))
	need(PermShiftDelete).Delete("/shifts/{id}", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.DeleteShift(r.Context(), companyOf(r), id)
	}))
	need(PermRosterEdit).Post("/rosters", post(http.StatusOK, func(r *http.Request, in struct {
		Entries []RosterEntry `json:"entries"`
	}) (any, error) {
		return nil, s.SetRoster(r.Context(), companyOf(r), in.Entries)
	}))
	r.With(auth.RequireAny(PermRosterView, PermRosterEdit)).Get("/rosters", page(5000, 20000, func(r *http.Request, cur dayCursor, limit int) ([]RosterRow, error) {
		q := RosterQuery{CompanyID: companyOf(r), AfterDate: cur.Date, AfterEmp: cur.Emp, Limit: limit}
		var err error
		if q.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if q.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if q.EmployeeID, err = httpx.QueryUUID(r, "employee_id"); err != nil {
			return nil, err
		}
		return s.ListRoster(r.Context(), q)
	}, func(x RosterRow) dayCursor {
		d, _ := time.Parse("2006-01-02", x.WorkDate)
		return dayCursor{Date: d, Emp: x.EmployeeID}
	}))
	need(PermRosterEdit).Post("/rosters/rotation", post(http.StatusOK, func(r *http.Request, in RotationInput) (any, error) {
		in.CompanyID = companyOf(r)
		n, err := s.GenerateRotation(r.Context(), in)
		return map[string]int{"written": n}, err
	}))
	need(PermHolidayCreate).Post("/holidays", post(http.StatusCreated, func(r *http.Request, in HolidayInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.AddHoliday(r.Context(), in)
		return idOut{id}, err
	}))
	need(PermHolidayEdit).Put("/holidays/{id}", putID(func(r *http.Request, id uuid.UUID, in HolidayInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.UpdateHoliday(r.Context(), id, in)
	}))
	need(PermHolidayDelete).Delete("/holidays/{id}", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.DeleteHoliday(r.Context(), companyOf(r), id)
	}))
	need(PermAttendanceEdit).Post("/devices", post(http.StatusOK, func(r *http.Request, in struct {
		BranchID uuid.UUID `json:"branch_id"`
		DeviceID string    `json:"device_id"`
		Kind     string    `json:"kind"`
		Name     string    `json:"name"`
	}) (any, error) {
		return nil, s.RegisterDevice(r.Context(), companyOf(r), in.BranchID, in.DeviceID, in.Kind, in.Name)
	}))

	// Employees. GET /employees/{id} is also open to the employee themselves.
	need(PermEmployeeView).Get("/employees", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		var after string
		if _, err := httpx.DecodeCursor(r, &after); err != nil {
			return nil, err
		}
		list, err := s.ListEmployees(r.Context(), companyOf(r), r.URL.Query().Get("search"), after, limit)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[Employee]{Items: list}
		if len(list) == limit {
			page.NextCursor = httpx.EncodeCursor(list[len(list)-1].EmployeeNo)
		}
		return page, nil
	}))
	need(PermEmployeeCreate).Post("/employees", post(http.StatusCreated, func(r *http.Request, in EmployeeInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateEmployee(r.Context(), in)
	}))
	r.Get("/employees/{id}", withID(func(r *http.Request, id uuid.UUID) (any, error) { return s.GetEmployee(r.Context(), id) }))
	need(PermEmployeeEdit).Put("/employees/{id}", post(http.StatusOK, func(r *http.Request, in EmployeeInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateEmployee(r.Context(), id, in)
	}))
	need(PermEmployeeDelete).Delete("/employees/{id}", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.DeleteEmployee(r.Context(), id)
	}))
	need(PermEmployeeEdit).Post("/employees/{id}/exit", post(http.StatusOK, func(r *http.Request, in struct {
		ExitDate time.Time `json:"exit_date"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return nil, s.SetExit(r.Context(), id, in.ExitDate)
	}))

	// Attendance.
	r.Post("/attendance/punches", post(http.StatusCreated, func(r *http.Request, in PunchInput) (any, error) {
		in.CompanyID = companyOf(r)
		in.IP = httpx.ClientIP(r, false)
		return s.Punch(r.Context(), in)
	}))
	need(PermAttendanceCreate).Post("/attendance/import", post(http.StatusOK, func(r *http.Request, in struct {
		DeviceID string         `json:"device_id"`
		Rows     []BiometricRow `json:"rows"`
	}) (any, error) {
		return s.ImportBiometric(r.Context(), companyOf(r), in.DeviceID, in.Rows)
	}))
	// Punches waiting for review, oldest first.
	need(PermAttendanceApprove).Get("/attendance/punches/pending", page(100, 500, func(r *http.Request, cur idCursor, limit int) ([]PendingPunch, error) {
		return s.ListPendingPunches(r.Context(), companyOf(r), cur.At, cur.ID, limit)
	}, func(x PendingPunch) idCursor { return idCursor{x.At, x.ID} }))
	need(PermAttendanceApprove).Post("/attendance/punches/{id}/review", post(http.StatusOK, func(r *http.Request, in struct {
		Approve bool   `json:"approve"`
		Comment string `json:"comment"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return nil, s.ReviewPunch(r.Context(), id, in.Approve, in.Comment)
	}))
	need(PermAttendanceEdit).Post("/attendance/compute", post(http.StatusOK, func(r *http.Request, in struct {
		From        time.Time   `json:"from"`
		To          time.Time   `json:"to"`
		EmployeeIDs []uuid.UUID `json:"employee_ids"`
	}) (any, error) {
		n, err := s.ComputeRange(r.Context(), companyOf(r), in.From, in.To, in.EmployeeIDs)
		return map[string]int{"days": n}, err
	}))
	r.Get("/attendance/days", get(func(r *http.Request) (any, error) {
		q := DayQuery{CompanyID: companyOf(r)}
		var err error
		if q.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if q.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if q.EmployeeID, err = httpx.QueryUUID(r, "employee_id"); err != nil {
			return nil, err
		}
		if q.Limit, err = httpx.Limit(r, 500, 1000); err != nil {
			return nil, err
		}
		var cur dayCursor
		if _, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		}
		q.AfterDate, q.AfterEmployee = cur.Date, cur.Emp
		days, err := s.ListDays(r.Context(), q)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[AttendanceDay]{Items: days}
		if len(days) == q.Limit {
			last := days[len(days)-1]
			page.NextCursor = httpx.EncodeCursor(dayCursor{last.Date, last.EmployeeID})
		}
		return page, nil
	}))
	need(PermAttendanceManual).Post("/attendance/override", post(http.StatusOK, func(r *http.Request, in DayOverride) (any, error) {
		in.CompanyID = companyOf(r)
		return nil, s.OverrideDay(r.Context(), in)
	}))

	// Leave.
	// Leave types are reference data for any signed-in user; ?include_inactive=true shows all.
	r.With(auth.Authenticated).Get("/leave/types", page(100, 500, func(r *http.Request, after string, limit int) ([]LeaveType, error) {
		return s.ListLeaveTypes(r.Context(), companyOf(r), after, r.URL.Query().Get("include_inactive") == "true", limit)
	}, func(x LeaveType) string { return x.Code }))
	// Leave requests, newest first: ?status=&employee_id=&from=&to=. Without hr.leave_request.view
	// the caller must pass their own employee_id.
	r.Get("/leave/requests", page(50, 200, func(r *http.Request, cur idCursor, limit int) ([]LeaveRequestRow, error) {
		q := LeaveQuery{CompanyID: companyOf(r), Status: r.URL.Query().Get("status"), AfterFrom: cur.At, AfterID: cur.ID, Limit: limit}
		var err error
		if q.EmployeeID, err = httpx.QueryUUID(r, "employee_id"); err != nil {
			return nil, err
		}
		if q.From, err = optionalDate(r, "from"); err != nil {
			return nil, err
		}
		if q.To, err = optionalDate(r, "to"); err != nil {
			return nil, err
		}
		return s.ListLeaveRequests(r.Context(), q)
	}, func(x LeaveRequestRow) idCursor { return idCursor{x.From, x.ID} }))
	need(PermLeaveTypeCreate).Post("/leave/types", post(http.StatusCreated, func(r *http.Request, in LeaveTypeInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreateLeaveType(r.Context(), in)
		return idOut{id}, err
	}))
	need(PermLeaveTypeEdit).Put("/leave/types/{id}", putID(func(r *http.Request, id uuid.UUID, in LeaveTypeInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.UpdateLeaveType(r.Context(), id, in)
	}))
	need(PermLeaveTypeDelete).Delete("/leave/types/{id}", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.DeleteLeaveType(r.Context(), companyOf(r), id)
	}))
	need(PermLeaveTypeEdit).Post("/leave/accrue", post(http.StatusOK, func(r *http.Request, in struct {
		Month time.Time `json:"month"`
	}) (any, error) {
		n, err := s.AccrueMonth(r.Context(), companyOf(r), in.Month)
		return map[string]int{"balances": n}, err
	}))
	need(PermLeaveTypeEdit).Post("/leave/year-end", post(http.StatusOK, func(r *http.Request, in struct {
		Year int `json:"year"`
	}) (any, error) {
		return nil, s.YearEnd(r.Context(), companyOf(r), in.Year)
	}))
	r.Get("/leave/balances", get(func(r *http.Request) (any, error) {
		emp, err := httpx.QueryUUID(r, "employee_id")
		if err != nil {
			return nil, err
		}
		year, err := strconv.Atoi(r.URL.Query().Get("year"))
		if err != nil {
			return nil, apperr.Validation("invalid_query", "Query parameter \"year\" must be a number.")
		}
		list, err := s.Balances(r.Context(), emp, year)
		return httpx.Page[LeaveBalance]{Items: list}, err
	}))
	r.Post("/leave/requests", post(http.StatusCreated, func(r *http.Request, in LeaveRequestInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.RequestLeave(r.Context(), in)
	}))
	need(PermLeaveApprove).Post("/leave/requests/{id}/approve", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.DecideLeave(r.Context(), id, true)
	}))
	need(PermLeaveApprove).Post("/leave/requests/{id}/reject", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.DecideLeave(r.Context(), id, false)
	}))
	r.With(auth.Authenticated).Post("/leave/requests/{id}/cancel", withID(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.CancelLeave(r.Context(), id)
	}))
	return r
}
