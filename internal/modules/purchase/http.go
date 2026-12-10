package purchase

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Mount registers the purchase routes under /purchase. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/purchase", (&Service{Pool: d.Pool}).Routes())
}

// Routes returns the purchase API, rooted at the module (mount it under /purchase). The company is
// the one in the caller's identity (X-Company-Id). Dates in JSON bodies are YYYY-MM-DD (an RFC 3339
// timestamp is accepted; its date part is used).
//
//	POST /quick-purchases                       purchase.quick_purchase.create
//	POST /quick-purchases/preview               purchase.quick_purchase.create (nothing is saved)
//	GET  /vendor-bills                          purchase.bill.view   (vendor_id, status, from, to, limit)
//	GET  /vendor-bills/{id}                     purchase.bill.view
//	GET  /vendor-bills/{id}/match               purchase.bill.view   (3-way match)
//	POST /vendor-bills/{id}/cancel              purchase.bill.cancel {reason}
//	POST /vendor-bills/{id}/landed-costs        inventory.landed_cost.create
//	POST /returns                               purchase.return.create
//	POST /vendor-payments                       acct.payment.create
//	GET  /vendors/{id}/ledger                   purchase.bill.view   (from, to)
//	GET  /payables                              purchase.bill.view   (vendor_id, as_of, overdue=true)
//	POST /orders                                purchase.order.create
//	GET  /orders · GET /orders/{id}             purchase.order.view
//	PUT  /orders/{id}?version=n                 purchase.order.edit
//	POST /orders/{id}/submit|reopen|close       purchase.order.edit
//	POST /orders/{id}/approve                   purchase.order.approve
//	POST /orders/{id}/cancel                    purchase.order.cancel
//	POST /orders/{id}/receive                   purchase.grn.create
//	GET  /grns/{id}                             purchase.grn.view
//	POST /grns/{id}/bill                        purchase.bill.create (accept_variance also needs purchase.bill.override_match)
//	POST /grns/{id}/cancel                      purchase.grn.cancel
//	POST /requisitions                          purchase.requisition.create
//	POST /requisitions/{id}/submit|close        purchase.requisition.edit
//	POST /requisitions/{id}/approve             purchase.requisition.approve
//	POST /requisitions/{id}/cancel              purchase.requisition.cancel
//	POST /rfqs                                  purchase.rfq.create
//	GET  /rfqs/{id}/comparison                  purchase.rfq.view
//	POST /vendor-quotations                     purchase.rfq.edit
//	POST /vendor-quotations/{id}/award          purchase.rfq.approve + purchase.order.create
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)
	need := func(perm string) chi.Router { return r.With(auth.Require(perm)) }

	need("purchase.quick_purchase.create").Post("/quick-purchases", s.hQuickPurchase(false))
	need("purchase.quick_purchase.create").Post("/quick-purchases/preview", s.hQuickPurchase(true))
	need("purchase.bill.view").Get("/vendor-bills", s.hListBills)
	need("purchase.bill.view").Get("/vendor-bills/{id}", s.hGetBill)
	need("purchase.bill.view").Get("/vendor-bills/{id}/match", s.hMatch)
	need("purchase.bill.cancel").Post("/vendor-bills/{id}/cancel", s.hCancelBill)
	need("inventory.landed_cost.create").Post("/vendor-bills/{id}/landed-costs", s.hLandedCost)
	need("purchase.return.create").Post("/returns", s.hReturn)
	need("acct.payment.create").Post("/vendor-payments", s.hPayVendor)
	need("purchase.bill.view").Get("/vendors/{id}/ledger", s.hVendorLedger)
	need("purchase.bill.view").Get("/payables", s.hPayables)

	need("purchase.order.create").Post("/orders", s.hCreateOrder)
	need("purchase.order.view").Get("/orders", s.hListOrders)
	need("purchase.order.view").Get("/orders/{id}", s.hGetOrder)
	need("purchase.order.edit").Put("/orders/{id}", s.hUpdateOrder)
	for action, perm := range map[string]string{
		ActionSubmit: "purchase.order.edit", ActionReopen: "purchase.order.edit", ActionClose: "purchase.order.edit",
		ActionApprove: PermApproveOrder, ActionCancel: "purchase.order.cancel",
	} {
		need(perm).Post("/orders/{id}/"+action, s.hOrderAction(action))
	}
	need("purchase.grn.create").Post("/orders/{id}/receive", s.hReceive)
	need("purchase.grn.view").Get("/grns/{id}", s.hGetGRN)
	need("purchase.bill.create").Post("/grns/{id}/bill", s.hBillGRN)
	need("purchase.grn.cancel").Post("/grns/{id}/cancel", s.hCancelGRN)

	need("purchase.requisition.create").Post("/requisitions", s.hCreateRequisition)
	for action, perm := range map[string]string{
		ActionSubmit: "purchase.requisition.edit", ActionClose: "purchase.requisition.edit",
		ActionApprove: "purchase.requisition.approve", ActionCancel: "purchase.requisition.cancel",
	} {
		need(perm).Post("/requisitions/{id}/"+action, s.hRequisitionAction(action))
	}
	need("purchase.rfq.create").Post("/rfqs", s.hCreateRFQ)
	need("purchase.rfq.view").Get("/rfqs/{id}/comparison", s.hComparison)
	need("purchase.rfq.edit").Post("/vendor-quotations", s.hAddQuotation)
	r.With(auth.Require("purchase.rfq.approve"), auth.Require("purchase.order.create")).Post("/vendor-quotations/{id}/award", s.hAward)
	return r
}

