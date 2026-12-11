package acct

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
)

// action is post for an action whose body is optional: an empty body is the zero value.
func action[T any](status int, fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if err := decodeBodyOpt(w, r, &in, true); err != nil {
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

// mountBanking registers account-role remapping, the year-end close, the bank-account register,
// cheques and bank reconciliation (docs/11-accounting.md §6, §7, §10).
func (s *Service) mountBanking(r chi.Router) {
	// Account roles.
	r.With(auth.Require(PermAccountEdit)).Put("/account-roles/{role}", post(http.StatusOK, func(r *http.Request, in RoleInput) (any, error) {
		in.CompanyID, in.Role = companyOf(r), chi.URLParam(r, "role")
		return s.SetAccountRole(r.Context(), in)
	}))

	// Year-end close.
	yearView := auth.RequireAny(PermYearClose, PermJournalView, PermReportsView)
	r.With(yearView).Get("/year-closings", get(func(r *http.Request) (any, error) {
		items, err := s.ListYearClosings(r.Context(), companyOf(r))
		return httpx.Page[YearClosing]{Items: items}, err
	}))
	r.With(yearView).Get("/year-closings/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetYearClosing(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermYearClose)).Post("/year-closings", func(w http.ResponseWriter, r *http.Request) {
		var in CloseYearInput
		if err := decodeBody(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		in.CompanyID = companyOf(r)
		out, created, err := s.CloseYear(r.Context(), in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		status := http.StatusOK // already closed: the same closing again
		if created {
			status = http.StatusCreated
		}
		httpx.JSON(w, status, out)
	})
	r.With(auth.Require(PermYearClose)).Post("/year-closings/{id}/reopen", post(http.StatusOK, func(r *http.Request, in ReopenYearInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.ID = companyOf(r), id
		return s.ReopenYear(r.Context(), in)
	}))

	// Bank-account register.
	bankView := auth.RequireAny(PermBankAccountView, PermBankRecView, PermReportsView)
	r.With(auth.Require(PermBankAccountCreate)).Post("/bank-accounts", post(http.StatusCreated, func(r *http.Request, in BankAccountInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateBankAccount(r.Context(), in)
	}))
	r.With(bankView).Get("/bank-accounts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetBankAccount(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermBankAccountEdit)).Put("/bank-accounts/{id}", post(http.StatusOK, func(r *http.Request, in BankAccountInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateBankAccount(r.Context(), id, in)
	}))
	r.With(bankView).Get("/bank-accounts/{id}/register", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		limit, err := httpx.Limit(r, 200, 1000)
		if err != nil {
			return nil, err
		}
		f := GLFilter{CompanyID: companyOf(r), AccountID: id, Limit: limit}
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
		reg, err := s.BankRegister(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if n := reg.Next(); n != nil {
			reg.NextCursor = httpx.EncodeCursor(*n)
		}
		return reg, nil
	}))

	// Cheques.
	chequeView := auth.Require(PermChequeView)
	r.With(chequeView).Get("/cheques", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 100, 500)
		if err != nil {
			return nil, err
		}
		q := r.URL.Query()
		f := ChequeFilter{CompanyID: companyOf(r), Direction: q.Get("direction"), Status: q.Get("status"), Limit: limit}
		if f.PartyID, err = httpx.QueryUUID(r, "party_id"); err != nil {
			return nil, err
		}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if f.DueBy, err = queryDate(r, "due_by"); err != nil {
			return nil, err
		}
		var c ChequeCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		items, err := s.ListCheques(r.Context(), f)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[Cheque]{Items: items}
		if len(items) == limit {
			last := items[len(items)-1]
			page.NextCursor = httpx.EncodeCursor(ChequeCursor{Date: last.ChequeDate.Format(dateLayout), ID: last.ID})
		}
		return page, nil
	}))
	r.With(auth.Require(PermChequeCreate)).Post("/cheques", post(http.StatusCreated, func(r *http.Request, in ChequeInput) (any, error) {
		if in.Direction == "out" {
			// Issuing a cheque posts the payment.
			if err := auth.Check(r.Context(), PermChequePost); err != nil {
				return nil, err
			}
		}
		if len(in.Allocations) > 0 {
			if err := auth.Check(r.Context(), PermPaymentAllocate); err != nil {
				return nil, err
			}
		}
		in.CompanyID = companyOf(r)
		return s.CreateCheque(r.Context(), in)
	}))
	r.With(chequeView).Get("/cheques/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetCheque(r.Context(), companyOf(r), id)
	}))
	chequeAction := func(fn func(*Service, *http.Request, ChequeAction) (Cheque, error)) http.HandlerFunc {
		return action(http.StatusOK, func(r *http.Request, in ChequeAction) (any, error) {
			id, err := httpx.PathUUID(r, "id")
			if err != nil {
				return nil, err
			}
			in.CompanyID, in.ID = companyOf(r), id
			return fn(s, r, in)
		})
	}
	r.With(auth.Require(PermChequePost)).Post("/cheques/{id}/deposit", chequeAction(func(s *Service, r *http.Request, in ChequeAction) (Cheque, error) {
		return s.DepositCheque(r.Context(), in)
	}))
	r.With(auth.Require(PermChequePost)).Post("/cheques/{id}/clear", chequeAction(func(s *Service, r *http.Request, in ChequeAction) (Cheque, error) {
		return s.ClearCheque(r.Context(), in)
	}))
	r.With(auth.Require(PermChequeCancel)).Post("/cheques/{id}/bounce", chequeAction(func(s *Service, r *http.Request, in ChequeAction) (Cheque, error) {
		return s.BounceCheque(r.Context(), in)
	}))
	r.With(auth.Require(PermChequeCancel)).Post("/cheques/{id}/cancel", chequeAction(func(s *Service, r *http.Request, in ChequeAction) (Cheque, error) {
		return s.CancelCheque(r.Context(), in)
	}))

	// Bank reconciliation.
	recView := auth.Require(PermBankRecView)
	r.With(auth.Require(PermBankRecCreate)).Post("/bank-accounts/{id}/statements", post(http.StatusCreated, func(r *http.Request, in StatementImportInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.BankAccountID = companyOf(r), id
		if in.AutoMatch == nil || *in.AutoMatch {
			if err := auth.Check(r.Context(), PermBankRecEdit); err != nil {
				return nil, apperr.Forbidden("forbidden", "Auto-matching needs %s; send \"auto_match\": false to import only.", PermBankRecEdit)
			}
		}
		return s.ImportStatement(r.Context(), in)
	}))
	r.With(recView).Get("/bank-accounts/{id}/statement-lines", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		limit, err := httpx.Limit(r, 200, 1000)
		if err != nil {
			return nil, err
		}
		f := StatementLineFilter{CompanyID: companyOf(r), BankAccountID: id, Status: r.URL.Query().Get("status"), Limit: limit}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		var c ChequeCursor
		if ok, err := httpx.DecodeCursor(r, &c); err != nil {
			return nil, err
		} else if ok {
			f.After = &c
		}
		items, err := s.ListStatementLines(r.Context(), f)
		if err != nil {
			return nil, err
		}
		page := httpx.Page[BankStatementLine]{Items: items}
		if len(items) == limit {
			last := items[len(items)-1]
			page.NextCursor = httpx.EncodeCursor(ChequeCursor{Date: last.Date.Format(dateLayout), ID: last.ID})
		}
		return page, nil
	}))
	r.With(auth.Require(PermBankRecEdit)).Post("/bank-accounts/{id}/auto-match", action(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		n, err := s.AutoMatch(r.Context(), companyOf(r), id)
		return map[string]int{"matched": n}, err
	}))
	r.With(recView).Get("/bank-accounts/{id}/reconciliation", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		asOf, err := queryDateOr(r, "as_of")
		if err != nil {
			return nil, err
		}
		return s.BankReconciliation(r.Context(), companyOf(r), id, asOf)
	}))
	r.With(auth.Require(PermBankRecEdit)).Post("/bank-statement-lines/{id}/match", post(http.StatusOK, func(r *http.Request, in MatchInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		if in.JournalLineID == uuid.Nil {
			e := apperr.Validation("journal_line_required", "Choose the book line to match.")
			e.Fields = map[string]string{"journal_line_id": "required"}
			return nil, e
		}
		in.CompanyID, in.StatementLineID = companyOf(r), id
		return s.MatchStatementLine(r.Context(), in)
	}))
	r.With(auth.Require(PermBankRecEdit)).Post("/bank-statement-lines/{id}/unmatch", action(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.UnmatchStatementLine(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermBankRecPost)).Post("/bank-statement-lines/{id}/journal", post(http.StatusCreated, func(r *http.Request, in StatementJournalInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.StatementLineID = companyOf(r), id
		return s.PostStatementLine(r.Context(), in)
	}))
}

// bankAccountsList serves GET /acct/bank-accounts: the full register (details and balances) to
// users with acct.bank_account.view, the plain list of money accounts to cashiers who only need to
// pick one.
func (s *Service) bankAccountsList(r *http.Request) (any, error) {
	if auth.Check(r.Context(), PermBankAccountView) == nil {
		all := false
		if v := r.URL.Query().Get("include_inactive"); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return nil, apperr.Validation("invalid_query", "Query parameter \"include_inactive\" must be true or false.")
			}
			all = b
		}
		items, err := s.ListBankAccounts(r.Context(), companyOf(r), all)
		return httpx.Page[BankAccount]{Items: items}, err
	}
	items, err := s.ListMoneyAccounts(r.Context(), companyOf(r))
	if items == nil {
		items = []MoneyAccount{}
	}
	return httpx.Page[MoneyAccount]{Items: items}, err
}
