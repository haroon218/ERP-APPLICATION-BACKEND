package inventory

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

func parseDec(s string) (dec.Decimal, error) { return decimal.NewFromString(strings.TrimSpace(s)) }

// ItemDetail is the item master as the API returns it.
type ItemDetail struct {
	ID            uuid.UUID       `json:"id"`
	CompanyID     uuid.UUID       `json:"company_id"`
	Code          string          `json:"code"`
	Name          string          `json:"name"`
	Description   *string         `json:"description"`
	ItemType      string          `json:"item_type"`
	CategoryID    *uuid.UUID      `json:"category_id"`
	BrandID       *uuid.UUID      `json:"brand_id"`
	BaseUomID     uuid.UUID       `json:"base_uom_id"`
	BaseUom       string          `json:"base_uom"`
	TemplateID    *uuid.UUID      `json:"template_id"`
	VariantValues json.RawMessage `json:"variant_values"`
	Tracking      string          `json:"tracking"`
	HasExpiry     bool            `json:"has_expiry"`
	TrackMode     string          `json:"track_mode"`
	SecondaryUom  *uuid.UUID      `json:"secondary_uom_id"`
	StdQty2PerQty *dec.Decimal    `json:"std_qty2_per_qty"`
	Valuation     *string         `json:"valuation_method"`
	CostByLot     bool            `json:"cost_by_lot"`
	LastCost      dec.Decimal     `json:"last_cost"`
	SalePrice     dec.Decimal     `json:"sale_price"`
	MinPrice      *dec.Decimal    `json:"min_price"`
	ReorderLevel  *dec.Decimal    `json:"reorder_level"`
	MaxQty        *dec.Decimal    `json:"max_qty"`
	Features      json.RawMessage `json:"features"`
	Status        string          `json:"status"`
	// IsSold is false for an ingredient or material: bought and used, never offered at the till.
	IsSold bool            `json:"is_sold"`
	Custom json.RawMessage `json:"custom"`
	// Season and collection (X6, ADR-0051): apparel buying and markdowns go by them; a variant takes its style's.
	Season     *string `json:"season"`
	Collection *string `json:"collection"`
	// ShelfLifeDays is how many days a batch sells, counting the day it is made (bakery, X4); nil = none.
	ShelfLifeDays *int       `json:"shelf_life_days"`
	Version       int        `json:"version"`
	UpdatedAt     time.Time  `json:"updated_at"`
	DeletedAt     *time.Time `json:"deleted_at,omitempty"`
	// Uoms are the units a document line may use besides the base unit: the item's own
	// conversions (1 bag = 25 kg) first, then the other sizes of the base unit's kind (g for kg, dozen
	// for pcs; same-size names such as pair or box for pcs are left out).
	// Filled by ListItems, so pickers can offer them; empty elsewhere.
	Uoms []ItemUnit `json:"uoms,omitempty"`
}

// ItemUnit is one unit an item can be bought or sold in: 1 unit = Factor base units.
type ItemUnit struct {
	UomID             uuid.UUID    `json:"uom_id"`
	Code              string       `json:"code"`
	Factor            dec.Decimal  `json:"factor"`
	Precision         int32        `json:"precision"`
	SalePrice         *dec.Decimal `json:"sale_price"`
	IsPurchaseDefault bool         `json:"is_purchase_default"`
	IsSalesDefault    bool         `json:"is_sales_default"`
}

// attachUnits fills Uoms for a page of items, with the conversions Factor (uom.go) accepts.
func attachUnits(ctx context.Context, tx pgx.Tx, items []ItemDetail) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(items))
	at := make(map[uuid.UUID]int, len(items))
	for i, it := range items {
		ids[i], at[it.ID] = it.ID, i
	}
	rows, err := tx.Query(ctx, `
		SELECT x.item_id, x.uom_id, x.code, x.factor, x.precision, x.sale_price, x.is_purchase_default, x.is_sales_default
		FROM (
			SELECT iu.item_id, u.id AS uom_id, u.code, iu.factor, u.precision, iu.sale_price,
			       iu.is_purchase_default, iu.is_sales_default, 1 AS ord
			FROM inventory.item_uoms iu JOIN inventory.uoms u ON u.id = iu.uom_id
			JOIN inventory.items i ON i.id = iu.item_id
			WHERE iu.item_id = ANY($1) AND iu.uom_id <> i.base_uom_id
			UNION ALL
			SELECT i.id, u.id, u.code, round(u.factor_to_ref / b.factor_to_ref, 10), u.precision, NULL::numeric,
			       false, false, 2
			FROM inventory.items i
			JOIN inventory.uoms b ON b.id = i.base_uom_id
			JOIN inventory.uoms u ON u.category_id = b.category_id AND u.factor_to_ref <> b.factor_to_ref
			WHERE i.id = ANY($1)
			  AND NOT EXISTS (SELECT 1 FROM inventory.item_uoms iu WHERE iu.item_id = i.id AND iu.uom_id = u.id)
		) x
		ORDER BY x.item_id, x.ord, x.factor, x.code`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var itemID uuid.UUID
		var u ItemUnit
		if err := rows.Scan(&itemID, &u.UomID, &u.Code, &u.Factor, &u.Precision, &u.SalePrice, &u.IsPurchaseDefault, &u.IsSalesDefault); err != nil {
			return err
		}
		i := at[itemID]
		items[i].Uoms = append(items[i].Uoms, u)
	}
	return rows.Err()
}

