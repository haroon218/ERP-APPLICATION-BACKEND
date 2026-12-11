package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// ItemStory is one item's life: where it came from, what it was made of, where it went, what it
// earned and what is left (docs/13 §2.11, docs/23 Scenario 1). Field names match
// web/src/app/features/items/items.api.ts (ItemStory, StoryLine).
type ItemStory struct {
	Item     StoryItem   `json:"item"`
	From     *string     `json:"from,omitempty"`
	To       *string     `json:"to,omitempty"`
	Bought   []StoryLine `json:"bought"`   // purchases, returns to vendors, landed cost
	Made     []StoryLine `json:"made"`     // produced by assembly, break bulk, mix, work orders
	UsedIn   []StoryLine `json:"used_in"`  // consumed to make other items
	Sold     []StoryLine `json:"sold"`     // invoice lines, plus units sold inside virtual combos
	Returned []StoryLine `json:"returned"` // customer returns
	Adjusted []StoryLine `json:"adjusted"` // write-offs, counts, opening stock, weight corrections
	// ComponentsBought shows, for an item made from others, where its components were bought
	// ("Necklace from Vendor A, 10 @ 1,200").
	ComponentsBought []StoryLine `json:"components_bought"`
	Totals           StoryTotals `json:"totals"`
}

// StoryItem identifies the item.
type StoryItem struct {
	ID          uuid.UUID `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	BaseUomCode string    `json:"base_uom_code"`
}

// StoryLine is one document line in a story section.
type StoryLine struct {
	Date        string       `json:"date"`
	DocType     string       `json:"doc_type"`
	DocID       uuid.UUID    `json:"doc_id"`
	DocNo       string       `json:"doc_no"`
	PartyName   *string      `json:"party_name"`
	Description string       `json:"description"`
	LotNo       *string      `json:"lot_no,omitempty"`
	Qty         dec.Decimal  `json:"qty"`
	Uom         string       `json:"uom"`
	UnitPrice   *dec.Decimal `json:"unit_price"`
	Amount      dec.Decimal  `json:"amount"`
	Cost        *dec.Decimal `json:"cost,omitempty"`
	Profit      *dec.Decimal `json:"profit,omitempty"`
}

// StoryTotals sums the story. bought_*/sold_*/left_* are the screen's names; qty_in, qty_out,
// on_hand, value, avg_cost and cogs are the report catalog's.
type StoryTotals struct {
	BoughtQty   dec.Decimal `json:"bought_qty"`
	BoughtValue dec.Decimal `json:"bought_value"`
	MadeQty     dec.Decimal `json:"made_qty"`
	MadeValue   dec.Decimal `json:"made_value"`
	SoldQty     dec.Decimal `json:"sold_qty"` // net of returns
	Revenue     dec.Decimal `json:"revenue"`  // net of returns
	CostOfSales dec.Decimal `json:"cost_of_sales"`
	Profit      dec.Decimal `json:"profit"`
	LeftQty     dec.Decimal `json:"left_qty"`
	LeftValue   dec.Decimal `json:"left_value"`

	QtyIn   dec.Decimal `json:"qty_in"`
	QtyOut  dec.Decimal `json:"qty_out"`
	OnHand  dec.Decimal `json:"on_hand"`
	Value   dec.Decimal `json:"value"`
	AvgCost dec.Decimal `json:"avg_cost"`
	COGS    dec.Decimal `json:"cogs"`
}

// StoryFilter limits the story to a date range and/or one lot. Zero values mean "all".
type StoryFilter struct {
	CompanyID uuid.UUID
	ItemID    uuid.UUID
	LotID     uuid.UUID
	From      time.Time
	To        time.Time
}

// docJoins resolves (source_type, source_id) of a stock move to a document number and party.
// Each join is a primary-key lookup guarded by the source type, so only one of them matches.
const docJoins = `
	LEFT JOIN purchase.vendor_bills vb ON m.source_type = 'purchase.vendor_bill' AND vb.id = m.source_id
	LEFT JOIN purchase.grns gr ON m.source_type = 'purchase.grn' AND gr.id = m.source_id
	LEFT JOIN purchase.purchase_returns pr ON m.source_type = 'purchase.purchase_return' AND pr.id = m.source_id
	LEFT JOIN inventory.landed_costs lc ON m.source_type = 'inventory.landed_cost' AND lc.id = m.source_id
	LEFT JOIN sales.invoice_keys iv ON m.source_type = 'sales.invoice' AND iv.id = m.source_id
	LEFT JOIN sales.sales_returns sr ON m.source_type = 'sales.sales_return' AND sr.id = m.source_id
	LEFT JOIN sales.deliveries dl ON m.source_type = 'sales.delivery' AND dl.id = m.source_id
	LEFT JOIN mfg.transformations tf ON m.source_type = 'mfg.transformation' AND tf.id = m.source_id
	LEFT JOIN mfg.work_orders wo ON m.source_type = 'mfg.work_order' AND wo.id = m.source_id
	LEFT JOIN inventory.adjustments ad ON m.source_type = 'inventory.adjustment' AND ad.id = m.source_id
	LEFT JOIN inventory.reason_codes rc ON rc.id = ad.reason_code_id
	LEFT JOIN wms.counts wc ON m.source_type = 'wms.count' AND wc.id = m.source_id
	LEFT JOIN core.parties pa ON pa.id = m.party_id`

const docNoExpr = `coalesce(vb.doc_no, gr.doc_no, pr.doc_no, lc.doc_no, iv.doc_no, sr.doc_no, dl.doc_no, tf.doc_no, wo.doc_no, ad.doc_no, wc.doc_no, '')`

// storyMovesSQL reads the item's moves that change quantity or value (location and state changes
// net to zero and are left out) with their documents. $1 company, $2 item, $3 lot or NULL,
// $4 from or NULL, $5 to or NULL.
const storyMovesSQL = `
	SELECT m.move_date, m.move_type, m.source_type, m.source_id, ` + docNoExpr + `, pa.name,
	       CASE WHEN m.lot_id <> '00000000-0000-0000-0000-000000000000' THEN l.lot_no END,
	       m.qty, m.value, m.unit_cost,
	       CASE m.move_type
	         WHEN 'consume' THEN coalesce((SELECT 'Used to make ' || string_agg(DISTINCT oi.name, ', ')
	                                      FROM mfg.transformation_outputs o JOIN inventory.items oi ON oi.id = o.item_id
	                                      WHERE o.transformation_id = m.source_id AND NOT o.is_waste), 'Used')
	         WHEN 'produce' THEN 'Made by ' || coalesce(replace(tf.kind, '_', ' '), 'work order')
	         WHEN 'purchase' THEN 'Purchase'
	         WHEN 'purchase_return' THEN 'Returned to vendor'
	         WHEN 'revalue' THEN CASE WHEN m.source_type = 'inventory.landed_cost' THEN 'Landed cost' ELSE 'Cost correction' END
	         WHEN 'adjust_in' THEN coalesce(rc.name, CASE WHEN m.source_type = 'wms.count' THEN 'Count gain' ELSE 'Stock added' END)
	         WHEN 'adjust_out' THEN coalesce(rc.name, CASE WHEN m.source_type = 'wms.count' THEN 'Count loss' ELSE 'Written off' END)
	         WHEN 'opening' THEN 'Opening stock'
	         WHEN 'waste' THEN 'Waste'
	         WHEN 'weight_variance' THEN 'Weight correction'
	         ELSE replace(m.move_type, '_', ' ')
	       END
	FROM inventory.stock_moves m
	LEFT JOIN inventory.lots l ON l.id = m.lot_id
	` + docJoins + `
	WHERE m.company_id = $1 AND m.item_id = $2 AND NOT m.pool_neutral
	  AND m.move_type IN ('purchase','purchase_return','revalue','produce','consume','adjust_in','adjust_out','opening','waste','weight_variance')
	  AND ($3::uuid IS NULL OR m.lot_id = $3)
	  AND ($4::date IS NULL OR m.move_date >= $4) AND ($5::date IS NULL OR m.move_date <= $5)
	ORDER BY m.move_date, m.seq`

// ItemStory builds the story of one item. Seven fixed queries, whatever the number of documents.
func (s *Service) ItemStory(ctx context.Context, f StoryFilter) (ItemStory, error) {
	var st ItemStory
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return st, err
	}
	var from, to *time.Time
	if !f.From.IsZero() {
		v := day(f.From)
		from = &v
		str := v.Format("2006-01-02")
		st.From = &str
	}
	if !f.To.IsZero() {
		v := day(f.To)
		to = &v
		str := v.Format("2006-01-02")
		st.To = &str
	}
	lot := nullUUID(f.LotID)
	seeCost := can(ctx, PermCostView)
	seeProfit := can(ctx, PermProfitView)

	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		// 1. The item.
		err := tx.QueryRow(ctx, `
			SELECT i.id, i.code, i.name, u.code FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id
			WHERE i.id = $1 AND i.company_id = $2`, f.ItemID, co).Scan(&st.Item.ID, &st.Item.Code, &st.Item.Name, &st.Item.BaseUomCode)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("The item")
		}
		if err != nil {
			return err
		}
		uom := st.Item.BaseUomCode

		// The item's first move bounds the move queries below, so the planner prunes the monthly
		// partitions from before the item existed instead of probing every one (KNOWN-ISSUES #7).
		// An item without moves skips them.
		first, err := firstMoveDate(ctx, tx, co, f.ItemID, f.LotID)
		if err != nil {
			return err
		}
		lower := first
		if from != nil && first != nil && from.After(*first) {
			lower = from
		}

		// 2. Moves: bought, made, used in, adjusted.
		if first != nil {
			if err := storyMoves(ctx, tx, &st, uom, co, f.ItemID, lot, lower, to); err != nil {
				return err
			}
		}

		// 3. Sold: the item's own invoice lines (revenue and profit live there, not on moves).
		rows, err := tx.Query(ctx, `
			SELECT v.doc_date, v.id, v.doc_no, p.name, l.qty, l.line_total, l.cost_total + coalesce(pa.amount, 0),
			       CASE WHEN l.lot_id IS NOT NULL AND l.lot_id <> '00000000-0000-0000-0000-000000000000' THEN lt.lot_no END,
			       v.kind
			FROM sales.invoice_lines l
			JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
			LEFT JOIN core.parties p ON p.id = v.customer_id
			LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
			LEFT JOIN (SELECT invoice_line_id, sum(amount) AS amount FROM sales.profit_adjustments GROUP BY invoice_line_id) pa ON pa.invoice_line_id = l.id
			WHERE l.company_id = $1 AND l.item_id = $2 AND v.status = 'posted'
			  AND ($3::uuid IS NULL OR l.lot_id = $3)
			  AND ($4::date IS NULL OR l.doc_date >= $4) AND ($5::date IS NULL OR l.doc_date <= $5)
			ORDER BY v.doc_date, v.doc_no, l.line_no`, co, f.ItemID, lot, from, to)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				d              time.Time
				id             uuid.UUID
				no, kind       string
				party, lotNo   *string
				qty, amt, cost dec.Decimal
			)
			if err := rows.Scan(&d, &id, &no, &party, &qty, &amt, &cost, &lotNo, &kind); err != nil {
				rows.Close()
				return err
			}
			if party == nil {
				w := "Walk-in"
				party = &w
			}
			line := StoryLine{Date: d.Format("2006-01-02"), DocType: "sales.invoice", DocID: id, DocNo: no, PartyName: party,
				Description: "Sale", LotNo: lotNo, Qty: qty, Uom: uom, Amount: amt}
			if kind == "pos" {
				line.Description = "POS sale"
			}
			if !qty.IsZero() {
				p := dec.Cost(dec.Div(amt, qty))
				line.UnitPrice = &p
			}
			c, pr := cost, amt.Sub(cost)
			line.Cost, line.Profit = &c, &pr
			st.Sold = append(st.Sold, line)
			st.Totals.SoldQty = st.Totals.SoldQty.Add(qty)
			st.Totals.Revenue = st.Totals.Revenue.Add(amt)
			st.Totals.CostOfSales = st.Totals.CostOfSales.Add(cost)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// 3b. Units sold inside virtual combos: quantity and cost only, the revenue belongs to the combo.
		rows, err = tx.Query(ctx, `
			SELECT v.doc_date, v.id, v.doc_no, p.name, ci.name, c.qty, c.cost
			FROM sales.invoice_line_components c
			JOIN sales.invoice_lines l ON l.id = c.invoice_line_id AND l.doc_date = c.invoice_doc_date
			JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
			JOIN inventory.items ci ON ci.id = l.item_id
			LEFT JOIN core.parties p ON p.id = v.customer_id
			WHERE c.item_id = $2 AND l.company_id = $1 AND v.status = 'posted'
			  AND ($3::date IS NULL OR c.invoice_doc_date >= $3) AND ($4::date IS NULL OR c.invoice_doc_date <= $4)
			  AND ($3::date IS NULL OR l.doc_date >= $3) AND ($4::date IS NULL OR l.doc_date <= $4)
			ORDER BY v.doc_date, v.doc_no`, co, f.ItemID, from, to)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				d         time.Time
				id        uuid.UUID
				no, combo string
				party     *string
				qty, cost dec.Decimal
			)
			if err := rows.Scan(&d, &id, &no, &party, &combo, &qty, &cost); err != nil {
				rows.Close()
				return err
			}
			if party == nil {
				w := "Walk-in"
				party = &w
			}
			c := cost
			st.Sold = append(st.Sold, StoryLine{Date: d.Format("2006-01-02"), DocType: "sales.invoice", DocID: id, DocNo: no,
				PartyName: party, Description: "Sold in " + combo, Qty: qty, Uom: uom, Amount: dec.Zero, Cost: &c})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// 4. Returned by customers.
		rows, err = tx.Query(ctx, `
			SELECT r.doc_date, r.id, r.doc_no, p.name, rl.qty, rl.line_total, rl.cost_total
			FROM sales.sales_return_lines rl
			JOIN sales.sales_returns r ON r.id = rl.sales_return_id
			LEFT JOIN core.parties p ON p.id = r.customer_id
			WHERE rl.company_id = $1 AND rl.item_id = $2 AND r.status = 'posted'
			  AND ($3::uuid IS NULL OR rl.lot_id = $3)
			  AND ($4::date IS NULL OR rl.doc_date >= $4) AND ($5::date IS NULL OR rl.doc_date <= $5)
			ORDER BY r.doc_date, r.doc_no, rl.line_no`, co, f.ItemID, lot, from, to)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				d              time.Time
				id             uuid.UUID
				no             string
				party          *string
				qty, amt, cost dec.Decimal
			)
			if err := rows.Scan(&d, &id, &no, &party, &qty, &amt, &cost); err != nil {
				rows.Close()
				return err
			}
			if party == nil {
				w := "Walk-in"
				party = &w
			}
			line := StoryLine{Date: d.Format("2006-01-02"), DocType: "sales.sales_return", DocID: id, DocNo: no, PartyName: party,
				Description: "Returned by customer", Qty: qty, Uom: uom, Amount: amt}
			if !qty.IsZero() {
				p := dec.Cost(dec.Div(amt, qty))
				line.UnitPrice = &p
			}
			c := cost
			line.Cost = &c
			st.Returned = append(st.Returned, line)
			st.Totals.SoldQty = st.Totals.SoldQty.Sub(qty)
			st.Totals.Revenue = st.Totals.Revenue.Sub(amt)
			st.Totals.CostOfSales = st.Totals.CostOfSales.Sub(cost)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// 5. Where the components of a made item were bought: the purchases of every item consumed
		// by the transformations that produced this item, by vendor.
		rows, err = tx.Query(ctx, `
			WITH made AS (
				SELECT DISTINCT o.transformation_id FROM mfg.transformation_outputs o
				JOIN mfg.transformations t ON t.id = o.transformation_id
				WHERE o.item_id = $2 AND t.company_id = $1 AND t.status = 'posted'
				  AND ($3::date IS NULL OR t.doc_date >= $3) AND ($4::date IS NULL OR t.doc_date <= $4)),
			comp AS (
				SELECT DISTINCT ti.item_id FROM mfg.transformation_inputs ti WHERE ti.transformation_id IN (SELECT transformation_id FROM made))
			SELECT min(m.move_date), ci.name, cu.code, pa.name, sum(m.qty), sum(m.value)
			FROM inventory.stock_moves m
			JOIN comp ON comp.item_id = m.item_id
			JOIN inventory.items ci ON ci.id = m.item_id
			JOIN inventory.uoms cu ON cu.id = ci.base_uom_id
			LEFT JOIN core.parties pa ON pa.id = m.party_id
			WHERE m.company_id = $1 AND m.move_type IN ('purchase','purchase_return') AND NOT m.pool_neutral
			GROUP BY ci.name, cu.code, pa.name
			ORDER BY ci.name, pa.name`, co, f.ItemID, from, to)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				d          time.Time
				comp, cu   string
				party      *string
				qty, value dec.Decimal
			)
			if err := rows.Scan(&d, &comp, &cu, &party, &qty, &value); err != nil {
				rows.Close()
				return err
			}
			line := StoryLine{Date: d.Format("2006-01-02"), DocType: "purchase", PartyName: party, Description: comp,
				Qty: qty, Uom: cu, Amount: value}
			if !qty.IsZero() {
				p := dec.Cost(dec.Div(value, qty))
				line.UnitPrice = &p
			}
			st.ComponentsBought = append(st.ComponentsBought, line)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// 6. Flows in the range and what is left at its end ($6, the first move, bounds the scan).
		if first == nil {
			return nil
		}
		return tx.QueryRow(ctx, `
			SELECT
			  coalesce(sum(qty) FILTER (WHERE qty > 0 AND NOT pool_neutral AND ($4::date IS NULL OR move_date >= $4)), 0),
			  coalesce(-sum(qty) FILTER (WHERE qty < 0 AND NOT pool_neutral AND ($4::date IS NULL OR move_date >= $4)), 0),
			  coalesce(sum(qty), 0),
			  coalesce(sum(value) FILTER (WHERE NOT pool_neutral), 0)
			FROM inventory.stock_moves
			WHERE company_id = $1 AND item_id = $2 AND ($3::uuid IS NULL OR lot_id = $3)
			  AND move_date >= $6 AND ($5::date IS NULL OR move_date <= $5)`, co, f.ItemID, lot, from, to, *first).
			Scan(&st.Totals.QtyIn, &st.Totals.QtyOut, &st.Totals.OnHand, &st.Totals.Value)
	})
	if err != nil {
		return st, err
	}
	t := &st.Totals
	t.Profit = t.Revenue.Sub(t.CostOfSales)
	t.COGS = t.CostOfSales
	t.LeftQty, t.LeftValue = t.OnHand, t.Value
	if t.OnHand.IsPositive() {
		t.AvgCost = dec.Cost(dec.Div(t.Value, t.OnHand))
	}
	for _, sec := range []*[]StoryLine{&st.Bought, &st.Made, &st.UsedIn, &st.Sold, &st.Returned, &st.Adjusted, &st.ComponentsBought} {
		if *sec == nil {
			*sec = []StoryLine{}
		}
	}
	if !seeCost {
		hideStoryCost(&st)
	}
	if !seeProfit {
		for _, sec := range [][]StoryLine{st.Sold, st.Returned} {
			for i := range sec {
				sec[i].Profit = nil
			}
		}
		t.Profit = dec.Zero
	}
	return st, nil
}

// hideStoryCost blanks cost figures for callers without inventory.cost.view.
func hideStoryCost(st *ItemStory) {
	for _, sec := range [][]StoryLine{st.Bought, st.Made, st.UsedIn, st.Adjusted, st.ComponentsBought} {
		for i := range sec {
			sec[i].Amount, sec[i].UnitPrice = dec.Zero, nil
		}
	}
	for _, sec := range [][]StoryLine{st.Sold, st.Returned} {
		for i := range sec {
			sec[i].Cost, sec[i].Profit = nil, nil
		}
	}
	t := &st.Totals
	t.BoughtValue, t.MadeValue, t.CostOfSales, t.COGS, t.Value, t.LeftValue, t.AvgCost, t.Profit = dec.Zero, dec.Zero, dec.Zero, dec.Zero, dec.Zero, dec.Zero, dec.Zero, dec.Zero
}

// storyMoves reads statement 2 of the Item Story: the item's moves that change quantity or value.
func storyMoves(ctx context.Context, tx pgx.Tx, st *ItemStory, uom string, co, itemID uuid.UUID, lot *uuid.UUID, from, to *time.Time) error {
	rows, err := tx.Query(ctx, storyMovesSQL, co, itemID, lot, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			d                     time.Time
			moveType, srcType, no string
			srcID                 uuid.UUID
			party, lotNo          *string
			qty, value, unit      dec.Decimal
			desc                  string
		)
		if err := rows.Scan(&d, &moveType, &srcType, &srcID, &no, &party, &lotNo, &qty, &value, &unit, &desc); err != nil {
			rows.Close()
			return err
		}
		line := StoryLine{Date: d.Format("2006-01-02"), DocType: srcType, DocID: srcID, DocNo: no, PartyName: party,
			Description: desc, LotNo: lotNo, Qty: qty, Uom: uom, Amount: value}
		if !qty.IsZero() {
			u := unit
			line.UnitPrice = &u
		}
		switch moveType {
		case "purchase", "purchase_return", "revalue":
			st.Bought = append(st.Bought, line)
			st.Totals.BoughtQty = st.Totals.BoughtQty.Add(qty)
			st.Totals.BoughtValue = st.Totals.BoughtValue.Add(value)
		case "produce":
			st.Made = append(st.Made, line)
			st.Totals.MadeQty = st.Totals.MadeQty.Add(qty)
			st.Totals.MadeValue = st.Totals.MadeValue.Add(value)
		case "consume":
			line.Qty, line.Amount = qty.Neg(), value.Neg()
			st.UsedIn = append(st.UsedIn, line)
		default:
			st.Adjusted = append(st.Adjusted, line)
		}
	}
	return rows.Err()
}
