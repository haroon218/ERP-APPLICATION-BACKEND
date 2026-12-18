package sales

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// MfgCombos is the ComboResolver backed by the manufacturing module's virtual recipes.
func MfgCombos(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) ([]Component, bool, error) {
	comps, ok, err := mfg.ComboComponents(ctx, tx, itemID)
	if err != nil || !ok {
		return nil, ok, err
	}
	out := make([]Component, len(comps))
	for i, c := range comps {
		out[i] = Component{ItemID: c.ItemID, Qty: c.Qty}
	}
	return out, true, nil
}

// Mount registers the sales routes under /sales. It satisfies httpx.Module.
// Handlers only decode, check the permission, call the service and encode. The company is the one
// in the caller's identity (X-Company-Id). Dates in JSON bodies are YYYY-MM-DD.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/sales", (&Service{Pool: d.Pool, Combos: MfgCombos}).Routes())
}

// Routes returns the sales router.
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	// Selling.
	r.With(auth.Require("sales.quick_sale.post")).Post("/quick-sales", post(http.StatusCreated, func(r *http.Request, in SaleInput) (any, error) {
		in.CompanyID, in.Kind = companyOf(r), "quick"
		out, err := s.CreateSale(r.Context(), in)
		return hideCost(r.Context(), out), err
	}))
	// Pre-orders with a deposit (bakery, X4, ADR-0053).
	r.With(auth.Require("sales.preorder.view")).Get("/preorders", get(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		rows, err := s.ListPreorders(r.Context(), companyOf(r), q.Get("status"), q.Get("date"), 0)
		return httpx.Page[Preorder]{Items: rows}, err
	}))
	r.With(auth.Require("sales.preorder.create")).Post("/preorders", post(http.StatusCreated, func(r *http.Request, in PreorderInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreatePreorder(r.Context(), in)
	}))
	r.With(auth.Require("sales.preorder.view")).Get("/preorders/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetPreorder(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require("sales.preorder.edit"), auth.Require("sales.quick_sale.post")).Post("/preorders/{id}/collect", post(http.StatusOK, func(r *http.Request, in PreorderCollectInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.CollectPreorder(r.Context(), companyOf(r), id, in)
	}))
	r.With(auth.Require("sales.preorder.edit")).Post("/preorders/{id}/cancel", post(http.StatusOK, func(r *http.Request, in PreorderCancelInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.CancelPreorder(r.Context(), companyOf(r), id, in)
	}))
	r.With(auth.Require("sales.invoice.post")).Post("/invoices", post(http.StatusCreated, func(r *http.Request, in SaleInput) (any, error) {
		in.CompanyID, in.Kind = companyOf(r), "invoice"
		out, err := s.CreateSale(r.Context(), in)
		return hideCost(r.Context(), out), err
	}))
	r.With(auth.Require("sales.invoice.view")).Get("/invoices", get(func(r *http.Request) (any, error) {
		f := InvoiceFilter{CompanyID: companyOf(r), Kind: r.URL.Query().Get("kind")}
		var err error
		if f.CustomerID, err = httpx.QueryUUID(r, "customer_id"); err != nil {
			return nil, err
		}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if f.Limit, err = httpx.Limit(r, 50, 200); err != nil {
			return nil, err
		}
		var cur InvoiceCursor
		if ok, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		} else if ok {
			f.After = &cur
		}
		rows, next, err := s.ListInvoices(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if !canSeeCost(r.Context()) {
			for i := range rows {
				rows[i].Profit, rows[i].ReturnedProfit = dec.Zero, dec.Zero
			}
		}
		page := httpx.Page[InvoiceRow]{Items: rows}
		if page.Items == nil {
			page.Items = []InvoiceRow{}
		}
		if next != nil {
			page.NextCursor = httpx.EncodeCursor(next)
		}
		return page, nil
	}))
	r.With(auth.Require("sales.invoice.view")).Get("/invoices/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		inv, err := s.GetInvoice(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if !canSeeCost(r.Context()) {
			inv.CostTotal, inv.Profit = dec.Zero, dec.Zero
			for i := range inv.Lines {
				l := &inv.Lines[i]
				l.UnitCost, l.CostTotal, l.Profit, l.ReturnedCost = dec.Zero, dec.Zero, dec.Zero, dec.Zero
			}
		}
		return inv, nil
	}))
	r.With(auth.Require("sales.invoice.cancel")).Post("/invoices/{id}/cancel", post(http.StatusOK, func(r *http.Request, in CancelInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.InvoiceID = companyOf(r), id
		if err := s.CancelInvoice(r.Context(), in); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "status": "cancelled"}, nil
	}))
	r.With(auth.Require("sales.return.post")).Post("/returns", post(http.StatusCreated, func(r *http.Request, in ReturnInput) (any, error) {
		in.CompanyID = companyOf(r)
		out, err := s.CreateReturn(r.Context(), in)
		if !canSeeCost(r.Context()) {
			out.CostTotal = dec.Zero
		}
		return out, err
	}))
	r.With(auth.Require("sales.return.post"), auth.Require(PermReturnWithoutInvoice)).Post("/returns/without-invoice", post(http.StatusCreated, func(r *http.Request, in NoInvoiceReturnInput) (any, error) {
		in.CompanyID = companyOf(r)
		out, err := s.CreateReturnWithoutInvoice(r.Context(), in)
		if !canSeeCost(r.Context()) {
			out.CostTotal = dec.Zero
			for i := range out.Lines {
				out.Lines[i].UnitCost, out.Lines[i].CostTotal = dec.Zero, dec.Zero
			}
		}
		return out, err
	}))

	// Commissions.
	r.With(auth.Require(PermCommissionView)).Get("/commissions", get(func(r *http.Request) (any, error) {
		f := CommissionFilter{CompanyID: companyOf(r)}
		var err error
		if f.SalespersonID, err = httpx.QueryUUID(r, "salesperson_id"); err != nil {
			return nil, err
		}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if f.Limit, err = httpx.Limit(r, 100, 500); err != nil {
			return nil, err
		}
		var cur CommissionCursor
		if ok, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		} else if ok {
			f.After = &cur
		}
		rep, err := s.Commissions(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if !canSeeCost(r.Context()) {
			// A profit-based base shows the profit.
			for i := range rep.Salespeople {
				rep.Salespeople[i].ProfitBase = dec.Zero
			}
			for i := range rep.Items {
				if rep.Items[i].Basis == "profit" {
					rep.Items[i].Base = dec.Zero
				}
			}
		}
		resp := struct {
			CommissionReport
			NextCursor string `json:"next_cursor,omitempty"`
		}{CommissionReport: rep}
		if rep.NextCursor != nil {
			resp.NextCursor = httpx.EncodeCursor(rep.NextCursor)
		}
		return resp, nil
	}))
	r.With(auth.Require(PermCommissionView)).Get("/commission-rules", get(func(r *http.Request) (any, error) {
		rows, err := s.ListCommissionRules(r.Context(), companyOf(r), r.URL.Query().Get("all") == "true")
		return httpx.Page[CommissionRule]{Items: rows}, err
	}))
	r.With(auth.Require(PermCommissionCreate)).Post("/commission-rules", post(http.StatusCreated, func(r *http.Request, in CommissionRuleInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateCommissionRule(r.Context(), in)
	}))
	// No body needed.
	r.With(auth.Require(PermCommissionEdit)).Post("/commission-rules/{id}/deactivate", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		if err := s.DeactivateCommissionRule(r.Context(), companyOf(r), id); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "is_active": false}, nil
	}))

	// Customer credit.
	r.With(auth.Require("acct.receipt.post")).Post("/receipts", post(http.StatusCreated, func(r *http.Request, in ReceiptInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.ReceivePayment(r.Context(), in)
	}))
	r.With(auth.RequireAny("reports.credit.view", "acct.receipt.view")).Get("/customers/{id}/khata", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		f := KhataFilter{CompanyID: companyOf(r), PartyID: id, Side: r.URL.Query().Get("side")}
		if f.Side != "" && f.Side != "ar" && f.Side != "loan" {
			return nil, apperr.Validation("invalid_query", "side must be ar or loan")
		}
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		return s.Khata(r.Context(), f)
	}))
	r.With(auth.RequireAny("reports.credit.view", "acct.receipt.view")).Get("/customers/{id}/outstanding", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		asOf, err := queryDate(r, "as_of")
		if err != nil {
			return nil, err
		}
		return s.Outstanding(r.Context(), companyOf(r), id, asOf)
	}))
	r.With(auth.Require("reports.credit.view")).Get("/due", get(func(r *http.Request) (any, error) {
		f := DueFilter{CompanyID: companyOf(r), OverdueOnly: r.URL.Query().Get("overdue_only") == "true", Side: r.URL.Query().Get("side")}
		var err error
		if f.Side != "" && f.Side != "ar" && f.Side != "loan" {
			return nil, apperr.Validation("invalid_query", "side must be ar or loan")
		}
		if f.PartyID, err = httpx.QueryUUID(r, "customer_id"); err != nil {
			return nil, err
		}
		if f.AsOf, err = queryDate(r, "as_of"); err != nil {
			return nil, err
		}
		return s.DueList(r.Context(), f)
	}))
	r.With(auth.Require("sales.reminder.create")).Post("/reminders", post(http.StatusCreated, func(r *http.Request, in ReminderInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.AddReminder(r.Context(), in)
		return map[string]any{"id": id}, err
	}))
	r.With(auth.Require("sales.reminder.view")).Get("/customers/{id}/reminders", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		rows, err := s.ListReminders(r.Context(), companyOf(r), id)
		if rows == nil {
			rows = []Reminder{}
		}
		return httpx.Page[Reminder]{Items: rows}, err
	}))
	r.With(auth.Require(PermBadDebtWriteOff)).Post("/write-offs", post(http.StatusCreated, func(r *http.Request, in WriteOffInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.WriteOff(r.Context(), in)
	}))

	// Installments.
	r.With(auth.Require("sales.installment_plan.create")).Post("/invoices/{id}/installments", post(http.StatusCreated, func(r *http.Request, in InstallmentInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.InvoiceID = companyOf(r), id
		return s.CreateInstallmentPlan(r.Context(), in)
	}))
	r.With(auth.Require("sales.installment_plan.view")).Get("/invoices/{id}/installments", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		asOf, err := queryDate(r, "as_of")
		if err != nil {
			return nil, err
		}
		return s.Installments(r.Context(), id, asOf)
	}))
	r.With(auth.Require("sales.installment_plan.post")).Post("/installments/{id}/late-fee", post(http.StatusCreated, func(r *http.Request, in struct {
		Date string `json:"date"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		d, err := parseDate(in.Date)
		if err != nil {
			return nil, err
		}
		return s.ChargeLateFee(r.Context(), id, d)
	}))
	// Recurring invoices ride on the invoice permissions: who may make an invoice may set one to repeat.
	r.With(auth.Require("sales.invoice.view")).Get("/recurring-invoices", get(func(r *http.Request) (any, error) {
		rows, err := s.ListRecurring(r.Context(), companyOf(r))
		return httpx.Page[Recurring]{Items: rows}, err
	}))
	r.With(auth.Require("sales.invoice.create")).Post("/recurring-invoices", post(http.StatusCreated, func(r *http.Request, in RecurringInput) (any, error) {
		return s.CreateRecurring(r.Context(), in)
	}))
	r.With(auth.Require("sales.invoice.create")).Put("/recurring-invoices/{id}/active", post(http.StatusOK, func(r *http.Request, in struct {
		Active bool `json:"active"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SetRecurringActive(r.Context(), id, in.Active)
	}))
	r.With(auth.Require("sales.invoice.create")).Post("/recurring-invoices/run", post(http.StatusOK, func(r *http.Request, in struct {
		Date string `json:"date"`
	}) (any, error) {
		d, err := parseDate(in.Date)
		if err != nil {
			return nil, err
		}
		rows, err := s.RunRecurring(r.Context(), companyOf(r), d)
		return httpx.Page[RecurringRun]{Items: rows}, err
	}))
	r.With(auth.Require("sales.installment_plan.post")).Post("/late-fees/run", post(http.StatusOK, func(r *http.Request, in struct {
		AsOf string `json:"as_of"`
	}) (any, error) {
		d, err := parseDate(in.AsOf)
		if err != nil {
			return nil, err
		}
		rows, err := s.ChargeLateFees(r.Context(), companyOf(r), d)
		if rows == nil {
			rows = []LateFeeResult{}
		}
		return httpx.Page[LateFeeResult]{Items: rows}, err
	}))

	// Cash loans.
	r.With(auth.Require("sales.loan.post")).Post("/loans", post(http.StatusCreated, func(r *http.Request, in LoanInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.LendCash(r.Context(), in)
	}))
	r.With(auth.Require("reports.credit.view")).Get("/loans/summary", get(func(r *http.Request) (any, error) {
		from, err := queryDate(r, "from")
		if err != nil {
			return nil, err
		}
		to, err := queryDate(r, "to")
		if err != nil {
			return nil, err
		}
		asOf, err := queryDate(r, "as_of")
		if err != nil {
			return nil, err
		}
		return s.LoanSummary(r.Context(), companyOf(r), from, to, asOf)
	}))
	r.With(auth.Require("sales.loan.view")).Get("/loans/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetLoan(r.Context(), id)
	}))
	r.With(auth.RequireAny("sales.loan.post", "acct.receipt.post")).Post("/loan-repayments", post(http.StatusCreated, func(r *http.Request, in LoanRepaymentInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.RepayLoan(r.Context(), in)
	}))

	// Goods on approval.
	r.With(auth.Require("sales.approval_note.post")).Post("/approval-notes", post(http.StatusCreated, func(r *http.Request, in ApprovalInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.IssueApproval(r.Context(), in)
	}))
	r.With(auth.Require("sales.approval_note.view")).Get("/approval-notes/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetApproval(r.Context(), id)
	}))
	r.With(auth.Require("sales.approval_note.post")).Post("/approval-notes/{id}/settle", post(http.StatusOK, func(r *http.Request, in SettleInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.NoteID = companyOf(r), id
		out, err := s.SettleApproval(r.Context(), in)
		if out.Invoice != nil {
			h := hideCost(r.Context(), *out.Invoice)
			out.Invoice = &h
		}
		return out, err
	}))
	r.With(auth.Require("sales.approval_note.view")).Get("/on-approval", get(func(r *http.Request) (any, error) {
		cust, err := httpx.QueryUUID(r, "customer_id")
		if err != nil {
			return nil, err
		}
		rows, err := s.ItemsOnApproval(r.Context(), companyOf(r), cust)
		if rows == nil {
			rows = []OnApprovalRow{}
		}
		return httpx.Page[OnApprovalRow]{Items: rows}, err
	}))

	// Advanced chain.
	r.With(auth.Require("sales.quotation.create")).Post("/quotations", post(http.StatusCreated, func(r *http.Request, in QuotationInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateQuotation(r.Context(), in)
	}))
	r.With(auth.Require("sales.order.post")).Post("/orders", post(http.StatusCreated, func(r *http.Request, in OrderInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateSalesOrder(r.Context(), in)
	}))
	r.With(auth.Require("sales.order.cancel")).Post("/orders/{id}/cancel", post(http.StatusOK, func(r *http.Request, in struct {
		Reason string `json:"reason"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		if err := s.CancelOrder(r.Context(), companyOf(r), id, in.Reason); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "status": "cancelled"}, nil
	}))
	// Wholesale (X2, ADR-0049): credit hold release, routes, targets.
	r.With(auth.Require("sales.order.approve")).Post("/orders/{id}/release", post(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.ReleaseOrder(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require("sales.route.view")).Get("/routes", get(func(r *http.Request) (any, error) {
		rows, err := s.ListRoutes(r.Context(), companyOf(r))
		return map[string]any{"items": rows}, err
	}))
	r.With(auth.Require("sales.route.create")).Post("/routes", post(http.StatusCreated, func(r *http.Request, in RouteInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.SaveRoute(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require("sales.route.edit")).Put("/routes/{id}", post(http.StatusOK, func(r *http.Request, in RouteInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.SaveRoute(r.Context(), id, in)
	}))
	r.With(auth.Require("sales.route.view")).Get("/routes/{id}/customers", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		rows, err := s.RouteCustomers(r.Context(), companyOf(r), id)
		return map[string]any{"items": rows}, err
	}))
	r.With(auth.Require("sales.route.edit")).Put("/routes/{id}/customers", post(http.StatusOK, func(r *http.Request, in struct {
		CustomerIDs []uuid.UUID `json:"customer_ids"`
	}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		rows, err := s.SetRouteCustomers(r.Context(), companyOf(r), id, in.CustomerIDs)
		return map[string]any{"items": rows}, err
	}))
	r.With(auth.Require("sales.quick_sale.post")).Post("/schemes/quote", post(http.StatusOK, func(r *http.Request, in SchemeQuoteInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.QuoteSchemes(r.Context(), in)
	}))
	r.With(auth.Require("sales.target.view")).Get("/targets", get(func(r *http.Request) (any, error) {
		rows, err := s.ListTargets(r.Context(), companyOf(r), r.URL.Query().Get("month"))
		return map[string]any{"items": rows}, err
	}))
	r.With(auth.Require("sales.target.edit")).Put("/targets", post(http.StatusOK, func(r *http.Request, in TargetInput) (any, error) {
		in.CompanyID = companyOf(r)
		rows, err := s.SetTarget(r.Context(), in)
		return map[string]any{"items": rows}, err
	}))
	r.With(auth.Require("sales.delivery.post")).Post("/orders/{id}/deliveries", post(http.StatusCreated, func(r *http.Request, in DeliveryInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.OrderID, in.BinsHandled = companyOf(r), id, false
		out, err := s.DeliverOrder(r.Context(), in)
		if !canSeeCost(r.Context()) {
			out.CostTotal = dec.Zero
			for i := range out.Lines {
				out.Lines[i].UnitCost, out.Lines[i].CostTotal = dec.Zero, dec.Zero
			}
		}
		return out, err
	}))

	// Document lists (keyset, newest first): ?customer_id, ?status (comma-separated, "open"
	// for quotations and orders), ?from, ?to, ?limit, ?cursor.
	r.With(auth.Require("sales.quotation.view")).Get("/quotations", get(func(r *http.Request) (any, error) {
		f, err := docFilter(r)
		if err != nil {
			return nil, err
		}
		rows, next, err := s.ListQuotations(r.Context(), f)
		if err != nil {
			return nil, err
		}
		return docPageOf(rows, next), nil
	}))
	r.With(auth.Require("sales.order.view")).Get("/orders", get(func(r *http.Request) (any, error) {
		f, err := docFilter(r)
		if err != nil {
			return nil, err
		}
		rows, next, err := s.ListOrders(r.Context(), f)
		if err != nil {
			return nil, err
		}
		return docPageOf(rows, next), nil
	}))
	r.With(auth.Require("sales.order.view")).Get("/orders/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetOrder(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require("sales.delivery.view")).Get("/deliveries", get(func(r *http.Request) (any, error) {
		f, err := docFilter(r)
		if err != nil {
			return nil, err
		}
		rows, next, err := s.ListDeliveries(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if !canSeeCost(r.Context()) {
			for i := range rows {
				rows[i].CostTotal = dec.Zero
			}
		}
		return docPageOf(rows, next), nil
	}))
	r.With(auth.Require("sales.return.view")).Get("/returns", get(func(r *http.Request) (any, error) {
		f, err := docFilter(r)
		if err != nil {
			return nil, err
		}
		rows, next, err := s.ListReturns(r.Context(), f)
		if err != nil {
			return nil, err
		}
		if !canSeeCost(r.Context()) {
			for i := range rows {
				rows[i].CostTotal = dec.Zero
			}
		}
		return docPageOf(rows, next), nil
	}))
	r.With(auth.Require("sales.invoice.post")).Post("/orders/{id}/invoice", post(http.StatusCreated, func(r *http.Request, in OrderInvoiceInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.OrderID = companyOf(r), id
		out, err := s.InvoiceOrder(r.Context(), in)
		return hideCost(r.Context(), out), err
	}))

	// Profit.
	r.With(auth.Require(PermProfitView)).Get("/profit/{by}", get(func(r *http.Request) (any, error) {
		f := ProfitFilter{CompanyID: companyOf(r)}
		var err error
		if f.From, err = queryDate(r, "from"); err != nil {
			return nil, err
		}
		if f.To, err = queryDate(r, "to"); err != nil {
			return nil, err
		}
		if f.CustomerID, err = httpx.QueryUUID(r, "customer_id"); err != nil {
			return nil, err
		}
		if f.ItemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
			return nil, err
		}
		if f.InvoiceID, err = httpx.QueryUUID(r, "invoice_id"); err != nil {
			return nil, err
		}
		var rows []ProfitRow
		switch chi.URLParam(r, "by") {
		case "lines":
			rows, err = s.ProfitByLine(r.Context(), f)
		case "invoices":
			rows, err = s.ProfitByInvoice(r.Context(), f)
		case "products":
			rows, err = s.ProfitByProduct(r.Context(), f)
		case "customers":
			rows, err = s.ProfitByCustomer(r.Context(), f)
		default:
			return nil, apperr.NotFound("The report")
		}
		if rows == nil {
			rows = []ProfitRow{}
		}
		return httpx.Page[ProfitRow]{Items: rows}, err
	}))
	return r
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

func canSeeCost(ctx context.Context) bool {
	id, _ := tenancy.From(ctx)
	return id.Can(PermProfitView)
}

// hideCost blanks cost and profit for users without sales.profit.view (docs/15 field rules).
func hideCost(ctx context.Context, out SaleResult) SaleResult {
	if canSeeCost(ctx) {
		return out
	}
	out.CostTotal, out.Profit = dec.Zero, dec.Zero
	for i := range out.Lines {
		l := &out.Lines[i]
		l.UnitCost, l.CostTotal, l.Profit = dec.Zero, dec.Zero, dec.Zero
	}
	var w []string
	for _, x := range out.Warnings {
		if x != "below_cost" {
			w = append(w, x)
		}
	}
	out.Warnings = w
	return out
}

// docFilter reads the query of a document list: customer_id, status (comma-separated), from, to,
// limit and cursor.
func docFilter(r *http.Request) (DocFilter, error) {
	f := DocFilter{CompanyID: companyOf(r)}
	var err error
	if f.CustomerID, err = httpx.QueryUUID(r, "customer_id"); err != nil {
		return f, err
	}
	if st := r.URL.Query().Get("status"); st != "" {
		f.Statuses = strings.Split(st, ",")
	}
	if f.From, err = queryDate(r, "from"); err != nil {
		return f, err
	}
	if f.To, err = queryDate(r, "to"); err != nil {
		return f, err
	}
	if f.Limit, err = httpx.Limit(r, 50, 200); err != nil {
		return f, err
	}
	var cur DocCursor
	if ok, err := httpx.DecodeCursor(r, &cur); err != nil {
		return f, err
	} else if ok {
		f.After = &cur
	}
	return f, nil
}

// docPageOf wraps a page of a document list in the list envelope.
func docPageOf[T any](rows []T, next *DocCursor) httpx.Page[T] {
	page := httpx.Page[T]{Items: rows}
	if page.Items == nil {
		page.Items = []T{}
	}
	if next != nil {
		page.NextCursor = httpx.EncodeCursor(next)
	}
	return page
}

func queryDate(r *http.Request, key string) (time.Time, error) {
	s := r.URL.Query().Get(key)
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, apperr.Validation("invalid_query", "Query parameter %q must be a date (YYYY-MM-DD).", key)
	}
	return t, nil
}

// post builds a handler that decodes a JSON body into T, runs fn and writes the result.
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
		httpx.JSON(w, http.StatusOK, out)
	}
}
