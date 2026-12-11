package purchase

import (
	"context"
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

// ReturnLine returns part of a bill line. Qty is in the item's base unit.
type ReturnLine struct {
	BillLineID uuid.UUID   `json:"vendor_bill_line_id"`
	Qty        dec.Decimal `json:"qty"`
}

// ReturnInput is a purchase return (debit note) against a posted bill.
type ReturnInput struct {
	CompanyID uuid.UUID    `json:"company_id"`
	BillID    uuid.UUID    `json:"vendor_bill_id"`
	Date      time.Time    `json:"-"`
	Reason    string       `json:"reason"`
	Lines     []ReturnLine `json:"lines"`
}

// ReturnResult is a posted purchase return.
type ReturnResult struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	JournalID   uuid.UUID   `json:"journal_id"`
	Total       dec.Decimal `json:"total"`             // the debit note: the bill price of the goods with their tax
	Tax         dec.Decimal `json:"tax_total"`         // tax taken back (in Total)
	Withholding dec.Decimal `json:"withholding_total"` // withholding taken back
	Credit      dec.Decimal `json:"vendor_credit"`     // what the vendor owes back: Total − Withholding
	CostTotal   dec.Decimal `json:"cost_total"`        // value that left stock
	// Variance is CostTotal less the bill price without tax and less the tax that was not
	// recoverable (both were in the cost), booked to Purchase Price Variance (positive is a loss:
	// the stock carried more cost, e.g. freight, than the vendor gives back).
	Variance      dec.Decimal `json:"variance"`
	VendorBalance dec.Decimal `json:"vendor_balance"`
}

// ReturnPurchase sends goods of a posted bill back to the vendor. Stock leaves at its current cost;
// the vendor is debited at the price billed, which lowers what is still open on the bill (or
// becomes a credit with the vendor when the bill was already paid):
//
//	Dr AP (bill price with tax, less withholding) · Dr Withholding Tax Payable / Cr Inventory (current cost)
//		· Cr Input Tax · difference to Purchase Price Variance
//
// The tax of the bill line is taken back in proportion to the quantity returned.
func (s *Service) ReturnPurchase(ctx context.Context, in ReturnInput) (ReturnResult, error) {
	var out ReturnResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = ReturnPurchaseTx(ctx, tx, in)
		return err
	})
	return out, err
}

