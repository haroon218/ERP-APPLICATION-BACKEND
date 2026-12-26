package pos

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// ---------------------------------------------------------------------------------------------
// Item lookup

// LookupResult is what the register needs to add a scanned item to the cart.
type LookupResult struct {
	ItemID      uuid.UUID   `json:"item_id"`
	Code        string      `json:"code"`
	Name        string      `json:"name"`
	ItemType    string      `json:"item_type"`
	Status      string      `json:"status"`
	Barcode     string      `json:"barcode"`
	UomID       uuid.UUID   `json:"uom_id"` // the unit the barcode stands for (base unit when none)
	UomCode     string      `json:"uom"`
	Factor      dec.Decimal `json:"factor"` // base units in one of UomID
	BaseUomCode string      `json:"base_uom"`
	Price       dec.Decimal `json:"price"` // price of one UomID
	MinPrice    dec.Decimal `json:"min_price"`
	Stock       dec.Decimal `json:"stock"` // available, in the base unit, in the terminal's warehouse
	// Source is barcode, code or scale (a weighing-scale label: prefix + item digits + weight or price).
	Source string `json:"source"`
	// Qty is what goes on the cart line in UomID: 1 for a plain barcode, the printed weight for a
	// weight label, the printed price divided by the unit price for a price label.
	Qty dec.Decimal `json:"qty"`
	// Amount is the price printed on a price-embedded scale label: the register sells the line by
	// amount (sales.SaleLine.Amount) so the receipt charges exactly what the label says.
	Amount *dec.Decimal `json:"amount,omitempty"`
	// TrackMode is dual for an item kept in two measures (sets and their weight); SecondaryUom is its
	// second unit and KgPrice the sale price of one kg of it (the item's kg unit), so the register can
	// sell it by the weight on the scale (Scenario 11). KgPrice is 0 when the item has no kg price.
	TrackMode string `json:"track_mode"`
	// Tracking is none, lot or serial; Serial is the serial / IMEI that was scanned (it found the item).
	Tracking     string      `json:"tracking"`
	Serial       string      `json:"serial,omitempty"`
	SecondaryUom string      `json:"secondary_uom"`
	KgPrice      dec.Decimal `json:"kg_price"`
	// Lots are the batches the register may sell now, first to expire first (the order an automatic
	// sale takes them): status ok, not past their date, with stock in the terminal's warehouse. At
	// most five; empty for an item without batches. Expired batches never appear (pharmacy rule).
	Lots []LookupLot `json:"lots,omitempty"`
	// Pharmacy (X5): the schedule (prescription and controlled medicines need the doctor and patient), the
	// generic name and the maximum retail price of one base unit. Empty for items without drug details.
	Schedule string       `json:"schedule,omitempty"`
	Generic  string       `json:"generic_name,omitempty"`
	MRP      *dec.Decimal `json:"mrp,omitempty"`
	// Accessories are the items the till suggests with this one (X7), in their order.
	Accessories []inventory.Accessory `json:"accessories,omitempty"`
	// Variants are the sizes and colours made from this item (phase P): the till asks which one instead of
	// selling the style itself.
	Variants []inventory.Accessory `json:"variants,omitempty"`
}

// LookupLot is one batch on hand, for the pharmacist to see or pick.
type LookupLot struct {
	LotID      uuid.UUID   `json:"lot_id"`
	LotNo      string      `json:"lot_no"`
	ExpiryDate *string     `json:"expiry_date"`
	Qty        dec.Decimal `json:"qty"`
}

const lookupLotsSQL = `
	SELECT l.id, l.lot_no, to_char(l.expiry_date, 'YYYY-MM-DD'), sum(sb.qty)
	FROM inventory.stock_balances sb
	JOIN inventory.lots l ON l.id = sb.lot_id
	JOIN core.companies c ON c.id = l.company_id
	WHERE sb.company_id = $1 AND sb.item_id = $2 AND sb.warehouse_id = $3 AND sb.state = 'available' AND l.status = 'ok'
	  AND (l.expiry_date IS NULL OR l.expiry_date >= (now() AT TIME ZONE c.timezone)::date)
	GROUP BY l.id, l.lot_no, l.expiry_date
	HAVING sum(sb.qty) > 0
	ORDER BY l.expiry_date NULLS LAST, l.id
	LIMIT 5`

// lookupSQL finds one item and returns everything the register shows. The hit is a barcode ($2),
// an item code ($2) or, for a scale label, an item id ($4); $2 is ” in that case.
const lookupSQL = `
	WITH hit AS (
		SELECT b.item_id, b.uom_id, b.barcode, 1 AS prio FROM inventory.item_barcodes b WHERE b.company_id = $1 AND b.barcode = $2 AND $2 <> ''
		UNION ALL
		SELECT i.id, NULL::uuid, NULL::text, 2 FROM inventory.items i WHERE i.company_id = $1 AND i.code = $2 AND $2 <> '' AND i.deleted_at IS NULL
		UNION ALL
		SELECT i.id, NULL::uuid, NULL::text, 3 FROM inventory.items i WHERE i.company_id = $1 AND i.id = $4::uuid AND i.deleted_at IS NULL
		ORDER BY prio LIMIT 1
	)
	SELECT i.id, i.code, i.name, i.item_type, i.status, i.is_sold, coalesce(hit.barcode, ''), u.id, u.code, coalesce(iu.factor, 1), bu.code,
		coalesce(iu.sale_price, i.sale_price * coalesce(iu.factor, 1)), i.min_price, t.warehouse_id,
		coalesce((SELECT sum(sb.qty) FROM inventory.stock_balances sb
		          WHERE sb.company_id = $1 AND sb.item_id = i.id AND sb.warehouse_id = t.warehouse_id AND sb.state = 'available'), 0),
		i.track_mode, coalesce(su.code, ''), i.tracking,
		coalesce((SELECT k.sale_price FROM inventory.item_uoms k JOIN inventory.uoms ku ON ku.id = k.uom_id AND ku.code = 'kg' WHERE k.item_id = i.id), 0)
	FROM hit
	JOIN inventory.items i ON i.id = hit.item_id
	JOIN pos.terminals t ON t.id = $3 AND t.company_id = $1
	JOIN inventory.uoms bu ON bu.id = i.base_uom_id
	JOIN inventory.uoms u ON u.id = coalesce(hit.uom_id, i.base_uom_id)
	LEFT JOIN inventory.item_uoms iu ON iu.item_id = i.id AND iu.uom_id = hit.uom_id
	LEFT JOIN inventory.uoms su ON su.id = i.secondary_uom_id`

