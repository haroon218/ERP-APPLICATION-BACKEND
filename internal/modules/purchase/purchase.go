// Package purchase is the procurement module: Quick Purchase (one screen: stock in, payable and
// optional payment), landed costs, vendor credit, and the advanced chain
// requisition → RFQ → quotation → purchase order → GRN → vendor bill (3-way match) → return.
//
// Every command runs in one database transaction: the document, its stock moves
// (inventory.Post) and its journal (acct.Post) commit together or not at all.
package purchase

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Source types written on stock moves, journals, ledger rows and document links.
const (
	SrcVendorBill     = "purchase.vendor_bill"
	SrcGRN            = "purchase.grn"
	SrcPurchaseOrder  = "purchase.purchase_order"
	SrcPurchaseReturn = "purchase.purchase_return"
	SrcLandedCost     = "inventory.landed_cost"
	SrcPayment        = "acct.payment"
)

// RolePurchasePriceVariance is the account role for differences between bill and stock cost.
const RolePurchasePriceVariance = "purchase_price_variance"

// Service exposes the purchase use cases. Each method runs in its own transaction.
type Service struct {
	Pool *pgxpool.Pool
}

// PaymentInput is money paid to the vendor at the time of purchase.
// Method alone (Amount zero) pays everything that is still open on the bill.
type PaymentInput struct {
	Method    string      `json:"method"` // cash, bank, card, cheque, wallet
	Amount    dec.Decimal `json:"amount"`
	Reference string      `json:"reference"`
}

// ChargeInput is an extra cost on a purchase (freight, customs, loading) that is spread onto the
// cost of the items.
type ChargeInput struct {
	ChargeType string      `json:"charge_type"` // freight, duty, insurance, loading, other
	Amount     dec.Decimal `json:"amount"`
	// AllocMethod is qty, value (default), weight or volume.
	AllocMethod string `json:"alloc_method"`
	// Who is paid. Leave both empty to add the charge to the purchase vendor's bill.
	// VendorID books a payable to another vendor (a freight company).
	// PayMethod (cash or bank) pays it on the spot.
	VendorID  uuid.UUID `json:"vendor_id"`
	PayMethod string    `json:"pay_method"`
	// TaxGroupID taxes the charge (a freight invoice with sales tax); empty means no tax.
	// TaxIncluded says the amount already includes that tax.
	TaxGroupID  uuid.UUID `json:"tax_group_id"`
	TaxIncluded bool      `json:"tax_included"`
}

// purchaseSettings are the tolerances in core.companies.settings.purchase.
type purchaseSettings struct {
	ReceiptOverPct    dec.Decimal // how much more than ordered may be received, in percent
	PriceTolerancePct dec.Decimal // bill price vs PO price difference accepted without a flag
}

func loadPurchaseSettings(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (purchaseSettings, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT settings FROM core.companies WHERE id = $1`, companyID).Scan(&raw); err != nil {
		if err == pgx.ErrNoRows {
			return purchaseSettings{}, apperr.NotFound("company")
		}
		return purchaseSettings{}, err
	}
	var m struct {
		Purchase struct {
			ReceiptOverPct    string `json:"receipt_over_pct"`
			PriceTolerancePct string `json:"price_tolerance_pct"`
		} `json:"purchase"`
	}
	_ = json.Unmarshal(raw, &m)
	s := purchaseSettings{}
	if v, err := decFrom(m.Purchase.ReceiptOverPct); err == nil {
		s.ReceiptOverPct = v
	}
	if v, err := decFrom(m.Purchase.PriceTolerancePct); err == nil {
		s.PriceTolerancePct = v
	}
	return s, nil
}

func decFrom(s string) (dec.Decimal, error) {
	if strings.TrimSpace(s) == "" {
		return dec.Zero, nil
	}
	return decimal.NewFromString(strings.TrimSpace(s))
}

// vendor is the part of a vendor the module needs.
type vendor struct {
	ID         uuid.UUID
	Name       string
	CreditDays int
}

func loadVendor(ctx context.Context, tx pgx.Tx, companyID, vendorID uuid.UUID) (vendor, error) {
	var v vendor
	var isVendor bool
	err := tx.QueryRow(ctx, `
		SELECT p.id, p.name, p.is_vendor, coalesce(vp.credit_days, 0)
		FROM core.parties p LEFT JOIN core.vendor_profiles vp ON vp.party_id = p.id
		WHERE p.id = $1 AND p.company_id = $2 AND p.deleted_at IS NULL`, vendorID, companyID).Scan(&v.ID, &v.Name, &isVendor, &v.CreditDays)
	if err == pgx.ErrNoRows {
		return v, apperr.NotFound("vendor")
	}
	if err != nil {
		return v, err
	}
	if !isVendor {
		return v, apperr.Validation("not_a_vendor", "%s is not marked as a vendor", v.Name)
	}
	return v, nil
}

func checkWarehouse(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) error {
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.warehouses WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL AND is_active`, warehouseID, companyID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("warehouse")
	}
	return nil
}

// link records that one document was created from, pays or returns another (core.document_links).
func link(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, fromType string, fromID uuid.UUID, toType string, toID uuid.UUID, relation string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.document_links (id, tenant_id, company_id, from_type, from_id, to_type, to_id, relation)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, ids.New(), id.TenantID, companyID, fromType, fromID, toType, toID, relation)
	return err
}

