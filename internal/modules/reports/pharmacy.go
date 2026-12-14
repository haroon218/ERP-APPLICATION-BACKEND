package reports

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Pharmacy reports (X5, ADR-0048): the controlled-drug register, every movement of a controlled medicine with
// its running balance and, for sales, the patient, doctor and prescription number.

// ControlledRow is one movement of a controlled medicine.
type ControlledRow struct {
	Date     time.Time   `json:"date"`
	Code     string      `json:"code"`
	Item     string      `json:"item"`
	Batch    string      `json:"batch"`
	Movement string      `json:"movement"`
	DocNo    string      `json:"doc_no"`
	In       dec.Decimal `json:"qty_in"`
	Out      dec.Decimal `json:"qty_out"`
	Balance  dec.Decimal `json:"balance"`
	Party    string      `json:"party"`
	Patient  string      `json:"patient"`
	Doctor   string      `json:"doctor"`
	RxNo     string      `json:"rx_no"`
}

// ControlledFilter selects the register.
type ControlledFilter struct {
	CompanyID uuid.UUID
	Range     Range
	ItemID    uuid.UUID
}

const controlledSQL = `
	WITH ctl AS (
	  SELECT item_id FROM inventory.item_pharma WHERE company_id = $1 AND schedule = 'controlled' AND ($4::uuid IS NULL OR item_id = $4)
	), opening AS (
	  SELECT m.item_id, sum(m.qty) AS q FROM inventory.stock_moves m JOIN ctl USING (item_id)
	  WHERE m.company_id = $1 AND m.move_date < $2 AND m.move_type NOT IN ('revalue','bin_move','state_change')
	    AND ($5::uuid[] IS NULL OR m.warehouse_id = ANY($5))
	  GROUP BY 1
	)
	SELECT m.move_date, i.code, i.name, coalesce(l.lot_no, ''), m.move_type, coalesce(si.doc_no, vb.doc_no, gr.doc_no, pr.doc_no, ''), m.qty,
	       coalesce(o.q, 0) + sum(m.qty) OVER (PARTITION BY m.item_id ORDER BY m.move_date, m.seq),
	       coalesce(pa.name, ''), coalesce(rx.patient_name, ''), coalesce(rx.doctor_name, ''), coalesce(rx.rx_no, '')
	FROM inventory.stock_moves m
	JOIN ctl USING (item_id)
	JOIN inventory.items i ON i.id = m.item_id
	LEFT JOIN inventory.lots l ON l.id = m.lot_id
	LEFT JOIN opening o ON o.item_id = m.item_id
	LEFT JOIN sales.invoices si ON si.id = m.source_id AND si.doc_date = m.move_date AND m.source_type = 'sales.invoice'
	LEFT JOIN purchase.vendor_bills vb ON vb.id = m.source_id AND m.source_type = 'purchase.vendor_bill'
	LEFT JOIN purchase.grns gr ON gr.id = m.source_id AND m.source_type = 'purchase.grn'
	LEFT JOIN purchase.purchase_returns pr ON pr.id = m.source_id AND m.source_type = 'purchase.purchase_return'
	LEFT JOIN sales.prescriptions rx ON rx.invoice_id = m.source_id
	LEFT JOIN core.parties pa ON pa.id = m.party_id
	WHERE m.company_id = $1 AND m.move_date >= $2 AND m.move_date <= $3 AND m.move_type NOT IN ('revalue','bin_move','state_change')
	  AND ($5::uuid[] IS NULL OR m.warehouse_id = ANY($5))
	ORDER BY i.name, m.item_id, m.move_date, m.seq`

// ControlledRegister lists the movements of controlled medicines in the period, by item, with the balance after each.
func (s *Service) ControlledRegister(ctx context.Context, f ControlledFilter) ([]ControlledRow, any, error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return nil, nil, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return nil, nil, err
	}
	out := []ControlledRow{}
	var in, outQty dec.Decimal
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, controlledSQL, co, rg.From, rg.To, nullUUID(f.ItemID), scopeWarehouses(ctx))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ControlledRow, error) {
			var x ControlledRow
			var qty dec.Decimal
			err := r.Scan(&x.Date, &x.Code, &x.Item, &x.Batch, &x.Movement, &x.DocNo, &qty, &x.Balance, &x.Party, &x.Patient, &x.Doctor, &x.RxNo)
			if qty.IsNegative() {
				x.Out = qty.Neg()
			} else {
				x.In = qty
			}
			return x, err
		})
		return err
	})
	for _, x := range out {
		in, outQty = in.Add(x.In), outQty.Add(x.Out)
	}
	return out, map[string]any{"qty_in": in, "qty_out": outQty, "movements": len(out)}, err
}

func init() {
	wrap(listReport{ID: "pharmacy.controlled_register", Title: "Controlled-drug register", Permission: PermInventory,
		Header: []string{"Date", "Code", "Medicine", "Batch", "Movement", "Doc", "In", "Out", "Balance", "Party", "Patient", "Doctor", "Rx no."}},
		func(ctx context.Context, s *Service, p Params) ([]ControlledRow, any, error) {
			var f ControlledFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return nil, nil, err
			}
			if f.ItemID, err = p.uuid("item_id"); err != nil {
				return nil, nil, err
			}
			return s.ControlledRegister(ctx, f)
		},
		func(x ControlledRow) []string {
			return []string{x.Date.Format(time.DateOnly), x.Code, x.Item, x.Batch, strings.ReplaceAll(x.Movement, "_", " "), x.DocNo,
				ds(x.In), ds(x.Out), ds(x.Balance), x.Party, x.Patient, x.Doctor, x.RxNo}
		})
}
