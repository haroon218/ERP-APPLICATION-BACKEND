package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// linkIssuedLots records the lot genealogy of an output report of a work order whose materials
// were issued by hand (IssueMaterials). The completion itself has no inputs (it relieves work in
// progress), so without this its output lots would not trace back to the material lots. Each lot
// issued so far is linked to every stock output of the report, with the share of its quantity and
// cost that this report relieves (relief / issued value), split over the outputs by their cost.
func linkIssuedLots(ctx context.Context, tx pgx.Tx, w WorkOrder, res Result, relief dec.Decimal) error {
	if !relief.IsPositive() || !w.WipIssued.IsPositive() {
		return nil
	}
	type issued struct {
		item, lot       uuid.UUID
		qty, qty2, cost dec.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT item_id, lot_id, -sum(qty), -sum(qty2), -sum(value) FROM inventory.stock_moves
		WHERE company_id = $1 AND source_type = $2 AND source_id = $3 AND move_type = 'consume'
		GROUP BY item_id, lot_id ORDER BY item_id, lot_id`, w.CompanyID, WorkOrderSource, w.ID)
	if err != nil {
		return err
	}
	var lots []issued
	for rows.Next() {
		var l issued
		if err := rows.Scan(&l.item, &l.lot, &l.qty, &l.qty2, &l.cost); err != nil {
			rows.Close()
			return err
		}
		if l.qty.IsPositive() {
			lots = append(lots, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	type output struct {
		item, lot uuid.UUID
		cost      dec.Decimal
	}
	var outs []output
	total := dec.Zero
	for _, o := range res.Outputs {
		if o.IsWaste || o.ItemID == uuid.Nil {
			continue
		}
		outs = append(outs, output{o.ItemID, o.LotID, o.Cost})
		total = total.Add(o.Cost)
	}
	if len(lots) == 0 || len(outs) == 0 {
		return nil
	}
	id, _ := tenancy.From(ctx)
	frac := minDec(dec.Div(relief, w.WipIssued), dec.I(1))
	for _, o := range outs {
		share := dec.Div(dec.I(1), dec.I(int64(len(outs))))
		if total.IsPositive() {
			share = dec.Div(o.cost, total)
		}
		f := frac.Mul(share)
		for _, l := range lots {
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.lot_genealogy (id, tenant_id, company_id, parent_lot_id, parent_item_id, child_lot_id, child_item_id, transformation_id, qty, qty2, cost)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				ids.New(), id.TenantID, w.CompanyID, l.lot, l.item, o.lot, o.item, res.ID,
				dec.Qty(l.qty.Mul(f)), dec.Qty(l.qty2.Mul(f)), dec.Money(l.cost.Mul(f))); err != nil {
				return err
			}
		}
	}
	return nil
}

// TraceLot is a lot a work order made, or a material lot it used.
type TraceLot struct {
	ItemID           uuid.UUID   `json:"item_id"`
	ItemName         string      `json:"item_name"`
	LotID            uuid.UUID   `json:"lot_id"` // uuid.Nil for an item without lots
	LotNo            string      `json:"lot_no"`
	Qty              dec.Decimal `json:"qty"`
	Cost             dec.Decimal `json:"cost"`
	TransformationID uuid.UUID   `json:"transformation_id,omitempty"`
	DocNo            string      `json:"doc_no,omitempty"`
	Date             *time.Time  `json:"date,omitempty"`
}

// LotReceipt is how stock came into a lot: bought, brought in as opening stock, made, counted in.
type LotReceipt struct {
	MoveType   string      `json:"move_type"`
	SourceType string      `json:"source_type"`
	SourceID   uuid.UUID   `json:"source_id"`
	Date       time.Time   `json:"date"`
	Qty        dec.Decimal `json:"qty"`
	Value      dec.Decimal `json:"value"`
	PartyID    *uuid.UUID  `json:"party_id"`
	PartyName  string      `json:"party_name"`
}

// TraceMaterial is a material lot that went into the work order (level 1), with where it came
// from (level 2): the lots it was made from, when a transformation made it, and its receipts.
type TraceMaterial struct {
	TraceLot
	MadeFrom []TraceLot   `json:"made_from"`
	Receipts []LotReceipt `json:"receipts"`
}

// WorkOrderTrace is the two-level backward trace of a work order.
type WorkOrderTrace struct {
	WorkOrderID uuid.UUID       `json:"work_order_id"`
	DocNo       string          `json:"doc_no"`
	ItemID      uuid.UUID       `json:"item_id"`
	Status      string          `json:"status"`
	Outputs     []TraceLot      `json:"outputs"`
	Materials   []TraceMaterial `json:"materials"`
}

// traceLimit bounds each list of a trace.
const traceLimit = 500

// TraceWorkOrder returns what a work order made (its output lots), the material lots that went
// into them (level 1) and, for each material lot, the lots it was made from and how it came into
// stock (level 2). Materials of items without lots appear once, with no lot and no sources: all
// their stock is one pool. Only posted (not cancelled) documents count.
func (s *Service) TraceWorkOrder(ctx context.Context, woID uuid.UUID) (WorkOrderTrace, error) {
	var out WorkOrderTrace
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := loadWorkOrder(ctx, tx, woID, false)
		if err != nil {
			return err
		}
		out = WorkOrderTrace{WorkOrderID: w.ID, DocNo: w.DocNo, ItemID: w.ItemID, Status: w.Status, Outputs: []TraceLot{}, Materials: []TraceMaterial{}}

		rows, err := tx.Query(ctx, `
			SELECT o.item_id, i.name, o.lot_id, coalesce(l.lot_no, ''), o.qty, o.cost_total, t.id, t.doc_no, t.doc_date
			FROM mfg.transformations t JOIN mfg.transformation_outputs o ON o.transformation_id = t.id
			JOIN inventory.items i ON i.id = o.item_id LEFT JOIN inventory.lots l ON l.id = o.lot_id
			WHERE t.work_order_id = $1 AND t.company_id = $2 AND t.status = 'posted' AND NOT o.is_waste
			ORDER BY t.doc_date, t.id, o.line_no LIMIT $3`, w.ID, w.CompanyID, traceLimit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var l TraceLot
			var d time.Time
			if err := rows.Scan(&l.ItemID, &l.ItemName, &l.LotID, &l.LotNo, &l.Qty, &l.Cost, &l.TransformationID, &l.DocNo, &d); err != nil {
				rows.Close()
				return err
			}
			l.Date = &d
			out.Outputs = append(out.Outputs, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Level 1: material lots, from the genealogy of the work order's posted documents.
		rows, err = tx.Query(ctx, `
			SELECT g.parent_item_id, i.name, g.parent_lot_id, coalesce(l.lot_no, ''), sum(g.qty), sum(g.cost)
			FROM mfg.transformations t JOIN mfg.lot_genealogy g ON g.transformation_id = t.id
			JOIN inventory.items i ON i.id = g.parent_item_id LEFT JOIN inventory.lots l ON l.id = g.parent_lot_id
			WHERE t.work_order_id = $1 AND t.company_id = $2 AND t.status = 'posted'
			GROUP BY g.parent_item_id, i.name, g.parent_lot_id, l.lot_no
			ORDER BY i.name, l.lot_no NULLS FIRST, g.parent_lot_id LIMIT $3`, w.ID, w.CompanyID, traceLimit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var m TraceMaterial
			if err := rows.Scan(&m.ItemID, &m.ItemName, &m.LotID, &m.LotNo, &m.Qty, &m.Cost); err != nil {
				rows.Close()
				return err
			}
			m.MadeFrom, m.Receipts = []TraceLot{}, []LotReceipt{}
			out.Materials = append(out.Materials, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Level 2: where each material lot came from.
		for i := range out.Materials {
			m := &out.Materials[i]
			if m.LotID == uuid.Nil {
				continue
			}
			if m.MadeFrom, err = madeFrom(ctx, tx, w.CompanyID, m.ItemID, m.LotID); err != nil {
				return err
			}
			if m.Receipts, err = lotReceipts(ctx, tx, w.CompanyID, m.ItemID, m.LotID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// madeFrom lists the lots a lot was made from, one level back, by posted transformations.
func madeFrom(ctx context.Context, tx pgx.Tx, companyID, itemID, lotID uuid.UUID) ([]TraceLot, error) {
	rows, err := tx.Query(ctx, `
		SELECT g.parent_item_id, i.name, g.parent_lot_id, coalesce(l.lot_no, ''), g.qty, g.cost, t.id, t.doc_no, t.doc_date
		FROM mfg.lot_genealogy g JOIN mfg.transformations t ON t.id = g.transformation_id
		JOIN inventory.items i ON i.id = g.parent_item_id LEFT JOIN inventory.lots l ON l.id = g.parent_lot_id
		WHERE g.company_id = $1 AND g.child_item_id = $2 AND g.child_lot_id = $3 AND t.status = 'posted'
		ORDER BY t.doc_date, t.id, i.name LIMIT $4`, companyID, itemID, lotID, traceLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TraceLot{}
	for rows.Next() {
		var l TraceLot
		var d time.Time
		if err := rows.Scan(&l.ItemID, &l.ItemName, &l.LotID, &l.LotNo, &l.Qty, &l.Cost, &l.TransformationID, &l.DocNo, &d); err != nil {
			return nil, err
		}
		l.Date = &d
		out = append(out, l)
	}
	return out, rows.Err()
}

// lotReceipts lists the documents that brought stock into a lot (incoming moves that are not
// transfers or state changes), grouped by document.
func lotReceipts(ctx context.Context, tx pgx.Tx, companyID, itemID, lotID uuid.UUID) ([]LotReceipt, error) {
	rows, err := tx.Query(ctx, `
		SELECT m.move_type, m.source_type, m.source_id, min(m.move_date), sum(m.qty), sum(m.value), m.party_id, coalesce(p.name, '')
		FROM inventory.stock_moves m LEFT JOIN core.parties p ON p.id = m.party_id
		WHERE m.company_id = $1 AND m.item_id = $2 AND m.lot_id = $3 AND m.qty > 0 AND NOT m.pool_neutral
		GROUP BY m.move_type, m.source_type, m.source_id, m.party_id, p.name
		ORDER BY min(m.move_date), m.source_id LIMIT $4`, companyID, itemID, lotID, traceLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LotReceipt{}
	for rows.Next() {
		var r LotReceipt
		if err := rows.Scan(&r.MoveType, &r.SourceType, &r.SourceID, &r.Date, &r.Qty, &r.Value, &r.PartyID, &r.PartyName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
