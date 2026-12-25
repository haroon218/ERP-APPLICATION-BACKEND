package acct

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

// Mount registers the accounting routes under /acct. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/acct", (&Service{Pool: d.Pool}).Routes())
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

func post[T any](status int, fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if err := decodeBody(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		out, err := fn(r, in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, status, out)
	}
}

func get(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	}
}

// queryDate reads an optional date query parameter ("YYYY-MM-DD").
func queryDate(r *http.Request, name string) (time.Time, error) {
	s := r.URL.Query().Get(name)
	if s == "" {
		return time.Time{}, nil
	}
	d, err := ParseDate(s)
	if err != nil {
		return time.Time{}, invalidDate(name, strconv.Quote(s))
	}
	return d.Time, nil
}

// queryDateOr reads a date query parameter, defaulting to today.
func queryDateOr(r *http.Request, name string) (time.Time, error) {
	d, err := queryDate(r, name)
	if err == nil && d.IsZero() {
		d = DateOf(time.Now()).Time
	}
	return d, err
}

type accountCursor struct {
	Code string `json:"c"`
}

// Routes returns the accounting API, rooted at the module (mount it under /acct).
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	// Chart of accounts.
	// Whoever records an expense picks its expense head from the chart.
	r.With(auth.RequireAny(PermAccountView, PermExpenseCreate)).Get("/accounts", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 100, 500)
		if err != nil {
			return nil, err
		}
		var c accountCursor
		if _, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		}
		f := AccountFilter{CompanyID: companyOf(r), Type: r.URL.Query().Get("type"), Q: r.URL.Query().Get("q"), After: c.Code, Limit: limit}
		if a := r.URL.Query().Get("active"); a != "" {
			b, err := strconv.ParseBool(a)
			if err != nil {
				return nil, apperr.Validation("invalid_query", "Query parameter \"active\" must be true or false.")
			}
			f.Active = &b
		}
		items, err := s.ListAccounts(r.Context(), f)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[Account]{Items: items}
		if page.Items == nil {
			page.Items = []Account{}
		}
		if len(items) == limit {
			page.NextCursor = httpx.EncodeCursor(accountCursor{Code: items[len(items)-1].Code})
		}
		return page, nil
	}))
	r.With(auth.Require(PermAccountCreate)).Post("/accounts", post(http.StatusCreated, func(r *http.Request, in AccountInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateAccount(r.Context(), in)
	}))
	r.With(auth.Require(PermAccountView)).Get("/accounts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetAccount(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermAccountEdit)).Put("/accounts/{id}", post(http.StatusOK, func(r *http.Request, in AccountInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateAccount(r.Context(), id, in)
	}))
	r.With(auth.Require(PermAccountView)).Get("/account-roles", get(func(r *http.Request) (any, error) {
		items, err := s.ListAccountRoles(r.Context(), companyOf(r))
		if items == nil {
			items = []RoleMapping{}
		}
		return httpx.Page[RoleMapping]{Items: items}, err
	}))

	// Journals.
	r.With(auth.Require(PermJournalPostManual)).Post("/journals", post(http.StatusCreated, func(r *http.Request, in ManualJournalInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.PostManualJournal(r.Context(), in)
		if err != nil {
			return nil, err
		}
		return s.GetJournal(r.Context(), in.CompanyID, id)
	}))
	r.With(auth.Require(PermJournalView)).Get("/journals", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		f := JournalFilter{CompanyID: companyOf(r), SourceType: r.URL.Query().Get("source"), Kind: r.URL.Query().Get("kind"), Limit: limit}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		var c JournalCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		items, err := s.ListJournals(r.Context(), f)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[JournalSummary]{Items: items}
		if page.Items == nil {
			page.Items = []JournalSummary{}
		}
		if len(items) == limit {
			last := items[len(items)-1]
			page.NextCursor = httpx.EncodeCursor(JournalCursor{Date: last.Date.Format(dateLayout), ID: last.ID})
		}
		return page, nil
	}))
	r.With(auth.Require(PermJournalView)).Get("/journals/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetJournal(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermJournalReverse)).Post("/journals/{id}/reverse", post(http.StatusCreated, func(r *http.Request, in ReverseInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.JournalID = companyOf(r), id
		return s.ReverseJournal(r.Context(), in)
	}))

	// Money in and out.
	moneyHandler := func(fn func(*http.Request, MoneyInput) (MoneyResult, error)) http.HandlerFunc {
		return post(http.StatusCreated, func(r *http.Request, in MoneyInput) (any, error) {
			if len(in.Allocations) > 0 {
				if err := auth.Check(r.Context(), PermPaymentAllocate); err != nil {
					return nil, err
				}
			}
			in.CompanyID = companyOf(r)
			return fn(r, in)
		})
	}
	r.With(auth.Require(PermReceiptCreate)).Post("/receipts", moneyHandler(func(r *http.Request, in MoneyInput) (MoneyResult, error) {
		return s.Receive(r.Context(), in)
	}))
	pay := moneyHandler(func(r *http.Request, in MoneyInput) (MoneyResult, error) {
		return s.Pay(r.Context(), in)
	})
	r.With(auth.Require(PermPaymentCreate)).Post("/payments", pay)
	r.With(auth.Require(PermPaymentCreate)).Post("/vendor-payments", pay)
	r.With(auth.Require(PermExpenseCreate)).Post("/expenses", post(http.StatusCreated, func(r *http.Request, in ExpenseInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.RecordExpense(r.Context(), in)
	}))
	expenseView := auth.RequireAny(PermExpenseView, PermExpenseCreate)
	r.With(expenseView).Get("/expenses", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		q := r.URL.Query()
		f := ExpenseFilter{CompanyID: companyOf(r), Status: q.Get("status"), Q: q.Get("q"), Limit: limit}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if a := q.Get("account_id"); a != "" {
			if f.AccountID, err = uuid.Parse(a); err != nil {
				return nil, apperr.Validation("invalid_query", "account_id must be a UUID")
			}
		}
		var c ExpenseCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		items, err := s.ListExpenses(r.Context(), f)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[ExpenseRow]{Items: items}
		if len(items) == limit {
			last := items[len(items)-1]
			page.NextCursor = httpx.EncodeCursor(ExpenseCursor{Date: last.Date.Format(dateLayout), ID: last.ID})
		}
		return page, nil
	}))
	r.With(expenseView).Get("/expenses/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetExpense(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermExpenseCancel)).Post("/expenses/{id}/cancel", post(http.StatusOK, func(r *http.Request, in CancelExpenseInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.ExpenseID = companyOf(r), id
		return s.CancelExpense(r.Context(), in)
	}))
	r.With(auth.RequireAny(PermBankAccountView, PermReceiptCreate, PermPaymentCreate, PermExpenseCreate, PermChequeCreate)).
		Get("/bank-accounts", get(s.bankAccountsList))

	// Party sub-ledger.
	partyView := auth.RequireAny(PermReceiptView, PermReceiptCreate, PermPaymentView, PermPaymentCreate, PermCreditReportsView, PermReportsView)
	r.With(partyView).Get("/parties/{id}/open-items", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		limit, err := httpx.Limit(r, 200, 500)
		if err != nil {
			return nil, err
		}
		f := OpenItemFilter{CompanyID: companyOf(r), PartyID: id, Side: r.URL.Query().Get("side"), Limit: limit}
		if f.AsOf, err = queryDate(r, "as_of"); err != nil {
			return nil, err
		}
		var c OpenItemCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		items, err := s.PartyOpenItems(r.Context(), f)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[OpenItemView]{Items: items}
		if len(items) == limit {
			last := items[len(items)-1]
			page.NextCursor = httpx.EncodeCursor(OpenItemCursor{Due: last.DueDate.Format(dateLayout), ID: last.ID})
		}
		return page, nil
	}))
	r.With(partyView).Get("/parties/{id}/ledger", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		limit, err := httpx.Limit(r, 100, 500)
		if err != nil {
			return nil, err
		}
		f := LedgerFilter{CompanyID: companyOf(r), PartyID: id, Side: r.URL.Query().Get("side"), Limit: limit}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		var c LedgerCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		page, err := s.PartyLedger(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if n := page.Next(); n != nil {
			page.NextCursor = httpx.EncodeCursor(*n)
		}
		return page, nil
	}))

	// Financial statements.
	reports := auth.Require(PermReportsView)
	r.With(reports).Get("/reports/trial-balance", get(func(r *http.Request) (any, error) {
		asOf, err := queryDateOr(r, "as_of")
		if err != nil {
			return nil, err
		}
		from, err := queryDate(r, "from")
		if err != nil {
			return nil, err
		}
		return s.TrialBalance(r.Context(), companyOf(r), from, asOf)
	}))
	r.With(reports).Get("/reports/profit-loss", get(func(r *http.Request) (any, error) {
		to, err := queryDateOr(r, "to")
		if err != nil {
			return nil, err
		}
		from, err := queryDate(r, "from")
		if err != nil {
			return nil, err
		}
		if from.IsZero() {
			from = time.Date(to.Year(), to.Month(), 1, 0, 0, 0, 0, time.UTC)
		}
		return s.ProfitLoss(r.Context(), companyOf(r), from, to)
	}))
	r.With(reports).Get("/reports/balance-sheet", get(func(r *http.Request) (any, error) {
		asOf, err := queryDateOr(r, "as_of")
		if err != nil {
			return nil, err
		}
		return s.BalanceSheet(r.Context(), companyOf(r), asOf)
	}))
	r.With(reports).Get("/reports/general-ledger", get(func(r *http.Request) (any, error) {
		accountID, err := httpx.QueryUUID(r, "account_id")
		if err != nil {
			return nil, err
		}
		limit, err := httpx.Limit(r, 200, 1000)
		if err != nil {
			return nil, err
		}
		f := GLFilter{CompanyID: companyOf(r), AccountID: accountID, Limit: limit}
		if f.To, err = queryDateOr(r, "to"); err != nil {
			return nil, err
		}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		var c GLCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		gl, err := s.GeneralLedger(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if n := gl.Next(); n != nil {
			gl.NextCursor = httpx.EncodeCursor(*n)
		}
		return gl, nil
	}))
	r.With(reports).Get("/reports/cash-book", get(func(r *http.Request) (any, error) {
		to, err := queryDateOr(r, "to")
		if err != nil {
			return nil, err
		}
		from, err := queryDate(r, "from")
		if err != nil {
			return nil, err
		}
		accountID, err := httpx.QueryUUID(r, "account_id")
		if err != nil {
			return nil, err
		}
		return s.CashBook(r.Context(), companyOf(r), accountID, from, to, 1000)
	}))
	aging := func(side string) http.HandlerFunc {
		return get(func(r *http.Request) (any, error) {
			asOf, err := queryDateOr(r, "as_of")
			if err != nil {
				return nil, err
			}
			limit, err := httpx.Limit(r, 100, 500)
			if err != nil {
				return nil, err
			}
			f := AgingFilter{CompanyID: companyOf(r), Side: side, AsOf: asOf, Limit: limit}
			var c AgingCursor
			if ok, err := httpx.DecodeCursor(r, &c); err != nil {
				return nil, err
			} else if ok {
				f.After = &c
			}
			out, err := s.AgingReport(r.Context(), f)
			if err != nil {
				return nil, err
			}
			if n := out.Next(); n != nil {
				out.NextCursor = httpx.EncodeCursor(*n)
			}
			return out, nil
		})
	}
	r.With(auth.RequireAny(PermReportsView, PermCreditReportsView)).Get("/reports/ar-aging", aging(SideAR))
	r.With(reports).Get("/reports/ap-aging", aging(SideAP))

	s.mountBanking(r)
	r.Route("/fixed-assets", s.assetRoutes)
	return r
}
