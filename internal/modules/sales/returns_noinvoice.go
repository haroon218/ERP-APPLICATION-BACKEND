package sales

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// PermReturnWithoutInvoice lets a manager take goods back without the invoice they were sold on
// (permission catalog, docs/15).
const PermReturnWithoutInvoice = "sales.return.without_invoice"

// NoInvoiceReturnLine is one item coming back. Qty is in the item's base unit.
type NoInvoiceReturnLine struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"` // required for lot-tracked items
	Qty    dec.Decimal `json:"qty"`
	// Qty2 is the measured second quantity of a dual-unit item; zero takes qty × the lot's average.
	Qty2 dec.Decimal `json:"qty2"`
	// UnitPrice is what is refunded per base unit. Nil takes the customer's price list, then the
	// item's sale price.
	UnitPrice *dec.Decimal `json:"unit_price"`
	// TaxGroupID is the output tax given back: nil resolves it as a sale on the return date would,
	// the zero uuid means none.
	TaxGroupID *uuid.UUID `json:"tax_group_id"`
}

// NoInvoiceReturnInput is a sales return without an invoice.
type NoInvoiceReturnInput struct {
	CompanyID   uuid.UUID             `json:"company_id"`
	CustomerID  uuid.UUID             `json:"customer_id"` // optional for a cash or bank refund
	WarehouseID uuid.UUID             `json:"warehouse_id"`
	Date        time.Time             `json:"-"`
	DocDate     string                `json:"date"`
	Lines       []NoInvoiceReturnLine `json:"lines"`
	// PricesIncludeTax says the unit prices include tax (nil: the company setting).
	PricesIncludeTax *bool `json:"prices_include_tax"`
	// RefundMethod is "cash" or "bank" (paid back now), or "credit_note" (kept on the customer's
	// account and used against the next sale; needs a customer). Default: credit_note with a
	// customer, cash without.
	RefundMethod string `json:"refund_method"`
	// ToState is the stock state the goods come back into (default "available"; "damaged" or "qc").
	ToState string `json:"to_state"`
	// Reason is required: the return bypasses the invoice check.
	Reason string `json:"reason"`
}

// NoInvoiceReturnLineResult is a posted line with the cost it came back at.
type NoInvoiceReturnLineResult struct {
	ItemID     uuid.UUID   `json:"item_id"`
	LotID      uuid.UUID   `json:"lot_id"`
	Qty        dec.Decimal `json:"qty"`
	Qty2       dec.Decimal `json:"qty2"`
	UnitPrice  dec.Decimal `json:"unit_price"`
	LineTotal  dec.Decimal `json:"line_total"` // without tax
	TaxGroupID uuid.UUID   `json:"tax_group_id"`
	TaxAmount  dec.Decimal `json:"tax_amount"`
	UnitCost   dec.Decimal `json:"unit_cost"`
	CostTotal  dec.Decimal `json:"cost_total"`
}

// NoInvoiceReturnResult is a posted return without an invoice.
type NoInvoiceReturnResult struct {
	ReturnResult
	RefundMethod string                      `json:"refund_method"`
	Lines        []NoInvoiceReturnLineResult `json:"lines"`
}

// CreateReturnWithoutInvoice takes goods back that cannot be traced to an invoice. It needs the
// manager permission sales.return.without_invoice. The goods come back at the item's current cost
// (the cost pool's average, or the last cost when the pool is empty), since there is no sale whose
// cost could be reversed; the customer is refunded at the given price (or the current selling price).
//
//	Dr Sales Returns / Cr Cash or Bank (refund) or Cr AR (credit note) · Dr Inventory / Cr COGS
//	+ Dr Sales Tax Payable for the tax given back (resolved as a sale on the return date would be)
//
// A credit note is a negative open item on the customer's account, used against the next sale.
func (s *Service) CreateReturnWithoutInvoice(ctx context.Context, in NoInvoiceReturnInput) (NoInvoiceReturnResult, error) {
	var out NoInvoiceReturnResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.createReturnWithoutInvoiceTx(ctx, tx, in)
		return err
	})
	return out, err
}