// Lookup finds an item by barcode (or by item code when no barcode matches) and returns its price
// and available stock in the terminal's warehouse, in one indexed query: item_barcodes is unique on
// (tenant, company, barcode), items on (tenant, company, code), stock_balances is keyed by item.
// A virtual combo has no stock of its own: its stock is what its components allow.
//
// When neither matches, the code is tried against the company's weighing-scale formats
// (inventory.ParseScaleBarcode): the item digits name the item (its code or a scale barcode, with
// or without leading zeros) and the label carries the weight or the price. A label whose check
// digit is wrong is a misread and fails with bad_check_digit.
func (s *Service) Lookup(ctx context.Context, terminalID uuid.UUID, code string) (LookupResult, error) {
	var out LookupResult
	code = strings.TrimSpace(code)
	if code == "" {
		return out, apperr.Validation("code_required", "scan a barcode or type an item code")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = lookupTx(ctx, tx, id.CompanyID, terminalID, code, nil)
		if err == nil {
			out.Qty = dec.I(1)
			out.Source = "barcode"
			if out.Barcode == "" {
				out.Source = "code"
			}
			return nil
		}
		if apperr.Code(err) != "not_found" {
			return err
		}
		// A serial / IMEI in stock finds its item (electronics: the cashier scans the box).
		var serialItem uuid.UUID
		switch err := tx.QueryRow(ctx, `SELECT item_id FROM inventory.serials WHERE company_id = $1 AND serial_no = $2 AND status = 'in_stock' LIMIT 1`,
			id.CompanyID, code).Scan(&serialItem); err {
		case nil:
			if out, err = lookupTx(ctx, tx, id.CompanyID, terminalID, "", &serialItem); err != nil {
				return err
			}
			out.Qty, out.Source, out.Serial = dec.I(1), "serial", code
			return nil
		case pgx.ErrNoRows:
		default:
			return err
		}
		return s.lookupScale(ctx, tx, id.CompanyID, terminalID, code, &out)
	})
	return out, err
}

