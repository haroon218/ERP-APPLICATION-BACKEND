package sales

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// ApprovalLine is one item handed to a customer on approval.
type ApprovalLine struct {
	ItemID uuid.UUID   `json:"item_id"`
	Qty    dec.Decimal `json:"qty"`
	UomID  uuid.UUID   `json:"uom_id"`
	Uom    string      `json:"uom"`
	LotID  uuid.UUID   `json:"lot_id"`
	// UnitPrice is the agreed price of one unit if the customer keeps it (default: the item's price).
	UnitPrice *dec.Decimal `json:"unit_price"`
}

// ApprovalInput hands goods to a customer to look at before deciding.
type ApprovalInput struct {
	CompanyID   uuid.UUID      `json:"company_id"`
	CustomerID  uuid.UUID      `json:"customer_id"`
	WarehouseID uuid.UUID      `json:"warehouse_id"`
	Date        time.Time      `json:"-"`
	DocDate     string         `json:"date"`
	ReturnBy    time.Time      `json:"-"`
	ReturnByStr string         `json:"return_by"`
	Lines       []ApprovalLine `json:"lines"`
	Notes       string         `json:"notes"`
}

// ApprovalLineResult is one line of an approval note. Quantities are in the item's base unit and
// UnitPrice is per base unit.
type ApprovalLineResult struct {
	ID          uuid.UUID   `json:"id"`
	ItemID      uuid.UUID   `json:"item_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	Qty         dec.Decimal `json:"qty"`
	QtyKept     dec.Decimal `json:"qty_kept"`
	QtyReturned dec.Decimal `json:"qty_returned"`
	UnitPrice   dec.Decimal `json:"unit_price"`
}

// ApprovalResult is an approval note.
type ApprovalResult struct {
	ID         uuid.UUID            `json:"id"`
	DocNo      string               `json:"doc_no"`
	Status     string               `json:"status"` // issued, partly_closed, closed
	CustomerID uuid.UUID            `json:"customer_id"`
	Lines      []ApprovalLineResult `json:"lines"`
	// Invoice is the credit invoice for what the customer kept (after a settlement with kept goods).
	Invoice *SaleResult `json:"invoice,omitempty"`
}

// IssueApproval moves goods from "available" to "on approval" for a customer. The goods still belong
// to the company: the moves are cost-neutral, nothing is posted to the ledger and nothing is owed.
func (s *Service) IssueApproval(ctx context.Context, in ApprovalInput) (ApprovalResult, error) {
	var out ApprovalResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if in.ReturnBy.IsZero() && in.ReturnByStr != "" {
		if in.ReturnBy, err = parseDate(in.ReturnByStr); err != nil {
			return out, err
		}
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "add at least one item")
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		cust, err := loadCustomer(ctx, tx, in.CompanyID, in.CustomerID)
		if err != nil {
			return err
		}
		branchID, err := checkWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		itemIDs := make([]uuid.UUID, 0, len(in.Lines))
		for _, l := range in.Lines {
			itemIDs = append(itemIDs, l.ItemID)
		}
		items, err := inventory.GetItems(ctx, tx, itemIDs)
		if err != nil {
			return err
		}
		if err := lockPools(ctx, tx, in.CompanyID, itemIDs); err != nil {
			return err
		}
		noteID := ids.New()
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, SrcApprovalNote, "APR")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.approval_notes (id, tenant_id, company_id, branch_id, doc_no, doc_date, customer_id, warehouse_id, return_by, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			noteID, tid, in.CompanyID, nullUUID(branchID), docNo, date, in.CustomerID, in.WarehouseID, nullDate(in.ReturnBy), nullStr(in.Notes), userID(ctx)); err != nil {
			return err
		}
		out = ApprovalResult{ID: noteID, DocNo: docNo, Status: "issued", CustomerID: in.CustomerID}
		lineNo := 0
		for i, l := range in.Lines {
			it, found := items[l.ItemID]
			if !found || it.CompanyID != in.CompanyID {
				return apperr.Validation("item_not_found", "line %d: the item does not exist", i+1)
			}
			if !it.Stocked() {
				return apperr.Validation("not_stocked", "line %d: %s does not hold stock and cannot go on approval", i+1, it.Name)
			}
			if !l.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", i+1)
			}
			uomID, err := resolveUom(ctx, tx, it, l.UomID, l.Uom)
			if err != nil {
				return err
			}
			avg, err := inventory.LotAvg(ctx, tx, it, l.LotID)
			if err != nil {
				return err
			}
			conv, err := inventory.ToBase(ctx, tx, it, avg, l.Qty, uomID)
			if err != nil {
				return err
			}
			var price dec.Decimal
			if l.UnitPrice != nil {
				price = *l.UnitPrice
			} else if price, err = defaultPrice(ctx, tx, it, uomID, conv.Factor, l.Qty, cust.PriceListID, date); err != nil {
				return err
			}
			if price.IsNegative() {
				return apperr.Validation("bad_price", "line %d: the price cannot be negative", i+1)
			}
			basePrice := dec.Cost(dec.Div(price.Mul(l.Qty), conv.Qty)) // per base unit
			allocs := []inventory.LotAlloc{{LotID: l.LotID, Qty: conv.Qty}}
			if l.LotID == uuid.Nil {
				if allocs, err = inventory.AllocateLotsWith(ctx, tx, in.CompanyID, it, in.WarehouseID, inventory.StateAvailable, conv.Qty, inventory.LotPick{AsOf: date}); err != nil {
					return err
				}
			}
			// One note line per lot, so a later settlement knows exactly which lot is with the customer.
			for _, a := range allocs {
				lineNo++
				lineID := ids.New()
				qty2 := dec.Zero
				if it.Dual() {
					lavg, err := inventory.LotAvg(ctx, tx, it, a.LotID)
					if err != nil {
						return err
					}
					qty2 = dec.Qty(a.Qty.Mul(lavg))
				}
				if _, err := inventory.Post(ctx, tx, in.CompanyID, approvalMoves(date, it.ID, a.LotID, in.WarehouseID, in.CustomerID, noteID, lineID,
					inventory.StateAvailable, inventory.StateOnApproval, "approval_out", a.Qty, qty2)); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO sales.approval_note_lines (id, tenant_id, approval_note_id, line_no, item_id, lot_id, qty, qty2, unit_price)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, lineID, tid, noteID, lineNo, it.ID, nullUUID(a.LotID), a.Qty, qty2, basePrice); err != nil {
					return err
				}
				out.Lines = append(out.Lines, ApprovalLineResult{ID: lineID, ItemID: it.ID, LotID: a.LotID, Qty: a.Qty, UnitPrice: basePrice})
			}
		}
		return s.emit(ctx, tx, "sales.approval.issued", map[string]any{"approval_note_id": noteID, "company_id": in.CompanyID, "customer_id": in.CustomerID})
	})
	return out, err
}

// approvalMoves builds the pair of cost-neutral moves that shift stock between two states.
func approvalMoves(date time.Time, itemID, lotID, warehouseID, partyID, noteID, lineID uuid.UUID, from, to, moveType string, qty, qty2 dec.Decimal) []inventory.Move {
	base := inventory.Move{Date: date, ItemID: itemID, LotID: lotID, WarehouseID: warehouseID, SourceType: SrcApprovalNote, SourceID: noteID,
		SourceLineID: lineID, PartyID: partyID, PoolNeutral: true}
	out, in := base, base
	_ = moveType
	out.State, out.Qty, out.Qty2, out.MoveType = from, qty.Neg(), qty2.Neg(), "approval_out"
	in.State, in.Qty, in.Qty2, in.MoveType = to, qty, qty2, "approval_in"
	return []inventory.Move{out, in}
}

// SettleLine says what happened to one approval line: how much the customer kept and how much came
// back (base unit). Anything not mentioned stays with the customer.
type SettleLine struct {
	LineID   uuid.UUID   `json:"line_id"`
	Kept     dec.Decimal `json:"kept"`
	Returned dec.Decimal `json:"returned"`
}

// SettleInput settles an approval note, fully or in part.
type SettleInput struct {
	CompanyID uuid.UUID    `json:"company_id"`
	NoteID    uuid.UUID    `json:"note_id"`
	Date      time.Time    `json:"-"`
	DocDate   string       `json:"date"`
	Lines     []SettleLine `json:"lines"`
	// Payments are taken against the invoice for the kept goods (empty = on credit).
	Payments       []Tender `json:"payments"`
	OverrideCredit bool     `json:"override_credit"`
}

// SettleApproval closes goods on approval: what the customer kept becomes a sale straight from the
// "on approval" stock (Dr AR / Cr Sales, Dr COGS / Cr Inventory); what came back returns to
// "available" with cost-neutral moves.
func (s *Service) SettleApproval(ctx context.Context, in SettleInput) (ApprovalResult, error) {
	var out ApprovalResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "say what was kept and what was returned")
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var docNo, status string
		var customerID, warehouseID uuid.UUID
		var noteDate time.Time
		err := tx.QueryRow(ctx, `SELECT doc_no, doc_date, status, customer_id, warehouse_id FROM sales.approval_notes WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.NoteID, in.CompanyID).
			Scan(&docNo, &noteDate, &status, &customerID, &warehouseID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("approval note")
		}
		if err != nil {
			return err
		}
		if status != "issued" && status != "partly_closed" {
			return apperr.Validation("note_closed", "approval note %s is already %s", docNo, status)
		}
		if date.Before(noteDate) {
			return apperr.Validation("bad_date", "a settlement cannot be dated before the approval note")
		}
		type row struct {
			in                  SettleLine
			itemID, lotID       uuid.UUID
			qty, qty2, kept, rt dec.Decimal
			price               dec.Decimal
		}
		var rws []row
		var lockIDs []uuid.UUID
		seen := map[uuid.UUID]bool{}
		for i, l := range in.Lines {
			if seen[l.LineID] {
				return apperr.Validation("duplicate_line", "line %d is listed twice", i+1)
			}
			seen[l.LineID] = true
			r := row{in: l}
			var lot *uuid.UUID
			err := tx.QueryRow(ctx, `
				SELECT item_id, lot_id, qty, qty2, qty_kept, qty_returned, unit_price FROM sales.approval_note_lines
				WHERE id = $1 AND approval_note_id = $2 FOR UPDATE`, l.LineID, in.NoteID).Scan(&r.itemID, &lot, &r.qty, &r.qty2, &r.kept, &r.rt, &r.price)
			if err == pgx.ErrNoRows {
				return apperr.Validation("line_not_found", "line %d does not belong to approval note %s", i+1, docNo)
			}
			if err != nil {
				return err
			}
			if lot != nil {
				r.lotID = *lot
			}
			if l.Kept.IsNegative() || l.Returned.IsNegative() || !l.Kept.Add(l.Returned).IsPositive() {
				return apperr.Validation("bad_qty", "line %d: give the quantity kept and/or returned", i+1)
			}
			if r.kept.Add(r.rt).Add(l.Kept).Add(l.Returned).GreaterThan(r.qty) {
				return apperr.Validation("over_settle", "line %d: only %s is still with the customer", i+1, r.qty.Sub(r.kept).Sub(r.rt).String())
			}
			rws = append(rws, r)
			lockIDs = append(lockIDs, r.itemID)
		}
		if err := lockPools(ctx, tx, in.CompanyID, lockIDs); err != nil {
			return err
		}

		// Returned goods go back to available.
		for _, r := range rws {
			if !r.in.Returned.IsPositive() {
				continue
			}
			qty2 := dec.Zero
			if r.qty.IsPositive() {
				qty2 = dec.Qty(r.qty2.Mul(r.in.Returned).Div(r.qty))
			}
			if _, err := inventory.Post(ctx, tx, in.CompanyID, approvalMoves(date, r.itemID, r.lotID, warehouseID, customerID, in.NoteID, r.in.LineID,
				inventory.StateOnApproval, inventory.StateAvailable, "approval_in", r.in.Returned, qty2)); err != nil {
				return err
			}
		}
		// Kept goods are sold from the on-approval stock.
		sale := SaleInput{CompanyID: in.CompanyID, Kind: "invoice", CustomerID: customerID, WarehouseID: warehouseID, Date: date,
			Payments: in.Payments, OverrideCredit: in.OverrideCredit, approvalNoteID: in.NoteID, Notes: "Kept from approval note " + docNo}
		for _, r := range rws {
			if !r.in.Kept.IsPositive() {
				continue
			}
			price := r.price
			sale.Lines = append(sale.Lines, SaleLine{ItemID: r.itemID, Qty: r.in.Kept, LotID: r.lotID, UnitPrice: &price, FromState: inventory.StateOnApproval, trustedPrice: true})
		}
		if len(sale.Lines) > 0 {
			res, err := s.CreateSaleTx(ctx, tx, sale)
			if err != nil {
				return err
			}
			out.Invoice = &res
		}
		for _, r := range rws {
			if _, err := tx.Exec(ctx, `UPDATE sales.approval_note_lines SET qty_kept = qty_kept + $2, qty_returned = qty_returned + $3 WHERE id = $1`,
				r.in.LineID, r.in.Kept, r.in.Returned); err != nil {
				return err
			}
		}
		var open dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(qty - qty_kept - qty_returned), 0) FROM sales.approval_note_lines WHERE approval_note_id = $1`, in.NoteID).Scan(&open); err != nil {
			return err
		}
		newStatus := "partly_closed"
		if open.IsZero() {
			newStatus = "closed"
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.approval_notes SET status = $2, updated_at = now(), version = version + 1 WHERE id = $1`, in.NoteID, newStatus); err != nil {
			return err
		}
		note, err := getApprovalTx(ctx, tx, in.NoteID)
		if err != nil {
			return err
		}
		note.Invoice = out.Invoice
		out = note
		return s.emit(ctx, tx, "sales.approval.settled", map[string]any{"approval_note_id": in.NoteID, "company_id": in.CompanyID, "status": newStatus})
	})
	return out, err
}

