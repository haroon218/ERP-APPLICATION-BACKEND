package payroll

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Mount registers the payroll routes under /payroll. Handlers decode, call the service and encode.
// Each route is guarded by auth.Require with its permission; the service checks again, so a call
// from another module is guarded too. GET /payslips/{id} and GET /loans/{id} carry no route guard:
// the service lets an employee read their own. The company is the one in the caller's identity.
// Dates in JSON bodies are RFC 3339 ("2026-12-01T00:00:00Z").
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/payroll", (&Service{Pool: d.Pool}).Routes())
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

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

// act builds a handler for a route with an {id} and no body.
func act(fn func(r *http.Request, id uuid.UUID) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := httpx.PathUUID(r, "id")
		var out any
		if err == nil {
			out, err = fn(r, id)
		}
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

// noStore keeps salary data out of browser and proxy caches.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type idOut struct {
	ID uuid.UUID `json:"id"`
}

// Routes returns the payroll router.
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany, noStore)
	need := func(perm string) chi.Router { return r.With(auth.Require(perm)) }

	// Set-up.
	need(PermComponentCreate).Post("/components", post(http.StatusCreated, func(r *http.Request, in ComponentInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreateComponent(r.Context(), in)
		return idOut{id}, err
	}))
	need(PermComponentEdit).Put("/components/{id}", post(http.StatusOK, func(r *http.Request, in ComponentUpdate) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateComponent(r.Context(), id, in)
	}))
	need(PermComponentCreate).Post("/formulas/check", post(http.StatusOK, func(r *http.Request, in struct {
		Formula string `json:"formula"`
	}) (any, error) {
		f, err := ParseFormula(in.Formula)
		if err != nil {
			return map[string]any{"valid": false, "error": err.Error()}, nil
		}
		return map[string]any{"valid": true, "variables": f.Vars()}, nil
	}))
	need(PermStructureCreate).Post("/structures", post(http.StatusCreated, func(r *http.Request, in StructureInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreateStructure(r.Context(), in)
		return idOut{id}, err
	}))
	// The formula tester: evaluates a saved or draft structure for sample values or an employee's
	// period without saving; formula errors come back with their position.
	need(PermStructureCreate).Post("/structures/preview", post(http.StatusOK, func(r *http.Request, in PreviewInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.PreviewStructure(r.Context(), in)
	}))
	need(PermStructureCreate).Post("/pay-groups", post(http.StatusCreated, func(r *http.Request, in PayGroupInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreatePayGroup(r.Context(), in)
		return idOut{id}, err
	}))
	need(PermStructureEdit).Put("/pay-groups/{id}", post(http.StatusOK, func(r *http.Request, in PayGroupInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdatePayGroup(r.Context(), id, in)
	}))
	// The pay group's calendar: ?from=2027-01-01 (default today) and ?count= periods (default 12, max 60).
	need(PermStructureView).Get("/pay-groups/{id}/periods", act(func(r *http.Request, id uuid.UUID) (any, error) {
		var from time.Time
		if v := r.URL.Query().Get("from"); v != "" {
			t, err := time.Parse("2006-01-02", v)
			if err != nil {
				return nil, apperr.Validation("bad_date", "from must be a date like 2027-01-01")
			}
			from = t
		}
		count := 0
		if v := r.URL.Query().Get("count"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, apperr.Validation("bad_count", "count must be a number from 1 to 60")
			}
			count = n
		}
		return s.PayGroupPeriods(r.Context(), companyOf(r), id, from, count)
	}))
	need(PermComponentView).Get("/components", page(100, 500, func(r *http.Request, after string, limit int) ([]ComponentInfo, error) {
		return s.ListComponents(r.Context(), companyOf(r), after, limit)
	}, func(x ComponentInfo) string { return x.Code }))
	need(PermStructureView).Get("/structures", page(100, 500, func(r *http.Request, after string, limit int) ([]StructureInfo, error) {
		return s.ListStructures(r.Context(), companyOf(r), after, limit)
	}, func(x StructureInfo) string { return x.Code }))
	need(PermStructureView).Get("/pay-groups", page(100, 500, func(r *http.Request, after string, limit int) ([]PayGroup, error) {
		return s.ListPayGroups(r.Context(), companyOf(r), after, limit)
	}, func(x PayGroup) string { return x.Code }))

	// Salaries. POST /salaries sets a first salary at once; every later change is a revision that
	// another person approves (POST /salary-revisions, then /approve or /reject).
	need(PermSalaryCreate).Post("/salaries", post(http.StatusOK, func(r *http.Request, in SalaryInput) (any, error) {
		in.CompanyID = companyOf(r)
		arrears, err := s.SetSalary(r.Context(), in)
		return map[string]decimal.Decimal{"arrears": arrears}, err
	}))
	need(PermSalaryCreate).Post("/salary-revisions", post(http.StatusCreated, func(r *http.Request, in SalaryInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.ProposeSalary(r.Context(), in)
	}))
	// Payroll staff (payroll.salary.view) and approvers (payroll.salary.approve): the service checks.
	r.Get("/salary-revisions", page(50, 200, func(r *http.Request, before uuid.UUID, limit int) ([]SalaryRevision, error) {
		emp, err := httpx.QueryUUID(r, "employee_id")
		if err != nil {
			return nil, err
		}
		return s.ListSalaryRevisions(r.Context(), RevisionQuery{CompanyID: companyOf(r), Status: r.URL.Query().Get("status"),
			EmployeeID: emp, BeforeID: before, Limit: limit})
	}, func(x SalaryRevision) uuid.UUID { return x.ID }))
	decide := func(approve bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Comment string `json:"comment"`
			}
			id, err := httpx.PathUUID(r, "id")
			if err == nil && r.ContentLength != 0 { // the body {"comment": "..."} is optional
				err = httpx.Decode(w, r, &in)
			}
			var out SalaryRevision
			if err == nil {
				out, err = s.DecideSalary(r.Context(), id, approve, in.Comment)
			}
			if err != nil {
				httpx.Error(w, r, err)
				return
			}
			httpx.JSON(w, http.StatusOK, out)
		}
	}
	need(PermSalaryApprove).Post("/salary-revisions/{id}/approve", decide(true))
	need(PermSalaryApprove).Post("/salary-revisions/{id}/reject", decide(false))
	// Salary history: payroll.salary.view, or the employee's own (self-service).
	r.Get("/employees/{id}/salaries", page(50, 200, func(r *http.Request, before time.Time, limit int) ([]SalaryRecord, error) {
		emp, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SalaryHistory(r.Context(), companyOf(r), emp, before, limit)
	}, func(x SalaryRecord) time.Time { return x.EffectiveFrom }))
	need(PermTaxSlabEdit).Put("/tax-slabs", post(http.StatusOK, func(r *http.Request, in struct {
		Country string    `json:"country"`
		TaxYear int       `json:"tax_year"`
		Slabs   []SlabRow `json:"slabs"`
	}) (any, error) {
		return nil, s.SetTaxSlabs(r.Context(), companyOf(r), in.Country, in.TaxYear, in.Slabs)
	}))
	need(PermStructureView).Get("/tax-slabs", func(w http.ResponseWriter, r *http.Request) {
		year, _ := strconv.Atoi(r.URL.Query().Get("tax_year"))
		out, err := s.TaxSlabs(r.Context(), companyOf(r), r.URL.Query().Get("country"), year)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"items": out})
	})

	// Inputs to a run.
	need(PermRunEdit).Post("/piece-work", post(http.StatusCreated, func(r *http.Request, in PieceWorkInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.AddPieceWork(r.Context(), in)
		return idOut{id}, err
	}))
	need(PermRunEdit).Post("/inputs", post(http.StatusCreated, func(r *http.Request, in InputEntry) (any, error) {
		in.CompanyID = companyOf(r)
		return nil, s.AddInput(r.Context(), in)
	}))
	need(PermRunEdit).Post("/leave-encashments", post(http.StatusCreated, func(r *http.Request, in struct {
		EmployeeID  uuid.UUID       `json:"employee_id"`
		LeaveTypeID uuid.UUID       `json:"leave_type_id"`
		Year        int             `json:"year"`
		Days        decimal.Decimal `json:"days"`
		PayDate     time.Time       `json:"pay_date"`
	}) (any, error) {
		return nil, s.EncashLeave(r.Context(), companyOf(r), in.EmployeeID, in.LeaveTypeID, in.Year, in.Days, in.PayDate)
	}))

	// Loans and advances.
	need(PermLoanCreate).Post("/loans", post(http.StatusCreated, func(r *http.Request, in LoanInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.DisburseLoan(r.Context(), in)
	}))
	// payroll.loan.view lists every loan; an employee lists their own with ?employee_id=.
	r.Get("/loans", page(50, 200, func(r *http.Request, before uuid.UUID, limit int) ([]LoanRow, error) {
		emp, err := httpx.QueryUUID(r, "employee_id")
		if err != nil {
			return nil, err
		}
		return s.ListLoans(r.Context(), LoanQuery{CompanyID: companyOf(r), Status: r.URL.Query().Get("status"),
			EmployeeID: emp, BeforeID: before, Limit: limit})
	}, func(x LoanRow) uuid.UUID { return x.ID }))
	r.Get("/loans/{id}", act(func(r *http.Request, id uuid.UUID) (any, error) { return s.GetLoan(r.Context(), id) })) // self-service
	need(PermLoanEdit).Post("/loan-installments/{id}/skip", act(func(r *http.Request, id uuid.UUID) (any, error) {
		return nil, s.SkipInstallment(r.Context(), id)
	}))

	// Runs.
	need(PermRunView).Get("/runs", func(w http.ResponseWriter, r *http.Request) {
		limit, err := httpx.Limit(r, 50, 200)
		var cur struct {
			Start time.Time `json:"s"`
			ID    uuid.UUID `json:"i"`
		}
		if err == nil {
			_, err = httpx.DecodeCursor(r, &cur)
		}
		var list []Run
		if err == nil {
			list, err = s.ListRuns(r.Context(), companyOf(r), cur.Start, cur.ID, limit)
		}
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		page := httpx.Page[Run]{Items: list}
		if len(list) == limit {
			cur.Start, cur.ID = list[len(list)-1].PeriodStart, list[len(list)-1].ID
			page.NextCursor = httpx.EncodeCursor(cur)
		}
		httpx.JSON(w, http.StatusOK, page)
	})
	need(PermRunCreate).Post("/runs", post(http.StatusCreated, func(r *http.Request, in RunInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateRun(r.Context(), in)
	}))
	need(PermRunCreate).Post("/final-settlements", post(http.StatusCreated, func(r *http.Request, in FinalInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateFinalRun(r.Context(), in)
	}))
	need(PermRunView).Get("/runs/{id}", act(func(r *http.Request, id uuid.UUID) (any, error) { return s.GetRun(r.Context(), id) }))
	// Totals by department and component with headcount, so the UI never sums payslips.
	need(PermRunView).Get("/runs/{id}/summary", act(func(r *http.Request, id uuid.UUID) (any, error) { return s.RunSummary(r.Context(), id) }))
	need(PermRunCompute).Post("/runs/{id}/compute", act(func(r *http.Request, id uuid.UUID) (any, error) { return s.Compute(r.Context(), id) }))
	need(PermRunCompute).Post("/runs/{id}/unlock", act(func(r *http.Request, id uuid.UUID) (any, error) { return nil, s.Unlock(r.Context(), id) }))
	need(PermRunApprove).Post("/runs/{id}/approve", act(func(r *http.Request, id uuid.UUID) (any, error) { return nil, s.Approve(r.Context(), id) }))
	need(PermRunPost).Post("/runs/{id}/post", act(func(r *http.Request, id uuid.UUID) (any, error) { return s.Post(r.Context(), id) }))
	type payIn struct {
		Method string    `json:"method"`
		Date   time.Time `json:"date"`
	}
	need(PermRunPay).Post("/runs/{id}/pay", post(http.StatusOK, func(r *http.Request, in payIn) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.Pay(r.Context(), id, in.Method, in.Date)
	}))
	need(PermRunCancel).Post("/runs/{id}/reverse", post(http.StatusOK, func(r *http.Request, in struct {
		Date time.Time `json:"date"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.Reverse(r.Context(), id, in.Date)
	}))
	need(PermPayslipView).Get("/runs/{id}/payslips", act(func(r *http.Request, id uuid.UUID) (any, error) {
		limit, err := httpx.Limit(r, 100, 500)
		if err != nil {
			return nil, err
		}
		var cur struct {
			After string `json:"a"`
		}
		if _, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		}
		list, err := s.ListPayslips(r.Context(), id, cur.After, limit)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[Payslip]{Items: list}
		if len(list) == limit {
			cur.After = list[len(list)-1].EmployeeNo
			page.NextCursor = httpx.EncodeCursor(cur)
		}
		return page, nil
	}))
	need(PermRunExport).Get("/runs/{id}/bank-file", func(w http.ResponseWriter, r *http.Request) {
		id, err := httpx.PathUUID(r, "id")
		var file []byte
		if err == nil {
			file, err = s.BankFile(r.Context(), id)
		}
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="salary-transfer.csv"`)
		_, _ = w.Write(file)
	})
	r.Get("/payslips/{id}", act(func(r *http.Request, id uuid.UUID) (any, error) { return s.GetPayslip(r.Context(), id) })) // self-service
	return r
}
