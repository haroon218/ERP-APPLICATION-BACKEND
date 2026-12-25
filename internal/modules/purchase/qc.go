package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// QCLine is the QC decision on one goods receipt line, in the item's base unit. A line can be
// decided in several steps; together they cannot exceed what is waiting for QC.
type QCLine struct {
	GRNLineID uuid.UUID   `json:"grn_line_id"`
	Accepted  dec.Decimal `json:"accepted"`
	Rejected  dec.Decimal `json:"rejected"`
	// RejectedSerials name the rejected units of a serial item, one for each.
	RejectedSerials []string `json:"rejected_serials,omitempty"`
}

// QCInput records QC decisions on a goods receipt.
type QCInput struct {
	CompanyID uuid.UUID `json:"company_id"`
	GRNID     uuid.UUID `json:"grn_id"`
	Date      time.Time `json:"-"`
	// Reason is why goods were rejected; it goes on the return to the vendor.
	Reason string   `json:"reason"`
	Lines  []QCLine `json:"lines"`
}

// QCResult is the receipt after the decision and, when goods were rejected, their return to the vendor.
type QCResult struct {
	GRN    GRN           `json:"grn"`
	Return *ReturnResult `json:"return,omitempty"`
}

// DecideQC accepts or rejects goods a receipt holds in QC.
//
// Accepted goods move from stock state "qc" to "available" (a pool-neutral state change: their
// cost does not move) and can then be billed.
//
// Rejected goods go back to the vendor on a purchase return made against the receipt. They leave
// stock at their current cost, the receipt value of those units comes off Goods Received Not
// Invoiced, and the order line counts them as not received, so a replacement can be received:
//
//	Dr GRNI (receipt value) / Cr Inventory (current cost) · difference to Purchase Price Variance
//
// Nothing was billed for rejected goods, so the vendor's account does not change.
func (s *Service) DecideQC(ctx context.Context, in QCInput) (QCResult, error) {
	var out QCResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = DecideQCTx(ctx, tx, in)
		return err
	})
	return out, err
}

// qcStatus names where a QC line stands.
func qcStatus(qty, pending, rejected dec.Decimal) string {
	switch {
	case pending.IsPositive():
		return "pending"
	case rejected.IsZero():
		return "accepted"
	case rejected.Equal(qty):
		return "rejected"
	}
	return "partial"
}

