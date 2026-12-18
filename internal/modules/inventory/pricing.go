package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// PriceList is a named set of prices, optionally valid for a period. One sale list is the default.
type PriceList struct {
	ID        uuid.UUID  `json:"id"`
	CompanyID uuid.UUID  `json:"company_id"`
	Code      string     `json:"code"`
	Name      string     `json:"name"`
	Kind      string     `json:"kind"` // sale or purchase
	Currency  string     `json:"currency_code"`
	ValidFrom *time.Time `json:"valid_from"`
	ValidTo   *time.Time `json:"valid_to"`
	IsDefault bool       `json:"is_default"`
}

// PriceListItem is the price of an item in a unit from a minimum quantity (quantity break).
type PriceListItem struct {
	ID        uuid.UUID   `json:"id"`
	ItemID    uuid.UUID   `json:"item_id"`
	ItemCode  string      `json:"item_code"` // read only
	ItemName  string      `json:"item_name"` // read only
	UomID     uuid.UUID   `json:"uom_id"`
	Uom       string      `json:"uom"` // unit code; empty = the item's base unit
	MinQty    dec.Decimal `json:"min_qty"`
	Price     dec.Decimal `json:"price"`
	ValidFrom *time.Time  `json:"valid_from"`
	ValidTo   *time.Time  `json:"valid_to"`
}

// SavePriceList creates a price list, or updates the one with the same code.
func (s *Service) SavePriceList(ctx context.Context, p PriceList) (PriceList, error) {
	p.Code, p.Name = strings.ToUpper(strings.TrimSpace(p.Code)), strings.TrimSpace(p.Name)
	if p.Code == "" {
		return p, apperr.Validation("code_required", "price list code is required")
	}
	if p.Name == "" {
		p.Name = p.Code
	}
	if p.Kind == "" {
		p.Kind = "sale"
	}
	if p.Kind != "sale" && p.Kind != "purchase" {
		return p, apperr.Validation("bad_kind", "a price list is for sale or purchase")
	}
	if p.Currency == "" {
		p.Currency = "PKR"
	}
	if p.ValidFrom != nil && p.ValidTo != nil && p.ValidTo.Before(*p.ValidFrom) {
		return p, apperr.Validation("bad_validity", "valid-to is before valid-from")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if p.IsDefault {
			if _, err := tx.Exec(ctx, `UPDATE inventory.price_lists SET is_default = false WHERE company_id = $1 AND kind = $2 AND is_default`, p.CompanyID, p.Kind); err != nil {
				return err
			}
		}
		if err := mapDBError(tx.QueryRow(ctx, `
			INSERT INTO inventory.price_lists (id, tenant_id, company_id, code, name, currency_code, kind, valid_from, valid_to, is_default)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = EXCLUDED.name, currency_code = EXCLUDED.currency_code,
				valid_from = EXCLUDED.valid_from, valid_to = EXCLUDED.valid_to, is_default = EXCLUDED.is_default
			RETURNING id`,
			ids.New(), id.TenantID, p.CompanyID, p.Code, p.Name, p.Currency, p.Kind, p.ValidFrom, p.ValidTo, p.IsDefault).Scan(&p.ID), "price list "+p.Code); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.price_list", p.ID, audit.ActionUpdate, nil, p, "", nil)
	})
	return p, err
}

