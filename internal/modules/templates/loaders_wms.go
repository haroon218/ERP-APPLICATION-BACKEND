package templates

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// loadPickList reads the pick tasks of a wave in walking order (pick sequence, then bin code),
// with the pickers assigned and the sales orders the wave serves. The id is the wave's.
func loadPickList(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	p := PickList{DocType: DocPickList, Title: "Pick List"}
	var companyID, branchID uuid.UUID
	var status, strategy string
	err := tx.QueryRow(ctx, `
		SELECT wv.company_id, w.branch_id, wv.doc_no, coalesce(wv.released_at, wv.created_at), w.name, wv.status, wv.strategy,
		       coalesce((SELECT string_agg(DISTINCT us.full_name, ', ' ORDER BY us.full_name)
		                   FROM wms.tasks t JOIN core.users us ON us.id = t.assigned_to WHERE t.wave_id = wv.id), ''),
		       coalesce((SELECT string_agg(DISTINCT so.doc_no, ', ' ORDER BY so.doc_no)
		                   FROM wms.tasks t JOIN sales.sales_orders so ON so.id = t.source_id WHERE t.wave_id = wv.id), '')
		FROM wms.waves wv
		JOIN core.warehouses w ON w.id = wv.warehouse_id
		WHERE wv.id = $1 AND `+inScope("wv"), id, printScope(ctx)).
		Scan(&companyID, &branchID, &p.WaveNo, &p.Date, &p.Warehouse, &status, &strategy, &p.Picker, &p.Orders)
	if err != nil {
		return p, found(err, "The wave")
	}
	if p.Header, err = docHeader(ctx, tx, companyID, branchID, status); err != nil {
		return p, err
	}
	if strategy != "" {
		p.Notes = "Strategy: " + strategy
	}
	rows, err := tx.Query(ctx, `
		SELECT coalesce(b.code, ''), i.code, i.name, coalesce(lt.lot_no, ''), t.qty, u.code,
		       coalesce(so.doc_no, t.tote, ''), t.status = 'done'
		FROM wms.tasks t
		JOIN inventory.items i ON i.id = t.item_id
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		LEFT JOIN wms.bins b ON b.id = t.from_bin_id
		LEFT JOIN inventory.lots lt ON lt.id = t.lot_id
		LEFT JOIN sales.sales_orders so ON so.id = t.source_id
		WHERE t.wave_id = $1 AND t.task_type = 'pick' AND t.status <> 'cancelled'
		ORDER BY b.pick_sequence NULLS LAST, b.code, i.code, t.lot_id, t.created_at, t.id`, id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		l := PickLine{No: len(p.Lines) + 1}
		if err := rows.Scan(&l.Bin, &l.Code, &l.Item, &l.LotNo, &l.Qty, &l.UOM, &l.Order, &l.Picked); err != nil {
			return p, err
		}
		p.Lines = append(p.Lines, l)
	}
	return p, rows.Err()
}
