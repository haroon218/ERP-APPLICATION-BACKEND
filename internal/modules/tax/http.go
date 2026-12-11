package tax

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Mount registers the tax routes under /tax. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/tax", (&Service{Pool: d.Pool}).Routes())
}

// Routes returns the tax API, rooted at the module (mount it under /tax). The company is the one in
// the caller's identity (X-Company-Id). Dates are YYYY-MM-DD. Lists are keyset pages
// {items, next_cursor}: pass ?cursor=<next_cursor> and ?limit= (default 50, at most 200).
//
//	GET    /codes                       acct.tax.view   (kind, active, as_of: the day `rate` is for; ordered by code)
//	POST   /codes                       acct.tax.create {code, name, kind, treatment, compound, recoverable, rate, effective_from, …}
//	GET    /codes/{id}                  acct.tax.view   (with every rate)
//	PUT    /codes/{id}?version=n        acct.tax.edit
//	POST   /codes/{id}/rates            acct.tax.edit   {effective_from, rate}: a new rate from a date on
//	DELETE /codes/{id}/rates/{rate_id}  acct.tax.delete
//	GET    /groups                      acct.tax.view   (active; ordered by code)
//	POST   /groups                      acct.tax.create {code, name, region, tax_code_ids}
//	GET    /groups/{id}                 acct.tax.view
//	PUT    /groups/{id}?version=n       acct.tax.edit
//	GET    /settings · PUT /settings    acct.tax.view · acct.tax.edit {rounding, decimals, …, version}
//	GET    /assignments                 acct.tax.view   (target_type)
//	GET    /assignments/{type}/{id}     acct.tax.view   (type: item, category, party)
//	PUT    /assignments/{type}/{id}     acct.tax.edit   {sales_group_id, purchase_group_id, exempt, exemption_ref, withholding_code_id, version}
//	DELETE /assignments/{type}/{id}     acct.tax.delete
//	POST   /calc                        acct.tax.view or any permission to create a sales or purchase document
//	GET    /register                    acct.tax.view or reports.acct.view (direction, kind, tax_code_id, party_id, source_type, source_id, from, to; newest first)
//	GET    /summary?from=&to=           acct.tax.view or reports.acct.view (tax return summary)
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)
	need := func(perm string) chi.Router { return r.With(auth.Require(perm)) }
	reports := r.With(auth.RequireAny(PermView, "reports.acct.view"))

	need(PermView).Get("/codes", s.hListCodes)
	need(PermCreate).Post("/codes", s.hCreateCode)
	need(PermView).Get("/codes/{id}", s.hGetCode)
	need(PermEdit).Put("/codes/{id}", s.hUpdateCode)
	need(PermEdit).Post("/codes/{id}/rates", s.hAddRate)
	need(PermDelete).Delete("/codes/{id}/rates/{rate_id}", s.hDeleteRate)
	need(PermView).Get("/groups", s.hListGroups)
	need(PermCreate).Post("/groups", s.hCreateGroup)
	need(PermView).Get("/groups/{id}", s.hGetGroup)
	need(PermEdit).Put("/groups/{id}", s.hUpdateGroup)
	need(PermView).Get("/settings", s.hGetSettings)
	need(PermEdit).Put("/settings", s.hSaveSettings)
	need(PermView).Get("/assignments", s.hListAssignments)
	need(PermView).Get("/assignments/{type}/{id}", s.hGetAssignment)
	need(PermEdit).Put("/assignments/{type}/{id}", s.hSaveAssignment)
	need(PermDelete).Delete("/assignments/{type}/{id}", s.hDeleteAssignment)
	r.With(auth.RequireAny(PermView, "purchase.quick_purchase.create", "purchase.order.create", "purchase.bill.create",
		"sales.quick_sale.create", "sales.invoice.create", "sales.order.create", "pos.sale.create")).Post("/calc", s.hCalc)
	reports.Get("/register", s.hRegister)
	reports.Get("/summary", s.hSummary)
	return r
}

// ---- helpers ----

func run[T any](w http.ResponseWriter, r *http.Request, status int, fn func() (T, error)) {
	out, err := fn()
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, status, out)
}

func body[T any](w http.ResponseWriter, r *http.Request, in any, status int, fn func() (T, error)) {
	if err := httpx.Decode(w, r, in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	run(w, r, status, fn)
}

func parseDate(s string) (time.Time, error) {
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t, nil
		}
	}
	return time.Time{}, apperr.Validation("bad_date", "date %q must be YYYY-MM-DD", s)
}

