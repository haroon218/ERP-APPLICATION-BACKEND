package mfg

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// CancelInput cancels a posted transformation.
type CancelInput struct {
	ID     uuid.UUID `json:"-"`
	Date   time.Time `json:"date"` // date of the reversal; today when empty
	Reason string    `json:"reason"`
}

// Kinds that can be cancelled on their own. Production output and subcontract receipts also change
// their work order or subcontract order, so they are corrected there.
var cancellable = map[string]bool{KindAssemble: true, KindDisassemble: true, KindBreakBulk: true, KindMix: true, KindRepack: true}

type docLine struct {
	rowID, item, lot uuid.UUID
	qty, qty2, cost  dec.Decimal
}

// poolKey names a cost pool: the item, and the lot when the item is costed by lot.
type poolKey struct{ item, lot uuid.UUID }

type poolState struct{ qty, value dec.Decimal }

// CancelTransformation reverses a posted assembly, unpack, break bulk, mix or repack in one
// transaction: its outputs leave stock and its inputs come back at the costs stored on the document,
// and the journal is reversed. It is refused with insufficient_stock when any output has already been
// used or sold.
//
// When an output's cost pool holds less value than the output was made at (its stock was mixed with
// cheaper units and some were sold), the pool gives what it has, never going negative, and the
// difference is booked to Production Variance so stock and the ledger stay equal.
func (s *Service) CancelTransformation(ctx context.Context, in CancelInput) (TransformationDoc, error) {
	var out TransformationDoc
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var companyID, warehouseID uuid.UUID
		var kind, status, docNo string
		var journalID *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT company_id, warehouse_id, kind, status, doc_no, journal_id FROM mfg.transformations WHERE id = $1 FOR UPDATE`, in.ID).
			Scan(&companyID, &warehouseID, &kind, &status, &docNo, &journalID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("transformation")
		}
		if err != nil {
			return err
		}
		if status != "posted" {
			return apperr.Conflict("wrong_state", "%s is %s: it cannot be cancelled again", docNo, status)
		}
		if !cancellable[kind] {
			return apperr.Conflict("cancel_not_supported", "%s is %s output: correct it from its order instead", docNo, kindLabel[kind])
		}
		before, err := loadTransformation(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		date := dateOrToday(in.Date)

		outs, err := docLines(ctx, tx, `SELECT id, item_id, lot_id, qty, qty2, cost_total FROM mfg.transformation_outputs
			WHERE transformation_id = $1 AND NOT is_waste ORDER BY line_no`, in.ID)
		if err != nil {
			return err
		}
		ins, err := docLines(ctx, tx, `SELECT id, item_id, lot_id, qty, qty2, cost_total FROM mfg.transformation_inputs
			WHERE transformation_id = $1 ORDER BY line_no`, in.ID)
		if err != nil {
			return err
		}
		itemIDs := make([]uuid.UUID, 0, len(outs)+len(ins))
		for _, l := range append(append([]docLine{}, outs...), ins...) {
			itemIDs = append(itemIDs, l.item)
		}
		items, err := inventory.GetItems(ctx, tx, itemIDs)
		if err != nil {
			return err
		}

		// 1. Lock the cost pools in the order inventory.Post uses, so concurrent postings cannot deadlock.
		key := func(l docLine) poolKey {
			if items[l.item].CostByLot {
				return poolKey{l.item, l.lot}
			}
			return poolKey{l.item, uuid.Nil}
		}
		keySet := map[poolKey]bool{}
		for _, l := range outs {
			keySet[key(l)] = true
		}
		for _, l := range ins {
			keySet[key(l)] = true
		}
		keys := make([]poolKey, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(a, b int) bool {
			if keys[a].item != keys[b].item {
				return keys[a].item.String() < keys[b].item.String()
			}
			return keys[a].lot.String() < keys[b].lot.String()
		})
		pools := make(map[poolKey]*poolState, len(keys))
		for _, k := range keys {
			p := &poolState{}
			err := tx.QueryRow(ctx, `SELECT qty, value FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 FOR UPDATE`,
				companyID, k.item, k.lot).Scan(&p.qty, &p.value)
			if err != nil && err != pgx.ErrNoRows {
				return err
			}
			pools[k] = p
		}

		// 2. The outputs must still be where they were made. The pool locks serialise every writer of
		// these items, so the balances cannot change under us.
		type balKey struct{ item, lot uuid.UUID }
		need := map[balKey]dec.Decimal{}
		var order []balKey
		for _, l := range outs {
			k := balKey{l.item, l.lot}
			if _, seen := need[k]; !seen {
				order = append(order, k)
			}
			need[k] = need[k].Add(l.qty)
		}
		for _, k := range order {
			var have dec.Decimal
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances
				WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = $6`,
				companyID, k.item, k.lot, warehouseID, uuid.Nil, inventory.StateAvailable).Scan(&have); err != nil {
				return err
			}
			if have.LessThan(need[k]) {
				it := items[k.item]
				return &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock",
					Detail: fmt.Sprintf("%s: %s %s of the %s %s made are still in stock; the rest has been used or sold, so %s cannot be cancelled",
						it.Name, have.String(), it.BaseUomCode, need[k].String(), it.BaseUomCode, docNo)}
			}
		}

		// 3. Reversal moves at the stored costs: outputs out, inputs back.
		moves := make([]inventory.Move, 0, len(outs)+len(ins))
		outStored, outTaken := dec.Zero, dec.Zero
		for _, l := range outs {
			p := pools[key(l)]
			v := l.cost
			if !l.qty.LessThan(p.qty) || v.GreaterThan(p.value) {
				v = p.value // the last units take whatever value is left (ADR-0005), never more
			}
			if v.IsNegative() {
				v = dec.Zero
			}
			p.qty, p.value = p.qty.Sub(l.qty), p.value.Sub(v)
			outStored, outTaken = outStored.Add(l.cost), outTaken.Add(v)
			val := v
			moves = append(moves, inventory.Move{Date: date, ItemID: l.item, LotID: l.lot, WarehouseID: warehouseID, Qty: l.qty.Neg(), Qty2: l.qty2.Neg(),
				Value: &val, MoveType: "produce", SourceType: SourceType, SourceID: in.ID, SourceLineID: l.rowID})
		}
		for _, l := range ins {
			p := pools[key(l)]
			p.qty, p.value = p.qty.Add(l.qty), p.value.Add(l.cost)
			val := l.cost
			moves = append(moves, inventory.Move{Date: date, ItemID: l.item, LotID: l.lot, WarehouseID: warehouseID, Qty: l.qty, Qty2: l.qty2,
				Value: &val, MoveType: "consume", SourceType: SourceType, SourceID: in.ID, SourceLineID: l.rowID})
		}
		if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
			return err
		}
		for _, l := range append(append([]docLine{}, outs...), ins...) {
			if items[l.item].Dual() {
				if err := refreshLotAvg(ctx, tx, l.lot); err != nil {
					return err
				}
			}
		}

		// 4. Reversing journal: every line of the original with debit and credit swapped, plus the
		// difference when a pool could not give back the full stored cost.
		var lines []acct.Line
		if journalID != nil {
			rows, err := tx.Query(ctx, `
				SELECT account_id, debit, credit, coalesce(party_id, '00000000-0000-0000-0000-000000000000'::uuid),
					coalesce(item_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(memo, '')
				FROM acct.journal_lines WHERE journal_id = $1 ORDER BY line_no`, *journalID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var l acct.Line
				var debit, credit dec.Decimal
				if err := rows.Scan(&l.AccountID, &debit, &credit, &l.PartyID, &l.ItemID, &l.Memo); err != nil {
					rows.Close()
					return err
				}
				l.Debit, l.Credit = credit, debit
				lines = append(lines, l)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		if diff := outStored.Sub(outTaken); !diff.IsZero() {
			lines = append(lines, acct.Dr(acct.RoleInventory, diff).WithMemo("Cost left in stock by the cancelled document"),
				acct.Cr(roleProductionVariance, diff))
		}
		var reversalID uuid.UUID
		if len(lines) > 0 {
			j := acct.Journal{CompanyID: companyID, Date: date, Kind: "reversal", SourceType: SourceType, SourceID: in.ID, Memo: "Cancel " + docNo, Lines: lines}
			if journalID != nil {
				j.Reverses = *journalID
			}
			if reversalID, err = acct.Post(ctx, tx, j); err != nil {
				return err
			}
		}

		// 5. A charge owed to a vendor comes off the vendor's ledger and open bill.
		rows, err := tx.Query(ctx, `SELECT amount, party_id FROM mfg.transformation_charges
			WHERE transformation_id = $1 AND credit_role = 'ap' AND party_id IS NOT NULL ORDER BY line_no`, in.ID)
		if err != nil {
			return err
		}
		type apCharge struct {
			amount dec.Decimal
			party  uuid.UUID
		}
		var apCharges []apCharge
		for rows.Next() {
			var c apCharge
			if err := rows.Scan(&c.amount, &c.party); err != nil {
				rows.Close()
				return err
			}
			apCharges = append(apCharges, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range apCharges {
			var openID uuid.UUID
			err := tx.QueryRow(ctx, `
				SELECT id FROM acct.open_items WHERE company_id = $1 AND source_type = $2 AND source_id = $3 AND party_id = $4 AND side = 'ap'
				  AND open_amount >= $5 ORDER BY created_at, id LIMIT 1 FOR UPDATE`, companyID, SourceType, in.ID, c.party, c.amount).Scan(&openID)
			if err == pgx.ErrNoRows {
				return apperr.Conflict("charge_settled", "the charge owed to the vendor on %s has already been paid: reverse the payment first", docNo)
			}
			if err != nil {
				return err
			}
			if err := acct.ReduceOpenItem(ctx, tx, openID, c.amount); err != nil {
				return err
			}
			if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: companyID, PartyID: c.party, Side: acct.SideAP, Date: date,
				SourceType: SourceType, SourceID: in.ID, DocNo: docNo, Description: "Cancel " + docNo, Debit: c.amount, JournalID: reversalID}); err != nil {
				return err
			}
		}

		// 6. The document is kept, marked cancelled.
		if _, err := tx.Exec(ctx, `
			UPDATE mfg.transformations SET status = 'cancelled', cancelled_at = now(), cancelled_by = $2, cancel_reason = $3, reversal_journal_id = $4,
				updated_at = now(), updated_by = $2, version = version + 1
			WHERE id = $1`, in.ID, nullUUID(id.UserID), nullStr(in.Reason), nullUUID(reversalID)); err != nil {
			return err
		}
		if out, err = loadTransformation(ctx, tx, in.ID); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.transformation", in.ID, audit.ActionCancel, before, out, "mfg.transformation.cancelled")
	})
	return out, err
}

func docLines(ctx context.Context, tx pgx.Tx, q string, id uuid.UUID) ([]docLine, error) {
	rows, err := tx.Query(ctx, q, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []docLine
	for rows.Next() {
		var l docLine
		if err := rows.Scan(&l.rowID, &l.item, &l.lot, &l.qty, &l.qty2, &l.cost); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