// ListPriceLists lists the price lists of a company.
func (s *Service) ListPriceLists(ctx context.Context, companyID uuid.UUID) ([]PriceList, error) {
	var out []PriceList
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, company_id, code, name, kind, currency_code, valid_from, valid_to, is_default FROM inventory.price_lists WHERE company_id = $1 ORDER BY code`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p PriceList
			if err := rows.Scan(&p.ID, &p.CompanyID, &p.Code, &p.Name, &p.Kind, &p.Currency, &p.ValidFrom, &p.ValidTo, &p.IsDefault); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// SetPrice sets the price of an item on a list for a unit and minimum quantity. The same
// item + unit + minimum quantity + valid-from replaces the earlier price.
func (s *Service) SetPrice(ctx context.Context, priceListID uuid.UUID, in PriceListItem) (PriceListItem, error) {
	if in.Price.IsNegative() || in.MinQty.IsNegative() {
		return in, apperr.Validation("bad_number", "price and minimum quantity cannot be negative")
	}
	if in.ValidFrom != nil && in.ValidTo != nil && in.ValidTo.Before(*in.ValidFrom) {
		return in, apperr.Validation("bad_validity", "valid-to is before valid-from")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.price_lists WHERE id = $1`, priceListID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return apperr.NotFound("price list")
		}
		it, err := GetItem(ctx, tx, in.ItemID)
		if err != nil {
			return err
		}
		if in.UomID == uuid.Nil {
			in.UomID = it.BaseUomID
			if in.Uom != "" {
				if in.UomID, err = UomID(ctx, tx, in.Uom); err != nil {
					return err
				}
			}
		}
		if _, err := Factor(ctx, tx, it, in.UomID); err != nil {
			return err
		}
		var old *dec.Decimal
		if err := tx.QueryRow(ctx, `
			WITH d AS (DELETE FROM inventory.price_list_items
				WHERE price_list_id = $1 AND item_id = $2 AND uom_id = $3 AND min_qty = $4 AND valid_from IS NOT DISTINCT FROM $5 RETURNING price)
			SELECT max(price) FROM d`,
			priceListID, in.ItemID, in.UomID, in.MinQty, in.ValidFrom).Scan(&old); err != nil {
			return err
		}
		in.ID = ids.New()
		_, err = tx.Exec(ctx, `
			INSERT INTO inventory.price_list_items (id, tenant_id, price_list_id, item_id, uom_id, min_qty, price, valid_from, valid_to)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			in.ID, id.TenantID, priceListID, in.ItemID, in.UomID, in.MinQty, dec.Cost(in.Price), in.ValidFrom, in.ValidTo)
		if err != nil {
			return mapDBError(err, "price")
		}
		return trail(ctx, tx, "inventory.price_list", priceListID, audit.ActionUpdate, map[string]any{"item_id": in.ItemID, "price": old}, in,
			EventPriceChanged, map[string]any{"price_list_id": priceListID, "item_id": in.ItemID})
	})
	return in, err
}

// ListPrices lists the prices on a list, optionally for one item.
func (s *Service) ListPrices(ctx context.Context, priceListID, itemID uuid.UUID) ([]PriceListItem, error) {
	var out []PriceListItem
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT p.id, p.item_id, i.code, i.name, p.uom_id, u.code, p.min_qty, p.price, p.valid_from, p.valid_to
			FROM inventory.price_list_items p JOIN inventory.uoms u ON u.id = p.uom_id JOIN inventory.items i ON i.id = p.item_id
			WHERE p.price_list_id = $1 AND ($2::uuid IS NULL OR p.item_id = $2)
			ORDER BY i.name, p.item_id, u.code, p.min_qty, p.valid_from NULLS FIRST LIMIT 5000`, priceListID, nullUUID(itemID))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p PriceListItem
			if err := rows.Scan(&p.ID, &p.ItemID, &p.ItemCode, &p.ItemName, &p.UomID, &p.Uom, &p.MinQty, &p.Price, &p.ValidFrom, &p.ValidTo); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// DeletePrice removes one price from a list.
