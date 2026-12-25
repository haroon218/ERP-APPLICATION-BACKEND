package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
)

var hundred = dec.I(100)

// itemAvgCost is the current average unit cost of an item across all its cost pools, falling back
// to the last purchase cost when there is no stock.
func itemAvgCost(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID) (dec.Decimal, error) {
	var qty, value, last dec.Decimal
	if err := tx.QueryRow(ctx, `
		SELECT coalesce((SELECT sum(qty) FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2), 0),
		       coalesce((SELECT sum(value) FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2), 0),
		       i.last_cost
		FROM inventory.items i WHERE i.id = $2`, companyID, itemID).Scan(&qty, &value, &last); err != nil {
		return dec.Zero, err
	}
	if qty.IsPositive() {
		return dec.Cost(dec.Div(value, qty)), nil
	}
	// A dish made to order has no stock: it costs what its ingredients cost today.
	comps, ok, err := ComboComponents(ctx, tx, itemID)
	if err != nil {
		return dec.Zero, err
	}
	if ok {
		sum := dec.Zero
		for _, c := range comps {
			unit, err := itemAvgCost(ctx, tx, companyID, c.ItemID)
			if err != nil {
				return dec.Zero, err
			}
			sum = sum.Add(c.Qty.Mul(unit))
		}
		return dec.Cost(sum), nil
	}
	return last, nil
}

// CostingLine is one component on a costing card, per unit of product.
type CostingLine struct {
	ItemID      uuid.UUID   `json:"item_id"`
	Name        string      `json:"name"`
	Qty         dec.Decimal `json:"qty"` // as written on the recipe
	Uom         string      `json:"uom"`
	BaseQty     dec.Decimal `json:"base_qty"` // in the component's base unit, including scrap
	UnitCost    dec.Decimal `json:"unit_cost"`
	Cost        dec.Decimal `json:"cost"`
	WeightG     dec.Decimal `json:"weight_g"`
	IsPacking   bool        `json:"is_packing"`
	InNetWeight bool        `json:"count_in_net_weight"`
}

// CostingCard shows what one unit of a product costs at current component costs, its net weight,
// its cost per kg, and the margin at the selling price per unit and per kg.
type CostingCard struct {
	ItemID          uuid.UUID     `json:"item_id"`
	Name            string        `json:"name"`
	BomID           uuid.UUID     `json:"bom_id"`
	Lines           []CostingLine `json:"lines"`
	Charges         []BomCharge   `json:"charges"`
	MaterialCost    dec.Decimal   `json:"material_cost"`
	ChargeCost      dec.Decimal   `json:"charge_cost"`
	UnitCost        dec.Decimal   `json:"unit_cost"`
	NetWeightG      dec.Decimal   `json:"net_weight_g"`
	CostPerKg       dec.Decimal   `json:"cost_per_kg"`
	SalePrice       dec.Decimal   `json:"sale_price"`
	Margin          dec.Decimal   `json:"margin"`
	MarginPct       dec.Decimal   `json:"margin_pct"`
	SalePricePerKg  dec.Decimal   `json:"sale_price_per_kg"`
	MarginPerKg     dec.Decimal   `json:"margin_per_kg"`
	MarginPctPerKg  dec.Decimal   `json:"margin_pct_per_kg"`
	CurrentAvgCost  dec.Decimal   `json:"current_avg_cost"` // of the stock on hand
	QtyOnHand       dec.Decimal   `json:"qty_on_hand"`
	ValueOnHand     dec.Decimal   `json:"value_on_hand"`
	OutputQtyRecipe dec.Decimal   `json:"recipe_output_qty"`
}