func (s *Service) createReturnWithoutInvoiceTx(ctx context.Context, tx pgx.Tx, in NoInvoiceReturnInput) (NoInvoiceReturnResult, error) {
	var out NoInvoiceReturnResult
	who, ok := tenancy.From(ctx)
	if !ok {
		return out, tenancy.ErrNoIdentity
	}
	if err := require(ctx, PermReturnWithoutInvoice, "take a return without an invoice"); err != nil {
		return out, err
	}
	if in.CompanyID == uuid.Nil {
		in.CompanyID = who.CompanyID
	}
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "add at least one item to return")
	}
	if in.Reason == "" {
		return out, apperr.Validation("reason_required", "say why goods are taken back without an invoice")
	}
	toState := in.ToState
	if toState == "" {
		toState = inventory.StateAvailable
	}
	switch toState {
	case inventory.StateAvailable, inventory.StateDamaged, inventory.StateQC:
	default:
		return out, apperr.Validation("bad_state", "returned goods go to available, damaged or qc")
	}
	method := in.RefundMethod
	if method == "" {
		method = "cash"
		if in.CustomerID != uuid.Nil {
			method = "credit_note"
		}
	}
	if method == "credit_account" {
		method = "credit_note"
	}
	switch method {
	case "cash", "bank", RefundStoreCredit, RefundExchange:
	case "credit_note":
		if in.CustomerID == uuid.Nil {
			return out, apperr.Validation("customer_required", "a credit note needs a customer")
		}
	default:
		return out, apperr.Validation("bad_refund_method", "refund by cash, bank or credit note")
	}

	branchID, err := checkWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
	if err != nil {
		return out, err
	}
	priceList := uuid.Nil
	if in.CustomerID != uuid.Nil {
		c, err := loadCustomer(ctx, tx, in.CompanyID, in.CustomerID)
		if err != nil {
			return out, err
		}
		priceList = c.PriceListID
	}

	itemIDs := make([]uuid.UUID, 0, len(in.Lines))
	for _, l := range in.Lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	items, err := inventory.GetItems(ctx, tx, itemIDs)
	if err != nil {
		return out, err
	}
	for i, l := range in.Lines {
		it, found := items[l.ItemID]
		if !found || it.CompanyID != in.CompanyID {
			return out, apperr.Validation("item_not_found", "line %d: the item does not exist", i+1)
		}
		if !it.Stocked() {
			return out, apperr.Validation("not_stocked", "line %d: %s holds no stock and cannot be returned", i+1, it.Name)
		}
		if it.Tracking == "serial" {
			return out, apperr.Validation("serial_needs_invoice", "line %d: %s is tracked by serial number; return it against its invoice", i+1, it.Name)
		}
		if it.Tracking == "lot" && l.LotID == uuid.Nil {
			return out, apperr.Validation("lot_required", "line %d: %s is tracked by lot: choose the lot", i+1, it.Name)
		}
		if l.LotID != uuid.Nil {
			if it.Tracking != "lot" {
				return out, apperr.Validation("lot_not_tracked", "line %d: %s is not tracked by lot", i+1, it.Name)
			}
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.lots WHERE id = $1 AND item_id = $2`, l.LotID, it.ID).Scan(&n); err != nil {
				return out, err
			}
			if n == 0 {
				return out, apperr.Validation("lot_not_found", "line %d: the lot does not belong to %s", i+1, it.Name)
			}
		}
		if !l.Qty.IsPositive() || l.Qty2.IsNegative() {
			return out, apperr.Validation("bad_qty", "line %d: the quantity to return must be greater than zero", i+1)
		}
		if l.UnitPrice != nil && l.UnitPrice.IsNegative() {
			return out, apperr.Validation("bad_price", "line %d: the refund price cannot be negative", i+1)
		}
	}
	if err := lockPools(ctx, tx, in.CompanyID, itemIDs); err != nil {
		return out, err
	}

	returnID := ids.New()
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, SrcReturn, "SRN")
	if err != nil {
		return out, err
	}
	refundMethod := method
	if method == "credit_note" {
		refundMethod = "credit_account"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sales.sales_returns (id, tenant_id, company_id, branch_id, doc_no, doc_date, invoice_id, customer_id, warehouse_id, refund_method, reason, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, $8, $9, $10, $11)`,
		returnID, who.TenantID, in.CompanyID, nullUUID(branchID), docNo, date, nullUUID(in.CustomerID), in.WarehouseID, refundMethod, in.Reason, userID(ctx)); err != nil {
		return out, err
	}

	// Price and cost every line first: the tax is worked out on the whole return.
	type priced struct {
		it                         inventory.Item
		lotID                      uuid.UUID
		qty, qty2, price, amount   dec.Decimal
		unitCost, cost, net, taxed dec.Decimal
		lineID, group              uuid.UUID
	}
	ps := make([]priced, len(in.Lines))
	tls := make([]taxLine, len(in.Lines))
	lineIDs := make([]uuid.UUID, len(in.Lines))
	for i, l := range in.Lines {
		it := items[l.ItemID]
		qty := dec.Qty(l.Qty)
		unitCost, err := inventory.AvgCost(ctx, tx, in.CompanyID, it, l.LotID)
		if err != nil {
			return out, err
		}
		unitCost = dec.Cost(unitCost)
		price := dec.Zero
		if l.UnitPrice != nil {
			price = dec.Cost(*l.UnitPrice)
		} else if price, err = defaultPrice(ctx, tx, it, it.BaseUomID, dec.I(1), qty, priceList, date); err != nil {
			return out, err
		}
		qty2 := dec.Zero
		if it.Dual() {
			qty2 = dec.Qty(l.Qty2)
			if qty2.IsZero() {
				avg, err := inventory.LotAvg(ctx, tx, it, l.LotID)
				if err != nil {
					return out, err
				}
				qty2 = dec.Qty(qty.Mul(avg))
			}
		}
		amount := money2(qty.Mul(price))
		ps[i] = priced{it: it, lotID: l.LotID, qty: qty, qty2: qty2, price: price, amount: amount, unitCost: unitCost,
			cost: dec.Money(qty.Mul(unitCost)), net: amount, lineID: ids.New()}
		tls[i] = taxLine{itemID: it.ID, categoryID: it.CategoryID, groupID: l.TaxGroupID, amount: amount}
		lineIDs[i] = ps[i].lineID
	}
	// The tax given back is the tax a sale of these goods would charge on the return date. A price
	// that includes tax refunds that price; one without tax refunds the price plus its tax.
	dt, err := calcSalesTax(ctx, tx, in.CompanyID, in.CustomerID, date, in.PricesIncludeTax, tls)
	if err != nil {
		return out, err
	}
	var taxes []tax.Entry
	if dt.taxed() {
		for i := range ps {
			if dt.groups[i] != uuid.Nil {
				ps[i].group = dt.groups[i]
				ps[i].net, ps[i].taxed = dt.line(i)
			}
		}
		taxes = tax.Reversal(dt.entries(lineIDs), dec.Zero, dec.I(1), dec.I(1), nil)
	}

	total, taxTotal, costTotal := dec.Zero, dec.Zero, dec.Zero
	var jl []acct.Line
	moves := make([]inventory.Move, 0, len(in.Lines))
	type summed struct{ qty, amount, cost dec.Decimal }
	perItem := map[uuid.UUID]*summed{}
	for i, p := range ps {
		it, qty, cost, amount := p.it, p.qty, p.cost, p.net
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.sales_return_lines (id, tenant_id, company_id, sales_return_id, doc_date, line_no, invoice_line_id, invoice_doc_date, item_id, lot_id,
				qty, qty2, unit_price, line_total, unit_cost, cost_total, tax_amount)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, NULL, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			p.lineID, who.TenantID, in.CompanyID, returnID, date, i+1, it.ID, nullUUID(p.lotID), qty, p.qty2, p.price, amount, p.unitCost, cost, p.taxed); err != nil {
			return out, err
		}
		v := cost
		moves = append(moves, inventory.Move{
			Date: date, ItemID: it.ID, LotID: p.lotID, WarehouseID: in.WarehouseID, State: toState, Qty: qty, Qty2: p.qty2, Value: &v,
			MoveType: "sale_return", SourceType: SrcReturn, SourceID: returnID, SourceLineID: p.lineID, PartyID: in.CustomerID,
		})
		jl = append(jl, acct.Dr(acct.RoleSalesReturns, amount).WithItem(it.ID, it.CategoryID))
		if cost.IsPositive() {
			jl = append(jl, acct.Dr(acct.RoleInventory, cost).WithItem(it.ID, it.CategoryID), acct.Cr(acct.RoleCOGS, cost).WithItem(it.ID, it.CategoryID))
		}
		total, taxTotal, costTotal = total.Add(amount).Add(p.taxed), taxTotal.Add(p.taxed), costTotal.Add(cost)
		sm := perItem[it.ID]
		if sm == nil {
			sm = &summed{}
			perItem[it.ID] = sm
		}
		sm.qty, sm.amount, sm.cost = sm.qty.Add(qty), sm.amount.Add(amount), sm.cost.Add(cost)
		out.Lines = append(out.Lines, NoInvoiceReturnLineResult{ItemID: it.ID, LotID: p.lotID, Qty: qty, Qty2: p.qty2, UnitPrice: p.price,
			LineTotal: amount, TaxGroupID: p.group, TaxAmount: p.taxed, UnitCost: p.unitCost, CostTotal: cost})
	}
	// The tax given back: Dr Sales Tax Payable.
	jl = append(jl, tax.PostingLines(taxes)...)
	if _, err := inventory.Post(ctx, tx, in.CompanyID, moves); err != nil {
		return out, err
	}

	refund, kept := dec.Zero, dec.Zero
	if total.IsPositive() {
		if method == "credit_note" {
			kept = total
			jl = append(jl, acct.Cr(acct.RoleAR, total).WithParty(in.CustomerID))
		} else {
			refund = total
			role, err := refundRole(method)
			if err != nil {
				return out, err
			}
			jl = append(jl, acct.Cr(role, total).WithMemo("Refund "+docNo))
		}
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: in.CompanyID, Date: date, SourceType: SrcReturn, SourceID: returnID, Memo: "Sales return " + docNo + " without invoice", Lines: jl,
	})
	if err != nil {
		return out, err
	}
	if err := tax.Record(ctx, tx, tax.Doc{
		CompanyID: in.CompanyID, Date: date, SourceType: SrcReturn, SourceID: returnID, DocNo: docNo, PartyID: in.CustomerID, JournalID: journalID,
	}, taxes); err != nil {
		return out, err
	}
	if kept.IsPositive() {
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
			CompanyID: in.CompanyID, PartyID: in.CustomerID, Side: acct.SideAR, Date: date, SourceType: SrcReturn, SourceID: returnID,
			DocNo: docNo, Description: "Credit note: return without invoice", Credit: kept, JournalID: journalID,
		}); err != nil {
			return out, err
		}
		if _, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
			CompanyID: in.CompanyID, PartyID: in.CustomerID, Side: acct.SideAR, SourceType: SrcReturn, SourceID: returnID,
			DocNo: docNo, Date: date, DueDate: date, Amount: kept.Neg(),
		}); err != nil {
			return out, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE sales.sales_returns SET total = $2, cost_total = $3, journal_id = $4, tax_total = $5 WHERE id = $1`,
		returnID, total, costTotal, nullUUID(journalID), taxTotal); err != nil {
		return out, err
	}

	// Daily summary: the return lowers the day it happens on (no salesperson).
	order := make([]uuid.UUID, 0, len(perItem))
	for id := range perItem {
		order = append(order, id)
	}
	sort.Slice(order, func(a, b int) bool { return order[a].String() < order[b].String() })
	for _, itemID := range order {
		sm := perItem[itemID]
		if err := addDailySummary(ctx, tx, who.TenantID, in.CompanyID, date, branchID, itemID, in.CustomerID, uuid.Nil,
			sm.qty.Neg(), sm.amount.Neg(), sm.cost.Neg(), sm.amount.Sub(sm.cost).Neg()); err != nil {
			return out, err
		}
	}

	out.ReturnResult = ReturnResult{ID: returnID, DocNo: docNo, Tax: taxTotal, Total: total, CostTotal: costTotal, Refunded: refund, CreditKept: kept,
		JournalID: journalID}
	out.RefundMethod = method
	if in.CustomerID != uuid.Nil {
		if out.PartyBalance, err = acct.PartyBalance(ctx, tx, in.CompanyID, in.CustomerID, acct.SideAR); err != nil {
			return out, err
		}
	}
	// The manager override is audited on its own, besides the posting event.
	if err := audit.Write(ctx, tx, SrcReturn, returnID, audit.ActionOverride, nil, map[string]any{
		"permission": PermReturnWithoutInvoice, "reason": in.Reason, "total": total.String(), "refund_method": method,
	}); err != nil {
		return out, err
	}
	err = s.emit(ctx, tx, "sales.return.posted", map[string]any{
		"return_id": returnID, "invoice_id": nil, "without_invoice": true, "company_id": in.CompanyID, "customer_id": in.CustomerID,
		"total": total.String(), "refund_method": method,
	})
	return out, err
}
