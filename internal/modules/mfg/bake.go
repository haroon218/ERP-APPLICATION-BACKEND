package mfg

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Bake plan (bakery, X4, ADR-0053): what to make for a day from the recipes. Each item with a recipe that is sold
// is suggested up to its par (the item's reorder level: what the shelf should hold when the shop opens), less what
// is still fresh on that day, plus the pre-orders to be picked up that day. The plan's ingredients are worked out
// from the recipes, against stock. Baking posts one assembly per line, all in one transaction; each batch takes its
// expiry from the item's shelf life.

// BakePlanLine is one product of the plan.
type BakePlanLine struct {
	ItemID    uuid.UUID   `json:"item_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Par       dec.Decimal `json:"par"`
	Fresh     dec.Decimal `json:"fresh"`     // available in the warehouse and still sellable on the day
	Preorders dec.Decimal `json:"preorders"` // open pre-orders picked up on the day
	Suggested dec.Decimal `json:"suggested"` // max(0, par + preorders − fresh)
	Qty       dec.Decimal `json:"qty"`       // what is planned (the suggestion unless given)
}

// BakeNeed is one ingredient the plan uses.
type BakeNeed struct {
	ItemID uuid.UUID   `json:"item_id"`
	Code   string      `json:"code"`
	Name   string      `json:"name"`
	Uom    string      `json:"uom"`
	Need   dec.Decimal `json:"need"`
	OnHand dec.Decimal `json:"on_hand"`
	Short  dec.Decimal `json:"short"`
}

// BakePlan is a day's plan.
type BakePlan struct {
	Date        string         `json:"date"`
	WarehouseID uuid.UUID      `json:"warehouse_id"`
	Lines       []BakePlanLine `json:"lines"`
	Needs       []BakeNeed     `json:"needs"`
	Short       bool           `json:"short"` // some ingredient is short
}

// BakeQty is a product and the quantity to bake.
type BakeQty struct {
	ItemID uuid.UUID   `json:"item_id"`
	Qty    dec.Decimal `json:"qty"`
}

// BakePlanInput asks for a plan. Without lines the suggestions are planned.
type BakePlanInput struct {
	CompanyID   uuid.UUID `json:"-"`
	Date        string    `json:"date"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Lines       []BakeQty `json:"lines"`
}

// BakeInput bakes the plan's quantities.
type BakeInput struct {
	CompanyID   uuid.UUID `json:"-"`
	Date        string    `json:"date"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Lines       []BakeQty `json:"lines"`
	Notes       string    `json:"notes"`
}

// BakeResult is what was baked: one assembly per product.
type BakeResult struct {
	Date    string       `json:"date"`
	Batches []BakedBatch `json:"batches"`
	Cost    dec.Decimal  `json:"cost"`
}

// BakedBatch is one product baked.
type BakedBatch struct {
	ItemID     uuid.UUID   `json:"item_id"`
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	Qty        dec.Decimal `json:"qty"`
	DocNo      string      `json:"doc_no"`
	LotNo      string      `json:"lot_no"`
	ExpiryDate *string     `json:"expiry_date"`
	Cost       dec.Decimal `json:"cost"`
}

func planDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return dateOrToday(time.Time{}), nil
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return d, apperr.Validation("bad_date", "date must be YYYY-MM-DD")
	}
	return d, nil
}

func bakeWarehouse(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) (uuid.UUID, error) {
	if warehouseID != uuid.Nil {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.warehouses w WHERE w.id = $1 AND w.company_id = $2)`,
			warehouseID, companyID).Scan(&ok)
		if err != nil {
			return uuid.Nil, err
		}
		if !ok {
			return uuid.Nil, apperr.Validation("warehouse_not_found", "warehouse not found")
		}
		return warehouseID, nil
	}
	err := tx.QueryRow(ctx, `SELECT w.id FROM core.warehouses w WHERE w.company_id = $1 AND w.kind = 'normal' ORDER BY w.code, w.id LIMIT 1`, companyID).Scan(&warehouseID)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.Validation("warehouse_required", "choose the warehouse")
	}
	return warehouseID, err
}