func (s *Service) DeletePrice(ctx context.Context, priceListID, priceID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM inventory.price_list_items WHERE id = $1 AND price_list_id = $2`, priceID, priceListID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("price")
		}
		return trail(ctx, tx, "inventory.price_list", priceListID, audit.ActionDelete, map[string]any{"price_id": priceID}, nil,
			EventPriceChanged, map[string]any{"price_list_id": priceListID})
	})
}

// Price is a resolved unit price and where it came from.
type Price struct {
	UnitPrice   dec.Decimal  `json:"unit_price"` // per one of the requested unit
	Source      string       `json:"source"`     // customer_price_list, group_price_list, default_price_list, unit_price, item_price
	PriceListID uuid.UUID    `json:"price_list_id"`
	Factor      dec.Decimal  `json:"factor"`    // base units in one requested unit
	MinPrice    *dec.Decimal `json:"min_price"` // lowest allowed price for the requested unit, when the item has one
}

// ResolvePrice finds the sale price of qty of an item in a unit for a customer on a date:
//
//  1. the customer's own price list,
//  2. the price list of the customer's group,
//  3. the company's default sale price list,
//  4. the sale price set on the item's unit (item_uoms.sale_price),
//  5. the item's sale price × the unit's factor.
//
// On a list the best quantity break applies: the entry with the highest minimum quantity that qty
// reaches, among entries valid on the date. A list without a price for the requested unit but with
// one for the base unit gives base price × factor (breaks then compare in base units).
// A list that is out of its validity period is skipped. uomID uuid.Nil means the base unit;
// customerID uuid.Nil means a walk-in customer.
func ResolvePrice(ctx context.Context, tx pgx.Tx, item Item, uomID uuid.UUID, qty dec.Decimal, customerID uuid.UUID, date time.Time) (Price, error) {
	if uomID == uuid.Nil {
		uomID = item.BaseUomID
	}
	factor, err := Factor(ctx, tx, item, uomID)
	if err != nil {
		return Price{}, err
	}
	out := Price{Factor: factor}
	var minPrice *dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT min_price FROM inventory.items WHERE id = $1`, item.ID).Scan(&minPrice); err != nil {
		return Price{}, err
	}
	if minPrice != nil {
		m := dec.Cost(minPrice.Mul(factor))
		out.MinPrice = &m
	}

	type cand struct {
		id     *uuid.UUID
		source string
	}
	var cands []cand
	if customerID != uuid.Nil {
		var own, group *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT cp.price_list_id, g.price_list_id FROM core.customer_profiles cp
			LEFT JOIN core.customer_groups g ON g.id = cp.customer_group_id WHERE cp.party_id = $1`, customerID).Scan(&own, &group)
		if err != nil && err != pgx.ErrNoRows {
			return Price{}, err
		}
		cands = append(cands, cand{own, "customer_price_list"}, cand{group, "group_price_list"})
	}
	var def *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM inventory.price_lists WHERE company_id = $1 AND kind = 'sale' AND is_default LIMIT 1`, item.CompanyID).Scan(&def); err != nil && err != pgx.ErrNoRows {
		return Price{}, err
	}
	cands = append(cands, cand{def, "default_price_list"})

	baseQty := qty.Mul(factor)
	for _, c := range cands {
		if c.id == nil {
			continue
		}
		var price dec.Decimal
		var rowUom uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT p.price, p.uom_id FROM inventory.price_list_items p JOIN inventory.price_lists l ON l.id = p.price_list_id
			WHERE p.price_list_id = $1 AND p.item_id = $2 AND l.kind = 'sale'
			  AND (l.valid_from IS NULL OR l.valid_from <= $6) AND (l.valid_to IS NULL OR l.valid_to >= $6)
			  AND (p.valid_from IS NULL OR p.valid_from <= $6) AND (p.valid_to IS NULL OR p.valid_to >= $6)
			  AND ((p.uom_id = $3 AND p.min_qty <= $5) OR (p.uom_id = $4 AND p.uom_id <> $3 AND p.min_qty <= $7))
			ORDER BY (p.uom_id = $3) DESC, p.min_qty DESC, p.valid_from DESC NULLS LAST LIMIT 1`,
			*c.id, item.ID, uomID, item.BaseUomID, qty, date, baseQty).Scan(&price, &rowUom)
		if err == pgx.ErrNoRows {
			continue
		}
		if err != nil {
			return Price{}, err
		}
		if rowUom != uomID {
			price = dec.Cost(price.Mul(factor))
		}
		out.UnitPrice, out.Source, out.PriceListID = price, c.source, *c.id
		return out, nil
	}

	if uomID != item.BaseUomID {
		var unitPrice *dec.Decimal
		err := tx.QueryRow(ctx, `SELECT sale_price FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, item.ID, uomID).Scan(&unitPrice)
		if err != nil && err != pgx.ErrNoRows {
			return Price{}, err
		}
		if unitPrice != nil {
			out.UnitPrice, out.Source = *unitPrice, "unit_price"
			return out, nil
		}
	}
	out.UnitPrice, out.Source = dec.Cost(item.SalePrice.Mul(factor)), "item_price"
	return out, nil
}