// lookupScale decodes a weighing-scale label.
func (s *Service) lookupScale(ctx context.Context, tx pgx.Tx, companyID, terminalID uuid.UUID, code string, out *LookupResult) error {
	notFound := apperr.NotFound("item with this barcode")
	formats, err := inventory.ListScaleFormats(ctx, tx, companyID)
	if err != nil {
		return err
	}
	p, ok, err := inventory.ParseScaleBarcode(formats, code)
	if err != nil {
		return err
	}
	if !ok {
		return notFound
	}
	trimmed := strings.TrimLeft(p.ItemCode, "0")
	var itemID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT i.id FROM inventory.items i
		WHERE i.company_id = $1 AND i.deleted_at IS NULL
		  AND (i.code IN ($2, $3) OR EXISTS (SELECT 1 FROM inventory.item_barcodes b WHERE b.item_id = i.id AND b.company_id = $1 AND b.barcode IN ($2, $3)))
		ORDER BY i.created_at, i.id LIMIT 1`, companyID, p.ItemCode, trimmed).Scan(&itemID)
	if err == pgx.ErrNoRows {
		return apperr.NotFound("item with scale code " + p.ItemCode)
	}
	if err != nil {
		return err
	}
	r, err := lookupTx(ctx, tx, companyID, terminalID, "", &itemID)
	if err != nil {
		return err
	}
	r.Barcode, r.Source = code, "scale"
	if p.Format.ValueKind == "weight" {
		r.Qty = dec.Qty(p.Value)
	} else {
		amount := dec.Money(p.Value)
		r.Amount = &amount
		r.Qty = dec.I(1)
		if r.Price.IsPositive() {
			r.Qty = dec.Qty(dec.Div(amount, r.Price))
		}
	}
	*out = r
	return nil
}

// lookupTx runs lookupSQL for a code or an item id. A miss is apperr.NotFound.
func lookupTx(ctx context.Context, tx pgx.Tx, companyID, terminalID uuid.UUID, code string, itemID *uuid.UUID) (LookupResult, error) {
	var out LookupResult
	var warehouseID uuid.UUID
	var minPrice *dec.Decimal
	var tracking string
	var sold bool
	err := tx.QueryRow(ctx, lookupSQL, companyID, code, terminalID, itemID).
		Scan(&out.ItemID, &out.Code, &out.Name, &out.ItemType, &out.Status, &sold, &out.Barcode, &out.UomID, &out.UomCode, &out.Factor,
			&out.BaseUomCode, &out.Price, &minPrice, &warehouseID, &out.Stock, &out.TrackMode, &out.SecondaryUom, &tracking, &out.KgPrice)
	if err == pgx.ErrNoRows {
		return out, apperr.NotFound("item with this barcode")
	}
	if err != nil {
		return out, err
	}
	if !sold {
		return out, apperr.Validation("not_for_sale", "%s is an ingredient or material, not something you sell", out.Name)
	}
	if minPrice != nil {
		out.MinPrice = *minPrice
	}
	out.Price = dec.Cost(out.Price)
	out.Tracking = tracking
	if tracking == "lot" {
		rows, err := tx.Query(ctx, lookupLotsSQL, companyID, out.ItemID, warehouseID)
		if err != nil {
			return out, err
		}
		if out.Lots, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (LookupLot, error) {
			var l LookupLot
			return l, r.Scan(&l.LotID, &l.LotNo, &l.ExpiryDate, &l.Qty)
		}); err != nil {
			return out, err
		}
	}
	if ph, err := inventory.PharmaOf(ctx, tx, []uuid.UUID{out.ItemID}); err != nil {
		return out, err
	} else if p, ok := ph[out.ItemID]; ok {
		out.Schedule, out.Generic, out.MRP = p.Schedule, p.GenericName, p.MRP
	}
	if out.ItemType == "combo" {
		if out.Stock, err = mfg.ComboAvailable(ctx, tx, companyID, out.ItemID, warehouseID); err != nil {
			return out, err
		}
	}
	if out.Accessories, err = inventory.AccessoriesOf(ctx, tx, companyID, out.ItemID); err != nil {
		return out, err
	}
	vrows, err := tx.Query(ctx, `
		SELECT id, code, name, coalesce(sale_price, 0) FROM inventory.items
		WHERE company_id = $1 AND template_id = $2 AND deleted_at IS NULL AND status = 'active' ORDER BY code LIMIT 200`, companyID, out.ItemID)
	if err != nil {
		return out, err
	}
	if out.Variants, err = pgx.CollectRows(vrows, func(r pgx.CollectableRow) (inventory.Accessory, error) {
		var v inventory.Accessory
		return v, r.Scan(&v.ID, &v.Code, &v.Name, &v.SalePrice)
	}); err != nil {
		return out, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Selling

// SaleInput is a receipt rung up at a register.
//
// Tenders are what the customer hands over. Card, wallet, bank and cheque amounts are taken as
// given. Cash is the amount received: the receipt takes what is still due after the other tenders
// and the rest is change. With a named customer anything not paid goes on credit to the khata.
type SaleInput struct {
	ShiftID        uuid.UUID        `json:"shift_id"`
	CustomerID     uuid.UUID        `json:"customer_id"`
	SalespersonID  uuid.UUID        `json:"salesperson_id"`
	Date           string           `json:"date"` // default: the shift's business date
	DueDate        string           `json:"due_date"`
	Lines          []sales.SaleLine `json:"lines"`
	Tenders        []sales.Tender   `json:"tenders"`
	OverrideCredit bool             `json:"override_credit"`
	Notes          string           `json:"notes"`
	// Prescription: doctor and patient for prescription and controlled medicines (X5, ADR-0048).
	Prescription *sales.Prescription `json:"prescription"`
	// ClientUUID is the receipt id made by the register; the same id posts once (offline replay).
	ClientUUID uuid.UUID `json:"client_uuid"`
	// OfflineAt is when the receipt was rung up with the register offline. Sent through /pos/sync,
	// such a receipt is posted as it was rung up and its rule breaks go to the review queue.
	OfflineAt *time.Time `json:"offline_at"`
	// OverrideToken is a supervisor's approval (docs/15 "POS PIN override") for a cashier who lacks
	// a permission the receipt needs. Each token is bound to this receipt's client_uuid, to one
	// action and to an amount:
	//
	//	pos.discount.override   the sum of the line discounts over the register's limit
	//	                        (every discount, when the cashier may give none)
	//	sales.price.override    the value, at the entered prices, of the lines whose entered price
	//	sales.price.below_min   is not the list price (below_min when one is under the item minimum)
	//
	// When an approval is missing the sale fails with 403 and the fields override_action,
	// override_amount and override_document_id say what to ask for.
	OverrideToken string `json:"override_token"`
	// Overrides are approvals by action, for a receipt that needs more than one.
	Overrides map[string]string `json:"overrides"`
	// How the order is served (R3, ADR-0040): dine_in (a table and its guests), takeaway or delivery.
	// Left out it follows from the table or the delivery; a till that does not use order types sends none.
	OrderType string         `json:"order_type"`
	TableID   uuid.UUID      `json:"table_id"`
	Covers    int            `json:"covers"`
	Delivery  *DeliveryInput `json:"delivery"`
	// CouponCode is a coupon (R5, ADR-0042): its discount, spread over the lines by the till, needs no
	// supervisor and no discount right.
	CouponCode string `json:"coupon_code"`
}

// SaleResult is the posted receipt with the cash received and the change.
type SaleResult struct {
	sales.SaleResult
	ShiftID      uuid.UUID   `json:"shift_id"`
	TerminalID   uuid.UUID   `json:"terminal_id"`
	CashReceived dec.Decimal `json:"cash_received"`
	ChangeDue    dec.Decimal `json:"change_due"`
	// Status is "accepted", or "duplicate" when ClientUUID was already posted.
	Status string `json:"status"`
	// Conflicts are the rules an offline receipt broke (queued for review).
	Conflicts []Conflict `json:"conflicts,omitempty"`
}

type sellOpts struct {
	offline  bool // the receipt came through /pos/sync
	exchange bool // the new half of an exchange: the "exchange" tender is the return's credit
}

// Sell posts a receipt in one transaction.
func (s *Service) Sell(ctx context.Context, in SaleInput) (SaleResult, error) {
	var out SaleResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.sellTx(ctx, tx, in, sellOpts{})
		return err
	})
	return out, err
}

func isCash(method string) bool { return method == "cash" || method == "" }

// sellTx posts one receipt inside tx.
//
// A receipt sent through /pos/sync with offline_at is "lenient" (docs/10 §8.3): it already happened
// at the counter, so it is posted as it was rung up. A closed shift, a date in a closed period (moved
// to the first open date), an inactive item, a changed price, a discount over the cashier's limit
// and a customer over the credit limit do not stop it; each is returned as a Conflict for the review
// queue. Stock that the "block" policy will not let go negative holds the receipt (heldError).
// Every other receipt follows the rules, with a supervisor's override token where a permission is
// missing.
func (s *Service) sellTx(ctx context.Context, tx pgx.Tx, in SaleInput, opt sellOpts) (SaleResult, error) {
	var out SaleResult
	id, err := who(ctx)
	if err != nil {
		return out, err
	}
	if in.ShiftID == uuid.Nil {
		return out, apperr.Validation("shift_required", "a receipt belongs to an open shift")
	}
	lenient := opt.offline && in.OfflineAt != nil

	// Replay: the same receipt id returns what was posted the first time.
	if in.ClientUUID != uuid.Nil {
		var invoiceID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM sales.invoice_keys WHERE company_id = $1 AND client_uuid = $2`, id.CompanyID, in.ClientUUID).Scan(&invoiceID)
		if err == nil {
			return s.replay(ctx, tx, invoiceID, in)
		}
		if err != pgx.ErrNoRows {
			return out, err
		}
	}

	sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
	if err != nil {
		return out, err
	}
	var conflicts []Conflict
	if sh.Status != "open" {
		if !lenient {
			return out, requireOpen(sh)
		}
		conflicts = append(conflicts, newConflict(ConflictShiftClosed, 0, uuid.Nil, map[string]any{"shift_no": sh.ShiftNo, "closed_at": sh.ClosedAt}))
	}
	orderType, err := checkOrder(ctx, tx, id.CompanyID, &in)
	if err != nil {
		return out, err
	}
	var warehouseID uuid.UUID
	var maxDisc *dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT warehouse_id, max_line_discount_pct FROM pos.terminals WHERE id = $1`, sh.TerminalID).Scan(&warehouseID, &maxDisc); err != nil {
		return out, err
	}

	// Tenders.
	cashReceived, nonCashSum := dec.Zero, dec.Zero
	exactCash := false // a cash tender without an amount: the customer pays the rest in cash, no change
	var nonCash []sales.Tender
	for i, t := range in.Tenders {
		switch t.Method {
		case "", "cash", "card", "wallet", "bank", "cheque", TenderGiftCard, TenderStoreCredit, TenderPoints, TenderCOD:
		case sales.RefundExchange:
			if !opt.exchange {
				return out, apperr.Validation("bad_payment_method", "tender %d: an exchange is taken through /pos/exchanges", i+1)
			}
		default:
			return out, apperr.Validation("bad_payment_method", "tender %d: unknown payment method %q", i+1, t.Method)
		}
		amt := dec.Money(t.Amount)
		if amt.IsNegative() {
			return out, apperr.Validation("bad_amount", "tender %d: the amount cannot be negative", i+1)
		}
		if isCash(t.Method) {
			if amt.IsZero() {
				exactCash = true
			}
			cashReceived = cashReceived.Add(amt)
			continue
		}
		if !amt.IsPositive() {
			return out, apperr.Validation("amount_required", "tender %d: enter the %s amount", i+1, t.Method)
		}
		nt := sales.Tender{Method: t.Method, Amount: amt, Reference: t.Reference}
		if t.Method == sales.RefundExchange {
			nt.Role = acct.RolePOSClearing
		}
		if t.Method == TenderCOD {
			nt.Role = acct.RoleRiderCash // the rider collects it at the door
		}
		nonCash = append(nonCash, nt)
		nonCashSum = nonCashSum.Add(amt)
	}

	// Date: the shift's business date unless the receipt carries its own. A date in a closed
	// accounting period moves to the first open date for an offline receipt; online it is refused.
	date := sh.BusinessDate
	if in.Date != "" {
		if date, err = parseDate(in.Date); err != nil {
			return out, err
		}
	}
	postDate, moved, err := firstOpenDate(ctx, tx, id.CompanyID, date)
	if err != nil {
		return out, err
	}
	var offlineDate *string
	if moved {
		if !lenient {
			return out, apperr.Conflict("period_closed", "%s is in a closed accounting period", date.Format("2006-01-02"))
		}
		od := date.Format("2006-01-02")
		offlineDate = &od
		conflicts = append(conflicts, newConflict(ConflictPeriodClosed, 0, uuid.Nil, map[string]any{
			"offline_date": od, "posted_date": postDate.Format("2006-01-02")}))
	}

	// Rules checked before posting. grants are the sales permissions the receipt posts with: an
	// offline receipt gets the ones it may already have broken, an online one those a supervisor
	// approved.
	var grants []string
	toks := approvalTokens{byAction: in.Overrides, single: in.OverrideToken}
	if lenient {
		grants = append(grants, offlinePerms...)
		blocked, err := blockedItems(ctx, tx, in.Lines)
		if err != nil {
			return out, err
		}
		conflicts = append(conflicts, blocked...)
	}
	if lenient || !can(ctx, sales.PermPriceOverride) || !can(ctx, sales.PermPriceBelowMin) {
		prices, err := priceChanges(ctx, tx, id.CompanyID, in.CustomerID, postDate, in.Lines)
		if err != nil {
			return out, err
		}
		needBelow, needChange, value := false, false, dec.Zero
		for _, p := range prices {
			if lenient {
				d := map[string]any{"charged": p.charged.String(), "server_price": p.list.String(), "below_min": p.belowMin}
				if p.minPrice != nil {
					d["min_price"] = p.minPrice.String()
				}
				conflicts = append(conflicts, newConflict(ConflictPriceChanged, p.lineNo, p.itemID, d))
				continue
			}
			needBelow = needBelow || (p.belowMin && !can(ctx, sales.PermPriceBelowMin))
			needChange = needChange || (p.changed && !can(ctx, sales.PermPriceOverride))
			value = value.Add(p.value)
		}
		if needBelow || needChange {
			action := sales.PermPriceOverride
			if needBelow {
				action = sales.PermPriceBelowMin
			}
			if _, err := checkOrOverride(ctx, tx, action, toks.take(ctx, action), in.ClientUUID, value, "price_override_required",
				"an entered price is not the list price: a supervisor must approve it"); err != nil {
				return out, err
			}
			grants = append(grants, sales.PermPriceOverride, sales.PermPriceBelowMin)
		}
	}
	// A coupon authorises its own discount; what it gives is checked once the subtotal is known.
	hasCoupon := strings.TrimSpace(in.CouponCode) != ""
	if hasCoupon {
		grants = append(grants, sales.PermDiscountApply)
	}
	noDiscountRight := !can(ctx, sales.PermDiscountApply)
	if noDiscountRight && !lenient {
		for i, l := range in.Lines {
			if l.IsFree {
				return out, apperr.Forbidden("forbidden", "line %d: a free item needs the permission %q", i+1, sales.PermDiscountApply)
			}
			if l.Discount.IsPositive() {
				// Every discount is over this cashier's limit: approved below by their own
				// pos.discount.override or by a supervisor's token.
				grants = append(grants, sales.PermDiscountApply)
				break
			}
		}
	}
	sellCtx := withPerms(ctx, grants...)

	// Gift cards, store credit and points: checked and locked now, taken off once the receipt posts.
	sv, nonCash, err := prepareStoredValue(ctx, tx, id.CompanyID, in.CustomerID, postDate, nonCash)
	if err != nil {
		return out, err
	}

	base := sales.SaleInput{
		CompanyID: id.CompanyID, Kind: "pos", CustomerID: in.CustomerID, WarehouseID: warehouseID, SalespersonID: in.SalespersonID,
		ShiftID: sh.ID, DocDate: postDate.Format("2006-01-02"), DueDateStr: in.DueDate, Lines: in.Lines,
		OverrideCredit: in.OverrideCredit || (lenient && in.CustomerID != uuid.Nil), Notes: in.Notes,
		ClientUUID: in.ClientUUID, OfflineAt: in.OfflineAt, Prescription: in.Prescription,
	}
	// shift_close: revenue and counter money wait for the shift's summary journal. A receipt posted
	// on another date (offline, moved out of a closed period) or into a closed shift posts in full.
	var def *deferral
	if sh.Status == "open" && sh.PostingMode == PostingShiftClose && postDate.Format(time.DateOnly) == sh.BusinessDate.Format(time.DateOnly) {
		def = &deferral{}
		base.Defer = def.fn
	}
	post := func(t pgx.Tx, si sales.SaleInput) (sales.SaleResult, error) {
		r, err := s.Sales.CreateSaleTx(sellCtx, t, si)
		if err != nil && lenient && apperr.Code(err) == "insufficient_stock" {
			detail := err.Error()
			var ae *apperr.Error
			if errors.As(err, &ae) {
				detail = ae.Detail
			}
			return r, &heldError{cause: err, shiftID: sh.ID, terminalID: sh.TerminalID,
				conflict: newConflict(ConflictNegativeStock, 0, uuid.Nil, map[string]any{"policy": "block", "detail": detail})}
		}
		return r, err
	}
	// A cash tender of zero tells the sales module to take whatever is still due.
	withCashRest := append(append([]sales.Tender{}, nonCash...), sales.Tender{Method: "cash"})

	var res sales.SaleResult
	cashUsed := dec.Zero
	switch {
	case exactCash:
		base.Payments = withCashRest
		if res, err = post(tx, base); err != nil {
			return out, err
		}
		cashUsed = res.Total.Sub(nonCashSum)
		if cashUsed.IsNegative() {
			cashUsed = dec.Zero
		}
		if cashUsed.GreaterThan(cashReceived) {
			cashReceived = cashUsed
		}
	case !cashReceived.IsPositive():
		base.Payments = nonCash
		if res, err = post(tx, base); err != nil {
			return out, err
		}
	case in.CustomerID == uuid.Nil:
		// Walk-in: cash covers the rest of the bill; the difference is change.
		base.Payments = withCashRest
		if res, err = post(tx, base); err != nil {
			return out, err
		}
		cashUsed = res.Total.Sub(nonCashSum)
		if cashUsed.GreaterThan(cashReceived) {
			return out, apperr.Validation("insufficient_payment", "the bill is %s: %s more is needed", res.Total.StringFixed(2), cashUsed.Sub(cashReceived).StringFixed(2))
		}
	default:
		// Named customer: price the receipt inside a savepoint to learn its total, then post it with
		// the cash that is actually kept. The rest of the bill goes on credit.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return out, err
		}
		probeIn := base
		probeIn.Payments = withCashRest
		probe, err := post(sp, probeIn)
		if rbErr := sp.Rollback(ctx); rbErr != nil && err == nil {
			err = rbErr
		}
		if err != nil {
			return out, err
		}
		due := probe.Total.Sub(nonCashSum)
		if due.IsNegative() {
			due = dec.Zero
		}
		cashUsed = cashReceived
		if cashUsed.GreaterThan(due) {
			cashUsed = due
		}
		base.Payments = nonCash
		if cashUsed.IsPositive() {
			base.Payments = append(append([]sales.Tender{}, nonCash...), sales.Tender{Method: "cash", Amount: cashUsed})
		}
		if res, err = post(tx, base); err != nil {
			return out, err
		}
	}
	if def != nil {
		if err := writeShiftPostings(ctx, tx, sh, sales.SrcInvoice, res.ID, def.lines, 1); err != nil {
			return out, err
		}
	}
	if err := applyStoredValue(ctx, tx, sh, sv, in.CustomerID, res); err != nil {
		return out, err
	}
	if err := recordOrder(ctx, tx, id, sh, in, orderType, res); err != nil {
		return out, err
	}

	// Line discounts above the register's limit (any discount, for a cashier who may give none)
	// need pos.discount.override: the cashier's own, or a supervisor's token.
	// The coupon's discount is approved by the coupon: it is taken off the line discounts first.
	// A promotion approves what it gives its own line (X1, ADR-0047), before the coupon.
	promoAllow, err := recordPromotions(ctx, tx, id, in, res)
	if err != nil {
		return out, err
	}
	allowance := dec.Zero
	if hasCoupon {
		c, disc, err := couponFor(ctx, tx, id.CompanyID, in.CouponCode, date, res.Subtotal)
		switch {
		case err != nil && !lenient:
			return out, err
		case err == nil:
			allowance = disc
			used := dec.Zero
			for i, l := range in.Lines {
				d := dec.Money(l.Discount)
				if i < len(promoAllow) {
					d = d.Sub(minDec(d, promoAllow[i]))
				}
				used = used.Add(d)
			}
			if used.GreaterThan(disc) {
				used = disc
			}
			if _, err := tx.Exec(ctx, `INSERT INTO pos.coupon_uses (id, tenant_id, company_id, coupon_id, invoice_id, discount) VALUES ($1, $2, $3, $4, $5, $6)`,
				ids.New(), id.TenantID, id.CompanyID, c.ID, res.ID, used); err != nil {
				return out, err
			}
		}
	}
	type overLine struct {
		i             int
		discount, pct dec.Decimal
	}
	var overs []overLine
	overAmt := dec.Zero
	for i, l := range in.Lines {
		if !l.Discount.IsPositive() || i >= len(res.Lines) {
			continue
		}
		disc := dec.Money(l.Discount)
		gross := res.Lines[i].LineTotal.Add(disc)
		if i < len(promoAllow) && promoAllow[i].IsPositive() {
			disc = disc.Sub(minDec(disc, promoAllow[i]))
			if !disc.IsPositive() {
				continue
			}
		}
		if allowance.IsPositive() {
			take := disc
			if take.GreaterThan(allowance) {
				take = allowance
			}
			allowance, disc = allowance.Sub(take), disc.Sub(take)
			if !disc.IsPositive() {
				continue
			}
		}
		pct := dec.Zero
		if gross.IsPositive() {
			pct = dec.Div(disc.Mul(dec.I(100)), gross)
		}
		if noDiscountRight || (maxDisc != nil && pct.GreaterThan(*maxDisc)) {
			overs = append(overs, overLine{i: i, discount: disc, pct: pct})
			overAmt = overAmt.Add(disc)
		}
	}
	if len(overs) > 0 {
		limit := "0"
		if maxDisc != nil && !noDiscountRight {
			limit = maxDisc.String()
		}
		if lenient {
			for _, o := range overs {
				conflicts = append(conflicts, newConflict(ConflictDiscountLimit, o.i+1, in.Lines[o.i].ItemID, map[string]any{
					"discount": o.discount.String(), "pct": dec.Money(o.pct).String(), "limit_pct": limit}))
			}
		} else {
			o, err := checkOrOverride(ctx, tx, PermDiscountOverride, toks.take(ctx, PermDiscountOverride), in.ClientUUID, overAmt,
				"discount_over_limit", "a discount over "+limit+"% needs a supervisor")
			if err != nil {
				return out, err
			}
			// A cashier who holds pos.discount.override approves their own discount: auth writes no
			// override row then, so each line over the limit is audited here (a supervisor's token is
			// audited by auth).
			if o == nil {
				for _, ol := range overs {
					if err := audit.Write(ctx, tx, sales.SrcInvoice, res.ID, audit.ActionOverride, nil, map[string]any{
						"line": ol.i + 1, "discount": ol.discount.String(), "limit_pct": limit, "approved_by": id.UserID,
					}); err != nil {
						return out, err
					}
				}
			} else if err := audit.Write(ctx, tx, sales.SrcInvoice, res.ID, audit.ActionOverride, nil, map[string]any{
				// auth's row is keyed by the cart's client id; this one ties the approval to the receipt.
				"action": PermDiscountOverride, "override_id": o.ID, "supervisor_id": o.SupervisorID,
				"amount": overAmt.String(), "limit_pct": limit,
			}); err != nil {
				return out, err
			}
		}
	}

	// Rules only known once the receipt has posted.
	if lenient {
		if in.CustomerID != uuid.Nil {
			var reasons []string
			for _, w := range res.Warnings {
				if w == "credit_limit_exceeded" || w == "credit_overdue" {
					reasons = append(reasons, w)
				}
			}
			if len(reasons) > 0 {
				conflicts = append(conflicts, newConflict(ConflictCreditLimit, 0, uuid.Nil, map[string]any{
					"reasons": reasons, "customer_id": in.CustomerID, "balance": res.PartyBalance.String()}))
			}
		}
		neg, err := negativeStock(ctx, tx, id.CompanyID, warehouseID, res.ID, in.Lines)
		if err != nil {
			return out, err
		}
		conflicts = append(conflicts, neg...)
	}

	change := cashReceived.Sub(cashUsed)
	if _, err := tx.Exec(ctx, `
		INSERT INTO pos.receipts (invoice_id, tenant_id, company_id, shift_id, terminal_id, cash_received, change_due, offline)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		res.ID, id.TenantID, id.CompanyID, sh.ID, sh.TerminalID, cashReceived, change, opt.offline || in.OfflineAt != nil); err != nil {
		return out, err
	}
	if len(conflicts) > 0 {
		cj, err := json.Marshal(conflicts)
		if err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sales.invoices SET sync_conflicts = $3,
				custom = CASE WHEN $4::text IS NULL THEN custom ELSE custom || jsonb_build_object('offline_date', $4::text) END
			WHERE id = $1 AND doc_date = $2`, res.ID, postDate, cj, offlineDate); err != nil {
			return out, err
		}
	}
	return SaleResult{SaleResult: res, ShiftID: sh.ID, TerminalID: sh.TerminalID, CashReceived: cashReceived, ChangeDue: change,
		Status: "accepted", Conflicts: conflicts}, nil
}

// replay returns a receipt that was already posted.
func (s *Service) replay(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID, in SaleInput) (SaleResult, error) {
	var out SaleResult
	inv, err := s.Sales.GetInvoice(ctx, invoiceID)
	if err != nil {
		return out, err
	}
	res := sales.SaleResult{ID: inv.ID, DocNo: inv.DocNo, Kind: inv.Kind, Date: inv.Date, CustomerID: inv.CustomerID, Subtotal: inv.Subtotal,
		Discount: inv.Discount, Rounding: inv.Rounding, Total: inv.Total, Paid: inv.Paid, Credit: inv.Credit, CostTotal: inv.CostTotal,
		Profit: inv.Profit, DueDate: inv.DueDate, BelowCost: inv.BelowCost, JournalID: inv.JournalID, Replayed: true}
	for _, l := range inv.Lines {
		res.Lines = append(res.Lines, sales.SaleLineResult{ID: l.ID, ItemID: l.ItemID, LotID: l.LotID, Qty: l.Qty, Qty2: l.Qty2, UnitPrice: l.UnitPrice,
			LineTotal: l.LineTotal, UnitCost: l.UnitCost, CostTotal: l.CostTotal, Profit: l.Profit, BelowCost: l.BelowCost})
	}
	out = SaleResult{SaleResult: res, Status: "duplicate"}
	var shiftID, terminalID *uuid.UUID
	err = tx.QueryRow(ctx, `SELECT shift_id, terminal_id, cash_received, change_due FROM pos.receipts WHERE invoice_id = $1`, invoiceID).
		Scan(&shiftID, &terminalID, &out.CashReceived, &out.ChangeDue)
	if err != nil && err != pgx.ErrNoRows {
		return out, err
	}
	out.ShiftID, out.TerminalID = deref(shiftID), deref(terminalID)
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Voids

// VoidInput cancels a receipt of the current shift. A cashier without pos.sale.void sends a
// supervisor's override token approved for pos.sale.void, this receipt (invoice id) and its total.
type VoidInput struct {
	InvoiceID     uuid.UUID `json:"-"`
	Reason        string    `json:"reason"`
	OverrideToken string    `json:"override_token"`
}

// Void cancels a receipt taken in a shift that is still open: stock comes back at its cost, the
// journal is reversed (for a walk-in sale that includes the money handed back). Nothing is deleted.
func (s *Service) Void(ctx context.Context, in VoidInput) error {
	if in.Reason == "" {
		return apperr.Validation("reason_required", "say why the receipt is voided")
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		return s.voidTx(ctx, tx, in)
	})
}

// voidTx cancels a receipt inside the caller's transaction (Void; a delivery coming back).
func (s *Service) voidTx(ctx context.Context, tx pgx.Tx, in VoidInput) error {
	return func() error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var shiftID uuid.UUID
		var total dec.Decimal
		err = tx.QueryRow(ctx, `
			SELECT r.shift_id, i.total FROM pos.receipts r JOIN sales.invoices i ON i.id = r.invoice_id
			WHERE r.invoice_id = $1 AND r.company_id = $2
			  AND i.doc_date = (SELECT k.doc_date FROM sales.invoice_keys k WHERE k.id = $1) -- one partition (ADR-0010)`,
			in.InvoiceID, id.CompanyID).Scan(&shiftID, &total)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("POS receipt")
		}
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, shiftID, "FOR SHARE")
		if err != nil {
			return err
		}
		if sh.Status != "open" {
			return apperr.Conflict("shift_closed", "only receipts of the open shift can be voided; take a return instead")
		}
		var exchanges int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.exchanges WHERE invoice_id = $1`, in.InvoiceID).Scan(&exchanges); err != nil {
			return err
		}
		if exchanges > 0 {
			return apperr.Conflict("exchange_receipt", "this receipt is the new half of an exchange; take a return instead")
		}
		approval, err := checkOrOverride(ctx, tx, PermSaleVoid, in.OverrideToken, in.InvoiceID, total,
			"override_required", "voiding a receipt needs a supervisor's approval")
		if err != nil {
			return err
		}
		if err := s.Sales.CancelInvoice(ctx, sales.CancelInput{CompanyID: id.CompanyID, InvoiceID: in.InvoiceID, Date: sh.BusinessDate, Reason: "POS void: " + in.Reason}); err != nil {
			return err
		}
		// shift_close: the receipt's lines waiting for the summary are taken back out.
		if sh.PostingMode == PostingShiftClose {
			if err := reverseShiftPostings(ctx, tx, sh, in.InvoiceID); err != nil {
				return err
			}
		}
		// Gift cards and points it was paid with come back; points it earned go.
		if err := reverseStoredValue(ctx, tx, sh, in.InvoiceID, sh.BusinessDate); err != nil {
			return err
		}
		var approvedBy, overrideID *uuid.UUID
		if approval != nil {
			approvedBy, overrideID = &approval.SupervisorID, &approval.ID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.voids (invoice_id, tenant_id, company_id, shift_id, reason, voided_by, approved_by, override_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			in.InvoiceID, id.TenantID, id.CompanyID, sh.ID, in.Reason, nullUUID(id.UserID), approvedBy, overrideID); err != nil {
			return err
		}
		return record(ctx, tx, SrcReceipt, in.InvoiceID, audit.ActionCancel, EventReceiptVoided, map[string]any{
			"invoice_id": in.InvoiceID, "shift_id": sh.ID, "reason": in.Reason, "total": total.String(), "approved_by": approvedBy,
		})
	}()
}