// bakeSuggestSQL: $1 company, $2 warehouse, $3 the day.
const bakeSuggestSQL = `
	SELECT i.id, i.code, i.name, coalesce(i.reorder_level, 0),
	       coalesce((SELECT sum(b.qty) FROM inventory.stock_balances b LEFT JOIN inventory.lots l ON l.id = b.lot_id
	                 WHERE b.company_id = $1 AND b.item_id = i.id AND b.warehouse_id = $2 AND b.state = 'available'
	                   AND (l.id IS NULL OR l.expiry_date IS NULL OR l.expiry_date >= $3::date)), 0),
	       coalesce((SELECT sum(pl.qty) FROM sales.preorder_lines pl JOIN sales.preorders p ON p.id = pl.preorder_id
	                 JOIN core.companies c ON c.id = p.company_id
	                 WHERE p.company_id = $1 AND pl.item_id = i.id AND p.status = 'open'
	                   AND (p.pickup_at AT TIME ZONE c.timezone)::date = $3::date), 0)
	FROM inventory.items i
	WHERE i.company_id = $1 AND i.deleted_at IS NULL AND i.is_sold AND i.status = 'active'
	  AND EXISTS (SELECT 1 FROM mfg.boms m WHERE m.item_id = i.id AND m.is_default AND m.is_active AND m.kind IN ('assembly', 'recipe'))
	ORDER BY i.code`

// PlanBake works out a day's plan.
func (s *Service) PlanBake(ctx context.Context, in BakePlanInput) (BakePlan, error) {
	var out BakePlan
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		date, err := planDate(in.Date)
		if err != nil {
			return err
		}
		wh, err := bakeWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		out = BakePlan{Date: date.Format("2006-01-02"), WarehouseID: wh, Lines: []BakePlanLine{}, Needs: []BakeNeed{}}
		rows, err := tx.Query(ctx, bakeSuggestSQL, in.CompanyID, wh, date)
		if err != nil {
			return err
		}
		out.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (BakePlanLine, error) {
			var l BakePlanLine
			err := r.Scan(&l.ItemID, &l.Code, &l.Name, &l.Par, &l.Fresh, &l.Preorders)
			l.Suggested = dec.Qty(l.Par.Add(l.Preorders).Sub(l.Fresh))
			if l.Suggested.IsNegative() {
				l.Suggested = dec.Zero
			}
			l.Qty = l.Suggested
			return l, err
		})
		if err != nil {
			return err
		}
		if len(in.Lines) > 0 {
			given := map[uuid.UUID]dec.Decimal{}
			for i, g := range in.Lines {
				if g.Qty.IsNegative() {
					return apperr.Validation("bad_qty", "line %d: the quantity cannot be negative", i+1)
				}
				given[g.ItemID] = dec.Qty(g.Qty)
			}
			known := map[uuid.UUID]bool{}
			for i := range out.Lines {
				known[out.Lines[i].ItemID] = true
				out.Lines[i].Qty = given[out.Lines[i].ItemID]
			}
			for i, g := range in.Lines {
				if !known[g.ItemID] {
					return apperr.Validation("no_recipe", "line %d: the item has no recipe to bake from", i+1)
				}
			}
		}
		qtys := make([]BakeQty, 0, len(out.Lines))
		for _, l := range out.Lines {
			if l.Qty.IsPositive() {
				qtys = append(qtys, BakeQty{ItemID: l.ItemID, Qty: l.Qty})
			}
		}
		if out.Needs, err = bakeNeeds(ctx, tx, in.CompanyID, wh, date, qtys); err != nil {
			return err
		}
		for _, n := range out.Needs {
			if n.Short.IsPositive() {
				out.Short = true
			}
		}
		return nil
	})
	return out, err
}