// CheckMinPrice refuses a unit price below the item's minimum price (for the unit the price is in).
// A caller with the right to sell below the minimum skips this check.
func CheckMinPrice(p Price, unitPrice dec.Decimal, itemName string) error {
	if p.MinPrice != nil && unitPrice.LessThan(*p.MinPrice) {
		return apperr.Validation("below_min_price", "%s cannot be sold below %s (entered %s)", itemName, p.MinPrice.String(), unitPrice.String())
	}
	return nil
}

// GetPrice resolves a price in its own transaction.
func (s *Service) GetPrice(ctx context.Context, itemID, uomID uuid.UUID, qty dec.Decimal, customerID uuid.UUID, date time.Time) (Price, error) {
	var p Price
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		it, err := GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		p, err = ResolvePrice(ctx, tx, it, uomID, qty, customerID, date)
		return err
	})
	return p, err
}

// ---- promotions ----

// PromoRule is the rule of a promotion. An empty ItemIDs and CategoryIDs means every item.
type PromoRule struct {
	ItemIDs     []uuid.UUID `json:"item_ids,omitempty"`
	CategoryIDs []uuid.UUID `json:"category_ids,omitempty"`
	MinQty      dec.Decimal `json:"min_qty"` // the promotion starts at this quantity
	Percent     dec.Decimal `json:"percent"` // kind percent: % off
	Amount      dec.Decimal `json:"amount"`  // kind fixed: amount off per unit
	BuyQty      dec.Decimal `json:"buy_qty"` // kind buy_x_get_y: buy X ...
	GetQty      dec.Decimal `json:"get_qty"` // ... get Y free
	// Mix and match (X1, ADR-0047): any MixQty units of the covered items together cost MixPrice.
	MixQty   dec.Decimal `json:"mix_qty"`
	MixPrice dec.Decimal `json:"mix_price"`
	// Happy hour (X1): weekdays as bits, Monday = 1 … Sunday = 64 (0 or 127: every day), and times
	// "HH:MM" in the company's time zone (from after to runs past midnight; both empty: all day).
	Days     int    `json:"days,omitempty"`
	FromTime string `json:"from_time,omitempty"`
	ToTime   string `json:"to_time,omitempty"`
	// Trade schemes (X2, ADR-0049): only customers in one of these groups get the promotion (empty: everyone).
	CustomerGroupIDs []uuid.UUID `json:"customer_group_ids,omitempty"`
}

// Promotion is a time-limited discount rule.
type Promotion struct {
	ID        uuid.UUID  `json:"id"`
	CompanyID uuid.UUID  `json:"company_id"`
	Name      string     `json:"name"`
	Kind      string     `json:"kind"` // percent, fixed, buy_x_get_y
	Rule      PromoRule  `json:"rule"`
	ValidFrom *time.Time `json:"valid_from"`
	ValidTo   *time.Time `json:"valid_to"`
	Priority  int        `json:"priority"`
	Active    bool       `json:"is_active"`
}

// PromoResult is what a promotion gives on one line.
type PromoResult struct {
	PromotionID uuid.UUID   `json:"promotion_id"`
	Name        string      `json:"name"`
	Discount    dec.Decimal `json:"discount"` // total off the line
	FreeQty     dec.Decimal `json:"free_qty"` // units of the line that are free (buy X get Y)
}