const detailCols = `i.id, i.company_id, i.code, i.name, i.description, i.item_type, i.category_id, i.brand_id, i.base_uom_id, u.code,
	i.template_id, i.variant_values, i.tracking, i.has_expiry, i.track_mode, i.secondary_uom_id, i.std_qty2_per_qty, i.valuation_method,
	i.cost_by_lot, i.last_cost, i.sale_price, i.min_price, i.reorder_level, i.max_qty, i.features, i.status, i.is_sold, i.custom, i.season, i.collection, i.shelf_life_days, i.version, i.updated_at, i.deleted_at`

func scanDetail(row pgx.Row) (ItemDetail, error) {
	var d ItemDetail
	err := row.Scan(&d.ID, &d.CompanyID, &d.Code, &d.Name, &d.Description, &d.ItemType, &d.CategoryID, &d.BrandID, &d.BaseUomID, &d.BaseUom,
		&d.TemplateID, &d.VariantValues, &d.Tracking, &d.HasExpiry, &d.TrackMode, &d.SecondaryUom, &d.StdQty2PerQty, &d.Valuation,
		&d.CostByLot, &d.LastCost, &d.SalePrice, &d.MinPrice, &d.ReorderLevel, &d.MaxQty, &d.Features, &d.Status, &d.IsSold, &d.Custom, &d.Season, &d.Collection, &d.ShelfLifeDays, &d.Version, &d.UpdatedAt, &d.DeletedAt)
	return d, err
}

// GetItemDetailTx loads the full item, including a soft-deleted one.
func GetItemDetailTx(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (ItemDetail, error) {
	d, err := scanDetail(tx.QueryRow(ctx, `SELECT `+detailCols+` FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id WHERE i.id = $1`, itemID))
	if err == pgx.ErrNoRows {
		return d, apperr.NotFound("item")
	}
	return d, err
}

// GetItemDetail loads the full item.
func (s *Service) GetItemDetail(ctx context.Context, itemID uuid.UUID) (ItemDetail, error) {
	var d ItemDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		d, err = GetItemDetailTx(ctx, tx, itemID)
		return err
	})
	return d, err
}

// ItemFilter narrows the item list.
type ItemFilter struct {
	CompanyID  uuid.UUID
	Query      string // exact code or barcode first, then trigram search on the name
	CategoryID uuid.UUID
	ItemType   string
	Status     string
	TemplateID uuid.UUID
	Season     string // exact season (X6)
	Deleted    bool   // list soft-deleted items instead
	Sold       bool   // only what is sold: no ingredients or materials
	Limit      int
	Cursor     string
}

type itemCursor struct {
	Name string    `json:"n"`
	ID   uuid.UUID `json:"i"`
}

