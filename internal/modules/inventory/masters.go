// Package inventory owns items, units, lots, the append-only stock ledger and stock valuation.
package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Service exposes inventory use cases that run in their own transaction.
type Service struct {
	Pool *pgxpool.Pool
}

// Feature keys that switch advanced sections on for one item (docs/07, docs/22 §4).
const (
	FeatureMultiUnit = "multi_unit"
	FeatureLot       = "lot"
	FeatureExpiry    = "expiry"
	FeatureSerial    = "serial"
	FeatureDualUnit  = "dual_unit"
	FeatureRecipe    = "recipe"
	FeatureVariants  = "variants"
	FeatureBins      = "bins"
)

type seedUom struct {
	category, code, name, factor string
	precision                    int
}

var defaultUoms = []seedUom{
	{"count", "pcs", "Piece", "1", 0},
	{"count", "pair", "Pair", "1", 0},
	{"count", "set", "Set", "1", 0},
	{"count", "dozen", "Dozen", "12", 0},
	{"weight", "kg", "Kilogram", "1", 3},
	{"weight", "g", "Gram", "0.001", 3},
	{"volume", "l", "Liter", "1", 3},
	{"volume", "ml", "Milliliter", "0.001", 0},
	{"length", "m", "Meter", "1", 2},
	{"length", "cm", "Centimeter", "0.01", 0},
	{"pack", "bag", "Bag", "1", 0},
	{"pack", "box", "Box", "1", 0},
	{"pack", "carton", "Carton", "1", 0},
	{"pack", "tray", "Tray", "1", 0},
	{"pack", "roll", "Roll", "1", 0},
	{"pack", "packet", "Packet", "1", 0},
	{"time", "hour", "Hour", "1", 2},
}

