package inventory

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// handler is a thin HTTP handler: it reads the request, calls one use case and returns the
// status and body. The identity (tenant, company, user, permissions) comes from the context.
type handler func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error)

// h guards a handler with auth.Require(perm) and writes its result as JSON, or the error as an
// RFC 7807 problem through httpx.Error. Routes are mounted behind auth.RequireCompany.
func h(perm string, fn handler) http.HandlerFunc {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := tenancy.From(r.Context())
		status, body, err := fn(w, r, id)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		httpx.JSON(w, status, body)
	})
	return auth.Require(perm)(inner).ServeHTTP
}

func queryDate(r *http.Request, key string) (time.Time, error) {
	s := r.URL.Query().Get(key)
	if s == "" {
		now := time.Now().UTC()
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return t, apperr.Validation("bad_date", "%s must be a date like 2027-01-31", key)
	}
	return t, nil
}

// Mount registers the HTTP API of the item master, price lists, promotions, stock documents, stock
// queries, custom fields and the import wizard. r is rooted at /api/v1 (paths follow docs/16) and
// already runs authentication and idempotency; every route here also needs X-Company-Id.
func Mount(r chi.Router, d httpx.Deps) {
	s := &Service{Pool: d.Pool}
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany)
		s.mount(r)
	})
}