// undoSaleTx takes back an order that never reached the customer. A sale on a customer's account that was also paid
// cannot be voided, so all of it is returned: what is still owed is taken off first, the rest leaves the drawer, or
// the cash the rider was to bring.
func (s *Service) undoSaleTx(ctx context.Context, tx pgx.Tx, in VoidInput) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	voidErr := s.voidTx(ctx, sp, in)
	if voidErr == nil {
		return sp.Commit(ctx)
	}
	if err := sp.Rollback(ctx); err != nil {
		return err
	}
	if apperr.Code(voidErr) != "invoice_settled" {
		return voidErr
	}
	var shiftID uuid.UUID
	var total dec.Decimal
	var methods []string
	if err := tx.QueryRow(ctx, `
		SELECT r.shift_id, i.total, ARRAY(SELECT DISTINCT p.method FROM sales.invoice_payments p WHERE p.invoice_id = i.id)
		FROM pos.receipts r JOIN sales.invoices i ON i.id = r.invoice_id AND i.doc_date = (SELECT k.doc_date FROM sales.invoice_keys k WHERE k.id = $1)
		WHERE r.invoice_id = $1`, in.InvoiceID).Scan(&shiftID, &total, &methods); err != nil {
		return err
	}
	if len(methods) != 1 || methods[0] != "cash" && methods[0] != TenderCOD {
		return voidErr // a card or an advance: a person decides how it is paid back
	}
	if _, err := checkOrOverride(ctx, tx, PermSaleVoid, in.OverrideToken, in.InvoiceID, total, "override_required", "voiding a receipt needs a supervisor's approval"); err != nil {
		return err
	}
	ret := ReturnInput{ShiftID: shiftID, InvoiceID: in.InvoiceID, Reason: in.Reason, RefundMethod: "cash", unpaidDelivery: methods[0] == TenderCOD}
	rows, err := tx.Query(ctx, `SELECT id, qty - returned_qty FROM sales.invoice_lines WHERE invoice_id = $1
		AND doc_date = (SELECT k.doc_date FROM sales.invoice_keys k WHERE k.id = $1) AND qty > returned_qty ORDER BY line_no`, in.InvoiceID)
	if err != nil {
		return err
	}
	if ret.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ReturnLine, error) {
		var l ReturnLine
		return l, r.Scan(&l.InvoiceLineID, &l.Qty)
	}); err != nil {
		return err
	}
	_, err = s.returnTx(withPerms(ctx, PermReturnCreate), tx, ret, uuid.Nil)
	return err
}