func optDate(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := parseDate(s)
	return &t, err
}

func optBool(r *http.Request, name string) (*bool, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return nil, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return nil, apperr.Validation("bad_query", "%s must be true or false", name)
	}
	return &b, nil
}

func versionOf(r *http.Request) (int, error) {
	v := r.URL.Query().Get("version")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, apperr.Validation("bad_version", "version must be a number")
	}
	return n, nil
}

// cursor reads ?cursor= and ?limit=.
func cursor(r *http.Request) (*Cursor, int, error) {
	limit, err := httpx.Limit(r, 50, 200)
	if err != nil {
		return nil, 0, err
	}
	var c Cursor
	ok, err := httpx.DecodeCursor(r, &c)
	if err != nil || !ok {
		return nil, limit, err
	}
	return &c, limit, nil
}

func pageOf[T any](l List[T]) httpx.Page[T] {
	p := httpx.Page[T]{Items: l.Items}
	if p.Items == nil {
		p.Items = []T{}
	}
	if l.Next != nil {
		p.NextCursor = httpx.EncodeCursor(l.Next)
	}
	return p
}

func get[T any](w http.ResponseWriter, r *http.Request, fn func(context.Context, uuid.UUID) (T, error)) {
	run(w, r, http.StatusOK, func() (T, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			var zero T
			return zero, err
		}
		return fn(r.Context(), id)
	})
}

// ---- codes ----

type codeBody struct {
	CodeInput
	EffectiveFrom string `json:"effective_from"`
}

func (s *Service) hListCodes(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Code], error) {
		f := CodeFilter{Kind: r.URL.Query().Get("kind")}
		var err error
		if f.Active, err = optBool(r, "active"); err != nil {
			return httpx.Page[Code]{}, err
		}
		asOf, err := optDate(r.URL.Query().Get("as_of"))
		if err != nil {
			return httpx.Page[Code]{}, err
		}
		if asOf != nil {
			f.AsOf = *asOf
		}
		if f.After, f.Limit, err = cursor(r); err != nil {
			return httpx.Page[Code]{}, err
		}
		l, err := s.ListCodes(r.Context(), f)
		return pageOf(l), err
	})
}

func (s *Service) hCreateCode(w http.ResponseWriter, r *http.Request) {
	var b codeBody
	body(w, r, &b, http.StatusCreated, func() (Code, error) {
		in := b.CodeInput
		from, err := optDate(b.EffectiveFrom)
		if err != nil {
			return Code{}, err
		}
		if from != nil {
			in.EffectiveFrom = *from
		}
		return s.CreateCode(r.Context(), in)
	})
}

func (s *Service) hGetCode(w http.ResponseWriter, r *http.Request) { get(w, r, s.GetCode) }

func (s *Service) hUpdateCode(w http.ResponseWriter, r *http.Request) {
	var in CodeInput
	body(w, r, &in, http.StatusOK, func() (Code, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Code{}, err
		}
		v, err := versionOf(r)
		if err != nil {
			return Code{}, err
		}
		return s.UpdateCode(r.Context(), id, v, in)
	})
}

func (s *Service) hAddRate(w http.ResponseWriter, r *http.Request) {
	var b struct {
		EffectiveFrom string      `json:"effective_from"`
		Rate          dec.Decimal `json:"rate"`
	}
	body(w, r, &b, http.StatusCreated, func() (Code, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Code{}, err
		}
		if b.EffectiveFrom == "" {
			return Code{}, apperr.Validation("date_required", "give the date the rate starts")
		}
		from, err := parseDate(b.EffectiveFrom)
		if err != nil {
			return Code{}, err
		}
		return s.AddRate(r.Context(), RateInput{CodeID: id, EffectiveFrom: from, Rate: b.Rate})
	})
}

func (s *Service) hDeleteRate(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Code, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Code{}, err
		}
		rateID, err := httpx.PathUUID(r, "rate_id")
		if err != nil {
			return Code{}, err
		}
		return s.DeleteRate(r.Context(), id, rateID)
	})
}

// ---- groups ----

func (s *Service) hListGroups(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Group], error) {
		var f GroupFilter
		var err error
		if f.Active, err = optBool(r, "active"); err != nil {
			return httpx.Page[Group]{}, err
		}
		if f.After, f.Limit, err = cursor(r); err != nil {
			return httpx.Page[Group]{}, err
		}
		l, err := s.ListGroups(r.Context(), f)
		return pageOf(l), err
	})
}

