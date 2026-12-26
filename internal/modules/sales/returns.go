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
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// ReturnLine returns part of one invoice line. Qty is in the item's base unit.
type ReturnLine struct {
	InvoiceLineID uuid.UUID   `json:"invoice_line_id"`
	Qty           dec.Decimal `json:"qty"`
	// Serials names the serial / IMEI units coming back (items tracked by serial). Without them, the units
	// of the line still out are taken when they are exactly the quantity returned.
	Serials []string `json:"serials,omitempty"`
}

// ReturnInput is a sales return (credit note) against one invoice.
type ReturnInput struct {
	CompanyID uuid.UUID    `json:"company_id"`
	InvoiceID uuid.UUID    `json:"invoice_id"`
	Date      time.Time    `json:"-"`
	DocDate   string       `json:"date"`
	Lines     []ReturnLine `json:"lines"`
	// RefundMethod says what happens to credit beyond what the customer still owes on the invoice:
	// "credit_account" (default) keeps it on the customer's account for the next sale;
	// "cash" or "bank" pays it back now. A walk-in sale is always refunded (cash by default).
	RefundMethod string `json:"refund_method"`
	// ToState is the stock state the goods come back into (default "available"; use "damaged" or "qc").
	ToState string `json:"to_state"`
	Reason  string `json:"reason"`

	// fromRider takes the refund off the cash riders are to bring (UnpaidDelivery).
	fromRider bool
}

// UnpaidDelivery is the return of a cash-on-delivery order whose cash was never collected.
func (in ReturnInput) UnpaidDelivery() ReturnInput {
	in.fromRider, in.RefundMethod = true, RefundCOD
	return in
}

// ReturnResult is a posted sales return. Total is what the customer gets back: the goods without
// tax plus Tax.
type ReturnResult struct {
	ID           uuid.UUID   `json:"id"`
	DocNo        string      `json:"doc_no"`
	Tax          dec.Decimal `json:"tax_total"`
	Total        dec.Decimal `json:"total"`
	CostTotal    dec.Decimal `json:"cost_total"`
	Refunded     dec.Decimal `json:"refunded"`        // paid back in cash or by bank
	CreditKept   dec.Decimal `json:"credit_kept"`     // left on the customer's account
	InvoiceLess  dec.Decimal `json:"invoice_reduced"` // taken off what was still owed on the invoice
	JournalID    uuid.UUID   `json:"journal_id"`
	PartyBalance dec.Decimal `json:"party_balance"`
}

// CreateReturn posts a sales return in one transaction. Goods come back at the cost they were sold
// at (the stored cost of the original stock moves), so profit is reversed exactly.
//
//	Dr Sales Returns / Cr AR (or Cash for a refund) · Dr Inventory / Cr COGS
//	+ Dr Sales Tax Payable for the tax of what comes back
//
// The tax of a returned line is its share of the tax the invoice charged on it, taken from the tax
// register (tax.Reversal): the units that complete the line take back exactly what is left, so a
// line returned in parts gives back all of its tax.
//
// The credit first reduces what is still open on the invoice; the rest is refunded or kept on the
// customer's account. Returning more than was sold is rejected.
func (s *Service) CreateReturn(ctx context.Context, in ReturnInput) (ReturnResult, error) {
	var out ReturnResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.createReturnTx(ctx, tx, in)
		return err
	})
	return out, err
}

type soldGroup struct {
	itemID, lotID       uuid.UUID
	qty, qty2, value    dec.Decimal // sold
	rQty, rQty2, rValue dec.Decimal // already returned
}