// ListItems returns items ordered by name with keyset pagination.
func (s *Service) ListItems(ctx context.Context, f ItemFilter) (Page[ItemDetail], error) {
	var page Page[ItemDetail]
	var cur itemCursor
	if err := decodeCursor(f.Cursor, &cur); err != nil {
		return page, err
	}
	limit := clampLimit(f.Limit)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		q := strings.TrimSpace(f.Query)
		if q != "" && f.Cursor == "" {
			// An exact code or barcode match wins (scanner input).
			rows, err := tx.Query(ctx, `SELECT `+detailCols+` FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id
				WHERE i.company_id = $1 AND i.deleted_at IS NULL
				  AND (i.is_sold OR NOT $3)
				  AND (i.code = $2 OR EXISTS (SELECT 1 FROM inventory.item_barcodes b WHERE b.item_id = i.id AND b.barcode = $2))
				ORDER BY i.name, i.id LIMIT 5`, f.CompanyID, q, f.Sold)
			if err != nil {
				return err
			}
			for rows.Next() {
				d, err := scanDetail(rows)
				if err != nil {
					rows.Close()
					return err
				}
				page.Items = append(page.Items, d)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(page.Items) > 0 {
				return attachUnits(ctx, tx, page.Items)
			}
		}
		rows, err := tx.Query(ctx, `SELECT `+detailCols+` FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id
			WHERE i.company_id = $1
			  AND (i.deleted_at IS NOT NULL) = $2
			  AND ($3 = '' OR i.name ILIKE '%' || $3 || '%' OR i.code ILIKE $3 || '%'
			       OR EXISTS (SELECT 1 FROM inventory.item_pharma ph WHERE ph.item_id = i.id AND ph.generic_name ILIKE '%' || $3 || '%'))
			  AND ($4::uuid IS NULL OR i.category_id = $4)
			  AND ($5 = '' OR i.item_type = $5)
			  AND ($6 = '' OR i.status = $6)
			  AND ($7::uuid IS NULL OR i.template_id = $7)
			  AND ($8 = '' OR (i.name, i.id) > ($8, $9))
			  AND ($11 = '' OR i.season = $11)
			  AND (i.is_sold OR NOT $12)
			ORDER BY i.name, i.id LIMIT $10`,
			f.CompanyID, f.Deleted, escapeLike(q), nullUUID(f.CategoryID), f.ItemType, f.Status, nullUUID(f.TemplateID), cur.Name, cur.ID, limit+1, strings.TrimSpace(f.Season), f.Sold)
		if err != nil {
			return err
		}
		for rows.Next() {
			d, err := scanDetail(rows)
			if err != nil {
				rows.Close()
				return err
			}
			page.Items = append(page.Items, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return attachUnits(ctx, tx, page.Items)
	})
	if err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = encodeCursor(itemCursor{last.Name, last.ID})
	}
	return page, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// ItemPatch changes the editable fields of an item. Nil fields are left alone.
type ItemPatch struct {
	Version      int            `json:"version"`
	Name         *string        `json:"name"`
	Description  *string        `json:"description"`
	CategoryID   *uuid.UUID     `json:"category_id"`
	BrandID      *uuid.UUID     `json:"brand_id"`
	SalePrice    *dec.Decimal   `json:"sale_price"`
	MinPrice     *dec.Decimal   `json:"min_price"`
	ReorderLevel *dec.Decimal   `json:"reorder_level"`
	MaxQty       *dec.Decimal   `json:"max_qty"`
	Valuation    *string        `json:"valuation_method"`
	Custom       map[string]any `json:"custom"`
	Status       *string        `json:"status"`
	IsSold       *bool          `json:"is_sold"`
	// Season and collection: "" clears; a style's change goes to its variants too (X6).
	Season     *string `json:"season"`
	Collection *string `json:"collection"`
	// ShelfLifeDays: days a batch sells, the day it is made included (0 clears).
	ShelfLifeDays *int `json:"shelf_life_days"`
}

// UpdateItem applies a patch with optimistic locking: a stale version gives a 409.
func (s *Service) UpdateItem(ctx context.Context, itemID uuid.UUID, p ItemPatch) (ItemDetail, error) {
	var out ItemDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		cur, err := GetItemDetailTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			return apperr.Conflict("deleted", "item %s is deleted; restore it first", cur.Name)
		}
		if p.Name != nil && strings.TrimSpace(*p.Name) == "" {
			return apperr.Validation("name_required", "item name is required")
		}
		if p.ShelfLifeDays != nil && (*p.ShelfLifeDays < 0 || *p.ShelfLifeDays > 3650) {
			return apperr.Validation("bad_shelf_life", "shelf life is 0 to 3650 days")
		}
		for _, d := range []*dec.Decimal{p.SalePrice, p.MinPrice, p.ReorderLevel, p.MaxQty} {
			if d != nil && d.IsNegative() {
				return apperr.Validation("bad_number", "prices and quantities cannot be negative")
			}
		}
		if (p.SalePrice != nil && !p.SalePrice.Equal(cur.SalePrice)) || p.MinPrice != nil {
			if err := auth.Check(ctx, PermEditPrice); err != nil {
				return err
			}
			sale, minPrice := cur.SalePrice, cur.MinPrice
			if p.SalePrice != nil {
				sale = *p.SalePrice
			}
			if p.MinPrice != nil {
				minPrice = p.MinPrice
			}
			if minPrice != nil && sale.IsPositive() && minPrice.GreaterThan(sale) {
				return apperr.Validation("min_above_sale", "the minimum price %s is above the sale price %s", minPrice.String(), sale.String())
			}
		}
		if p.Status != nil && !validStatus(*p.Status) {
			return apperr.Validation("bad_status", "status must be draft, active, blocked or discontinued")
		}
		if p.Valuation != nil && *p.Valuation != "" {
			if !validValuation(*p.Valuation) {
				return apperr.Validation("bad_valuation", "unknown valuation method %q", *p.Valuation)
			}
			if hasStock, err := itemHasStock(ctx, tx, itemID); err != nil {
				return err
			} else if hasStock {
				return apperr.Conflict("has_stock", "the valuation method cannot change while the item has stock")
			}
		}
		var custom []byte
		if p.Custom != nil {
			if err := ValidateCustom(ctx, tx, "item", p.Custom); err != nil {
				return err
			}
			custom, _ = json.Marshal(p.Custom)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE inventory.items SET
				name = coalesce($3, name), description = coalesce($4, description),
				category_id = coalesce($5, category_id), brand_id = coalesce($6, brand_id),
				sale_price = coalesce($7, sale_price), min_price = coalesce($8, min_price),
				reorder_level = coalesce($9, reorder_level), max_qty = coalesce($10, max_qty),
				valuation_method = CASE WHEN $11::text IS NULL THEN valuation_method ELSE nullif($11, '') END,
				custom = coalesce($12::jsonb, custom), status = coalesce($13, status),
				season = CASE WHEN $15::text IS NULL THEN season ELSE nullif($15, '') END,
				collection = CASE WHEN $16::text IS NULL THEN collection ELSE nullif($16, '') END,
				shelf_life_days = CASE WHEN $17::int IS NULL THEN shelf_life_days ELSE nullif($17, 0) END,
				is_sold = coalesce($18, is_sold),
				version = version + 1, updated_at = now(), updated_by = $14
			WHERE id = $1 AND version = $2`,
			itemID, p.Version, trimPtr(p.Name), p.Description, p.CategoryID, p.BrandID, p.SalePrice, p.MinPrice, p.ReorderLevel, p.MaxQty,
			p.Valuation, custom, p.Status, nullUUID(id.UserID), trimPtr(p.Season), trimPtr(p.Collection), p.ShelfLifeDays, p.IsSold)
		if err != nil {
			return mapDBError(err, "item")
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("version_conflict", "item %s was changed by someone else; reload and try again", cur.Name)
		}
		if p.Season != nil || p.Collection != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE inventory.items v SET season = t.season, collection = t.collection, version = v.version + 1, updated_at = now()
				FROM inventory.items t WHERE t.id = $1 AND v.template_id = t.id`, itemID); err != nil {
				return err
			}
		}
		if out, err = GetItemDetailTx(ctx, tx, itemID); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.item", itemID, audit.ActionUpdate, cur, out, EventItemUpdated, map[string]any{"item_id": itemID, "version": out.Version})
	})
	return out, err
}