// ---- helpers ----

// optDate parses an optional date.
func optDate(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := parseDate(s)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// reqDate parses a date that defaults to today when empty.
func reqDate(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return parseDate(s)
}

// readOptional decodes a body that may be empty.
func readOptional(w http.ResponseWriter, r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	return httpx.Decode(w, r, v)
}

// run calls fn and writes its result with status, or the error as a problem.
func run[T any](w http.ResponseWriter, r *http.Request, status int, fn func() (T, error)) {
	out, err := fn()
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, status, out)
}

// body decodes the JSON body into in, then runs fn.
func body[T any](w http.ResponseWriter, r *http.Request, in any, status int, fn func() (T, error)) {
	if err := httpx.Decode(w, r, in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	run(w, r, status, fn)
}

// ---- request bodies ----

type quickLineBody struct {
	QuickPurchaseLine
	ExpiryDate string `json:"expiry_date"`
}

type quickBody struct {
	QuickPurchaseInput
	DocDate string          `json:"doc_date"`
	DueDate string          `json:"due_date"`
	Lines   []quickLineBody `json:"lines"`
}

func (b quickBody) input() (QuickPurchaseInput, error) {
	in := b.QuickPurchaseInput
	var err error
	if in.Date, err = reqDate(b.DocDate); err != nil {
		return in, err
	}
	if in.DueDate, err = optDate(b.DueDate); err != nil {
		return in, err
	}
	in.Lines = make([]QuickPurchaseLine, len(b.Lines))
	for i, l := range b.Lines {
		in.Lines[i] = l.QuickPurchaseLine
		if in.Lines[i].ExpiryDate, err = optDate(l.ExpiryDate); err != nil {
			return in, err
		}
	}
	return in, nil
}

var errPreview = errors.New("preview")

func (s *Service) hQuickPurchase(preview bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var b quickBody
		status := http.StatusCreated
		if preview {
			status = http.StatusOK
		}
		body(w, r, &b, status, func() (PurchaseResult, error) {
			in, err := b.input()
			if err != nil {
				return PurchaseResult{}, err
			}
			if !preview {
				return s.QuickPurchase(r.Context(), in)
			}
			// A preview runs the whole posting and rolls the transaction back.
			var out PurchaseResult
			err = tenancy.WithTx(r.Context(), s.Pool, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				if out, err = QuickPurchaseTx(ctx, tx, in); err != nil {
					return err
				}
				return errPreview
			})
			if errors.Is(err, errPreview) {
				err = nil
			}
			return out, err
		})
	}
}