func (p Promotion) validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return apperr.Validation("name_required", "promotion name is required")
	}
	r := p.Rule
	switch p.Kind {
	case "percent":
		if !r.Percent.IsPositive() || r.Percent.GreaterThan(dec.I(100)) {
			return apperr.Validation("bad_percent", "percent must be more than 0 and at most 100")
		}
	case "fixed":
		if !r.Amount.IsPositive() {
			return apperr.Validation("bad_amount", "the amount off must be more than zero")
		}
	case "buy_x_get_y":
		if !r.BuyQty.IsPositive() || !r.GetQty.IsPositive() {
			return apperr.Validation("bad_quantities", "buy and get quantities must be more than zero")
		}
	case "mix_match":
		if !r.MixQty.IsPositive() || !r.MixQty.Equal(r.MixQty.Floor()) || r.MixQty.LessThan(dec.I(2)) {
			return apperr.Validation("bad_quantities", "mix and match needs a whole number of items, at least 2")
		}
		if r.MixPrice.IsNegative() || r.MixPrice.IsZero() {
			return apperr.Validation("bad_amount", "the price of the set must be more than zero")
		}
	default:
		return apperr.Validation("bad_kind", "promotion kind must be percent, fixed, buy_x_get_y or mix_match")
	}
	if r.Days < 0 || r.Days > 127 {
		return apperr.Validation("bad_days", "days must be a set of weekdays")
	}
	if (strings.TrimSpace(r.FromTime) == "") != (strings.TrimSpace(r.ToTime) == "") {
		return apperr.Validation("bad_time", "give both a start and an end time, or neither")
	}
	for _, t := range []string{r.FromTime, r.ToTime} {
		if _, err := time.Parse("15:04", strings.TrimSpace(t)); strings.TrimSpace(t) != "" && err != nil {
			return apperr.Validation("bad_time", "times are HH:MM, for example 17:00")
		}
	}
	if r.FromTime != "" && strings.TrimSpace(r.FromTime) == strings.TrimSpace(r.ToTime) {
		return apperr.Validation("bad_time", "the start and end time are the same")
	}
	if r.MinQty.IsNegative() {
		return apperr.Validation("bad_min_qty", "minimum quantity cannot be negative")
	}
	if p.ValidFrom != nil && p.ValidTo != nil && p.ValidTo.Before(*p.ValidFrom) {
		return apperr.Validation("bad_validity", "valid-to is before valid-from")
	}
	return nil
}

// CreatePromotion adds a promotion.
func (s *Service) CreatePromotion(ctx context.Context, p Promotion) (Promotion, error) {
	if err := p.validate(); err != nil {
		return p, err
	}
	p.ID, p.Active = ids.New(), true
	rule, _ := json.Marshal(p.Rule)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		_, err := tx.Exec(ctx, `
			INSERT INTO inventory.promotions (id, tenant_id, company_id, name, kind, rule, valid_from, valid_to, priority)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			p.ID, id.TenantID, p.CompanyID, strings.TrimSpace(p.Name), p.Kind, rule, p.ValidFrom, p.ValidTo, p.Priority)
		if err != nil {
			return mapDBError(err, "promotion")
		}
		return trail(ctx, tx, "inventory.promotion", p.ID, audit.ActionCreate, nil, p, "", nil)
	})
	return p, err
}

// UpdatePromotion changes a promotion's name, kind, rule, dates and priority (X1). Receipts already sold
// keep what they were given.
func (s *Service) UpdatePromotion(ctx context.Context, p Promotion) (Promotion, error) {
	if err := p.validate(); err != nil {
		return p, err
	}
	rule, _ := json.Marshal(p.Rule)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			UPDATE inventory.promotions SET name = $3, kind = $4, rule = $5, valid_from = $6, valid_to = $7, priority = $8,
				version = version + 1, updated_at = now()
			WHERE id = $1 AND company_id = $2 RETURNING is_active`,
			p.ID, p.CompanyID, strings.TrimSpace(p.Name), p.Kind, rule, p.ValidFrom, p.ValidTo, p.Priority).Scan(&p.Active)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("promotion")
		}
		if err != nil {
			return mapDBError(err, "promotion")
		}
		return trail(ctx, tx, "inventory.promotion", p.ID, audit.ActionUpdate, nil, p, "", nil)
	})
	return p, err
}