// SeedCompany creates the default units (tenant level), reason codes and a General category.
// It is idempotent and is registered as a company seeder at start-up.
func SeedCompany(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error {
	cats := map[string]uuid.UUID{}
	for _, u := range defaultUoms {
		catID, ok := cats[u.category]
		if !ok {
			if err := tx.QueryRow(ctx, `
				INSERT INTO inventory.uom_categories (id, tenant_id, code, name) VALUES ($1, $2, $3, initcap($3))
				ON CONFLICT (tenant_id, code) DO UPDATE SET name = inventory.uom_categories.name RETURNING id`,
				ids.New(), tenantID, u.category).Scan(&catID); err != nil {
				return err
			}
			cats[u.category] = catID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.uoms (id, tenant_id, category_id, code, name, factor_to_ref, precision)
			VALUES ($1, $2, $3, $4, $5, $6::numeric, $7) ON CONFLICT (tenant_id, code) DO NOTHING`,
			ids.New(), tenantID, catID, u.code, u.name, u.factor, u.precision); err != nil {
			return err
		}
	}
	reasons := []struct{ code, name, kind, role string }{
		{"DAMAGED", "Damaged", "damage", "loss_damage"},
		{"EXPIRED", "Expired", "expiry", "loss_expiry"},
		{"THEFT", "Theft or missing", "theft", "loss_shrinkage"},
		{"WASTE", "Waste", "waste", "loss_waste"},
		{"FOUND", "Found", "found", "inventory_gain"},
		{"CORRECTION", "Correction", "correction", "inventory_gain"},
		{"SAMPLE", "Given as sample", "sample", "loss_shrinkage"},
	}
	for _, r := range reasons {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.reason_codes (id, tenant_id, company_id, code, name, kind, account_role)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (tenant_id, company_id, code) DO NOTHING`,
			ids.New(), tenantID, companyID, r.code, r.name, r.kind, r.role); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO inventory.item_categories (id, tenant_id, company_id, code, name, path)
		SELECT $1, $2, $3, 'GENERAL', 'General', '/GENERAL/'
		WHERE NOT EXISTS (SELECT 1 FROM inventory.item_categories WHERE company_id = $3 AND code = 'GENERAL')`,
		ids.New(), tenantID, companyID)
	return err
}

// Settings are the company-level inventory settings stored in core.companies.settings.
type Settings struct {
	Valuation     string // wavg (default), fifo, fefo
	NegativeStock string // block (default), warn, allow
	UnpackLabor   string // loss (default) or spread
	// From the industry template's item_defaults (docs/22 §4), as item feature names: features a new
	// stock item starts with, and features every stock item must keep (pharmacy: lot and expiry).
	ItemFeatures      []string
	MandatoryFeatures []string
}

// templateFeatures maps the item feature keys of the industry templates (core.ItemFeatureKeys) to the
// item features a new item can start with. Variants is only the flag that shows the Sizes and colours
// card (apparel); the variants themselves are made there. The others need data first (dual unit, recipe)
// or are not item features here (scale barcode, warranty, landed cost) and are not preset.
var templateFeatures = map[string]string{
	"multi_uom": FeatureMultiUnit, "lot": FeatureLot, "expiry": FeatureExpiry, "serial": FeatureSerial, "bins": FeatureBins,
	"variants": FeatureVariants,
}

func itemFeatureNames(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if f, ok := templateFeatures[k]; ok {
			out = append(out, f)
		}
	}
	return out
}

// Mandatory reports whether every stock item of the company must have the feature.
func (s Settings) Mandatory(feature string) bool {
	for _, f := range s.MandatoryFeatures {
		if f == feature || (feature == FeatureLot && f == FeatureExpiry) {
			return true // expiry lives on lots, so mandatory expiry makes lots mandatory too
		}
	}
	return false
}

// LoadSettings reads the inventory settings of a company.
func LoadSettings(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (Settings, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT settings FROM core.companies WHERE id = $1`, companyID).Scan(&raw); err != nil {
		if err == pgx.ErrNoRows {
			return Settings{}, apperr.NotFound("company")
		}
		return Settings{}, err
	}
	var m struct {
		Valuation     string `json:"valuation_method"`
		NegativeStock string `json:"negative_stock"`
		UnpackLabor   string `json:"unpack_labor"`
		ItemDefaults  struct {
			Features  []string `json:"features"`
			Mandatory []string `json:"mandatory"`
		} `json:"item_defaults"`
	}
	_ = json.Unmarshal(raw, &m)
	s := Settings{Valuation: m.Valuation, NegativeStock: m.NegativeStock, UnpackLabor: m.UnpackLabor,
		ItemFeatures: itemFeatureNames(m.ItemDefaults.Features), MandatoryFeatures: itemFeatureNames(m.ItemDefaults.Mandatory)}
	if s.Valuation == "" {
		s.Valuation = "wavg"
	}
	if s.NegativeStock == "" {
		s.NegativeStock = "block"
	}
	if s.UnpackLabor == "" {
		s.UnpackLabor = "loss"
	}
	return s, nil
}

// Item is the part of the item master that posting and pricing need.
type Item struct {
	ID             uuid.UUID
	CompanyID      uuid.UUID
	Code           string
	Name           string
	ItemType       string
	CategoryID     uuid.UUID
	BaseUomID      uuid.UUID
	BaseUomCode    string
	SecondaryUomID uuid.UUID
	Tracking       string
	HasExpiry      bool
	TrackMode      string
	StdQty2PerQty  dec.Decimal
	Valuation      string // item override or ""
	CostByLot      bool
	SalePrice      dec.Decimal
	ReorderLevel   *dec.Decimal
}

// Stocked reports whether the item has stock of its own.
func (i Item) Stocked() bool {
	switch i.ItemType {
	case "service", "combo", "digital", "non_inventory":
		return false
	}
	return true
}

// Dual reports whether the item is tracked in two units at once.
func (i Item) Dual() bool { return i.TrackMode == "dual" }

const itemCols = `i.id, i.company_id, i.code, i.name, i.item_type, coalesce(i.category_id, '00000000-0000-0000-0000-000000000000'::uuid),
	i.base_uom_id, u.code, coalesce(i.secondary_uom_id, '00000000-0000-0000-0000-000000000000'::uuid), i.tracking, i.has_expiry, i.track_mode,
	coalesce(i.std_qty2_per_qty, 0), coalesce(i.valuation_method, ''), i.cost_by_lot, i.sale_price, i.reorder_level`

func scanItem(row pgx.Row) (Item, error) {
	var it Item
	err := row.Scan(&it.ID, &it.CompanyID, &it.Code, &it.Name, &it.ItemType, &it.CategoryID, &it.BaseUomID, &it.BaseUomCode,
		&it.SecondaryUomID, &it.Tracking, &it.HasExpiry, &it.TrackMode, &it.StdQty2PerQty, &it.Valuation, &it.CostByLot, &it.SalePrice, &it.ReorderLevel)
	return it, err
}

// GetItem loads one item.
func GetItem(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (Item, error) {
	it, err := scanItem(tx.QueryRow(ctx, `SELECT `+itemCols+` FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id WHERE i.id = $1 AND i.deleted_at IS NULL`, itemID))
	if err == pgx.ErrNoRows {
		return it, apperr.NotFound("item")
	}
	return it, err
}

// GetItems loads several items keyed by id.
func GetItems(ctx context.Context, tx pgx.Tx, itemIDs []uuid.UUID) (map[uuid.UUID]Item, error) {
	out := map[uuid.UUID]Item{}
	rows, err := tx.Query(ctx, `SELECT `+itemCols+` FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id WHERE i.id = ANY($1) AND i.deleted_at IS NULL`, itemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out[it.ID] = it
	}
	return out, rows.Err()
}

// UomID returns the id of a unit by code.
func UomID(ctx context.Context, tx pgx.Tx, code string) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM inventory.uoms WHERE code = $1`, strings.ToLower(code)).Scan(&id)
	if err == pgx.ErrNoRows {
		return id, apperr.Validation("uom_not_found", "unit %q does not exist", code)
	}
	return id, err
}

// AltUom is an alternate unit of an item: 1 of this unit = Factor × base unit.
type AltUom struct {
	UomCode         string      `json:"uom"`
	Factor          dec.Decimal `json:"factor"`
	PurchaseDefault bool        `json:"purchase_default"`
	SalesDefault    bool        `json:"sales_default"`
	SalePrice       dec.Decimal `json:"sale_price"`
}

// ItemInput creates an item. Only Name and Uom are required: a simple item needs name, barcode,
// unit, cost price, sale price and category. Everything else is an advanced option that stays off
// unless set (spec Section 6A "simple items must stay simple").
type ItemInput struct {
	CompanyID    uuid.UUID
	Code         string
	Name         string
	Barcode      string
	Uom          string // base unit code
	CostPrice    dec.Decimal
	SalePrice    dec.Decimal
	CategoryID   uuid.UUID
	ItemType     string
	ReorderLevel *dec.Decimal
	// NotSold marks an ingredient or material: bought and used, never offered at the till.
	NotSold bool

	// Advanced options.
	Lots          bool
	Expiry        bool
	CostByLot     bool
	Valuation     string
	SecondaryUom  string      // switches dual-unit tracking on
	StdQty2PerQty dec.Decimal // standard secondary quantity per one base unit
	CountMethod   string
	AltUoms       []AltUom
}

// CreateItem creates an item in its own transaction.
func (s *Service) CreateItem(ctx context.Context, in ItemInput) (Item, error) {
	var out Item
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreateItemTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreateItemTx creates an item inside the caller's transaction.
func CreateItemTx(ctx context.Context, tx pgx.Tx, in ItemInput) (Item, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Item{}, tenancy.ErrNoIdentity
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return Item{}, apperr.Validation("name_required", "item name is required")
	}
	if in.Uom == "" {
		in.Uom = "pcs"
	}
	if in.SalePrice.IsNegative() || in.CostPrice.IsNegative() {
		return Item{}, apperr.Validation("bad_price", "prices cannot be negative")
	}
	baseUom, err := UomID(ctx, tx, in.Uom)
	if err != nil {
		return Item{}, err
	}
	if in.ItemType == "" {
		in.ItemType = "stockable"
	}
	if in.Code == "" {
		if in.Code, err = numbering.Next(ctx, tx, in.CompanyID, "inventory.item", "ITM"); err != nil {
			return Item{}, err
		}
	}
	// Industry template defaults (docs/22 §4): a new stock item starts with the template's item
	// features, and the mandatory ones (pharmacy: lot and expiry) are always on.
	preset := map[string]bool{}
	if (Item{ItemType: in.ItemType}).Stocked() {
		st, err := LoadSettings(ctx, tx, in.CompanyID)
		if err != nil {
			return Item{}, err
		}
		for _, f := range append(append([]string{}, st.ItemFeatures...), st.MandatoryFeatures...) {
			preset[f] = true
		}
		in.Lots = in.Lots || preset[FeatureLot]
		in.Expiry = in.Expiry || preset[FeatureExpiry]
	}
	features := map[string]bool{}
	tracking := "none"
	if in.Lots || in.Expiry || in.CostByLot {
		tracking = "lot"
		features[FeatureLot] = true
	}
	if in.Expiry {
		features[FeatureExpiry] = true
	}
	trackMode := "qty_only"
	var secondary *uuid.UUID
	var std *dec.Decimal
	if in.SecondaryUom != "" {
		sid, err := UomID(ctx, tx, in.SecondaryUom)
		if err != nil {
			return Item{}, err
		}
		if !in.StdQty2PerQty.IsPositive() {
			return Item{}, apperr.Validation("std_conversion_required", "a dual-unit item needs a standard conversion between its two units")
		}
		secondary, std, trackMode = &sid, &in.StdQty2PerQty, "dual"
		features[FeatureDualUnit] = true
	}
	if len(in.AltUoms) > 0 || preset[FeatureMultiUnit] {
		features[FeatureMultiUnit] = true
	}
	if preset[FeatureSerial] && tracking == "none" {
		tracking = "serial"
		features[FeatureSerial] = true
	}
	if preset[FeatureBins] {
		features[FeatureBins] = true
	}
	if preset[FeatureVariants] {
		features[FeatureVariants] = true
	}
	if in.ItemType == "kit" || in.ItemType == "combo" {
		features[FeatureRecipe] = true
	}
	countMethod := in.CountMethod
	if countMethod == "" {
		countMethod = "weight_only"
	}
	featJSON, _ := json.Marshal(features)
	itemID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.items (id, tenant_id, company_id, code, name, item_type, category_id, base_uom_id, tracking, has_expiry,
			track_mode, secondary_uom_id, std_qty2_per_qty, count_method, valuation_method, cost_by_lot, last_cost, standard_cost, sale_price,
			reorder_level, features, is_manufactured, created_by, updated_by, is_sold)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17, $18, $19, $20, $21, $22, $22, $23)`,
		itemID, id.TenantID, in.CompanyID, in.Code, in.Name, in.ItemType, nullUUID(in.CategoryID), baseUom, tracking, in.Expiry,
		trackMode, secondary, std, countMethod, nullStr(in.Valuation), in.CostByLot, dec.Cost(in.CostPrice), dec.Cost(in.SalePrice),
		in.ReorderLevel, featJSON, in.ItemType == "kit", nullUUID(id.UserID), !in.NotSold); err != nil {
		return Item{}, fmt.Errorf("inventory: insert item: %w", err)
	}
	if in.Barcode != "" {
		if _, err := tx.Exec(ctx, `INSERT INTO inventory.item_barcodes (id, tenant_id, company_id, item_id, barcode) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), id.TenantID, in.CompanyID, itemID, in.Barcode); err != nil {
			return Item{}, fmt.Errorf("inventory: insert barcode: %w", err)
		}
	}
	for _, a := range in.AltUoms {
		uomID, err := UomID(ctx, tx, a.UomCode)
		if err != nil {
			return Item{}, err
		}
		if !a.Factor.IsPositive() {
			return Item{}, apperr.Validation("bad_factor", "conversion factor for %s must be greater than zero", a.UomCode)
		}
		var price *dec.Decimal
		if a.SalePrice.IsPositive() {
			price = &a.SalePrice
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.item_uoms (id, tenant_id, item_id, uom_id, factor, is_purchase_default, is_sales_default, sale_price)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			ids.New(), id.TenantID, itemID, uomID, a.Factor, a.PurchaseDefault, a.SalesDefault, price); err != nil {
			return Item{}, err
		}
	}
	return GetItem(ctx, tx, itemID)
}

// FormSection is one group of fields on the item form.
type FormSection struct {
	Key    string   `json:"key"`
	Fields []string `json:"fields"`
}

// FormSchema returns the sections the item form shows for an item: the simple fields always, and an
// advanced section only when its feature is switched on for that item.
func FormSchema(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) ([]FormSection, error) {
	var raw []byte
	var itemType string
	if err := tx.QueryRow(ctx, `SELECT features, item_type FROM inventory.items WHERE id = $1`, itemID).Scan(&raw, &itemType); err != nil {
		if err == pgx.ErrNoRows {
			return nil, apperr.NotFound("item")
		}
		return nil, err
	}
	feats := map[string]bool{}
	_ = json.Unmarshal(raw, &feats)
	out := []FormSection{{Key: "basic", Fields: []string{"name", "barcode", "unit", "cost_price", "sale_price", "category"}}}
	add := func(feature string, fields ...string) {
		if feats[feature] {
			out = append(out, FormSection{Key: feature, Fields: fields})
		}
	}
	add(FeatureMultiUnit, "alternate_units", "purchase_unit", "sales_unit")
	add(FeatureLot, "lot_tracking", "cost_by_lot")
	add(FeatureExpiry, "expiry", "shelf_life_days")
	add(FeatureSerial, "serial_tracking")
	add(FeatureDualUnit, "secondary_unit", "standard_conversion", "count_method")
	add(FeatureRecipe, "recipe", "charges")
	add(FeatureVariants, "variant_attributes")
	add(FeatureBins, "default_bin")
	return out, nil
}

// LotInput describes a lot to find or create.
type LotInput struct {
	CompanyID     uuid.UUID
	ItemID        uuid.UUID
	LotNo         string // generated when empty
	VendorID      uuid.UUID
	SourceType    string
	SourceID      uuid.UUID
	ExpiryDate    *time.Time
	AvgQty2PerQty dec.Decimal // the lot's own average, for dual-unit items
}

// EnsureLot returns the lot with this number for the item, creating it when it does not exist.
func EnsureLot(ctx context.Context, tx pgx.Tx, in LotInput) (uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	if in.LotNo == "" {
		no, err := numbering.Next(ctx, tx, in.CompanyID, "inventory.lot", "LOT")
		if err != nil {
			return uuid.Nil, err
		}
		in.LotNo = no
	}
	var avg *dec.Decimal
	if in.AvgQty2PerQty.IsPositive() {
		avg = &in.AvgQty2PerQty
	}
	var lotID uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO inventory.lots (id, tenant_id, company_id, item_id, lot_no, vendor_id, source_type, source_id, expiry_date, avg_qty2_per_qty)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (tenant_id, company_id, item_id, lot_no) DO UPDATE SET lot_no = EXCLUDED.lot_no
		RETURNING id`,
		ids.New(), id.TenantID, in.CompanyID, in.ItemID, in.LotNo, nullUUID(in.VendorID), nullStr(in.SourceType), nullUUID(in.SourceID), in.ExpiryDate, avg).Scan(&lotID)
	return lotID, err
}

// LotAvg returns the lot's average secondary quantity per base unit, falling back to the item standard.
func LotAvg(ctx context.Context, tx pgx.Tx, item Item, lotID uuid.UUID) (dec.Decimal, error) {
	if lotID != uuid.Nil {
		var avg *dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT avg_qty2_per_qty FROM inventory.lots WHERE id = $1`, lotID).Scan(&avg); err != nil && err != pgx.ErrNoRows {
			return dec.Zero, err
		}
		if avg != nil && avg.IsPositive() {
			return *avg, nil
		}
	}
	return item.StdQty2PerQty, nil
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// DefaultExpiry is the expiry of a batch made or received on date for an item with expiry dates: the item's
// shelf life, or the company's default_shelf_life_days (bakery, X4). nil when the item has no expiry or no
// shelf life is known.
func DefaultExpiry(ctx context.Context, tx pgx.Tx, item Item, date time.Time) (*time.Time, error) {
	if !item.HasExpiry {
		return nil, nil
	}
	var days *int
	err := tx.QueryRow(ctx, `
		SELECT coalesce(i.shelf_life_days, nullif(c.settings->>'default_shelf_life_days', '')::int)
		FROM inventory.items i JOIN core.companies c ON c.id = i.company_id WHERE i.id = $1`, item.ID).Scan(&days)
	if err != nil || days == nil || *days <= 0 {
		return nil, err
	}
	if date.IsZero() {
		date = time.Now().UTC()
	}
	// A batch sells through its expiry date: one day of shelf life is the day it was made.
	d := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, *days-1)
	return &d, nil
}