// ---------------------------------------------------------------------------------------------
// Held carts

// HoldInput parks a cart on a terminal. Cart is the register's own cart document.
type HoldInput struct {
	TerminalID uuid.UUID       `json:"terminal_id"`
	ShiftID    uuid.UUID       `json:"shift_id"`
	CustomerID uuid.UUID       `json:"customer_id"`
	TableID    uuid.UUID       `json:"table_id"`
	Label      string          `json:"label"`
	Cart       json.RawMessage `json:"cart"`
}

// HeldCart is a parked cart.
type HeldCart struct {
	ID         uuid.UUID       `json:"id"`
	TerminalID uuid.UUID       `json:"terminal_id"`
	ShiftID    *uuid.UUID      `json:"shift_id"`
	CustomerID *uuid.UUID      `json:"customer_id"`
	TableID    *uuid.UUID      `json:"table_id"`
	Label      string          `json:"label"`
	Cart       json.RawMessage `json:"cart"`
	Status     string          `json:"status"`
	CreatedAt  time.Time       `json:"created_at"`
	CreatedBy  *uuid.UUID      `json:"created_by"`
}

const heldCols = `id, terminal_id, shift_id, customer_id, table_id, label, cart, status, created_at, created_by`

func scanHeld(row pgx.Row) (HeldCart, error) {
	var h HeldCart
	var cart []byte
	err := row.Scan(&h.ID, &h.TerminalID, &h.ShiftID, &h.CustomerID, &h.TableID, &h.Label, &cart, &h.Status, &h.CreatedAt, &h.CreatedBy)
	h.Cart = cart
	return h, err
}