func (s *Service) hListBills(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Bill], error) {
		q := r.URL.Query()
		vendorID, err := httpx.QueryUUID(r, "vendor_id")
		if err != nil {
			return httpx.Page[Bill]{}, err
		}
		from, err := optDate(q.Get("from"))
		if err != nil {
			return httpx.Page[Bill]{}, err
		}
		to, err := optDate(q.Get("to"))
		if err != nil {
			return httpx.Page[Bill]{}, err
		}
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return httpx.Page[Bill]{}, err
		}
		items, err := s.ListBills(r.Context(), BillFilter{VendorID: vendorID, Status: q.Get("status"), From: from, To: to, Limit: limit})
		return httpx.Page[Bill]{Items: items}, err
	})
}

func (s *Service) hGetBill(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Bill, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Bill{}, err
		}
		return s.GetBill(r.Context(), id)
	})
}

func (s *Service) hMatch(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Match, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Match{}, err
		}
		return s.MatchBill(r.Context(), id)
	})
}

type cancelBody struct {
	Reason string `json:"reason"`
	Date   string `json:"date"`
}

func (b cancelBody) input(r *http.Request) (CancelInput, error) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		return CancelInput{}, err
	}
	date, err := reqDate(b.Date)
	return CancelInput{ID: id, Reason: b.Reason, Date: date}, err
}

func (s *Service) hCancelBill(w http.ResponseWriter, r *http.Request) {
	var b cancelBody
	body(w, r, &b, http.StatusOK, func() (Bill, error) {
		in, err := b.input(r)
		if err != nil {
			return Bill{}, err
		}
		return s.CancelBill(r.Context(), in)
	})
}

func (s *Service) hCancelGRN(w http.ResponseWriter, r *http.Request) {
	var b cancelBody
	body(w, r, &b, http.StatusOK, func() (GRN, error) {
		in, err := b.input(r)
		if err != nil {
			return GRN{}, err
		}
		return s.CancelGRN(r.Context(), in)
	})
}

func (s *Service) hLandedCost(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Date    string        `json:"doc_date"`
		Charges []ChargeInput `json:"charges"`
	}
	body(w, r, &b, http.StatusCreated, func() (httpx.Page[LandedCost], error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return httpx.Page[LandedCost]{}, err
		}
		date, err := reqDate(b.Date)
		if err != nil {
			return httpx.Page[LandedCost]{}, err
		}
		items, err := s.AddLandedCost(r.Context(), LandedCostInput{BillID: id, Date: date, Charges: b.Charges})
		return httpx.Page[LandedCost]{Items: items}, err
	})
}

func (s *Service) hReturn(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ReturnInput
		DocDate string `json:"doc_date"`
	}
	body(w, r, &b, http.StatusCreated, func() (ReturnResult, error) {
		var err error
		if b.ReturnInput.Date, err = reqDate(b.DocDate); err != nil {
			return ReturnResult{}, err
		}
		return s.ReturnPurchase(r.Context(), b.ReturnInput)
	})
}

func (s *Service) hPayVendor(w http.ResponseWriter, r *http.Request) {
	var b struct {
		PayVendorInput
		DocDate string `json:"doc_date"`
	}
	body(w, r, &b, http.StatusCreated, func() (acct.PaymentResult, error) {
		var err error
		if b.PayVendorInput.Date, err = reqDate(b.DocDate); err != nil {
			return acct.PaymentResult{}, err
		}
		if len(b.Allocations) > 0 {
			if err := auth.Check(r.Context(), "acct.payment.allocate"); err != nil {
				return acct.PaymentResult{}, err
			}
		}
		return s.PayVendor(r.Context(), b.PayVendorInput)
	})
}

func (s *Service) hVendorLedger(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (VendorLedger, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return VendorLedger{}, err
		}
		from, err := optDate(r.URL.Query().Get("from"))
		if err != nil {
			return VendorLedger{}, err
		}
		to, err := optDate(r.URL.Query().Get("to"))
		if err != nil {
			return VendorLedger{}, err
		}
		return s.VendorLedger(r.Context(), id, from, to)
	})
}