func (s *Service) mount(r chi.Router) {

	// ---- items ----
	r.Get("/inventory/items", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		q := r.URL.Query()
		f := ItemFilter{CompanyID: id.CompanyID, Query: q.Get("q"), ItemType: q.Get("type"), Status: q.Get("status"), Season: q.Get("season"),
			Deleted: q.Get("deleted") == "true", Sold: q.Get("sold") == "true", Limit: queryInt(r, "limit"), Cursor: q.Get("cursor")}
		var err error
		if f.CategoryID, err = httpx.QueryUUID(r, "category_id"); err != nil {
			return 0, nil, err
		}
		if f.TemplateID, err = httpx.QueryUUID(r, "template_id"); err != nil {
			return 0, nil, err
		}
		page, err := s.ListItems(r.Context(), f)
		return http.StatusOK, page, err
	}))
	r.Post("/inventory/items", h("inventory.item.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var body struct {
			Code          string       `json:"code"`
			Name          string       `json:"name"`
			Barcode       string       `json:"barcode"`
			Unit          string       `json:"unit"`
			CostPrice     dec.Decimal  `json:"cost_price"`
			SalePrice     dec.Decimal  `json:"sale_price"`
			CategoryID    uuid.UUID    `json:"category_id"`
			ItemType      string       `json:"item_type"`
			ReorderLevel  *dec.Decimal `json:"reorder_level"`
			Lots          bool         `json:"lots"`
			Expiry        bool         `json:"expiry"`
			CostByLot     bool         `json:"cost_by_lot"`
			Valuation     string       `json:"valuation_method"`
			SecondaryUnit string       `json:"secondary_unit"`
			StdQty2PerQty dec.Decimal  `json:"std_qty2_per_qty"`
			CountMethod   string       `json:"count_method"`
			AltUoms       []AltUom     `json:"alternate_units"`
			IsSold        *bool        `json:"is_sold"` // left out: sold
		}
		if err := httpx.Decode(w, r, &body); err != nil {
			return 0, nil, err
		}
		d, err := s.AddItem(r.Context(), ItemInput{CompanyID: id.CompanyID, Code: body.Code, Name: body.Name, Barcode: body.Barcode, Uom: body.Unit,
			CostPrice: body.CostPrice, SalePrice: body.SalePrice, CategoryID: body.CategoryID, ItemType: body.ItemType, ReorderLevel: body.ReorderLevel,
			Lots: body.Lots, Expiry: body.Expiry, CostByLot: body.CostByLot, Valuation: body.Valuation, SecondaryUom: body.SecondaryUnit,
			StdQty2PerQty: body.StdQty2PerQty, CountMethod: body.CountMethod, AltUoms: body.AltUoms,
			NotSold: body.IsSold != nil && !*body.IsSold})
		return http.StatusCreated, d, err
	}))
	// ---- menu modifiers (R1, ADR-0038) ----
	r.Get("/inventory/modifier-groups", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		out, err := s.ListModifierGroups(r.Context(), r.URL.Query().Get("all") == "true")
		return http.StatusOK, map[string]any{"items": out}, err
	}))
	r.Post("/inventory/modifier-groups", h("pos.menu.manage", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		var in GroupInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		out, err := s.SaveModifierGroup(r.Context(), uuid.Nil, in)
		return http.StatusCreated, out, err
	}))
	r.Put("/inventory/modifier-groups/{id}", h("pos.menu.manage", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		gid, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in GroupInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		out, err := s.SaveModifierGroup(r.Context(), gid, in)
		return http.StatusOK, out, err
	}))
	r.Put("/inventory/modifier-groups/{id}/items", h("pos.menu.manage", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		gid, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in struct {
			ItemIDs []uuid.UUID `json:"item_ids"`
		}
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		if in.ItemIDs == nil {
			in.ItemIDs = []uuid.UUID{}
		}
		if err := s.SetModifierItems(r.Context(), gid, in.ItemIDs); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, map[string]any{"id": gid, "item_ids": in.ItemIDs}, nil
	}))
	r.Get("/inventory/menu", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		out, err := s.GetMenu(r.Context())
		return http.StatusOK, out, err
	}))
	// ---- deals (R2, ADR-0039) ----
	r.Get("/inventory/deals", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		out, err := s.ListDeals(r.Context())
		return http.StatusOK, map[string]any{"items": out}, err
	}))
	r.Post("/inventory/deals", h("pos.menu.manage", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		var in DealInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		out, err := s.SaveDeal(r.Context(), uuid.Nil, in)
		return http.StatusCreated, out, err
	}))
	r.Put("/inventory/deals/{id}", h("pos.menu.manage", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in DealInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		out, err := s.SaveDeal(r.Context(), id, in)
		return http.StatusOK, out, err
	}))
	// Serial numbers / IMEI lookup (warranty claims, "where is this unit").
	r.Get("/inventory/serials", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		itemID, err := httpx.QueryUUID(r, "item_id")
		if err != nil {
			return 0, nil, err
		}
		var items []SerialRow
		err = tenancy.WithTx(r.Context(), s.Pool, func(ctx context.Context, tx pgx.Tx) error {
			items, err = FindSerials(ctx, tx, id.CompanyID, r.URL.Query().Get("q"), itemID, queryInt(r, "limit"))
			return err
		})
		return http.StatusOK, httpx.Page[SerialRow]{Items: items}, err
	}))
	r.Get("/inventory/items/lookup", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		hit, err := s.Lookup(r.Context(), id.CompanyID, r.URL.Query().Get("barcode"))
		return http.StatusOK, hit, err
	}))
	r.Route("/inventory/items/{id}", func(r chi.Router) {
		r.Get("/", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			d, err := s.GetItemDetail(r.Context(), itemID)
			return http.StatusOK, d, err
		}))
		r.Patch("/", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var p ItemPatch
			if err := httpx.Decode(w, r, &p); err != nil {
				return 0, nil, err
			}
			d, err := s.UpdateItem(r.Context(), itemID, p)
			return http.StatusOK, d, err
		}))
		r.Delete("/", h("inventory.item.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			return http.StatusNoContent, nil, s.DeleteItem(r.Context(), itemID, queryInt(r, "version"))
		}))
		r.Post("/restore", h("inventory.item.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			if err := s.RestoreItem(r.Context(), itemID); err != nil {
				return 0, nil, err
			}
			d, err := s.GetItemDetail(r.Context(), itemID)
			return http.StatusOK, d, err
		}))
		r.Get("/form-schema", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			sections, err := s.GetFormSchema(r.Context(), itemID)
			return http.StatusOK, map[string]any{"sections": sections}, err
		}))
		r.Put("/features/{feature}", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var body struct {
				On bool `json:"on"`
				FeatureOptions
			}
			if err := httpx.Decode(w, r, &body); err != nil {
				return 0, nil, err
			}
			d, err := s.SetFeature(r.Context(), itemID, chi.URLParam(r, "feature"), body.On, body.FeatureOptions)
			return http.StatusOK, d, err
		}))
		r.Get("/price", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			customerID, err := httpx.QueryUUID(r, "customer_id")
			if err != nil {
				return 0, nil, err
			}
			uomID, err := httpx.QueryUUID(r, "uom_id")
			if err != nil {
				return 0, nil, err
			}
			qty, err := queryDec(r, "qty")
			if err != nil {
				return 0, nil, err
			}
			if !qty.IsPositive() {
				qty = dec.I(1)
			}
			date, err := queryDate(r, "date")
			if err != nil {
				return 0, nil, err
			}
			p, err := s.GetPrice(r.Context(), itemID, uomID, qty, customerID, date)
			return http.StatusOK, p, err
		}))
		// alternate units
		r.Get("/uoms", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			rows, err := s.ListItemUoms(r.Context(), itemID)
			return http.StatusOK, map[string]any{"items": rows}, err
		}))
		r.Put("/uoms", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var a AltUom
			if err := httpx.Decode(w, r, &a); err != nil {
				return 0, nil, err
			}
			if err := s.SetItemUom(r.Context(), itemID, a); err != nil {
				return 0, nil, err
			}
			rows, err := s.ListItemUoms(r.Context(), itemID)
			return http.StatusOK, map[string]any{"items": rows}, err
		}))
		r.Delete("/uoms/{uom}", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			return http.StatusNoContent, nil, s.RemoveItemUom(r.Context(), itemID, chi.URLParam(r, "uom"))
		}))
		// barcodes
		r.Get("/barcodes", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			rows, err := s.ListBarcodes(r.Context(), itemID)
			return http.StatusOK, httpx.Page[BarcodeInput]{Items: rows}, err
		}))
		r.Post("/barcodes", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var in BarcodeInput
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, in, s.AddBarcode(r.Context(), itemID, in)
		}))
		r.Delete("/barcodes/{barcode}", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			return http.StatusNoContent, nil, s.RemoveBarcode(r.Context(), itemID, chi.URLParam(r, "barcode"))
		}))
		// accessories suggested at the till (X7)
		r.Get("/accessories", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			rows, err := s.ListAccessories(r.Context(), itemID)
			return http.StatusOK, httpx.Page[Accessory]{Items: rows}, err
		}))
		r.Put("/accessories", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var in struct {
				AccessoryIDs []uuid.UUID `json:"accessory_ids"`
			}
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			rows, err := s.SetAccessories(r.Context(), itemID, in.AccessoryIDs)
			return http.StatusOK, httpx.Page[Accessory]{Items: rows}, err
		}))
		// size × colour grid (X6)
		r.Get("/variant-grid", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			g, err := s.GetVariantGrid(r.Context(), itemID)
			return http.StatusOK, g, err
		}))
		// variants
		r.Get("/variants", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			rows, err := s.ListVariants(r.Context(), itemID)
			return http.StatusOK, map[string]any{"items": rows}, err
		}))
		r.Post("/variants", h("inventory.item.create", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var in VariantInput
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			rows, err := s.GenerateVariants(r.Context(), itemID, in)
			return http.StatusCreated, map[string]any{"items": rows}, err
		}))
		// vendors
		r.Put("/vendors", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var in ItemVendorInput
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			return http.StatusOK, in, s.SetItemVendor(r.Context(), itemID, in)
		}))
		r.Delete("/vendors/{party_id}", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			partyID, err := httpx.PathUUID(r, "party_id")
			if err != nil {
				return 0, nil, err
			}
			return http.StatusNoContent, nil, s.RemoveItemVendor(r.Context(), itemID, partyID)
		}))
		// planning (MRP): safety stock, lead time, lot sizing
		r.Get("/planning", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			p, err := s.GetItemPlanning(r.Context(), itemID)
			return http.StatusOK, p, err
		}))
		r.Put("/planning", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			itemID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var in ItemPlanningInput
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			p, err := s.SetItemPlanning(r.Context(), itemID, in)
			return http.StatusOK, p, err
		}))
	})

	// ---- lots ----
	r.Put("/inventory/lots/{id}/status", h("inventory.lot.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		lotID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in LotStatusInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in.LotID = lotID
		return http.StatusNoContent, nil, s.SetLotStatus(r.Context(), in)
	}))

	r.Put("/inventory/lots/{id}/potency", h("inventory.lot.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		lotID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in LotPotencyInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in.LotID = lotID
		return http.StatusNoContent, nil, s.SetLotPotency(r.Context(), in)
	}))

	// ---- categories, brands, units, attributes, reason codes, scale formats ----
	r.Get("/inventory/categories", h("inventory.category.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListCategories(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Post("/inventory/categories", h("inventory.category.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var in CategoryInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in.CompanyID = id.CompanyID
		c, err := s.CreateCategory(r.Context(), in)
		return http.StatusCreated, c, err
	}))
	r.Patch("/inventory/categories/{id}", h("inventory.category.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		catID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in CategoryInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		c, err := s.UpdateCategory(r.Context(), catID, in)
		return http.StatusOK, c, err
	}))
	r.Delete("/inventory/categories/{id}", h("inventory.category.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		catID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.DeleteCategory(r.Context(), catID)
	}))
	r.Get("/inventory/brands", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListBrands(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Post("/inventory/brands", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var body struct {
			Name string `json:"name"`
		}
		if err := httpx.Decode(w, r, &body); err != nil {
			return 0, nil, err
		}
		b, err := s.CreateBrand(r.Context(), id.CompanyID, body.Name)
		return http.StatusCreated, b, err
	}))
	r.Delete("/inventory/brands/{id}", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		brandID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.DeleteBrand(r.Context(), brandID)
	}))
	r.Get("/inventory/uoms", h("inventory.uom.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		rows, err := s.ListUoms(r.Context())
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Post("/inventory/uoms", h("inventory.uom.create", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		var u Uom
		if err := httpx.Decode(w, r, &u); err != nil {
			return 0, nil, err
		}
		u, err := s.CreateUom(r.Context(), u)
		return http.StatusCreated, u, err
	}))
	r.Get("/inventory/attributes", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListAttributes(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Get("/inventory/reason-codes", h("inventory.reason_code.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListReasonCodes(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Put("/inventory/scale-barcode-formats", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var f ScaleFormat
		if err := httpx.Decode(w, r, &f); err != nil {
			return 0, nil, err
		}
		f.CompanyID = id.CompanyID
		f, err := s.SaveScaleFormat(r.Context(), f)
		return http.StatusOK, f, err
	}))

	// ---- price lists and promotions ----
	r.Get("/inventory/price-lists", h("inventory.price_list.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListPriceLists(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Put("/inventory/price-lists", h("inventory.price_list.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var p PriceList
		if err := httpx.Decode(w, r, &p); err != nil {
			return 0, nil, err
		}
		p.CompanyID = id.CompanyID
		p, err := s.SavePriceList(r.Context(), p)
		return http.StatusOK, p, err
	}))
	r.Get("/inventory/price-lists/{id}/items", h("inventory.price_list.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		listID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		itemID, err := httpx.QueryUUID(r, "item_id")
		if err != nil {
			return 0, nil, err
		}
		rows, err := s.ListPrices(r.Context(), listID, itemID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Put("/inventory/price-lists/{id}/items", h("inventory.price_list.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		listID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in PriceListItem
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in, err = s.SetPrice(r.Context(), listID, in)
		return http.StatusOK, in, err
	}))
	r.Delete("/inventory/price-lists/{id}/items/{price_id}", h("inventory.price_list.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		listID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		priceID, err := httpx.PathUUID(r, "price_id")
		if err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.DeletePrice(r.Context(), listID, priceID)
	}))
	// Pharmacy (X5, ADR-0048): drug details and substitutes.
	r.Get("/inventory/items/{id}/pharma", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		itemID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		p, err := s.GetPharma(r.Context(), itemID)
		return http.StatusOK, p, err
	}))
	r.Put("/inventory/items/{id}/pharma", h("inventory.item.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		itemID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var p ItemPharma
		if err := httpx.Decode(w, r, &p); err != nil {
			return 0, nil, err
		}
		p.ItemID = itemID
		p, err = s.SavePharma(r.Context(), p)
		return http.StatusOK, p, err
	}))
	r.Get("/inventory/items/{id}/substitutes", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		itemID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		rows, err := s.Substitutes(r.Context(), itemID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	// day-end wastage list (bakery, X4)
	r.Get("/inventory/stale-stock", h("inventory.adjustment.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		wh, err := httpx.QueryUUID(r, "warehouse_id")
		if err != nil {
			return 0, nil, err
		}
		rows, err := s.StaleStock(r.Context(), wh, r.URL.Query().Get("date"))
		return http.StatusOK, httpx.Page[StaleRow]{Items: rows}, err
	}))
	// serial history and warranty claims (X7, ADR-0052)
	r.Get("/inventory/serials/{id}/history", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		serialID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		rows, err := s.SerialHistory(r.Context(), serialID)
		return http.StatusOK, httpx.Page[SerialEvent]{Items: rows}, err
	}))
	r.Get("/inventory/warranty-claims", h("inventory.warranty.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		q := r.URL.Query()
		rows, err := s.ListClaims(r.Context(), q.Get("status"), q.Get("q"), queryInt(r, "limit"))
		return http.StatusOK, httpx.Page[WarrantyClaim]{Items: rows}, err
	}))
	r.Post("/inventory/warranty-claims", h("inventory.warranty.create", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		var in ClaimInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		c, err := s.OpenClaim(r.Context(), in)
		return http.StatusCreated, c, err
	}))
	r.Get("/inventory/warranty-claims/{id}", h("inventory.warranty.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		claimID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		c, err := s.GetClaim(r.Context(), claimID)
		return http.StatusOK, c, err
	}))
	r.Post("/inventory/warranty-claims/{id}/send", h("inventory.warranty.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		claimID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in ClaimSendInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		c, err := s.SendClaimToVendor(r.Context(), claimID, in)
		return http.StatusOK, c, err
	}))
	r.Post("/inventory/warranty-claims/{id}/back", h("inventory.warranty.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		claimID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in ClaimBackInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		c, err := s.ClaimBack(r.Context(), claimID, in)
		return http.StatusOK, c, err
	}))
	r.Post("/inventory/warranty-claims/{id}/deliver", h("inventory.warranty.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		claimID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in ClaimStepInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		c, err := s.DeliverClaim(r.Context(), claimID, in)
		return http.StatusOK, c, err
	}))
	r.Post("/inventory/warranty-claims/{id}/cancel", h("inventory.warranty.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		claimID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var in ClaimStepInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		c, err := s.CancelClaim(r.Context(), claimID, in)
		return http.StatusOK, c, err
	}))
	// markdowns (X6, ADR-0051)
	r.Get("/inventory/markdowns", h("inventory.markdown.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListMarkdowns(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Post("/inventory/markdowns", h("inventory.markdown.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var in MarkdownInput
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in.CompanyID = id.CompanyID
		m, err := s.ApplyMarkdown(r.Context(), in)
		return http.StatusCreated, m, err
	}))
	r.Get("/inventory/markdowns/{id}", h("inventory.markdown.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		mdID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		m, err := s.GetMarkdown(r.Context(), mdID)
		return http.StatusOK, m, err
	}))
	r.Post("/inventory/markdowns/{id}/revert", h("inventory.markdown.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		mdID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		m, err := s.RevertMarkdown(r.Context(), id.CompanyID, mdID)
		return http.StatusOK, m, err
	}))
	r.Get("/inventory/promotions", h("inventory.promotion.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListPromotions(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Post("/inventory/promotions", h("inventory.promotion.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var p Promotion
		if err := httpx.Decode(w, r, &p); err != nil {
			return 0, nil, err
		}
		p.CompanyID = id.CompanyID
		p, err := s.CreatePromotion(r.Context(), p)
		return http.StatusCreated, p, err
	}))
	r.Put("/inventory/promotions/{id}", h("inventory.promotion.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		promoID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var p Promotion
		if err := httpx.Decode(w, r, &p); err != nil {
			return 0, nil, err
		}
		p.ID, p.CompanyID = promoID, id.CompanyID
		p, err = s.UpdatePromotion(r.Context(), p)
		return http.StatusOK, p, err
	}))
	r.Put("/inventory/promotions/{id}/active", h("inventory.promotion.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		promoID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		var body struct {
			Active bool `json:"is_active"`
		}
		if err := httpx.Decode(w, r, &body); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.SetPromotionActive(r.Context(), promoID, body.Active)
	}))

	// ---- stock documents ----
	doc := func(create func(r *http.Request, in AdjustInput) (Adjustment, error)) handler {
		return func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
			var in AdjustInput
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			in.CompanyID = id.CompanyID
			a, err := create(r, in)
			return http.StatusCreated, a, err
		}
	}
	r.Get("/inventory/adjustments", h("inventory.adjustment.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		q := r.URL.Query()
		page, err := s.ListAdjustments(r.Context(), AdjustmentFilter{CompanyID: id.CompanyID, Kind: q.Get("kind"), Status: q.Get("status"),
			Limit: queryInt(r, "limit"), Cursor: q.Get("cursor")})
		return http.StatusOK, page, err
	}))
	r.Post("/inventory/adjustments", h("inventory.adjustment.create", doc(func(r *http.Request, in AdjustInput) (Adjustment, error) {
		return s.Adjust(r.Context(), in)
	})))
	r.Post("/inventory/write-offs", h("inventory.adjustment.write_off", doc(func(r *http.Request, in AdjustInput) (Adjustment, error) {
		return s.WriteOff(r.Context(), in)
	})))
	r.Post("/inventory/opening-stock", h("inventory.opening.post", doc(func(r *http.Request, in AdjustInput) (Adjustment, error) {
		return s.OpeningStock(r.Context(), in)
	})))
	r.Get("/inventory/adjustments/{id}", h("inventory.adjustment.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		docID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		a, err := s.GetAdjustment(r.Context(), docID)
		return http.StatusOK, a, err
	}))
	action := func(run func(r *http.Request, docID uuid.UUID, reason string) (Adjustment, error)) handler {
		return func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			docID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var body struct {
				Reason string `json:"reason"`
			}
			if r.ContentLength != 0 {
				if err := httpx.Decode(w, r, &body); err != nil {
					return 0, nil, err
				}
			}
			a, err := run(r, docID, body.Reason)
			return http.StatusOK, a, err
		}
	}
	r.Post("/inventory/adjustments/{id}/post", h("inventory.adjustment.post", action(func(r *http.Request, docID uuid.UUID, _ string) (Adjustment, error) {
		return s.PostAdjustment(r.Context(), docID)
	})))
	r.Post("/inventory/adjustments/{id}/approve", h("inventory.adjustment.approve", action(func(r *http.Request, docID uuid.UUID, _ string) (Adjustment, error) {
		return s.ApproveAdjustment(r.Context(), docID)
	})))
	r.Post("/inventory/adjustments/{id}/cancel", h("inventory.adjustment.cancel", action(func(r *http.Request, docID uuid.UUID, reason string) (Adjustment, error) {
		return s.CancelAdjustment(r.Context(), docID, reason)
	})))
	r.Post("/inventory/weight-corrections", h("inventory.adjustment.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var in WeightCorrection
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in.CompanyID = id.CompanyID
		res, err := s.CorrectWeight(r.Context(), in)
		return http.StatusCreated, res, err
	}))

	// ---- stock queries ----
	r.Get("/inventory/stock", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		q := r.URL.Query()
		f := StockFilter{CompanyID: id.CompanyID, Query: q.Get("q"), InStockOnly: q.Get("in_stock") == "true", Limit: queryInt(r, "limit"), Cursor: q.Get("cursor")}
		var err error
		if f.WarehouseID, err = httpx.QueryUUID(r, "warehouse_id"); err != nil {
			return 0, nil, err
		}
		if f.CategoryID, err = httpx.QueryUUID(r, "category_id"); err != nil {
			return 0, nil, err
		}
		page, err := s.StockSummary(r.Context(), f)
		if err == nil && !id.Can("inventory.cost.view") {
			for i := range page.Items {
				page.Items[i].Value, page.Items[i].AvgCost = dec.Zero, dec.Zero
			}
		}
		return http.StatusOK, page, err
	}))
	r.Get("/inventory/stock/expiring", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		asOf, err := queryDate(r, "as_of")
		if err != nil {
			return 0, nil, err
		}
		days := queryInt(r, "days")
		if days == 0 && r.URL.Query().Get("days") == "" {
			days = 30
		}
		rows, err := s.ExpiryList(r.Context(), id.CompanyID, asOf, days)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Get("/inventory/stock/{item_id}", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		itemID, err := httpx.PathUUID(r, "item_id")
		if err != nil {
			return 0, nil, err
		}
		uomID, err := httpx.QueryUUID(r, "uom_id")
		if err != nil {
			return 0, nil, err
		}
		rows, err := s.StockDetail(r.Context(), id.CompanyID, itemID, uomID)
		if err == nil && !id.Can("inventory.cost.view") {
			for i := range rows {
				rows[i].Value = dec.Zero
			}
		}
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Get("/inventory/stock-moves", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		f := LedgerFilter{CompanyID: id.CompanyID, Limit: queryInt(r, "limit"), Cursor: r.URL.Query().Get("cursor")}
		var err error
		if f.ItemID, err = httpx.QueryUUID(r, "item_id"); err != nil {
			return 0, nil, err
		}
		if f.WarehouseID, err = httpx.QueryUUID(r, "warehouse_id"); err != nil {
			return 0, nil, err
		}
		page, err := s.StockLedger(r.Context(), f)
		if err == nil && !id.Can("inventory.cost.view") {
			for i := range page.Items {
				page.Items[i].Value, page.Items[i].UnitCost, page.Items[i].BalanceVal = dec.Zero, dec.Zero, dec.Zero
			}
		}
		return http.StatusOK, page, err
	}))
	r.Get("/inventory/reorder-suggestions", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ReorderList(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Post("/inventory/reorder-suggestions/refresh", h("inventory.item.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		n, err := s.GenerateReorderSuggestions(r.Context(), id.CompanyID)
		return http.StatusOK, map[string]any{"created": n}, err
	}))

	// ---- custom fields ----
	r.Get("/core/custom-fields", h("core.custom_field.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		rows, err := s.ListCustomFields(r.Context(), r.URL.Query().Get("entity"))
		return http.StatusOK, map[string]any{"items": rows}, err
	}))
	r.Put("/core/custom-fields", h("core.custom_field.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		var d CustomFieldDef
		if err := httpx.Decode(w, r, &d); err != nil {
			return 0, nil, err
		}
		d, err := s.SaveCustomField(r.Context(), d)
		return http.StatusOK, d, err
	}))
	r.Delete("/core/custom-fields/{id}", h("core.custom_field.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		fieldID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.DeleteCustomField(r.Context(), fieldID)
	}))

	// ---- import wizard (CSV) ----
	// POST /core/imports?entity=items|parties|opening_stock with the CSV as the request body
	// (text/csv), or as multipart/form-data with the fields "entity" and "file".
	r.Post("/core/imports", h("core.import.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		entity, name := r.URL.Query().Get("entity"), r.URL.Query().Get("file_name")
		var content []byte
		var err error
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(MaxImportBytes + 1<<20); err != nil {
				return 0, nil, apperr.Validation("bad_upload", "the upload could not be read")
			}
			if v := r.FormValue("entity"); v != "" {
				entity = v
			}
			file, head, err := r.FormFile("file")
			if err != nil {
				return 0, nil, apperr.Validation("file_required", "attach the CSV file in the field named file")
			}
			defer file.Close()
			name = head.Filename
			content, err = io.ReadAll(io.LimitReader(file, MaxImportBytes+1))
			if err != nil {
				return 0, nil, apperr.Validation("bad_upload", "the upload could not be read")
			}
		} else if content, err = io.ReadAll(io.LimitReader(r.Body, MaxImportBytes+1)); err != nil {
			return 0, nil, apperr.Validation("bad_upload", "the upload could not be read")
		}
		job, err := s.UploadImport(r.Context(), id.CompanyID, entity, name, content)
		return http.StatusCreated, job, err
	}))
	r.Get("/core/imports/{id}/preview", h("core.import.create", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		jobID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		p, err := s.PreviewImport(r.Context(), jobID)
		return http.StatusOK, p, err
	}))
	r.Post("/core/imports/{id}/commit", h("core.import.create", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		jobID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		job, err := s.CommitImport(r.Context(), jobID)
		return http.StatusOK, job, err
	}))
}