// AddItem creates an item with its audit row and inventory.item.created event in one transaction.
// Setting a sale price needs inventory.item.edit_price only when the caller's role restricts prices;
// creating an item with a price is part of creating it, so inventory.item.create is enough.
func (s *Service) AddItem(ctx context.Context, in ItemInput) (ItemDetail, error) {
	var out ItemDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		it, err := CreateItemTx(ctx, tx, in)
		if err != nil {
			return mapDBError(err, "an item with this code or barcode")
		}
		if out, err = GetItemDetailTx(ctx, tx, it.ID); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.item", it.ID, audit.ActionCreate, nil, out, EventItemCreated, map[string]any{"item_id": it.ID, "code": out.Code})
	})
	return out, err
}

func trimPtr(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}

func validStatus(s string) bool {
	return s == "draft" || s == "active" || s == "blocked" || s == "discontinued"
}

func validValuation(s string) bool {
	switch s {
	case "wavg", "fifo", "fefo", "standard", "specific":
		return true
	}
	return false
}

func itemHasStock(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (bool, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.stock_balances WHERE item_id = $1 AND (qty <> 0 OR qty2 <> 0)`, itemID).Scan(&n)
	return n > 0, err
}

func itemHasMoves(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (bool, error) {
	var found bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.stock_moves WHERE item_id = $1)`, itemID).Scan(&found)
	return found, err
}