// SetPromotionActive switches a promotion on or off.
func (s *Service) SetPromotionActive(ctx context.Context, promotionID uuid.UUID, active bool) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE inventory.promotions SET is_active = $2, version = version + 1, updated_at = now() WHERE id = $1`, promotionID, active)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("promotion")
		}
		return trail(ctx, tx, "inventory.promotion", promotionID, audit.ActionUpdate, nil, map[string]any{"is_active": active}, "", nil)
	})
}

func loadPromotions(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, date *time.Time) ([]Promotion, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, company_id, name, kind, rule, valid_from, valid_to, priority, is_active FROM inventory.promotions
		WHERE company_id = $1 AND ($2::date IS NULL OR (is_active AND (valid_from IS NULL OR valid_from <= $2) AND (valid_to IS NULL OR valid_to >= $2)))
		ORDER BY priority DESC, created_at, id`, companyID, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Promotion
	for rows.Next() {
		var p Promotion
		var rule []byte
		if err := rows.Scan(&p.ID, &p.CompanyID, &p.Name, &p.Kind, &rule, &p.ValidFrom, &p.ValidTo, &p.Priority, &p.Active); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rule, &p.Rule); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPromotions lists every promotion of a company, active or not.
func (s *Service) ListPromotions(ctx context.Context, companyID uuid.UUID) ([]Promotion, error) {
	var out []Promotion
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadPromotions(ctx, tx, companyID, nil)
		return err
	})
	return out, err
}

// Applies reports whether the promotion covers the item.
func (p Promotion) Applies(itemID, categoryID uuid.UUID) bool {
	r := p.Rule
	if len(r.ItemIDs) == 0 && len(r.CategoryIDs) == 0 {
		return true
	}
	for _, id := range r.ItemIDs {
		if id == itemID {
			return true
		}
	}
	for _, id := range r.CategoryIDs {
		if id == categoryID && categoryID != uuid.Nil {
			return true
		}
	}
	return false
}

// Apply computes what the promotion gives on a line of qty at unitPrice (qty in the unit the price is for):
//
//	percent      qty × price × percent / 100
//	fixed        qty × amount (never more than the price)
//	buy_x_get_y  for every full group of X + Y units, Y are free: discount = free units × price
//
// Nothing is given below the rule's minimum quantity.
func (p Promotion) Apply(qty, unitPrice dec.Decimal) PromoResult {
	res := PromoResult{PromotionID: p.ID, Name: p.Name}
	r := p.Rule
	if !qty.IsPositive() || qty.LessThan(r.MinQty) {
		return res
	}
	switch p.Kind {
	case "percent":
		res.Discount = dec.Money(qty.Mul(unitPrice).Mul(r.Percent).Div(dec.I(100)))
	case "fixed":
		off := r.Amount
		if off.GreaterThan(unitPrice) {
			off = unitPrice
		}
		res.Discount = dec.Money(qty.Mul(off))
	case "buy_x_get_y":
		group := r.BuyQty.Add(r.GetQty)
		if group.IsPositive() {
			res.FreeQty = qty.Div(group).Floor().Mul(r.GetQty)
			res.Discount = dec.Money(res.FreeQty.Mul(unitPrice))
		}
	}
	return res
}

// BestPromotion evaluates the promotions valid on the date for a line and returns the one that
// gives the largest discount; among equal discounts the higher priority wins. Promotions do not stack.
// The result has a zero Discount when nothing applies.
func BestPromotion(ctx context.Context, tx pgx.Tx, item Item, qty, unitPrice dec.Decimal, date time.Time) (PromoResult, error) {
	promos, err := loadPromotions(ctx, tx, item.CompanyID, &date)
	if err != nil {
		return PromoResult{}, err
	}
	var best PromoResult
	for _, p := range promos { // ordered by priority, highest first
		if !p.Applies(item.ID, item.CategoryID) {
			continue
		}
		if r := p.Apply(qty, unitPrice); r.Discount.GreaterThan(best.Discount) {
			best = r
		}
	}
	return best, nil
}
