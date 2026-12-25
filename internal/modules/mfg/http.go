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

// optionalBody is post with a body that may be left out (status 200): no body decodes as the
// zero T.
func optionalBody[T any](fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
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
		httpx.JSON(w, http.StatusOK, out)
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

// queryDate reads an optional YYYY-MM-DD query parameter.
func queryDate(r *http.Request, name string) (*time.Time, error) {
	s := r.URL.Query().Get(name)
	if s == "" {
		return nil, nil
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, apperr.Validation("invalid_query", "Query parameter %q must be a date (YYYY-MM-DD).", name)
	}
	return &d, nil
}

// listArgs reads limit, cursor (a DocCursor), from and to.
func listArgs(r *http.Request) (limit int, after *DocCursor, from, to *time.Time, err error) {
	if limit, err = httpx.Limit(r, 50, 200); err != nil {
		return
	}
	var cur DocCursor
	var ok bool
	if ok, err = httpx.DecodeCursor(r, &cur); err != nil {
		return
	} else if ok {
		after = &cur
	}
	if from, err = queryDate(r, "from"); err != nil {
		return
	}
	to, err = queryDate(r, "to")
	return
}

// Routes returns the manufacturing API, rooted at the module (mount it under /mfg).
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	// Lists: keyset pagination, ?limit= and ?cursor= (next_cursor of the previous page).
	r.With(auth.Require("mfg.bom.view")).Get("/boms", get(func(r *http.Request) (any, error) {
		f := BomFilter{CompanyID: companyOf(r), Status: r.URL.Query().Get("status"), Kind: r.URL.Query().Get("kind")}
		var err error
		if f.ItemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
			return nil, err
		}
		if f.Limit, err = httpx.Limit(r, 50, 200); err != nil {
			return nil, err
		}
		var cur BomCursor
		if ok, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		} else if ok {
			f.After = &cur
		}
		return s.ListBoms(r.Context(), f)
	}))
	r.With(auth.Require("mfg.assembly.view")).Get("/transformations", get(func(r *http.Request) (any, error) {
		f := TransformationFilter{CompanyID: companyOf(r), Kind: r.URL.Query().Get("kind"), Status: r.URL.Query().Get("status")}
		var err error
		if f.ItemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
			return nil, err
		}
		if f.Limit, f.After, f.From, f.To, err = listArgs(r); err != nil {
			return nil, err
		}
		return s.ListTransformations(r.Context(), f)
	}))
	r.With(auth.Require("mfg.assembly.view")).Get("/transformations/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetTransformation(r.Context(), id)
	}))
	r.With(auth.Require("mfg.assembly.cancel")).Post("/transformations/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		var in CancelInput
		if r.ContentLength != 0 { // the body ({date, reason}) is optional
			if err := httpx.Decode(w, r, &in); err != nil {
				httpx.Error(w, r, err)
				return
			}
		}
		var err error
		if in.ID, err = httpx.PathUUID(r, "id"); err != nil {
			httpx.Error(w, r, err)
			return
		}
		out, err := s.CancelTransformation(r.Context(), in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	})
	r.With(auth.Require("mfg.work_order.view")).Get("/work-orders", get(func(r *http.Request) (any, error) {
		f := WorkOrderFilter{CompanyID: companyOf(r), Status: r.URL.Query().Get("status")}
		var err error
		if f.ItemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
			return nil, err
		}
		if f.Limit, f.After, f.From, f.To, err = listArgs(r); err != nil {
			return nil, err
		}
		return s.ListWorkOrders(r.Context(), f)
	}))
	r.With(auth.Require("mfg.subcontract.view")).Get("/subcontract-orders", get(func(r *http.Request) (any, error) {
		f := SubcontractFilter{CompanyID: companyOf(r), Status: r.URL.Query().Get("status")}
		var err error
		if f.VendorID, err = httpx.QueryUUID(r, "vendor_id"); err != nil {
			return nil, err
		}
		if f.ItemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
			return nil, err
		}
		if f.Limit, f.After, _, _, err = listArgs(r); err != nil {
			return nil, err
		}
		return s.ListSubcontractOrders(r.Context(), f)
	}))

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
		// ?date=YYYY-MM-DD returns the version valid on that date (ADR-0015).
		on, err := queryDate(r, "date")
		if err != nil {
			return nil, err
		}
		if on != nil {
			return s.BomOn(r.Context(), companyOf(r), id, *on)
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
	// Batch plan (process, X9): what a batch takes by the strength of its lots; POST /assemblies makes it.
	r.With(auth.Require("mfg.assembly.view")).Post("/batch-plan", post(http.StatusOK, func(r *http.Request, in BatchPlanInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.PlanBatch(r.Context(), in)
	}))
	// Bake plan (bakery, X4).
	r.With(auth.Require("mfg.assembly.view")).Post("/bake-plan", post(http.StatusOK, func(r *http.Request, in BakePlanInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.PlanBake(r.Context(), in)
	}))
	r.With(auth.Require("mfg.assembly.create")).Post("/bakes", post(http.StatusCreated, func(r *http.Request, in BakeInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.Bake(r.Context(), in)
	}))
	r.With(auth.Require("mfg.assembly.create")).Post("/disassemblies", post(http.StatusCreated, func(r *http.Request, in DisassembleInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.Disassemble(r.Context(), in)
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
	r.With(auth.Require("mfg.work_center.view")).Get("/work-centers", get(func(r *http.Request) (any, error) {
		rows, err := s.ListWorkCenters(r.Context(), companyOf(r))
		return httpx.Page[WorkCenter]{Items: rows}, err
	}))
	r.With(auth.Require("mfg.routing.view")).Get("/routings", get(func(r *http.Request) (any, error) {
		itemID, err := httpx.QueryUUID(r, "item_id")
		if err != nil {
			return nil, err
		}
		rows, err := s.ListRoutings(r.Context(), companyOf(r), itemID)
		return httpx.Page[Routing]{Items: rows}, err
	}))
	r.With(auth.Require("mfg.mrp.view")).Get("/mrp-suggestions", get(func(r *http.Request) (any, error) {
		return s.LatestSuggestions(r.Context(), companyOf(r))
	}))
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
	r.With(auth.Require("mfg.work_center.edit")).Put("/work-centers/{id}", post(http.StatusOK, func(r *http.Request, in WorkCenterInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateWorkCenter(r.Context(), id, in)
	}))
	r.With(auth.Require("mfg.routing.edit")).Put("/routings/{id}", post(http.StatusOK, func(r *http.Request, in RoutingInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateRouting(r.Context(), id, in)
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
	r.With(auth.Require("mfg.work_order.view")).Get("/work-orders/{id}/trace", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.TraceWorkOrder(r.Context(), id)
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
	r.With(auth.Require("mfg.work_order.post")).Post("/work-orders/{id}/inspections", post(http.StatusOK, func(r *http.Request, in InspectInput) (any, error) {
		var err error
		if in.WorkOrderID, err = httpx.PathUUID(r, "id"); err != nil {
			return nil, err
		}
		return s.InspectOutput(r.Context(), in)
	}))
	r.With(auth.Require("mfg.work_order.close")).Post("/work-orders/{id}/close", optionalBody(func(r *http.Request, in CloseInput) (any, error) {
		var err error
		if in.WorkOrderID, err = httpx.PathUUID(r, "id"); err != nil {
			return nil, err
		}
		return s.CloseWorkOrderWith(r.Context(), in)
	}))
	r.With(auth.Require("mfg.mrp.run")).Post("/mrp-runs", post(http.StatusCreated, func(r *http.Request, in MRPInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.RunMRP(r.Context(), in)
	}))
	r.With(auth.Require("mfg.mrp.convert")).Post("/mrp-suggestions/convert", post(http.StatusCreated, func(r *http.Request, in ConvertInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.ConvertSuggestions(r.Context(), in)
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