// DeleteItem soft-deletes an item. An item with stock cannot be deleted.
func (s *Service) DeleteItem(ctx context.Context, itemID uuid.UUID, version int) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if has, err := itemHasStock(ctx, tx, itemID); err != nil {
			return err
		} else if has {
			return apperr.Conflict("has_stock", "the item still has stock; write it off or sell it first, or set the status to discontinued")
		}
		tag, err := tx.Exec(ctx, `UPDATE inventory.items SET deleted_at = now(), version = version + 1, updated_at = now() WHERE id = $1 AND version = $2 AND deleted_at IS NULL`, itemID, version)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return versionOrMissing(ctx, tx, itemID)
		}
		return trail(ctx, tx, "inventory.item", itemID, audit.ActionDelete, nil, nil, EventItemDeleted, map[string]any{"item_id": itemID})
	})
}

// RestoreItem brings a soft-deleted item back. It fails when its code is now used by another item.
func (s *Service) RestoreItem(ctx context.Context, itemID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE inventory.items SET deleted_at = NULL, version = version + 1, updated_at = now() WHERE id = $1 AND deleted_at IS NOT NULL`, itemID)
		if err != nil {
			return mapDBError(err, "an item with this code")
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("deleted item")
		}
		return trail(ctx, tx, "inventory.item", itemID, audit.ActionUpdate, map[string]any{"deleted": true}, map[string]any{"deleted": false},
			EventItemUpdated, map[string]any{"item_id": itemID, "restored": true})
	})
}

func versionOrMissing(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) error {
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.items WHERE id = $1 AND deleted_at IS NULL`, itemID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("item")
	}
	return apperr.Conflict("version_conflict", "the item was changed by someone else; reload and try again")
}

// FeatureOptions carries what a feature needs when it is switched on.
type FeatureOptions struct {
	SecondaryUom  string      `json:"secondary_uom"`    // dual_unit
	StdQty2PerQty dec.Decimal `json:"std_qty2_per_qty"` // dual_unit
	CostByLot     bool        `json:"cost_by_lot"`      // lot
}