func getApprovalTx(ctx context.Context, tx pgx.Tx, noteID uuid.UUID) (ApprovalResult, error) {
	var out ApprovalResult
	err := tx.QueryRow(ctx, `SELECT id, doc_no, status, customer_id FROM sales.approval_notes WHERE id = $1`, noteID).Scan(&out.ID, &out.DocNo, &out.Status, &out.CustomerID)
	if err == pgx.ErrNoRows {
		return out, apperr.NotFound("approval note")
	}
	if err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, `
		SELECT id, item_id, coalesce(lot_id, `+zeroUUID+`), qty, qty_kept, qty_returned, unit_price
		FROM sales.approval_note_lines WHERE approval_note_id = $1 ORDER BY line_no`, noteID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var l ApprovalLineResult
		if err := rows.Scan(&l.ID, &l.ItemID, &l.LotID, &l.Qty, &l.QtyKept, &l.QtyReturned, &l.UnitPrice); err != nil {
			return out, err
		}
		out.Lines = append(out.Lines, l)
	}
	return out, rows.Err()
}

// GetApproval returns an approval note with its lines.
func (s *Service) GetApproval(ctx context.Context, noteID uuid.UUID) (ApprovalResult, error) {
	var out ApprovalResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getApprovalTx(ctx, tx, noteID)
		return err
	})
	return out, err
}