// ReturnPurchaseTx is ReturnPurchase inside the caller's transaction.
func ReturnPurchaseTx(ctx context.Context, tx pgx.Tx, in ReturnInput) (ReturnResult, error) {
	var out ReturnResult
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return out, err
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("lines_required", "choose what to return")
	}
	b, err := loadBill(ctx, tx, companyID, in.BillID, true)
	if err != nil {
		return out, err
	}
	if b.Status != "posted" {
		return out, apperr.Conflict("wrong_status", "bill %s is %s: only a posted bill can be returned against", b.DocNo, b.Status)
	}
	date := orToday(in.Date)
	blines, err := loadBillLines(ctx, tx, b.ID)
	if err != nil {
		return out, err
	}
	byID := map[uuid.UUID]*BillLine{}
	for i := range blines {
		byID[blines[i].ID] = &blines[i]
	}
	retID := ids.New()
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.purchase_return", "PRN")
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO purchase.purchase_returns (id, tenant_id, company_id, doc_no, doc_date, vendor_bill_id, vendor_id, warehouse_id, status, reason, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'posted', $9, $10)`,
		retID, id.TenantID, companyID, docNo, date, b.ID, b.VendorID, b.WarehouseID, nullStr(in.Reason), nullUUID(id.UserID)); err != nil {
		return out, err
	}

	// The tax the bill recorded, per bill line.
	entries, err := tax.JournalEntries(ctx, tx, b.JournalID)
	if err != nil {
		return out, err
	}
	byLine := map[uuid.UUID][]tax.Entry{}
	for _, e := range entries {
		if e.SourceLineID != uuid.Nil {
			byLine[e.SourceLineID] = append(byLine[e.SourceLineID], e)
		}
	}

	type ret struct {
		lineID                                        uuid.UUID
		bl                                            *BillLine
		item                                          inventory.Item
		qty                                           dec.Decimal
		qty2                                          dec.Decimal
		amount                                        dec.Decimal // without tax
		tax, recoverable, nonRecoverable, withholding dec.Decimal
	}
	var reversed []tax.Entry
	rets := make([]ret, 0, len(in.Lines))
	moves := make([]inventory.Move, 0, len(in.Lines))
	for i, l := range in.Lines {
		bl, ok := byID[l.BillLineID]
		if !ok {
			return out, apperr.Validation("bad_line", "line %d is not a line of bill %s", i+1, b.DocNo)
		}
		qty := dec.Qty(l.Qty)
		left := bl.Qty.Sub(bl.ReturnedQty)
		if !qty.IsPositive() {
			return out, apperr.Validation("bad_qty", "%s: quantity must be greater than zero", bl.ItemName)
		}
		if qty.GreaterThan(left) {
			return out, apperr.Validation("over_return", "%s: only %s of this bill line can still be returned", bl.ItemName, left)
		}
		item, err := inventory.GetItem(ctx, tx, bl.ItemID)
		if err != nil {
			return out, err
		}
		// Amount at the bill price; the part that completes the line takes the exact remainder.
		before := dec.Money(bl.LineTotal.Mul(bl.ReturnedQty).Div(bl.Qty))
		amount := dec.Money(bl.LineTotal.Mul(bl.ReturnedQty.Add(qty)).Div(bl.Qty)).Sub(before)
		r := ret{lineID: ids.New(), bl: bl, item: item, qty: qty, qty2: dec.Qty(bl.Qty2.Mul(qty).Div(bl.Qty)), amount: amount}
		rev := tax.Reversal(byLine[bl.ID], bl.ReturnedQty, qty, bl.Qty, map[uuid.UUID]uuid.UUID{bl.ID: r.lineID})
		t, rec, nonrec, wht := tax.Sum(rev)
		r.tax, r.recoverable, r.nonRecoverable, r.withholding = t.Neg(), rec.Neg(), nonrec.Neg(), wht.Neg()
		reversed = append(reversed, rev...)
		bl.ReturnedQty = bl.ReturnedQty.Add(qty)
		rets = append(rets, r)
		moves = append(moves, inventory.Move{
			Date: date, ItemID: item.ID, LotID: bl.LotID, WarehouseID: bl.WarehouseID, Qty: qty.Neg(), Qty2: r.qty2.Neg(),
			MoveType: "purchase_return", SourceType: SrcPurchaseReturn, SourceID: retID, SourceLineID: r.lineID, PartyID: b.VendorID,
		})
	}
	posted, err := inventory.Post(ctx, tx, companyID, moves)
	if err != nil {
		return out, err
	}
	jl := make([]acct.Line, 0, len(rets)*2+1)
	for i, r := range rets {
		cost := posted[i].Cost()
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.purchase_return_lines (id, tenant_id, purchase_return_id, line_no, vendor_bill_line_id, item_id, lot_id, qty, qty2, unit_price, line_total, cost_total,
				tax_amount, tax_recoverable, wht_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			r.lineID, id.TenantID, retID, i+1, r.bl.ID, r.item.ID, r.bl.LotID, r.qty, r.qty2, dec.Cost(dec.Div(r.amount, r.qty)), r.amount, cost,
			r.tax, r.recoverable, r.withholding); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.vendor_bill_lines SET returned_qty = returned_qty + $2 WHERE id = $1`, r.bl.ID, r.qty); err != nil {
			return out, err
		}
		jl = append(jl, acct.Cr(acct.RoleInventory, cost).WithItem(r.item.ID, r.item.CategoryID))
		if v := cost.Sub(r.amount).Sub(r.nonRecoverable); !v.IsZero() {
			jl = append(jl, acct.Dr(RolePurchasePriceVariance, v).WithItem(r.item.ID, r.item.CategoryID).WithMemo("Return: stock cost differs from bill price"))
		}
		out.Total, out.CostTotal = out.Total.Add(r.amount).Add(r.tax), out.CostTotal.Add(cost)
		out.Tax, out.Withholding = out.Tax.Add(r.tax), out.Withholding.Add(r.withholding)
		out.Variance = out.Variance.Add(cost.Sub(r.amount).Sub(r.nonRecoverable))
	}
	out.Credit = out.Total.Sub(out.Withholding)
	jl = append(jl, tax.PostingLines(reversed)...)
	jl = append(jl, acct.Dr(acct.RoleAP, out.Credit).WithParty(b.VendorID))
	if out.JournalID, err = acct.Post(ctx, tx, acct.Journal{
		CompanyID: companyID, Date: date, SourceType: SrcPurchaseReturn, SourceID: retID, Memo: "Purchase return " + docNo + " of " + b.DocNo, Lines: jl,
	}); err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_returns SET total = $2, cost_total = $3, journal_id = $4, tax_total = $5, wht_total = $6 WHERE id = $1`,
		retID, out.Total, out.CostTotal, nullUUID(out.JournalID), out.Tax, out.Withholding); err != nil {
		return out, err
	}
	if err := tax.Record(ctx, tx, tax.Doc{
		CompanyID: companyID, Date: date, SourceType: SrcPurchaseReturn, SourceID: retID, DocNo: docNo, PartyID: b.VendorID, JournalID: out.JournalID,
	}, reversed); err != nil {
		return out, err
	}
	if err := creditVendor(ctx, tx, companyID, b.VendorID, b.OpenItemID, out.Credit, date, SrcPurchaseReturn, retID, docNo, "Purchase return of "+b.DocNo, out.JournalID); err != nil {
		return out, err
	}
	if err := link(ctx, tx, companyID, SrcVendorBill, b.ID, SrcPurchaseReturn, retID, "returned"); err != nil {
		return out, err
	}
	bal, err := acct.PartyBalance(ctx, tx, companyID, b.VendorID, acct.SideAP)
	if err != nil {
		return out, err
	}
	out.ID, out.DocNo, out.VendorBalance = retID, docNo, bal.Neg()
	return out, record(ctx, tx, SrcPurchaseReturn, retID, audit.ActionPost, EventReturnPosted, nil,
		map[string]any{"result": out, "vendor_bill_id": b.ID, "reason": in.Reason, "lines": in.Lines})
}