// SetFeature switches an advanced section on or off for one item.
// A feature that changes how stock is keyed (lot, serial, dual unit) can only change while the item
// has no stock, and a feature cannot be switched off while records depend on it.
func (s *Service) SetFeature(ctx context.Context, itemID uuid.UUID, feature string, on bool, opt FeatureOptions) (ItemDetail, error) {
	var out ItemDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := GetItemDetailTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM inventory.items WHERE id = $1 FOR UPDATE`, itemID); err != nil {
			return err
		}
		hasStock, err := itemHasStock(ctx, tx, itemID)
		if err != nil {
			return err
		}
		blockIfStock := func(what string) error {
			if hasStock {
				return apperr.Conflict("has_stock", "%s cannot change while the item has stock; bring the stock to zero first", what)
			}
			return nil
		}
		set := []string{}
		args := []any{itemID}
		add := func(sql string, v any) {
			args = append(args, v)
			set = append(set, strings.Replace(sql, "?", "$"+itoa(len(args)), 1))
		}
		feats := map[string]bool{}
		_ = json.Unmarshal(cur.Features, &feats)
		if !on && (Item{ItemType: cur.ItemType}).Stocked() {
			st, err := LoadSettings(ctx, tx, cur.CompanyID)
			if err != nil {
				return err
			}
			if st.Mandatory(feature) {
				return apperr.Conflict("feature_mandatory", "%s is required for every item of this company (set by its industry template)", featureLabel(feature))
			}
		}
		switch feature {
		case FeatureLot:
			if err := blockIfStock("lot tracking"); err != nil {
				return err
			}
			if on {
				add("tracking = ?", "lot")
				add("cost_by_lot = ?", opt.CostByLot)
			} else {
				add("tracking = ?", "none")
				add("cost_by_lot = ?", false)
				add("has_expiry = ?", false)
				feats[FeatureExpiry] = false
			}
		case FeatureExpiry:
			if on {
				if cur.Tracking != "lot" {
					if err := blockIfStock("expiry tracking (it needs lots)"); err != nil {
						return err
					}
					add("tracking = ?", "lot")
					feats[FeatureLot] = true
				}
			} else {
				var n int
				if err := tx.QueryRow(ctx, `
					SELECT count(*) FROM inventory.stock_balances b JOIN inventory.lots l ON l.id = b.lot_id
					WHERE b.item_id = $1 AND b.qty <> 0 AND l.expiry_date IS NOT NULL`, itemID).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return apperr.Conflict("in_use", "expiry cannot be switched off while lots with an expiry date are in stock")
				}
			}
			add("has_expiry = ?", on)
		case FeatureSerial:
			if err := blockIfStock("serial tracking"); err != nil {
				return err
			}
			if on {
				add("tracking = ?", "serial")
			} else {
				add("tracking = ?", "none")
			}
		case FeatureDualUnit:
			if err := blockIfStock("dual-unit tracking"); err != nil {
				return err
			}
			if on {
				if opt.SecondaryUom == "" || !opt.StdQty2PerQty.IsPositive() {
					return apperr.Validation("std_conversion_required", "a dual-unit item needs a second unit and a standard conversion")
				}
				sid, err := UomID(ctx, tx, opt.SecondaryUom)
				if err != nil {
					return err
				}
				if sid == cur.BaseUomID {
					return apperr.Validation("same_unit", "the second unit must differ from the base unit")
				}
				add("secondary_uom_id = ?", sid)
				add("std_qty2_per_qty = ?", opt.StdQty2PerQty)
				add("track_mode = ?", "dual")
			} else {
				add("track_mode = ?", "qty_only")
			}
		case FeatureMultiUnit:
			if !on {
				var n int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.item_uoms WHERE item_id = $1`, itemID).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return apperr.Conflict("in_use", "remove the item's alternate units before switching multi-unit off")
				}
			}
		case FeatureRecipe:
			if !on {
				if n, err := countIfTable(ctx, tx, "mfg.boms", `SELECT count(*) FROM mfg.boms WHERE item_id = $1`, itemID); err != nil {
					return err
				} else if n > 0 {
					return apperr.Conflict("in_use", "the item has a recipe; delete the recipe before switching this off")
				}
			}
		case FeatureVariants:
			if !on {
				var n int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.items WHERE template_id = $1 AND deleted_at IS NULL`, itemID).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return apperr.Conflict("in_use", "the item has %d variants; delete them before switching variants off", n)
				}
			}
		case FeatureBins:
		default:
			return apperr.Validation("unknown_feature", "unknown feature %q", feature)
		}
		feats[feature] = on
		for k, v := range feats {
			if !v {
				delete(feats, k)
			}
		}
		fj, _ := json.Marshal(feats)
		add("features = ?", fj)
		if _, err := tx.Exec(ctx, `UPDATE inventory.items SET `+strings.Join(set, ", ")+`, version = version + 1, updated_at = now() WHERE id = $1`, args...); err != nil {
			return mapDBError(err, "item")
		}
		if out, err = GetItemDetailTx(ctx, tx, itemID); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.item", itemID, audit.ActionUpdate, map[string]any{"features": cur.Features}, map[string]any{"features": out.Features},
			EventItemUpdated, map[string]any{"item_id": itemID, "feature": feature, "on": on})
	})
	return out, err
}

// featureLabel names a feature in messages.
func featureLabel(feature string) string {
	switch feature {
	case FeatureLot:
		return "Batch (lot) tracking"
	case FeatureExpiry:
		return "Expiry tracking"
	case FeatureSerial:
		return "Serial numbers"
	case FeatureMultiUnit:
		return "More units"
	case FeatureBins:
		return "Bin locations"
	}
	return feature
}

func itoa(n int) string {
	return decimal.NewFromInt(int64(n)).String()
}

// countIfTable runs a count query only when the table exists (other modules may not be installed yet).
func countIfTable(ctx context.Context, tx pgx.Tx, table, q string, args ...any) (int, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil || !exists {
		return 0, err
	}
	var n int
	err := tx.QueryRow(ctx, q, args...).Scan(&n)
	return n, err
}

// GetFormSchema exposes FormSchema as a use case.
func (s *Service) GetFormSchema(ctx context.Context, itemID uuid.UUID) ([]FormSection, error) {
	var out []FormSection
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = FormSchema(ctx, tx, itemID)
		return err
	})
	return out, err
}

// ---- alternate units, barcodes, vendors ----

// ItemUomRow is an alternate unit of an item.
type ItemUomRow struct {
	ID              uuid.UUID    `json:"id"`
	UomID           uuid.UUID    `json:"uom_id"`
	Uom             string       `json:"uom"`
	Factor          dec.Decimal  `json:"factor"`
	PurchaseDefault bool         `json:"purchase_default"`
	SalesDefault    bool         `json:"sales_default"`
	SalePrice       *dec.Decimal `json:"sale_price"`
}

// SetItemUom adds or changes an alternate unit and switches the multi-unit feature on.
// The factor of a unit cannot change once the item has stock moves (history is in base units, but
// open documents entered in that unit would silently change meaning).
func (s *Service) SetItemUom(ctx context.Context, itemID uuid.UUID, a AltUom) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		it, err := GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		uomID, err := UomID(ctx, tx, a.UomCode)
		if err != nil {
			return err
		}
		if uomID == it.BaseUomID {
			return apperr.Validation("same_unit", "the base unit cannot be an alternate unit")
		}
		if !a.Factor.IsPositive() {
			return apperr.Validation("bad_factor", "conversion factor must be greater than zero")
		}
		var old dec.Decimal
		err = tx.QueryRow(ctx, `SELECT factor FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, itemID, uomID).Scan(&old)
		if err == nil && !old.Equal(a.Factor) {
			if moved, err := itemHasMoves(ctx, tx, itemID); err != nil {
				return err
			} else if moved {
				return apperr.Conflict("in_use", "the conversion of %s cannot change after the item has stock movements; add a new unit instead", a.UomCode)
			}
		} else if err != nil && err != pgx.ErrNoRows {
			return err
		}
		var price *dec.Decimal
		if a.SalePrice.IsPositive() {
			price = &a.SalePrice
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.item_uoms (id, tenant_id, item_id, uom_id, factor, is_purchase_default, is_sales_default, sale_price)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, item_id, uom_id) DO UPDATE SET factor = EXCLUDED.factor, is_purchase_default = EXCLUDED.is_purchase_default,
				is_sales_default = EXCLUDED.is_sales_default, sale_price = EXCLUDED.sale_price`,
			ids.New(), id.TenantID, itemID, uomID, a.Factor, a.PurchaseDefault, a.SalesDefault, price); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.items SET features = features || '{"multi_unit": true}'::jsonb, version = version + 1, updated_at = now() WHERE id = $1`, itemID); err != nil {
			return err
		}
		return itemChange(ctx, tx, itemID, "unit_set", a)
	})
}