// Hold parks a cart. Held carts reserve no stock; recalling one re-prices it at the register.
func (s *Service) Hold(ctx context.Context, in HoldInput) (HeldCart, error) {
	var out HeldCart
	if len(in.Cart) == 0 || string(in.Cart) == "null" {
		return out, apperr.Validation("cart_required", "there is nothing to hold")
	}
	var probe any
	if err := json.Unmarshal(in.Cart, &probe); err != nil {
		return out, apperr.Validation("bad_cart", "the cart must be JSON")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.terminals WHERE id = $1 AND company_id = $2`, in.TerminalID, id.CompanyID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return apperr.NotFound("terminal")
		}
		if in.TableID != uuid.Nil {
			if err := checkTableFree(ctx, tx, id.CompanyID, in.TableID); err != nil {
				return err
			}
		}
		cartID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.held_carts (id, tenant_id, company_id, terminal_id, shift_id, table_id, label, customer_id, cart, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			cartID, id.TenantID, id.CompanyID, in.TerminalID, nullUUID(in.ShiftID), nullUUID(in.TableID), in.Label, nullUUID(in.CustomerID),
			[]byte(in.Cart), nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = scanHeld(tx.QueryRow(ctx, `SELECT `+heldCols+` FROM pos.held_carts WHERE id = $1`, cartID)); err != nil {
			return err
		}
		return record(ctx, tx, SrcHeldCart, cartID, audit.ActionCreate, EventCartHeld, map[string]any{"held_cart_id": cartID, "terminal_id": in.TerminalID, "label": in.Label})
	})
	return out, err
}

// ListHeld returns the carts parked on a terminal, oldest first.
func (s *Service) ListHeld(ctx context.Context, terminalID uuid.UUID) ([]HeldCart, error) {
	out := []HeldCart{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+heldCols+` FROM pos.held_carts WHERE company_id = $1 AND terminal_id = $2 AND status = 'held' ORDER BY created_at, id LIMIT 200`,
			id.CompanyID, terminalID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			h, err := scanHeld(rows)
			if err != nil {
				return err
			}
			out = append(out, h)
		}
		return rows.Err()
	})
	return out, err
}

// Resume takes a held cart back to the register. A cart can be resumed once.
func (s *Service) Resume(ctx context.Context, cartID uuid.UUID) (HeldCart, error) {
	return s.closeCart(ctx, cartID, "resumed", EventCartResumed)
}

// Discard throws a held cart away.
func (s *Service) Discard(ctx context.Context, cartID uuid.UUID) (HeldCart, error) {
	return s.closeCart(ctx, cartID, "discarded", EventCartDiscarded)
}

func (s *Service) closeCart(ctx context.Context, cartID uuid.UUID, status, event string) (HeldCart, error) {
	var out HeldCart
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		h, err := scanHeld(tx.QueryRow(ctx, `SELECT `+heldCols+` FROM pos.held_carts WHERE id = $1 AND company_id = $2 FOR UPDATE`, cartID, id.CompanyID))
		if err == pgx.ErrNoRows {
			return apperr.NotFound("held cart")
		}
		if err != nil {
			return err
		}
		if h.Status != "held" {
			return apperr.Conflict("cart_not_held", "this cart was already %s", h.Status)
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.held_carts SET status = $2, closed_at = now(), closed_by = $3 WHERE id = $1`, cartID, status, nullUUID(id.UserID)); err != nil {
			return err
		}
		h.Status = status
		out = h
		action := audit.ActionUpdate
		if status == "discarded" {
			action = audit.ActionDelete
		}
		return record(ctx, tx, SrcHeldCart, cartID, action, event, map[string]any{"held_cart_id": cartID, "status": status})
	})
	return out, err
}