func (s *Service) hPayables(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Payable], error) {
		q := r.URL.Query()
		vendorID, err := httpx.QueryUUID(r, "vendor_id")
		if err != nil {
			return httpx.Page[Payable]{}, err
		}
		asOf, err := reqDate(q.Get("as_of"))
		if err != nil {
			return httpx.Page[Payable]{}, err
		}
		items, err := s.Payables(r.Context(), PayablesFilter{VendorID: vendorID, AsOf: asOf, OverdueOnly: q.Get("overdue") == "true"})
		return httpx.Page[Payable]{Items: items}, err
	})
}

type orderBody struct {
	OrderInput
	DocDate      string `json:"doc_date"`
	ExpectedDate string `json:"expected_date"`
}

func (b orderBody) input() (OrderInput, error) {
	in := b.OrderInput
	var err error
	if in.Date, err = reqDate(b.DocDate); err != nil {
		return in, err
	}
	in.ExpectedDate, err = optDate(b.ExpectedDate)
	return in, err
}

func (s *Service) hCreateOrder(w http.ResponseWriter, r *http.Request) {
	var b orderBody
	body(w, r, &b, http.StatusCreated, func() (Order, error) {
		in, err := b.input()
		if err != nil {
			return Order{}, err
		}
		return s.CreateOrder(r.Context(), in)
	})
}

func (s *Service) hUpdateOrder(w http.ResponseWriter, r *http.Request) {
	var b orderBody
	body(w, r, &b, http.StatusOK, func() (Order, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Order{}, err
		}
		version, err := strconv.Atoi(r.URL.Query().Get("version"))
		if err != nil {
			return Order{}, apperr.Validation("version_required", "give the version of the order you are changing (?version=n)")
		}
		in, err := b.input()
		if err != nil {
			return Order{}, err
		}
		return s.UpdateOrder(r.Context(), id, version, in)
	})
}

func (s *Service) hListOrders(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (httpx.Page[Order], error) {
		vendorID, err := httpx.QueryUUID(r, "vendor_id")
		if err != nil {
			return httpx.Page[Order]{}, err
		}
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return httpx.Page[Order]{}, err
		}
		items, err := s.ListOrders(r.Context(), r.URL.Query().Get("status"), vendorID, limit)
		return httpx.Page[Order]{Items: items}, err
	})
}

func (s *Service) hGetOrder(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Order, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Order{}, err
		}
		return s.GetOrder(r.Context(), id)
	})
}

type actionBody struct {
	Version int    `json:"version"`
	Reason  string `json:"reason"`
}

func (s *Service) hOrderAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		run(w, r, http.StatusOK, func() (Order, error) {
			id, err := httpx.PathUUID(r, "id")
			if err != nil {
				return Order{}, err
			}
			var b actionBody
			if err := readOptional(w, r, &b); err != nil {
				return Order{}, err
			}
			return s.SetOrderStatus(r.Context(), id, action, b.Version, b.Reason)
		})
	}
}

func (s *Service) hReceive(w http.ResponseWriter, r *http.Request) {
	type lineBody struct {
		ReceiveLine
		ExpiryDate string `json:"expiry_date"`
	}
	var b struct {
		ReceiveInput
		DocDate string     `json:"doc_date"`
		Lines   []lineBody `json:"lines"`
	}
	run(w, r, http.StatusCreated, func() (GRN, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return GRN{}, err
		}
		if err := readOptional(w, r, &b); err != nil {
			return GRN{}, err
		}
		in := b.ReceiveInput
		in.OrderID = id
		if in.Date, err = reqDate(b.DocDate); err != nil {
			return GRN{}, err
		}
		in.Lines = make([]ReceiveLine, len(b.Lines))
		for i, l := range b.Lines {
			in.Lines[i] = l.ReceiveLine
			if in.Lines[i].ExpiryDate, err = optDate(l.ExpiryDate); err != nil {
				return GRN{}, err
			}
		}
		return s.ReceiveGoods(r.Context(), in)
	})
}