// CostingCard builds the costing card of a product from its default recipe.
func (s *Service) CostingCard(ctx context.Context, companyID, itemID uuid.UUID) (CostingCard, error) {
	var card CostingCard
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		item, err := inventory.GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		bom, err := defaultBom(ctx, tx, companyID, itemID)
		if err != nil {
			return err
		}
		card = CostingCard{ItemID: itemID, Name: item.Name, BomID: bom.ID, Charges: bom.Charges, SalePrice: item.SalePrice, OutputQtyRecipe: bom.OutputQty}
		uoms := uomCache{}
		weightKg := dec.Zero
		for _, l := range bom.Lines {
			comp, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return err
			}
			conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, l.Qty, l.UomID)
			if err != nil {
				return err
			}
			scrap := hundred.Add(l.ScrapPct).Div(hundred)
			base := dec.Qty(dec.Div(conv.Qty.Mul(scrap), bom.OutputQty))
			unit, err := itemAvgCost(ctx, tx, companyID, l.ItemID)
			if err != nil {
				return err
			}
			cl := CostingLine{ItemID: l.ItemID, Name: comp.Name, Qty: l.Qty, Uom: l.UomCode, BaseQty: base, UnitCost: unit,
				Cost: dec.Money(base.Mul(unit)), IsPacking: l.IsPacking, InNetWeight: l.InNetWeight}
			// Net weight counts what ends up in the product: scrap is left out.
			w, err := uoms.weightKg(ctx, tx, comp, dec.Div(conv.Qty, bom.OutputQty), dec.Div(conv.Qty2, bom.OutputQty))
			if err != nil {
				return err
			}
			cl.WeightG = dec.Qty(w.Mul(dec.I(1000)))
			if l.InNetWeight {
				weightKg = weightKg.Add(w)
			}
			card.MaterialCost = card.MaterialCost.Add(cl.Cost)
			card.Lines = append(card.Lines, cl)
		}
		for _, c := range bom.Charges {
			card.ChargeCost = card.ChargeCost.Add(c.AmountPerUnit)
		}
		card.UnitCost = card.MaterialCost.Add(card.ChargeCost)
		card.NetWeightG = dec.Qty(weightKg.Mul(dec.I(1000)))
		if weightKg.IsPositive() {
			card.CostPerKg = dec.Money(dec.Div(card.UnitCost, weightKg))
		}
		if card.SalePrice.IsPositive() {
			card.Margin = card.SalePrice.Sub(card.UnitCost)
			card.MarginPct = dec.Div(card.Margin, card.SalePrice).Mul(hundred).Round(2)
		}
		// A price per kg comes from a weight unit set up on the item (1 kg = N sets, priced per kg).
		var price *dec.Decimal
		var factor dec.Decimal
		err = tx.QueryRow(ctx, `
			SELECT iu.sale_price, u.factor_to_ref FROM inventory.item_uoms iu
			JOIN inventory.uoms u ON u.id = iu.uom_id JOIN inventory.uom_categories c ON c.id = u.category_id
			WHERE iu.item_id = $1 AND c.code = 'weight' AND iu.sale_price IS NOT NULL ORDER BY u.factor_to_ref DESC LIMIT 1`, itemID).Scan(&price, &factor)
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
		if err == nil && price != nil && factor.IsPositive() {
			card.SalePricePerKg = dec.Money(dec.Div(*price, factor))
			if card.CostPerKg.IsPositive() && card.SalePricePerKg.IsPositive() {
				card.MarginPerKg = card.SalePricePerKg.Sub(card.CostPerKg)
				card.MarginPctPerKg = dec.Div(card.MarginPerKg, card.SalePricePerKg).Mul(hundred).Round(2)
			}
		}
		if item.Stocked() {
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(qty), 0), coalesce(sum(value), 0) FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2`,
				companyID, itemID).Scan(&card.QtyOnHand, &card.ValueOnHand); err != nil {
				return err
			}
			if card.QtyOnHand.IsPositive() {
				card.CurrentAvgCost = dec.Cost(dec.Div(card.ValueOnHand, card.QtyOnHand))
			}
		}
		return nil
	})
	return card, err
}

// CostSource is one origin of the cost of a finished lot: a bulk lot bought from a vendor, a
// component without lots, or charges added on the way.
type CostSource struct {
	Kind       string      `json:"kind"` // material or charge
	ItemID     uuid.UUID   `json:"item_id"`
	ItemName   string      `json:"item_name"`
	LotID      uuid.UUID   `json:"lot_id"`
	LotNo      string      `json:"lot_no"`
	VendorID   uuid.UUID   `json:"vendor_id"`
	VendorName string      `json:"vendor_name"`
	Qty        dec.Decimal `json:"qty"` // in the source item's base unit
	Cost       dec.Decimal `json:"cost"`
}

// CostBreakdown answers "what went into this set or packet": the sources always add up to TotalCost.
type CostBreakdown struct {
	ItemID    uuid.UUID    `json:"item_id"`
	LotID     uuid.UUID    `json:"lot_id"`
	Qty       dec.Decimal  `json:"qty"`
	UnitCost  dec.Decimal  `json:"unit_cost"`
	TotalCost dec.Decimal  `json:"total_cost"`
	Sources   []CostSource `json:"sources"`
}

type srcKey struct {
	kind      string
	item, lot uuid.UUID
}

type breakdown struct {
	ctx     context.Context
	tx      pgx.Tx
	company uuid.UUID
	order   []srcKey
	sums    map[srcKey]*CostSource
}

func (b *breakdown) add(kind string, item, lot uuid.UUID, qty, cost dec.Decimal) {
	k := srcKey{kind, item, lot}
	s, ok := b.sums[k]
	if !ok {
		s = &CostSource{Kind: kind, ItemID: item, LotID: lot}
		b.sums[k] = s
		b.order = append(b.order, k)
	}
	s.Qty, s.Cost = s.Qty.Add(qty), s.Cost.Add(cost)
}

// explode follows the genealogy of (item, lot) upwards and spreads cost over what it was made from.
// Unpack documents are skipped: they only return components to where they came from.
func (b *breakdown) explode(item, lot uuid.UUID, qty, cost dec.Decimal, path map[srcKey]bool, depth int) error {
	self := srcKey{"", item, lot}
	type edge struct {
		item, lot uuid.UUID
		qty, cost dec.Decimal
	}
	var edges []edge
	produced, producedQty := dec.Zero, dec.Zero
	if depth < 20 && !path[self] {
		rows, err := b.tx.Query(b.ctx, `
			SELECT g.parent_item_id, g.parent_lot_id, sum(g.qty), sum(g.cost)
			FROM mfg.lot_genealogy g JOIN mfg.transformations t ON t.id = g.transformation_id
			WHERE g.company_id = $1 AND g.child_item_id = $2 AND g.child_lot_id = $3 AND t.status = 'posted' AND t.kind <> 'disassemble'
			  AND NOT (g.parent_item_id = g.child_item_id AND g.parent_lot_id = g.child_lot_id)
			GROUP BY g.parent_item_id, g.parent_lot_id ORDER BY min(g.created_at), g.parent_item_id`, b.company, item, lot)
		if err != nil {
			return err
		}
		for rows.Next() {
			var e edge
			if err := rows.Scan(&e.item, &e.lot, &e.qty, &e.cost); err != nil {
				rows.Close()
				return err
			}
			edges = append(edges, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(edges) > 0 {
			if err := b.tx.QueryRow(b.ctx, `
				SELECT coalesce(sum(o.cost_total), 0), coalesce(sum(o.qty), 0)
				FROM mfg.transformation_outputs o JOIN mfg.transformations t ON t.id = o.transformation_id
				WHERE t.company_id = $1 AND o.item_id = $2 AND o.lot_id = $3 AND NOT o.is_waste AND t.status = 'posted' AND t.kind <> 'disassemble'`,
				b.company, item, lot).Scan(&produced, &producedQty); err != nil {
				return err
			}
		}
	}
	if len(edges) == 0 || !produced.IsPositive() {
		b.add("material", item, lot, qty, cost)
		return nil
	}
	weights := make([]dec.Decimal, 0, len(edges)+1)
	fromInputs := dec.Zero
	for _, e := range edges {
		weights = append(weights, e.cost)
		fromInputs = fromInputs.Add(e.cost)
	}
	added := produced.Sub(fromInputs)
	if added.IsNegative() {
		added = dec.Zero
	}
	weights = append(weights, added)
	parts := dec.Allocate(cost, weights)
	frac := dec.Div(cost, produced)
	path[self] = true
	defer delete(path, self)
	for i, e := range edges {
		if err := b.explode(e.item, e.lot, dec.Qty(e.qty.Mul(frac)), parts[i], path, depth+1); err != nil {
			return err
		}
	}
	if c := parts[len(parts)-1]; !c.IsZero() {
		b.add("charge", item, lot, dec.Zero, c)
	}
	return nil
}

// LotCostBreakdown shows which bulk lots, vendors, quantities and rupees went into qty units of a
// finished item (and lot, when it is tracked by lot), at its current cost. qty zero means one unit.
func (s *Service) LotCostBreakdown(ctx context.Context, companyID, itemID, lotID uuid.UUID, qty dec.Decimal) (CostBreakdown, error) {
	out := CostBreakdown{ItemID: itemID, LotID: lotID, Qty: qty}
	if !qty.IsPositive() {
		out.Qty = dec.I(1)
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		item, err := inventory.GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if item.CostByLot && lotID != uuid.Nil {
			out.UnitCost, err = inventory.AvgCost(ctx, tx, companyID, item, lotID)
		} else {
			out.UnitCost, err = itemAvgCost(ctx, tx, companyID, itemID)
		}
		if err != nil {
			return err
		}
		out.TotalCost = dec.Money(out.UnitCost.Mul(out.Qty))
		b := &breakdown{ctx: ctx, tx: tx, company: companyID, sums: map[srcKey]*CostSource{}}
		if err := b.explode(itemID, lotID, out.Qty, out.TotalCost, map[srcKey]bool{}, 0); err != nil {
			return err
		}
		for _, k := range b.order {
			src := *b.sums[k]
			var lotNo, vendor *string
			var vendorID *uuid.UUID
			if err := tx.QueryRow(ctx, `
				SELECT i.name, l.lot_no, l.vendor_id, p.name FROM inventory.items i
				LEFT JOIN inventory.lots l ON l.id = $2 LEFT JOIN core.parties p ON p.id = l.vendor_id WHERE i.id = $1`, src.ItemID, src.LotID).
				Scan(&src.ItemName, &lotNo, &vendorID, &vendor); err != nil {
				return err
			}
			if lotNo != nil {
				src.LotNo = *lotNo
			}
			if vendorID != nil {
				src.VendorID = *vendorID
			}
			if vendor != nil {
				src.VendorName = *vendor
			}
			out.Sources = append(out.Sources, src)
		}
		return nil
	})
	return out, err
}

// TraceNode is one step of a lot trace.
type TraceNode struct {
	Depth            int         `json:"depth"`
	ItemID           uuid.UUID   `json:"item_id"`
	ItemName         string      `json:"item_name"`
	LotID            uuid.UUID   `json:"lot_id"`
	LotNo            string      `json:"lot_no"`
	TransformationID uuid.UUID   `json:"transformation_id"`
	DocNo            string      `json:"doc_no"`
	Kind             string      `json:"kind"`
	Date             time.Time   `json:"date"`
	Qty              dec.Decimal `json:"qty"`
	Cost             dec.Decimal `json:"cost"`
}

// TraceBackward lists everything that went into an item's lot, level by level (finished lot → bulk lots).
func (s *Service) TraceBackward(ctx context.Context, companyID, itemID, lotID uuid.UUID) ([]TraceNode, error) {
	return s.trace(ctx, companyID, itemID, lotID, "child", "parent")
}

// TraceForward lists everything an item's lot went into, level by level (bulk lot → finished lots).
// Use it for a recall: which finished goods contain this lot.
func (s *Service) TraceForward(ctx context.Context, companyID, itemID, lotID uuid.UUID) ([]TraceNode, error) {
	return s.trace(ctx, companyID, itemID, lotID, "parent", "child")
}

// trace walks mfg.lot_genealogy from one side to the other. It does not continue through items
// without lots: all their stock is one pool, so the trail ends there.
func (s *Service) trace(ctx context.Context, companyID, itemID, lotID uuid.UUID, from, to string) ([]TraceNode, error) {
	var out []TraceNode
	q := `
		WITH RECURSIVE live AS (
			SELECT g.* FROM mfg.lot_genealogy g JOIN mfg.transformations t ON t.id = g.transformation_id
			WHERE g.company_id = $1 AND t.status = 'posted'
		), tr AS (
			SELECT g.` + to + `_item_id AS item_id, g.` + to + `_lot_id AS lot_id, g.transformation_id, g.qty, g.cost, 1 AS depth, ARRAY[g.id] AS path
			FROM live g
			WHERE g.` + from + `_item_id = $2 AND g.` + from + `_lot_id = $3
			UNION ALL
			SELECT g.` + to + `_item_id, g.` + to + `_lot_id, g.transformation_id, g.qty, g.cost, tr.depth + 1, tr.path || g.id
			FROM live g JOIN tr ON g.` + from + `_item_id = tr.item_id AND g.` + from + `_lot_id = tr.lot_id
			WHERE tr.depth < 10 AND NOT g.id = ANY(tr.path)
			  AND tr.lot_id <> '00000000-0000-0000-0000-000000000000'::uuid
		)
		SELECT tr.depth, tr.item_id, i.name, tr.lot_id, coalesce(l.lot_no, ''), t.id, t.doc_no, t.kind, t.doc_date, tr.qty, tr.cost
		FROM tr JOIN mfg.transformations t ON t.id = tr.transformation_id
		JOIN inventory.items i ON i.id = tr.item_id LEFT JOIN inventory.lots l ON l.id = tr.lot_id
		ORDER BY tr.depth, t.doc_date, t.id, i.name LIMIT 1000`
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, companyID, itemID, lotID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n TraceNode
			if err := rows.Scan(&n.Depth, &n.ItemID, &n.ItemName, &n.LotID, &n.LotNo, &n.TransformationID, &n.DocNo, &n.Kind, &n.Date, &n.Qty, &n.Cost); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}
