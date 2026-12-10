package mfg

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Mount registers the manufacturing routes under /mfg. It satisfies httpx.Module.
// Handlers only decode, check the permission, call the service and encode. The company is the one
// in the caller's identity (X-Company-Id). Dates in JSON bodies are RFC 3339.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/mfg", (&Service{Pool: d.Pool}).Routes())
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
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

// itemLot reads the item_id (required), lot_id and qty query parameters.
func itemLot(r *http.Request) (itemID, lotID uuid.UUID, qty dec.Decimal, err error) {
	if itemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
		return
	}
	if itemID == uuid.Nil {
		err = apperr.Validation("invalid_query", "Query parameter %q is required.", "item_id")
		return
	}
	if lotID, err = httpx.QueryUUID(r, "lot_id"); err != nil {
		return
	}
	if s := r.URL.Query().Get("qty"); s != "" {
		if qty, err = decimal.NewFromString(s); err != nil {
			err = apperr.Validation("invalid_query", "Query parameter %q must be a number.", "qty")
		}
	}
	return
}

// Routes returns the manufacturing API, rooted at the module (mount it under /mfg).
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	// Recipes.
	r.With(auth.Require("mfg.bom.create")).Post("/boms", post(http.StatusCreated, func(r *http.Request, in BomInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateBom(r.Context(), in)
	}))
	r.With(auth.Require("mfg.bom.view")).Get("/boms/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetBom(r.Context(), id)
	}))
	r.With(auth.Require("mfg.bom.view")).Get("/items/{id}/bom", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.DefaultBom(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require("mfg.costing.view")).Get("/items/{id}/costing-card", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.CostingCard(r.Context(), companyOf(r), id)
	}))

	// Quick Assembly, unpack, break bulk, mix, repack.
	r.With(auth.Require("mfg.assembly.create")).Post("/assemblies", post(http.StatusCreated, func(r *http.Request, in AssembleInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.Assemble(r.Context(), in)
	}))
	r.With(auth.Require("mfg.assembly.create")).Post("/unpacks", post(http.StatusCreated, func(r *http.Request, in UnpackInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.Unpack(r.Context(), in)
	}))
	r.With(auth.Require("mfg.assembly.create")).Post("/break-bulks", post(http.StatusCreated, func(r *http.Request, in BreakBulkInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.BreakBulk(r.Context(), in)
	}))
	r.With(auth.Require("mfg.assembly.create")).Post("/mixes", post(http.StatusCreated, func(r *http.Request, in MixInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.Mix(r.Context(), in)
	}))
	r.With(auth.Require("mfg.assembly.create")).Post("/repacks", post(http.StatusCreated, func(r *http.Request, in RepackInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.Repack(r.Context(), in)
	}))

	// Costing and traceability.
	r.With(auth.Require("mfg.costing.view")).Get("/lot-cost-breakdown", get(func(r *http.Request) (any, error) {
		itemID, lotID, qty, err := itemLot(r)
		if err != nil {
			return nil, err
		}
		return s.LotCostBreakdown(r.Context(), companyOf(r), itemID, lotID, qty)
	}))
	r.With(auth.Require("mfg.assembly.view")).Get("/trace/backward", get(func(r *http.Request) (any, error) {
		itemID, lotID, _, err := itemLot(r)
		if err != nil {
			return nil, err
		}
		return s.TraceBackward(r.Context(), companyOf(r), itemID, lotID)
	}))
	r.With(auth.Require("mfg.assembly.view")).Get("/trace/forward", get(func(r *http.Request) (any, error) {
		itemID, lotID, _, err := itemLot(r)
		if err != nil {
			return nil, err
		}
		return s.TraceForward(r.Context(), companyOf(r), itemID, lotID)
	}))

	// Full manufacturing.
	r.With(auth.Require("mfg.work_center.create")).Post("/work-centers", post(http.StatusCreated, func(r *http.Request, in WorkCenterInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreateWorkCenter(r.Context(), in)
		return map[string]uuid.UUID{"id": id}, err
	}))
	r.With(auth.Require("mfg.routing.create")).Post("/routings", post(http.StatusCreated, func(r *http.Request, in RoutingInput) (any, error) {
		in.CompanyID = companyOf(r)
		id, err := s.CreateRouting(r.Context(), in)
		return map[string]uuid.UUID{"id": id}, err
	}))
	r.With(auth.Require("mfg.work_order.create")).Post("/work-orders", post(http.StatusCreated, func(r *http.Request, in WorkOrderInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateWorkOrder(r.Context(), in)
	}))
	r.With(auth.Require("mfg.work_order.view")).Get("/work-orders/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetWorkOrder(r.Context(), id)
	}))
	r.With(auth.Require("mfg.work_order.release")).Post("/work-orders/{id}/release", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.ReleaseWorkOrder(r.Context(), id)
	}))
	r.With(auth.Require("mfg.work_order.cancel")).Post("/work-orders/{id}/cancel", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.CancelWorkOrder(r.Context(), id)
	}))
	r.With(auth.Require("mfg.work_order.post")).Post("/work-orders/{id}/issues", post(http.StatusCreated, func(r *http.Request, in IssueInput) (any, error) {
		var err error
		if in.WorkOrderID, err = httpx.PathUUID(r, "id"); err != nil {
			return nil, err
		}
		return s.IssueMaterials(r.Context(), in)
	}))
	r.With(auth.Require("mfg.work_order.edit")).Post("/work-orders/{id}/operations", post(http.StatusOK, func(r *http.Request, in OperationInput) (any, error) {
		var err error
		if in.WorkOrderID, err = httpx.PathUUID(r, "id"); err != nil {
			return nil, err
		}
		return s.RecordOperation(r.Context(), in)
	}))
	r.With(auth.Require("mfg.work_order.post")).Post("/work-orders/{id}/completions", post(http.StatusCreated, func(r *http.Request, in CompleteInput) (any, error) {
		var err error
		if in.WorkOrderID, err = httpx.PathUUID(r, "id"); err != nil {
			return nil, err
		}
		return s.CompleteWorkOrder(r.Context(), in)
	}))
	r.With(auth.Require("mfg.work_order.close")).Post("/work-orders/{id}/close", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.CloseWorkOrder(r.Context(), id, time.Time{})
	}))
	r.With(auth.Require("mfg.mrp.run")).Post("/mrp-runs", post(http.StatusCreated, func(r *http.Request, in MRPInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.RunMRP(r.Context(), in)
	}))
	r.With(auth.Require("mfg.subcontract.create")).Post("/subcontract-orders", post(http.StatusCreated, func(r *http.Request, in SubcontractInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.SendSubcontract(r.Context(), in)
	}))
	r.With(auth.Require("mfg.subcontract.post")).Post("/subcontract-orders/{id}/receipts", post(http.StatusCreated, func(r *http.Request, in SubcontractReceiveInput) (any, error) {
		var err error
		if in.OrderID, err = httpx.PathUUID(r, "id"); err != nil {
			return nil, err
		}
		return s.ReceiveSubcontract(r.Context(), in)
	}))
	return r
}