// RemoveItemUom removes an alternate unit that no price list uses.
func (s *Service) RemoveItemUom(ctx context.Context, itemID uuid.UUID, uomCode string) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		uomID, err := UomID(ctx, tx, uomCode)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.price_list_items WHERE item_id = $1 AND uom_id = $2`, itemID, uomID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return apperr.Conflict("in_use", "unit %s is used on a price list for this item", uomCode)
		}
		tag, err := tx.Exec(ctx, `DELETE FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, itemID, uomID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("alternate unit")
		}
		return itemChange(ctx, tx, itemID, "unit_removed", uomCode)
	})
}

// ListItemUoms lists the alternate units of an item, largest first.
func (s *Service) ListItemUoms(ctx context.Context, itemID uuid.UUID) ([]ItemUomRow, error) {
	var out []ItemUomRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT iu.id, iu.uom_id, u.code, iu.factor, iu.is_purchase_default, iu.is_sales_default, iu.sale_price
			FROM inventory.item_uoms iu JOIN inventory.uoms u ON u.id = iu.uom_id WHERE iu.item_id = $1 ORDER BY iu.factor DESC, u.code`, itemID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ItemUomRow
			if err := rows.Scan(&r.ID, &r.UomID, &r.Uom, &r.Factor, &r.PurchaseDefault, &r.SalesDefault, &r.SalePrice); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// BarcodeInput adds a barcode to an item, optionally for one of its units.
type BarcodeInput struct {
	Barcode string `json:"barcode"`
	Uom     string `json:"uom"`  // empty = base unit
	Kind    string `json:"kind"` // ean13 (default), upc, code128, qr, scale, tag
}

// ListBarcodes returns the barcodes of an item, oldest first (C5).
func (s *Service) ListBarcodes(ctx context.Context, itemID uuid.UUID) ([]BarcodeInput, error) {
	out := []BarcodeInput{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT b.barcode, coalesce(u.code, ''), b.kind FROM inventory.item_barcodes b
			LEFT JOIN inventory.uoms u ON u.id = b.uom_id WHERE b.item_id = $1 ORDER BY b.id`, itemID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (BarcodeInput, error) {
			var b BarcodeInput
			return b, r.Scan(&b.Barcode, &b.Uom, &b.Kind)
		})
		return err
	})
	return out, err
}