func (s *Service) createReturnTx(ctx context.Context, tx pgx.Tx, in ReturnInput) (ReturnResult, error) {
	var out ReturnResult
	who, ok := tenancy.From(ctx)
	if !ok {
		return out, tenancy.ErrNoIdentity
	}
	if in.CompanyID == uuid.Nil {
		in.CompanyID = who.CompanyID
	}
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "choose at least one line to return")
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
	switch in.RefundMethod {
	case "", "credit_account", "cash", "bank", RefundStoreCredit, RefundExchange:
	default:
		if in.RefundMethod == RefundCOD && in.fromRider {
			break
		}
		return out, apperr.Validation("bad_refund_method", "refund method must be credit_account, cash or bank")
	}

	var invDocNo, status string
	var invDate time.Time
	var customerID, branchID, salespersonID *uuid.UUID
	var warehouseID, invJournal uuid.UUID
	if invDate, err = invoiceDate(ctx, tx, in.InvoiceID); err != nil {
		return out, err
	}
	err = tx.QueryRow(ctx, `
		SELECT doc_no, doc_date, status, customer_id, warehouse_id, branch_id, salesperson_id, coalesce(journal_id, `+zeroUUID+`)
		FROM sales.invoices WHERE id = $1 AND company_id = $2 AND doc_date = $3 FOR UPDATE`, in.InvoiceID, in.CompanyID, invDate).
		Scan(&invDocNo, &invDate, &status, &customerID, &warehouseID, &branchID, &salespersonID, &invJournal)
	if err == pgx.ErrNoRows {
		return out, apperr.NotFound("invoice")
	}
	if err != nil {
		return out, err
	}
	if status != "posted" {
		return out, apperr.Validation("invoice_not_posted", "invoice %s is %s and cannot be returned against", invDocNo, status)
	}
	if date.Before(invDate) {
		return out, apperr.Validation("bad_date", "a return cannot be dated before its invoice")
	}
	partyID := uuid.Nil
	if customerID != nil {
		partyID = *customerID
	}

	// Load the lines being returned and check quantities.
	type retLine struct {
		lineID, itemID, key uuid.UUID
		categoryID          uuid.UUID
		qty, sold, returned dec.Decimal
		lineTotal, retAmt   dec.Decimal
		costTotal, retCost  dec.Decimal
		keySrc              string
		amount, cost, qty2  dec.Decimal
		lotID               uuid.UUID
		moves               []inventory.Move
		retID               uuid.UUID  // the return line
		serialID            *uuid.UUID // the unit the invoice line sold, when it sold one
		serials             []string
		tax                 dec.Decimal // given back with it
		taxes               []tax.Entry
	}
	seen := map[uuid.UUID]bool{}
	rls := make([]*retLine, 0, len(in.Lines))
	var lockIDs []uuid.UUID
	for i, l := range in.Lines {
		if seen[l.InvoiceLineID] {
			return out, apperr.Validation("duplicate_line", "line %d: the same invoice line is listed twice", i+1)
		}
		seen[l.InvoiceLineID] = true
		r := &retLine{lineID: l.InvoiceLineID, qty: dec.Qty(l.Qty), retID: ids.New(), serials: l.Serials}
		var deliveryLine *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT l.item_id, l.qty, l.returned_qty, l.line_total, l.returned_amount, l.cost_total, l.returned_cost, l.delivery_line_id,
				coalesce(i.category_id, `+zeroUUID+`), l.serial_id
			FROM sales.invoice_lines l JOIN inventory.items i ON i.id = l.item_id
			WHERE l.id = $1 AND l.invoice_id = $2 AND l.doc_date = $3 FOR UPDATE OF l`, l.InvoiceLineID, in.InvoiceID, invDate).
			Scan(&r.itemID, &r.sold, &r.returned, &r.lineTotal, &r.retAmt, &r.costTotal, &r.retCost, &deliveryLine, &r.categoryID, &r.serialID)
		if err == pgx.ErrNoRows {
			return out, apperr.Validation("line_not_found", "line %d does not belong to invoice %s", i+1, invDocNo)
		}
		if err != nil {
			return out, err
		}
		if !r.qty.IsPositive() {
			return out, apperr.Validation("bad_qty", "line %d: the quantity to return must be greater than zero", i+1)
		}
		if r.returned.Add(r.qty).GreaterThan(r.sold) {
			return out, apperr.Validation("over_return", "line %d: only %s can still be returned (sold %s, already returned %s)",
				i+1, r.sold.Sub(r.returned).String(), r.sold.String(), r.returned.String())
		}
		r.key, r.keySrc = r.lineID, SrcInvoice
		if deliveryLine != nil {
			r.key, r.keySrc = *deliveryLine, SrcDelivery
		}
		rls = append(rls, r)
	}

	returnID := ids.New()
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, SrcReturn, "SRN")
	if err != nil {
		return out, err
	}

	// The tax the invoice charged, per invoice line (none for an invoice without tax).
	invTaxes, err := tax.JournalEntries(ctx, tx, invJournal)
	if err != nil {
		return out, err
	}
	taxByLine := entriesByLine(invTaxes)

	// Work out, per line, the tax given back, and the stock that comes back and at what cost.
	for _, r := range rls {
		full := r.returned.Add(r.qty).Equal(r.sold)
		if full {
			r.amount = r.lineTotal.Sub(r.retAmt)
		} else {
			r.amount = money2(r.lineTotal.Mul(r.qty).Div(r.sold))
		}
		if ts := taxByLine[r.lineID]; len(ts) > 0 {
			r.taxes = tax.Reversal(ts, r.returned, r.qty, r.sold, map[uuid.UUID]uuid.UUID{r.lineID: r.retID})
			r.tax = entriesTax(r.taxes).Neg()
		}
		groups, err := soldGroups(ctx, tx, in.InvoiceID, r.keySrc, r.key)
		if err != nil {
			return out, err
		}
		if len(groups) == 0 {
			// Nothing left stock for this line (a service): only the stored cost is reversed.
			if full {
				r.cost = r.costTotal.Sub(r.retCost)
			} else {
				r.cost = dec.Money(r.costTotal.Mul(r.qty).Div(r.sold))
			}
			continue
		}
		// Per item: the share of this return; within an item the lots are refilled in order.
		itemTotals := map[uuid.UUID]dec.Decimal{}
		for _, g := range groups {
			itemTotals[g.itemID] = itemTotals[g.itemID].Add(g.qty)
		}
		want := map[uuid.UUID]dec.Decimal{}
		for itemID, total := range itemTotals {
			want[itemID] = dec.Qty(total.Mul(r.qty).Div(r.sold))
		}
		lots := map[uuid.UUID]bool{}
		for _, g := range groups {
			left := g.qty.Sub(g.rQty)
			take := left
			if !full {
				take = minDec(want[g.itemID], left)
			}
			if !take.IsPositive() {
				continue
			}
			want[g.itemID] = want[g.itemID].Sub(take)
			value, qty2 := g.value.Sub(g.rValue), g.qty2.Sub(g.rQty2)
			if !take.Equal(left) {
				// A part: its share of the original cost. The last part takes what is left (ADR-0005).
				value = dec.Money(g.value.Mul(take).Div(g.qty))
				qty2 = dec.Qty(g.qty2.Mul(take).Div(g.qty))
			}
			if value.IsNegative() {
				value = dec.Zero
			}
			v := value
			r.moves = append(r.moves, inventory.Move{
				Date: date, ItemID: g.itemID, LotID: g.lotID, WarehouseID: warehouseID, State: toState,
				Qty: take, Qty2: qty2, Value: &v, MoveType: "sale_return", SourceType: SrcReturn, SourceID: returnID,
				SourceLineID: r.key, PartyID: partyID,
			})
			r.cost, r.qty2 = r.cost.Add(value), r.qty2.Add(qty2)
			lots[g.lotID] = true
			lockIDs = append(lockIDs, g.itemID)
		}
		if len(lots) == 1 {
			r.lotID = r.moves[0].LotID
		}
	}
	if err := lockPools(ctx, tx, in.CompanyID, lockIDs); err != nil {
		return out, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO sales.sales_returns (id, tenant_id, company_id, branch_id, doc_no, doc_date, invoice_id, customer_id, warehouse_id, reason, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		returnID, who.TenantID, in.CompanyID, branchID, docNo, date, in.InvoiceID, customerID, warehouseID, nullStr(in.Reason), userID(ctx)); err != nil {
		return out, err
	}

	total, taxTotal, costTotal := dec.Zero, dec.Zero, dec.Zero
	var jl []acct.Line
	var commissions []commissionLine
	var taxes []tax.Entry
	itemCats := map[uuid.UUID]uuid.UUID{}
	for i, r := range rls {
		// The commission of the returned share comes back too (all that is left when the line is
		// now fully returned).
		back, err := reverseLineCommission(ctx, tx, r.lineID, invDate, r.itemID, r.categoryID, r.amount, r.cost, r.returned.Add(r.qty).Equal(r.sold))
		if err != nil {
			return out, err
		}
		commissions = append(commissions, back...)
		if len(r.moves) > 0 {
			if _, err := inventory.Post(ctx, tx, in.CompanyID, r.moves); err != nil {
				return out, err
			}
		}
		if r.serialID != nil || len(r.serials) > 0 || len(r.moves) > 0 {
			it, err := inventory.GetItem(ctx, tx, r.itemID)
			if err != nil {
				return out, err
			}
			if err := inventory.ReturnSerials(ctx, tx, in.CompanyID, it, in.InvoiceID, r.serialID, r.qty, r.serials, warehouseID,
				inventory.SerialDoc{Type: "sales_return", ID: returnID, No: docNo, PartyID: partyID}, date); err != nil {
				return out, err
			}
		}
		unitPrice, unitCost := dec.Cost(dec.Div(r.amount, r.qty)), dec.Cost(dec.Div(r.cost, r.qty))
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.sales_return_lines (id, tenant_id, company_id, sales_return_id, doc_date, line_no, invoice_line_id, invoice_doc_date, item_id, lot_id,
				qty, qty2, unit_price, line_total, unit_cost, cost_total, tax_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
			r.retID, who.TenantID, in.CompanyID, returnID, date, i+1, r.lineID, invDate, r.itemID, nullUUID(r.lotID), r.qty, r.qty2,
			unitPrice, r.amount, unitCost, r.cost, r.tax); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sales.invoice_lines SET returned_qty = returned_qty + $2, returned_amount = returned_amount + $3, returned_cost = returned_cost + $4
			WHERE id = $1 AND doc_date = $5`, r.lineID, r.qty, r.amount, r.cost, invDate); err != nil {
			return out, err
		}
		total, taxTotal, costTotal = total.Add(r.amount).Add(r.tax), taxTotal.Add(r.tax), costTotal.Add(r.cost)
		taxes = append(taxes, r.taxes...)
		jl = append(jl, acct.Dr(acct.RoleSalesReturns, r.amount).WithItem(r.itemID, r.categoryID))
		if r.cost.IsPositive() && len(r.moves) > 0 {
			jl = append(jl, acct.Cr(acct.RoleCOGS, r.cost).WithItem(r.itemID, r.categoryID))
			for _, m := range r.moves {
				cat, ok := itemCats[m.ItemID]
				if !ok {
					it, err := inventory.GetItem(ctx, tx, m.ItemID)
					if err != nil {
						return out, err
					}
					cat = it.CategoryID
					itemCats[m.ItemID] = cat
				}
				jl = append(jl, acct.Dr(acct.RoleInventory, *m.Value).WithItem(m.ItemID, cat))
			}
		}
	}
	// The tax given back: Dr Sales Tax Payable (negative output entries post on the debit side).
	jl = append(jl, tax.PostingLines(taxes)...)

	// Settle the credit: the invoice's open amount first, then refund or keep.
	invoiceLess, refund, kept := dec.Zero, dec.Zero, dec.Zero
	refundMethod := in.RefundMethod
	if partyID == uuid.Nil {
		if refundMethod == "" || refundMethod == "credit_account" {
			refundMethod = "cash"
		}
		refund = total
	} else {
		if refundMethod == "" {
			refundMethod = "credit_account"
		}
		rows, err := tx.Query(ctx, `
			SELECT id, open_amount FROM acct.open_items
			WHERE source_type = $1 AND source_id = $2 AND side = 'ar' AND open_amount > 0
			ORDER BY due_date DESC, id DESC FOR UPDATE`, SrcInvoice, in.InvoiceID)
		if err != nil {
			return out, err
		}
		type oi struct {
			id   uuid.UUID
			open dec.Decimal
		}
		var items []oi
		for rows.Next() {
			var o oi
			if err := rows.Scan(&o.id, &o.open); err != nil {
				rows.Close()
				return out, err
			}
			items = append(items, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
		left := total
		for _, o := range items {
			if !left.IsPositive() {
				break
			}
			a := minDec(left, o.open)
			if err := acct.ReduceOpenItem(ctx, tx, o.id, a); err != nil {
				return out, err
			}
			left, invoiceLess = left.Sub(a), invoiceLess.Add(a)
		}
		if refundMethod == "credit_account" {
			kept = left
		} else {
			refund = left
		}
	}
	if total.IsPositive() {
		if partyID != uuid.Nil {
			jl = append(jl, acct.Cr(acct.RoleAR, total.Sub(refund)).WithParty(partyID))
		}
		if refund.IsPositive() {
			role, err := refundRole(refundMethod)
			if err != nil {
				return out, err
			}
			jl = append(jl, acct.Cr(role, refund).WithMemo("Refund "+docNo))
		}
	}
	jl = append(jl, commissionJournal(commissions, "Commission reversed on "+docNo)...)
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: in.CompanyID, Date: date, SourceType: SrcReturn, SourceID: returnID, Memo: "Sales return " + docNo + " for " + invDocNo, Lines: jl,
	})
	if err != nil {
		return out, err
	}
	if err := writeCommissions(ctx, tx, who.TenantID, in.CompanyID, in.InvoiceID, invDate, date, SrcReturn, returnID, docNo, journalID, commissions); err != nil {
		return out, err
	}
	if err := tax.Record(ctx, tx, tax.Doc{
		CompanyID: in.CompanyID, Date: date, SourceType: SrcReturn, SourceID: returnID, DocNo: docNo, PartyID: partyID, JournalID: journalID,
	}, taxes); err != nil {
		return out, err
	}
	if partyID != uuid.Nil && total.Sub(refund).IsPositive() {
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
			CompanyID: in.CompanyID, PartyID: partyID, Side: acct.SideAR, Date: date, SourceType: SrcReturn, SourceID: returnID,
			DocNo: docNo, Description: "Sales return for " + invDocNo, Credit: total.Sub(refund), JournalID: journalID,
		}); err != nil {
			return out, err
		}
		if kept.IsPositive() {
			if _, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
				CompanyID: in.CompanyID, PartyID: partyID, Side: acct.SideAR, SourceType: SrcReturn, SourceID: returnID,
				DocNo: docNo, Date: date, DueDate: date, Amount: kept.Neg(),
			}); err != nil {
				return out, err
			}
		}
		if err := syncInstallments(ctx, tx, in.CompanyID, partyID); err != nil {
			return out, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE sales.sales_returns SET total = $2, cost_total = $3, refund_method = $4, journal_id = $5, tax_total = $6 WHERE id = $1`,
		returnID, total, costTotal, refundMethod, nullUUID(journalID), taxTotal); err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `UPDATE sales.invoices SET credit_amount = greatest(credit_amount - $2, 0), updated_at = now(), version = version + 1 WHERE id = $1 AND doc_date = $3`,
		in.InvoiceID, invoiceLess, invDate); err != nil {
		return out, err
	}

	// Daily summary: the return lowers the day it happens on.
	br, sp := uuid.Nil, uuid.Nil
	if branchID != nil {
		br = *branchID
	}
	if salespersonID != nil {
		sp = *salespersonID
	}
	sorted := append([]*retLine(nil), rls...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].itemID.String() < sorted[b].itemID.String() })
	for _, r := range sorted {
		if err := addDailySummary(ctx, tx, who.TenantID, in.CompanyID, date, br, r.itemID, partyID, sp, r.qty.Neg(), r.amount.Neg(), r.cost.Neg(), r.amount.Sub(r.cost).Neg()); err != nil {
			return out, err
		}
	}
	if err := link(ctx, tx, in.CompanyID, SrcReturn, returnID, SrcInvoice, in.InvoiceID, "return_of"); err != nil {
		return out, err
	}

	out = ReturnResult{ID: returnID, DocNo: docNo, Tax: taxTotal, Total: total, CostTotal: costTotal, Refunded: refund, CreditKept: kept, InvoiceLess: invoiceLess,
		JournalID: journalID}
	if partyID != uuid.Nil {
		if out.PartyBalance, err = acct.PartyBalance(ctx, tx, in.CompanyID, partyID, acct.SideAR); err != nil {
			return out, err
		}
	}
	err = s.emit(ctx, tx, "sales.return.posted", map[string]any{
		"return_id": returnID, "invoice_id": in.InvoiceID, "company_id": in.CompanyID, "total": total.String(),
	})
	return out, err
}

// soldGroups returns, per item and lot, what one sale line took from stock and what earlier returns
// of this invoice already brought back. keySrc/key identify the stock moves of the line: the
// invoice line itself, or the delivery line when stock left on a delivery.
func soldGroups(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID, keySrc string, key uuid.UUID) ([]soldGroup, error) {
	rows, err := tx.Query(ctx, `
		SELECT item_id, lot_id,
			coalesce(sum(-qty) FILTER (WHERE source_type = $1), 0), coalesce(sum(-qty2) FILTER (WHERE source_type = $1), 0),
			coalesce(sum(-value) FILTER (WHERE source_type = $1), 0),
			coalesce(sum(qty) FILTER (WHERE source_type = $2), 0), coalesce(sum(qty2) FILTER (WHERE source_type = $2), 0),
			coalesce(sum(value) FILTER (WHERE source_type = $2), 0)
		FROM inventory.stock_moves
		WHERE source_line_id = $3 AND NOT pool_neutral
		  AND ((source_type = $1 AND move_type = 'sale')
		    OR (source_type = $2 AND move_type = 'sale_return' AND source_id IN (SELECT id FROM sales.sales_returns WHERE invoice_id = $4)))
		GROUP BY item_id, lot_id
		ORDER BY item_id, lot_id`, keySrc, SrcReturn, key, invoiceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []soldGroup
	for rows.Next() {
		var g soldGroup
		if err := rows.Scan(&g.itemID, &g.lotID, &g.qty, &g.qty2, &g.value, &g.rQty, &g.rQty2, &g.rValue); err != nil {
			return nil, err
		}
		if g.qty.IsPositive() {
			out = append(out, g)
		}
	}
	return out, rows.Err()
}