func (s *Service) hCreateGroup(w http.ResponseWriter, r *http.Request) {
	var in GroupInput
	body(w, r, &in, http.StatusCreated, func() (Group, error) { return s.CreateGroup(r.Context(), in) })
}

func (s *Service) hGetGroup(w http.ResponseWriter, r *http.Request) { get(w, r, s.GetGroup) }

func (s *Service) hUpdateGroup(w http.ResponseWriter, r *http.Request) {
	var in GroupInput
	body(w, r, &in, http.StatusOK, func() (Group, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Group{}, err
		}
		v, err := versionOf(r)
		if err != nil {
			return Group{}, err
		}
		return s.UpdateGroup(r.Context(), id, v, in)
	})
}

// ---- settings and assignments ----

func (s *Service) hGetSettings(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Settings, error) { return s.GetSettings(r.Context()) })
}

func (s *Service) hSaveSettings(w http.ResponseWriter, r *http.Request) {
	var in Settings
	body(w, r, &in, http.StatusOK, func() (Settings, error) {
		in.CompanyID = uuid.Nil // always the caller's company
		return s.SaveSettings(r.Context(), in)
	})
}

func (s *Service) hListAssignments(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Assignment], error) {
		f := AssignmentFilter{TargetType: r.URL.Query().Get("target_type")}
		var err error
		if f.After, f.Limit, err = cursor(r); err != nil {
			return httpx.Page[Assignment]{}, err
		}
		l, err := s.ListAssignments(r.Context(), f)
		return pageOf(l), err
	})
}

func (s *Service) hGetAssignment(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Assignment, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Assignment{}, err
		}
		return s.GetAssignment(r.Context(), chi.URLParam(r, "type"), id)
	})
}

func (s *Service) hSaveAssignment(w http.ResponseWriter, r *http.Request) {
	var in Assignment
	body(w, r, &in, http.StatusOK, func() (Assignment, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Assignment{}, err
		}
		in.TargetType, in.TargetID = chi.URLParam(r, "type"), id
		return s.SaveAssignment(r.Context(), in)
	})
}

func (s *Service) hDeleteAssignment(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err == nil {
		err = s.DeleteAssignment(r.Context(), chi.URLParam(r, "type"), id)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- calculation and register ----

func (s *Service) hCalc(w http.ResponseWriter, r *http.Request) {
	var b struct {
		PreviewInput
		DocDate string `json:"doc_date"`
	}
	body(w, r, &b, http.StatusOK, func() (Preview, error) {
		in := b.PreviewInput
		d, err := optDate(b.DocDate)
		if err != nil {
			return Preview{}, err
		}
		if d != nil {
			in.Date = *d
		}
		return s.Preview(r.Context(), in)
	})
}

func (s *Service) hRegister(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Entry], error) {
		q := r.URL.Query()
		f := RegisterFilter{Direction: q.Get("direction"), Kind: q.Get("kind"), SourceType: q.Get("source_type")}
		var err error
		if f.CodeID, err = httpx.QueryUUID(r, "tax_code_id"); err != nil {
			return httpx.Page[Entry]{}, err
		}
		if f.PartyID, err = httpx.QueryUUID(r, "party_id"); err != nil {
			return httpx.Page[Entry]{}, err
		}
		if f.SourceID, err = httpx.QueryUUID(r, "source_id"); err != nil {
			return httpx.Page[Entry]{}, err
		}
		if f.From, err = optDate(q.Get("from")); err != nil {
			return httpx.Page[Entry]{}, err
		}
		if f.To, err = optDate(q.Get("to")); err != nil {
			return httpx.Page[Entry]{}, err
		}
		if f.After, f.Limit, err = cursor(r); err != nil {
			return httpx.Page[Entry]{}, err
		}
		l, err := s.Register(r.Context(), f)
		return pageOf(l), err
	})
}

func (s *Service) hSummary(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Summary, error) {
		q := r.URL.Query()
		if q.Get("from") == "" || q.Get("to") == "" {
			return Summary{}, apperr.Validation("period_required", "give from and to")
		}
		from, err := parseDate(q.Get("from"))
		if err != nil {
			return Summary{}, err
		}
		to, err := parseDate(q.Get("to"))
		if err != nil {
			return Summary{}, err
		}
		return s.Summarise(r.Context(), from, to)
	})
}