// OnApprovalRow is goods still with a customer on approval.
type OnApprovalRow struct {
	NoteID       uuid.UUID   `json:"approval_note_id"`
	DocNo        string      `json:"doc_no"`
	DocDate      time.Time   `json:"doc_date"`
	ReturnBy     *time.Time  `json:"return_by"`
	CustomerID   uuid.UUID   `json:"customer_id"`
	CustomerName string      `json:"customer_name"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemName     string      `json:"item_name"`
	Qty          dec.Decimal `json:"qty"`
	SaleValue    dec.Decimal `json:"sale_value"` // at the agreed price
}

// ItemsOnApproval is the "Items on approval" report: what is still out, with whom, at sale price.
// customerID is optional.
func (s *Service) ItemsOnApproval(ctx context.Context, companyID, customerID uuid.UUID) ([]OnApprovalRow, error) {
	companyID = s.company(ctx, companyID)
	var out []OnApprovalRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT n.id, n.doc_no, n.doc_date, n.return_by, n.customer_id, p.name, l.item_id, i.name,
				sum(l.qty - l.qty_kept - l.qty_returned), sum(round((l.qty - l.qty_kept - l.qty_returned) * l.unit_price, 2))
			FROM sales.approval_notes n
			JOIN sales.approval_note_lines l ON l.approval_note_id = n.id
			JOIN core.parties p ON p.id = n.customer_id
			JOIN inventory.items i ON i.id = l.item_id
			WHERE n.company_id = $1 AND n.status IN ('issued', 'partly_closed') AND l.qty > l.qty_kept + l.qty_returned
			  AND ($2::uuid IS NULL OR n.customer_id = $2)
			GROUP BY n.id, n.doc_no, n.doc_date, n.return_by, n.customer_id, p.name, l.item_id, i.name
			ORDER BY p.name, n.doc_date, n.doc_no, i.name`, companyID, nullUUID(customerID))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r OnApprovalRow
			if err := rows.Scan(&r.NoteID, &r.DocNo, &r.DocDate, &r.ReturnBy, &r.CustomerID, &r.CustomerName, &r.ItemID, &r.ItemName, &r.Qty, &r.SaleValue); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