// resolveUom returns the unit of a line: an explicit id, a code, the item's default purchase unit,
// or the base unit.
func resolveUom(ctx context.Context, tx pgx.Tx, item inventory.Item, uomID uuid.UUID, code string) (uuid.UUID, error) {
	if uomID != uuid.Nil {
		return uomID, nil
	}
	if code != "" {
		return inventory.UomID(ctx, tx, code)
	}
	var def uuid.UUID
	err := tx.QueryRow(ctx, `SELECT uom_id FROM inventory.item_uoms WHERE item_id = $1 AND is_purchase_default LIMIT 1`, item.ID).Scan(&def)
	if err == nil {
		return def, nil
	}
	if err != pgx.ErrNoRows {
		return uuid.Nil, err
	}
	return item.BaseUomID, nil
}

type uomInfo struct {
	Category string
	Factor   dec.Decimal
}

func loadUomInfo(ctx context.Context, tx pgx.Tx, uomID uuid.UUID) (uomInfo, error) {
	var u uomInfo
	err := tx.QueryRow(ctx, `
		SELECT c.code, u.factor_to_ref FROM inventory.uoms u JOIN inventory.uom_categories c ON c.id = u.category_id WHERE u.id = $1`, uomID).
		Scan(&u.Category, &u.Factor)
	if err == pgx.ErrNoRows {
		return u, apperr.Validation("uom_not_found", "unit does not exist")
	}
	return u, err
}

// allocLine is what landed-cost allocation needs to know about a bill line.
type allocLine struct {
	LineID      uuid.UUID
	Item        inventory.Item
	LotID       uuid.UUID
	WarehouseID uuid.UUID   // where the line's goods are (landed costs added to a posted bill)
	Qty         dec.Decimal // base unit
	LineTotal   dec.Decimal
}

// allocBasis returns the weight each line carries for an allocation method.
//
//	qty    — base quantity
//	value  — line total
//	weight — kilograms: the base quantity when the item is stocked by weight, else qty × item weight
//	volume — liters: the base quantity when the item is stocked by volume, else qty × item volume
func allocBasis(ctx context.Context, tx pgx.Tx, method string, lines []allocLine) ([]dec.Decimal, error) {
	out := make([]dec.Decimal, len(lines))
	for i, l := range lines {
		switch method {
		case "qty":
			out[i] = l.Qty
		case "value", "":
			out[i] = l.LineTotal
		case "weight", "volume":
			u, err := loadUomInfo(ctx, tx, l.Item.BaseUomID)
			if err != nil {
				return nil, err
			}
			if u.Category == method {
				out[i] = l.Qty.Mul(u.Factor)
				continue
			}
			var per *dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT `+method+` FROM inventory.items WHERE id = $1`, l.Item.ID).Scan(&per); err != nil {
				return nil, err
			}
			if per != nil {
				out[i] = l.Qty.Mul(*per)
			}
		default:
			return nil, apperr.Validation("bad_alloc_method", "unknown allocation method %q (use qty, value, weight or volume)", method)
		}
	}
	sum := dec.Zero
	for _, w := range out {
		sum = sum.Add(w)
	}
	if !sum.IsPositive() {
		return nil, apperr.Validation("no_alloc_basis", "the charge cannot be spread by %s: the lines have no %s", method, method)
	}
	return out, nil
}

// creditVendor books an amount the vendor now owes back (a return or a cancelled bill): a debit row
// in the vendor ledger, a reduction of what is still open on the bill, and, when that is not enough
// (the bill was already paid), a credit the vendor holds for us.
func creditVendor(ctx context.Context, tx pgx.Tx, companyID, vendorID, billOpenItemID uuid.UUID, amount dec.Decimal, date time.Time, srcType string, srcID uuid.UUID, docNo, desc string, journalID uuid.UUID) error {
	if !amount.IsPositive() {
		return nil
	}
	if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
		CompanyID: companyID, PartyID: vendorID, Side: acct.SideAP, Date: date, SourceType: srcType, SourceID: srcID,
		DocNo: docNo, Description: desc, Debit: amount, JournalID: journalID,
	}); err != nil {
		return err
	}
	open := dec.Zero
	if billOpenItemID != uuid.Nil {
		if err := tx.QueryRow(ctx, `SELECT open_amount FROM acct.open_items WHERE id = $1 FOR UPDATE`, billOpenItemID).Scan(&open); err != nil && err != pgx.ErrNoRows {
			return err
		}
	}
	use := amount
	if open.LessThan(use) {
		use = open
	}
	if use.IsPositive() {
		if err := acct.ReduceOpenItem(ctx, tx, billOpenItemID, use); err != nil {
			return err
		}
	}
	if rest := amount.Sub(use); rest.IsPositive() {
		if _, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
			CompanyID: companyID, PartyID: vendorID, Side: acct.SideAP, SourceType: srcType, SourceID: srcID,
			DocNo: docNo, Date: date, DueDate: date, Amount: rest.Neg(),
		}); err != nil {
			return err
		}
	}
	return nil
}

func userID(ctx context.Context) *uuid.UUID {
	id, _ := tenancy.From(ctx)
	return nullUUID(id.UserID)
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

func parseDate(s string) (time.Time, error) {
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t, nil
		}
	}
	return time.Time{}, apperr.Validation("bad_date", "date %q must be YYYY-MM-DD", s)
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