// bakeNeeds adds up the ingredients of the recipes (one level) and compares them with what is available.
func bakeNeeds(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, date time.Time, lines []BakeQty) ([]BakeNeed, error) {
	need := map[uuid.UUID]*BakeNeed{}
	for _, l := range lines {
		bom, err := bomOn(ctx, tx, companyID, l.ItemID, date, false)
		if err != nil {
			return nil, err
		}
		ratio := dec.Div(l.Qty, bom.OutputQty)
		for _, bl := range bom.Lines {
			if bl.IsByproduct {
				continue
			}
			q := dec.Qty(bl.Qty.Mul(ratio).Mul(dec.I(100).Add(bl.ScrapPct)).Div(dec.I(100)))
			n := need[bl.ItemID]
			if n == nil {
				n = &BakeNeed{ItemID: bl.ItemID, Code: bl.ItemCode, Name: bl.ItemName, Uom: bl.UomCode}
				need[bl.ItemID] = n
			}
			n.Need = n.Need.Add(q)
		}
	}
	out := make([]BakeNeed, 0, len(need))
	for _, n := range need {
		err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(b.qty), 0), (SELECT u.code FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id WHERE i.id = $2)
			FROM inventory.stock_balances b LEFT JOIN inventory.lots l ON l.id = b.lot_id
			WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.state = 'available'
			  AND (l.id IS NULL OR l.expiry_date IS NULL OR l.expiry_date >= $4::date)`, companyID, n.ItemID, warehouseID, date).Scan(&n.OnHand, &n.Uom)
		if err != nil {
			return nil, err
		}
		n.Need = dec.Qty(n.Need)
		if n.Need.GreaterThan(n.OnHand) {
			n.Short = dec.Qty(n.Need.Sub(n.OnHand))
		}
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, nil
}

// Bake makes every line of the plan in one transaction (all or nothing).
func (s *Service) Bake(ctx context.Context, in BakeInput) (BakeResult, error) {
	var out BakeResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		date, err := planDate(in.Date)
		if err != nil {
			return err
		}
		wh, err := bakeWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		out = BakeResult{Date: date.Format("2006-01-02"), Batches: []BakedBatch{}}
		seen := map[uuid.UUID]bool{}
		for i, l := range in.Lines {
			if !l.Qty.IsPositive() {
				continue
			}
			if seen[l.ItemID] {
				return apperr.Validation("duplicate_line", "line %d: the item is listed twice", i+1)
			}
			seen[l.ItemID] = true
			res, err := assembleTx(ctx, tx, AssembleInput{CompanyID: in.CompanyID, WarehouseID: wh, Date: date, ItemID: l.ItemID, Qty: l.Qty,
				Notes: strings.TrimSpace(in.Notes)}, 0)
			if err != nil {
				if e, ok := err.(*apperr.Error); ok {
					e.Detail = "line " + itoa(i+1) + ": " + e.Detail
				}
				return err
			}
			b := BakedBatch{ItemID: l.ItemID, Qty: l.Qty, DocNo: res.DocNo, Cost: res.OutputCost}
			for _, o := range res.Outputs {
				if o.ItemID == l.ItemID && !o.IsWaste {
					var exp *time.Time
					if err := tx.QueryRow(ctx, `SELECT l.lot_no, l.expiry_date FROM inventory.lots l WHERE l.id = $1`, o.LotID).Scan(&b.LotNo, &exp); err != nil && err != pgx.ErrNoRows {
						return err
					}
					if exp != nil {
						d := exp.Format("2006-01-02")
						b.ExpiryDate = &d
					}
				}
			}
			if err := tx.QueryRow(ctx, `SELECT code, name FROM inventory.items WHERE id = $1`, l.ItemID).Scan(&b.Code, &b.Name); err != nil {
				return err
			}
			out.Batches = append(out.Batches, b)
			out.Cost = out.Cost.Add(res.OutputCost)
		}
		if len(out.Batches) == 0 {
			return apperr.Validation("nothing_to_bake", "give at least one item and quantity to bake")
		}
		return nil
	})
	return out, err
}

func itoa(n int) string {
	return dec.I(int64(n)).String()
}