// AddBarcode adds a barcode. Barcodes are unique per company.
func (s *Service) AddBarcode(ctx context.Context, itemID uuid.UUID, in BarcodeInput) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		it, err := GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		in.Barcode = strings.TrimSpace(in.Barcode)
		if in.Barcode == "" {
			return apperr.Validation("barcode_required", "barcode is required")
		}
		var uomID *uuid.UUID
		if in.Uom != "" {
			u, err := UomID(ctx, tx, in.Uom)
			if err != nil {
				return err
			}
			if _, err := Factor(ctx, tx, it, u); err != nil {
				return err
			}
			uomID = &u
		}
		if in.Kind == "" {
			in.Kind = "ean13"
		}
		_, err = tx.Exec(ctx, `INSERT INTO inventory.item_barcodes (id, tenant_id, company_id, item_id, uom_id, barcode, kind) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), id.TenantID, it.CompanyID, itemID, uomID, in.Barcode, in.Kind)
		if err != nil {
			return mapDBError(err, "barcode "+in.Barcode)
		}
		return itemChange(ctx, tx, itemID, "barcode_added", in)
	})
}

// RemoveBarcode deletes a barcode of an item.
func (s *Service) RemoveBarcode(ctx context.Context, itemID uuid.UUID, barcode string) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM inventory.item_barcodes WHERE item_id = $1 AND barcode = $2`, itemID, barcode)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("barcode")
		}
		return itemChange(ctx, tx, itemID, "barcode_removed", barcode)
	})
}

// ItemVendorInput links a vendor to an item.
type ItemVendorInput struct {
	PartyID        uuid.UUID    `json:"party_id"`
	VendorItemCode string       `json:"vendor_item_code"`
	LastPrice      *dec.Decimal `json:"last_price"`
	LeadTimeDays   *int         `json:"lead_time_days"`
	Preferred      bool         `json:"is_preferred"`
}

// SetItemVendor adds or updates a vendor of an item. Only one vendor per item is preferred.
func (s *Service) SetItemVendor(ctx context.Context, itemID uuid.UUID, in ItemVendorInput) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var isVendor bool
		if err := tx.QueryRow(ctx, `SELECT is_vendor FROM core.parties WHERE id = $1 AND deleted_at IS NULL`, in.PartyID).Scan(&isVendor); err != nil {
			if err == pgx.ErrNoRows {
				return apperr.NotFound("vendor")
			}
			return err
		}
		if !isVendor {
			return apperr.Validation("not_a_vendor", "the party is not a vendor")
		}
		if in.Preferred {
			if _, err := tx.Exec(ctx, `UPDATE inventory.item_vendors SET is_preferred = false WHERE item_id = $1`, itemID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO inventory.item_vendors (id, tenant_id, item_id, party_id, vendor_item_code, last_price, lead_time_days, is_preferred)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, item_id, party_id) DO UPDATE SET vendor_item_code = EXCLUDED.vendor_item_code, last_price = EXCLUDED.last_price,
				lead_time_days = EXCLUDED.lead_time_days, is_preferred = EXCLUDED.is_preferred`,
			ids.New(), id.TenantID, itemID, in.PartyID, nullStr(in.VendorItemCode), in.LastPrice, in.LeadTimeDays, in.Preferred)
		if err != nil {
			return mapDBError(err, "item vendor")
		}
		return itemChange(ctx, tx, itemID, "vendor_set", in)
	})
}

// RemoveItemVendor unlinks a vendor from an item.
func (s *Service) RemoveItemVendor(ctx context.Context, itemID, partyID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM inventory.item_vendors WHERE item_id = $1 AND party_id = $2`, itemID, partyID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return itemChange(ctx, tx, itemID, "vendor_removed", partyID)
	})
}

// itemChange records a change to a part of an item (units, barcodes, vendors).
func itemChange(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, what string, detail any) error {
	return trail(ctx, tx, "inventory.item", itemID, audit.ActionUpdate, nil, map[string]any{what: detail},
		EventItemUpdated, map[string]any{"item_id": itemID, "change": what})
}