func (s *Service) hGetGRN(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (GRN, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return GRN{}, err
		}
		return s.GetGRN(r.Context(), id)
	})
}

func (s *Service) hBillGRN(w http.ResponseWriter, r *http.Request) {
	var b struct {
		BillGRNInput
		DocDate string `json:"doc_date"`
		DueDate string `json:"due_date"`
	}
	run(w, r, http.StatusCreated, func() (PurchaseResult, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return PurchaseResult{}, err
		}
		if err := readOptional(w, r, &b); err != nil {
			return PurchaseResult{}, err
		}
		in := b.BillGRNInput
		in.GRNID = id
		if in.Date, err = reqDate(b.DocDate); err != nil {
			return PurchaseResult{}, err
		}
		if in.DueDate, err = optDate(b.DueDate); err != nil {
			return PurchaseResult{}, err
		}
		return s.BillGRN(r.Context(), in)
	})
}

func (s *Service) hCreateRequisition(w http.ResponseWriter, r *http.Request) {
	var b struct {
		RequisitionInput
		DocDate  string `json:"doc_date"`
		NeededBy string `json:"needed_by"`
	}
	body(w, r, &b, http.StatusCreated, func() (Requisition, error) {
		in := b.RequisitionInput
		var err error
		if in.Date, err = reqDate(b.DocDate); err != nil {
			return Requisition{}, err
		}
		if in.NeededBy, err = optDate(b.NeededBy); err != nil {
			return Requisition{}, err
		}
		return s.CreateRequisition(r.Context(), in)
	})
}

type statusResult struct {
	ID     uuid.UUID `json:"id"`
	Status string    `json:"status"`
}

func (s *Service) hRequisitionAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		run(w, r, http.StatusOK, func() (statusResult, error) {
			id, err := httpx.PathUUID(r, "id")
			if err != nil {
				return statusResult{}, err
			}
			var b actionBody
			if err := readOptional(w, r, &b); err != nil {
				return statusResult{}, err
			}
			status, err := s.SetRequisitionStatus(r.Context(), id, action, b.Version)
			return statusResult{ID: id, Status: status}, err
		})
	}
}

func (s *Service) hCreateRFQ(w http.ResponseWriter, r *http.Request) {
	var b struct {
		RFQInput
		DocDate string `json:"doc_date"`
	}
	body(w, r, &b, http.StatusCreated, func() (RFQ, error) {
		in := b.RFQInput
		var err error
		if in.Date, err = reqDate(b.DocDate); err != nil {
			return RFQ{}, err
		}
		return s.CreateRFQ(r.Context(), in)
	})
}

func (s *Service) hComparison(w http.ResponseWriter, r *http.Request) {
	run(w, r, http.StatusOK, func() (Comparison, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Comparison{}, err
		}
		return s.CompareQuotations(r.Context(), id)
	})
}

func (s *Service) hAddQuotation(w http.ResponseWriter, r *http.Request) {
	var b struct {
		QuotationInput
		DocDate    string `json:"doc_date"`
		ValidUntil string `json:"valid_until"`
	}
	body(w, r, &b, http.StatusCreated, func() (Quotation, error) {
		in := b.QuotationInput
		var err error
		if in.Date, err = reqDate(b.DocDate); err != nil {
			return Quotation{}, err
		}
		if in.ValidUntil, err = optDate(b.ValidUntil); err != nil {
			return Quotation{}, err
		}
		return s.AddQuotation(r.Context(), in)
	})
}

func (s *Service) hAward(w http.ResponseWriter, r *http.Request) {
	var b struct {
		WarehouseID uuid.UUID `json:"warehouse_id"`
		DocDate     string    `json:"doc_date"`
	}
	run(w, r, http.StatusCreated, func() (Order, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return Order{}, err
		}
		if err := readOptional(w, r, &b); err != nil {
			return Order{}, err
		}
		date, err := reqDate(b.DocDate)
		if err != nil {
			return Order{}, err
		}
		return s.AwardQuotation(r.Context(), id, b.WarehouseID, date)
	})
}