// DecideQCTx is DecideQC inside the caller's transaction.
func DecideQCTx(ctx context.Context, tx pgx.Tx, in QCInput) (QCResult, error) {
	var out QCResult
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return out, err
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("lines_required", "give the accepted and rejected quantity of at least one line")
	}
	g, err := loadGRN(ctx, tx, companyID, in.GRNID, true)
	if err != nil {
		return out, err
	}
	if g.Status != "qc_pending" {
		return out, apperr.Conflict("wrong_status", "receipt %s is %s: nothing on it is waiting for QC", g.DocNo, g.Status)
	}
	date := orToday(in.Date)
	byID := map[uuid.UUID]*GRNLine{}
	for i := range g.Lines {
		byID[g.Lines[i].ID] = &g.Lines[i]
	}

	type decision struct {
		gl         *GRNLine
		item       inventory.Item
		acc, rej   dec.Decimal
		acc2, rej2 dec.Decimal
		retLineID  uuid.UUID
		value      dec.Decimal // receipt value of the rejected units
		rejSerials []string
		rejMove    int // index of the rejection move, -1 when nothing is rejected
	}
	ds := make([]decision, 0, len(in.Lines))
	seen := map[uuid.UUID]bool{}
	anyRejected := false
	for i, l := range in.Lines {
		gl, ok := byID[l.GRNLineID]
		if !ok {
			return out, apperr.Validation("bad_line", "line %d is not a line of receipt %s", i+1, g.DocNo)
		}
		if seen[gl.ID] {
			return out, apperr.Validation("duplicate_line", "line %d decides a receipt line twice", i+1)
		}
		seen[gl.ID] = true
		d := decision{gl: gl, acc: dec.Qty(l.Accepted), rej: dec.Qty(l.Rejected), rejSerials: l.RejectedSerials, rejMove: -1}
		if d.acc.IsNegative() || d.rej.IsNegative() {
			return out, apperr.Validation("bad_qty", "%s: quantities cannot be negative", gl.ItemName)
		}
		decided := d.acc.Add(d.rej)
		if !decided.IsPositive() {
			return out, apperr.Validation("bad_qty", "%s: accept or reject a quantity greater than zero", gl.ItemName)
		}
		if decided.GreaterThan(gl.QtyPending) {
			return out, apperr.Validation("over_decided", "%s: %s waiting for QC, %s decided", gl.ItemName, gl.QtyPending, decided)
		}
		if d.item, err = inventory.GetItem(ctx, tx, gl.ItemID); err != nil {
			return out, err
		}
		// Second quantity, cumulative over the line so the last decision takes the exact rest.
		q2 := func(n dec.Decimal) dec.Decimal { return dec.Qty(gl.Qty2.Mul(n).Div(gl.Qty)) }
		done := gl.Qty.Sub(gl.QtyPending)
		d.acc2 = q2(done.Add(d.acc)).Sub(q2(done))
		d.rej2 = q2(done.Add(decided)).Sub(q2(done.Add(d.acc)))
		anyRejected = anyRejected || d.rej.IsPositive()
		ds = append(ds, d)
	}

	var ret ReturnResult
	if anyRejected {
		ret.ID = ids.New()
		if ret.DocNo, err = numbering.Next(ctx, tx, companyID, "purchase.purchase_return", "PRN"); err != nil {
			return out, err
		}
		reason := in.Reason
		if reason == "" {
			reason = "Rejected at QC"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.purchase_returns (id, tenant_id, company_id, doc_no, doc_date, grn_id, vendor_id, warehouse_id, status, reason, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'posted', $9, $10)`,
			ret.ID, id.TenantID, companyID, ret.DocNo, date, g.ID, g.VendorID, g.WarehouseID, reason, nullUUID(id.UserID)); err != nil {
			return out, err
		}
	}
	lineIDs := make([]uuid.UUID, len(ds))
	for i, d := range ds {
		lineIDs[i] = d.gl.ID
	}
	cleared, err := grniClearing(ctx, tx, lineIDs)
	if err != nil {
		return out, err
	}

	var moves []inventory.Move
	for i := range ds {
		d := &ds[i]
		gl := d.gl
		if d.acc.IsPositive() {
			base := inventory.Move{
				Date: date, ItemID: gl.ItemID, LotID: gl.LotID, WarehouseID: gl.WarehouseID, MoveType: "state_change",
				SourceType: SrcGRN, SourceID: g.ID, SourceLineID: gl.ID, PartyID: g.VendorID, PoolNeutral: true,
			}
			from, to := base, base
			from.State, from.Qty, from.Qty2 = inventory.StateQC, d.acc.Neg(), d.acc2.Neg()
			to.State, to.Qty, to.Qty2 = inventory.StateAvailable, d.acc, d.acc2
			moves = append(moves, from, to)
		}
		if d.rej.IsPositive() {
			d.retLineID = ids.New()
			d.value = grniSlice(*gl, cleared[gl.ID].Value, d.rej)
			d.rejMove = len(moves)
			moves = append(moves, inventory.Move{
				Date: date, ItemID: gl.ItemID, LotID: gl.LotID, WarehouseID: gl.WarehouseID, State: inventory.StateQC, Qty: d.rej.Neg(), Qty2: d.rej2.Neg(),
				MoveType: "purchase_return", SourceType: SrcPurchaseReturn, SourceID: ret.ID, SourceLineID: d.retLineID, PartyID: g.VendorID,
			})
		}
	}
	posted, err := inventory.Post(ctx, tx, companyID, moves)
	if err != nil {
		return out, err
	}

	var jl []acct.Line
	lineNo := 0
	for _, d := range ds {
		gl := d.gl
		pending, rejected := gl.QtyPending.Sub(d.acc).Sub(d.rej), gl.QtyRejected.Add(d.rej)
		if _, err := tx.Exec(ctx, `UPDATE purchase.grn_lines SET qty_pending = $2, qty_rejected = $3, qc_status = $4 WHERE id = $1`,
			gl.ID, pending, rejected, qcStatus(gl.Qty, pending, rejected)); err != nil {
			return out, err
		}
		doc := inventory.SerialDoc{Type: "goods_receipt", ID: g.ID, No: g.DocNo, PartyID: g.VendorID}
		if err := inventory.DecideSerials(ctx, tx, d.item, gl.ID, d.rej, d.rejSerials, pending.IsZero(), doc, date); err != nil {
			return out, err
		}
		if d.rejMove < 0 {
			continue
		}
		lineNo++
		cost := posted[d.rejMove].Cost()
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.purchase_return_lines (id, tenant_id, purchase_return_id, line_no, grn_line_id, item_id, lot_id, qty, qty2, unit_price, line_total, cost_total)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			d.retLineID, id.TenantID, ret.ID, lineNo, gl.ID, gl.ItemID, gl.LotID, d.rej, d.rej2, dec.Cost(dec.Div(d.value, d.rej)), d.value, cost); err != nil {
			return out, err
		}
		// Rejected goods count as not received: the order can take a replacement.
		if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_order_lines SET qty_received = qty_received - $2 WHERE id = $1`, gl.OrderLineID, d.rej); err != nil {
			return out, err
		}
		jl = append(jl, acct.Dr(acct.RoleGRNI, d.value).WithParty(g.VendorID).WithItem(d.item.ID, d.item.CategoryID))
		jl = append(jl, acct.Cr(acct.RoleInventory, cost).WithItem(d.item.ID, d.item.CategoryID))
		if v := cost.Sub(d.value); !v.IsZero() {
			jl = append(jl, acct.Dr(RolePurchasePriceVariance, v).WithItem(d.item.ID, d.item.CategoryID).WithMemo("Rejected at QC: stock cost differs from receipt value"))
		}
		ret.Total, ret.CostTotal = ret.Total.Add(d.value), ret.CostTotal.Add(cost)
	}
	if anyRejected {
		if ret.JournalID, err = acct.Post(ctx, tx, acct.Journal{
			CompanyID: companyID, Date: date, SourceType: SrcPurchaseReturn, SourceID: ret.ID, Memo: "Rejected at QC: " + ret.DocNo + " of " + g.DocNo, Lines: jl,
		}); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_returns SET total = $2, cost_total = $3, journal_id = $4 WHERE id = $1`,
			ret.ID, ret.Total, ret.CostTotal, nullUUID(ret.JournalID)); err != nil {
			return out, err
		}
		if err := link(ctx, tx, companyID, SrcGRN, g.ID, SrcPurchaseReturn, ret.ID, "rejected"); err != nil {
			return out, err
		}
		if err := refreshOrderStatus(ctx, tx, g.OrderID); err != nil {
			return out, err
		}
		bal, err := acct.PartyBalance(ctx, tx, companyID, g.VendorID, acct.SideAP)
		if err != nil {
			return out, err
		}
		ret.Variance, ret.VendorBalance = ret.CostTotal.Sub(ret.Total), bal.Neg()
		out.Return = &ret
	}
	if err := refreshGRNStatus(ctx, tx, g.ID); err != nil {
		return out, err
	}
	if out.GRN, err = loadGRN(ctx, tx, companyID, g.ID, false); err != nil {
		return out, err
	}
	if out.Return != nil {
		if err := record(ctx, tx, SrcPurchaseReturn, ret.ID, audit.ActionPost, EventReturnPosted, nil,
			map[string]any{"result": ret, "grn_id": g.ID, "reason": in.Reason, "kind": "qc_rejection"}); err != nil {
			return out, err
		}
	}
	return out, record(ctx, tx, SrcGRN, g.ID, audit.ActionApprove, EventGRNQCDecided, g,
		map[string]any{"status": out.GRN.Status, "lines": in.Lines, "return_id": nullUUID(ret.ID)})
}
