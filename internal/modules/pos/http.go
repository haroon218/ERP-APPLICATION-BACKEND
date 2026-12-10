package pos

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Mount registers the POS routes under /pos. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/pos", New(d.Pool).Routes())
}

// Routes returns the POS router. The company is the caller's (X-Company-Id).
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)
	anyPOS := auth.RequireAny(PermSaleCreate, PermShiftOpen, PermShiftClose, PermShiftView, PermRegisterManage)

	// Terminals.
	r.With(auth.Require(PermRegisterManage)).Post("/terminals", post(http.StatusCreated, func(r *http.Request, in TerminalInput) (any, error) {
		return s.CreateTerminal(r.Context(), in)
	}))
	r.With(anyPOS).Get("/terminals", get(func(r *http.Request) (any, error) {
		items, err := s.ListTerminals(r.Context())
		return httpx.Page[Terminal]{Items: items}, err
	}))
	r.With(anyPOS).Get("/terminals/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetTerminal(r.Context(), id)
	}))
	r.With(auth.Require(PermRegisterManage)).Put("/terminals/{id}", post(http.StatusOK, func(r *http.Request, in TerminalInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.UpdateTerminal(r.Context(), id, in)
	}))

	// Item lookup for the register.
	r.With(auth.Require(PermSaleCreate)).Get("/lookup", get(func(r *http.Request) (any, error) {
		terminalID, err := httpx.QueryUUID(r, "terminal_id")
		if err != nil {
			return nil, err
		}
		if terminalID == uuid.Nil {
			return nil, apperr.Validation("invalid_query", "terminal_id is required")
		}
		out, err := s.Lookup(r.Context(), terminalID, r.URL.Query().Get("code"))
		if err == nil && !canSeeCost(r.Context()) {
			out.MinPrice = dec.Zero
		}
		return out, err
	}))

	// Shifts.
	r.With(auth.Require(PermShiftOpen)).Post("/shifts", post(http.StatusCreated, func(r *http.Request, in OpenShiftInput) (any, error) {
		return s.OpenShift(r.Context(), in)
	}))
	r.With(anyPOS).Get("/shifts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetShift(r.Context(), id)
	}))
	r.With(auth.RequireAny(PermShiftView, PermShiftClose)).Get("/shifts/{id}/x-report", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.XReport(r.Context(), id)
	}))
	r.With(auth.RequireAny(PermShiftView, PermShiftClose)).Get("/shifts/{id}/z-report", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.ZReport(r.Context(), id)
	}))
	r.With(auth.Require(PermShiftClose)).Post("/shifts/{id}/close", post(http.StatusOK, func(r *http.Request, in CloseShiftInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.ShiftID = id
		return s.CloseShift(r.Context(), in)
	}))
	r.With(auth.Require(PermCashMove)).Post("/shifts/{id}/cash-movements", post(http.StatusCreated, func(r *http.Request, in CashMovementInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.ShiftID = id
		return s.MoveCash(r.Context(), in)
	}))

	// Selling, voids, returns.
	r.With(auth.Require(PermSaleCreate)).Post("/sales", post(http.StatusCreated, func(r *http.Request, in SaleInput) (any, error) {
		out, err := s.Sell(r.Context(), in)
		return hideCost(r.Context(), out), err
	}))
	r.With(auth.Require(PermSaleVoid)).Post("/receipts/{id}/void", post(http.StatusOK, func(r *http.Request, in VoidInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.InvoiceID = id
		if err := s.Void(r.Context(), in); err != nil {
			return nil, err
		}
		return map[string]any{"invoice_id": id, "status": "cancelled"}, nil
	}))
	r.With(auth.Require(PermReturnCreate)).Post("/returns", post(http.StatusCreated, func(r *http.Request, in ReturnInput) (any, error) {
		out, err := s.Return(r.Context(), in)
		if !canSeeCost(r.Context()) {
			out.CostTotal = dec.Zero
		}
		return out, err
	}))

	// Held carts.
	r.With(auth.Require(PermSaleCreate)).Post("/held-carts", post(http.StatusCreated, func(r *http.Request, in HoldInput) (any, error) {
		return s.Hold(r.Context(), in)
	}))
	r.With(auth.Require(PermSaleCreate)).Get("/held-carts", get(func(r *http.Request) (any, error) {
		terminalID, err := httpx.QueryUUID(r, "terminal_id")
		if err != nil {
			return nil, err
		}
		if terminalID == uuid.Nil {
			return nil, apperr.Validation("invalid_query", "terminal_id is required")
		}
		items, err := s.ListHeld(r.Context(), terminalID)
		return httpx.Page[HeldCart]{Items: items}, err
	}))
	r.With(auth.Require(PermSaleCreate)).Post("/held-carts/{id}/resume", post(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.Resume(r.Context(), id)
	}))
	r.With(auth.Require(PermSaleCreate)).Delete("/held-carts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.Discard(r.Context(), id)
	}))

	// Offline sync.
	r.With(auth.Require(PermSaleCreate)).Post("/sync", post(http.StatusOK, func(r *http.Request, in SyncInput) (any, error) {
		return s.Sync(r.Context(), in)
	}))
	r.With(auth.RequireAny(PermShiftClose, PermShiftView)).Get("/sync/failed", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		items, err := s.FailedSync(r.Context(), limit)
		return httpx.Page[FailedItem]{Items: items}, err
	}))
	return r
}

func canSeeCost(ctx context.Context) bool {
	id, _ := tenancy.From(ctx)
	return id.Can(sales.PermProfitView)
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
	w := out.Warnings[:0:0]
	for _, x := range out.Warnings {
		if x != "below_cost" {
			w = append(w, x)
		}
	}
	out.Warnings = w
	return out
}

// post builds a handler that decodes a JSON body into T, runs fn and writes the result.
func post[T any](status int, fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if r.ContentLength != 0 {
			if err := httpx.Decode(w, r, &in); err != nil {
				httpx.Error(w, r, err)
				return
			}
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
