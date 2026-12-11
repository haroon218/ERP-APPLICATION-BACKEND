package mfg_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// woScalar reads one number in a tenant transaction of the fixture.
func woScalar(f *testkit.Fixture, q string, args ...any) dec.Decimal {
	f.T.Helper()
	var v dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&v) })
	return v
}

// Component scrap % (bom_lines.scrap_pct) raises what a work order needs of the component: the
// requirement, the standard cost, what release reserves, what MRP asks for, and what backflush
// consumes. Bread takes 2 kg of flour per loaf plus 10% scrap: 10 loaves need 22 kg, not 20.
func TestWorkOrderComponentScrapRaisesRequirements(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "15", "750") // 50 per kg
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID,
		Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2"), ScrapPct: d("10")}}}))

	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("10")}))
	eq(t, "flour required (20 kg + 10% scrap)", wo.Materials[0].QtyRequired, "22")
	eq(t, "standard cost (22 kg at 50)", wo.StandardCost, "1100")

	// MRP sees the planned order's 22 kg against 15 kg on hand.
	plan := ok(s.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(2)}))
	if len(plan.Suggestions) != 1 || plan.Suggestions[0].ItemID != flour.ID || plan.Suggestions[0].Kind != "purchase" {
		t.Fatalf("suggestions: %+v", plan.Suggestions)
	}
	eq(t, "flour demand from the work order", plan.Suggestions[0].Demand, "22")
	eq(t, "flour to buy", plan.Suggestions[0].Qty, "7")

	// 10 kg more arrive; release reserves the full 22 kg.
	f.Stock(flour.ID, uuid.Nil, d("10"), dec.Zero, d("500"))
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	eq(t, "reserved on release", woScalar(f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations WHERE source_id = $1 AND released_at IS NULL`, wo.ID), "22")

	// Backflush consumes the requirement with its scrap allowance: 2.2 kg per loaf.
	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("4")}))
	f.AssertInvariants()
	eq(t, "flour used for 4 loaves", res.Inputs[0].Qty, "8.8")
	eq(t, "first batch cost", res.OutputCost, "440")
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("6")}))
	f.AssertInvariants()
	eq(t, "flour left (25 − 22)", f.StockQty(flour.ID), "3")
	eq(t, "bread value", f.StockValue(bread.ID), "1100")
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	eq(t, "flour issued", wo.Materials[0].QtyIssued, "22")
	eq(t, "variance against standard", wo.Variance, "0")

	// A work order issued by hand takes the same 22 kg.
	f.Stock(flour.ID, uuid.Nil, d("30"), dec.Zero, d("1500"))
	man := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), ItemID: bread.ID, Qty: d("10"), ManualIssue: true}))
	ok(s.ReleaseWorkOrder(f.Ctx, man.ID))
	man = ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: man.ID, Date: testkit.Day(4)}))
	f.AssertInvariants()
	eq(t, "issued by hand", man.Materials[0].QtyIssued, "22")
	eq(t, "work in progress", f.AccountBalance("1410"), "1100")
}

// woOutcome is what a work order left behind in one company.
type woOutcome struct {
	stock    map[string][2]dec.Decimal // item name → quantity, value
	consumed map[string][2]dec.Decimal // component name → quantity and value consumed (net of returns)
	accounts map[string]dec.Decimal    // account code → balance
	wo       mfg.WorkOrder
	outputs  []dec.Decimal // output cost of each completion
}

// runBreadOrder makes 10 loaves in two output reports (4 then 6) in a fresh company, with the
// materials backflushed or issued by hand first, and closes the order.
func runBreadOrder(t *testing.T, manual bool) woOutcome {
	t.Helper()
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "100", "5000") // 50 per kg
	yeast := stocked(f, "Yeast", "g", "1000", "2000") // 2 per g
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	wc := ok(s.CreateWorkCenter(f.Ctx, mfg.WorkCenterInput{CompanyID: f.CompanyID, Code: "OVEN", Name: "Oven", LaborRate: d("120"), OverheadRate: d("40")}))
	routing := ok(s.CreateRouting(f.Ctx, mfg.RoutingInput{CompanyID: f.CompanyID, ItemID: bread.ID, Code: "R-BREAD",
		Operations: []mfg.RoutingOpInput{{WorkCenterID: wc, Description: "Bake", RunMinutesPerUnit: d("30")}}}))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID, RoutingID: routing,
		Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2"), ScrapPct: d("10")}, {ItemID: yeast.ID, Qty: d("15")}}}))

	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("10"), ManualIssue: manual}))
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	if manual {
		ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: wo.ID, Date: testkit.Day(2)}))
		f.AssertInvariants()
	}
	ok(s.RecordOperation(f.Ctx, mfg.OperationInput{WorkOrderID: wo.ID, Seq: 10, Minutes: d("330")}))
	var out woOutcome
	for _, q := range []string{"4", "6"} {
		res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d(q)}))
		f.AssertInvariants()
		out.outputs = append(out.outputs, res.OutputCost)
	}
	out.wo = ok(s.CloseWorkOrder(f.Ctx, wo.ID, testkit.Day(4)))
	f.AssertInvariants()

	out.stock, out.consumed = map[string][2]dec.Decimal{}, map[string][2]dec.Decimal{}
	for _, it := range []inventory.Item{flour, yeast, bread} {
		out.stock[it.Name] = [2]dec.Decimal{f.StockQty(it.ID), f.StockValue(it.ID)}
	}
	for _, it := range []inventory.Item{flour, yeast} {
		out.consumed[it.Name] = [2]dec.Decimal{
			woScalar(f, `SELECT coalesce(-sum(qty), 0) FROM inventory.stock_moves WHERE company_id = $1 AND item_id = $2 AND move_type = 'consume'`, f.CompanyID, it.ID),
			woScalar(f, `SELECT coalesce(-sum(value), 0) FROM inventory.stock_moves WHERE company_id = $1 AND item_id = $2 AND move_type = 'consume'`, f.CompanyID, it.ID),
		}
	}
	out.accounts = map[string]dec.Decimal{}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT a.code, sum(l.debit - l.credit) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id
			WHERE l.company_id = $1 GROUP BY a.code`, f.CompanyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var code string
			var bal dec.Decimal
			if err := rows.Scan(&code, &bal); err != nil {
				return err
			}
			if !bal.IsZero() {
				out.accounts[code] = bal
			}
		}
		return rows.Err()
	})
	return out
}

// Backflush equals manual issue (doc 22, M9 acceptance): the same work order, once with its
// materials backflushed at each output report and once issued by hand to work in progress first,
// ends with the same stock, the same consumption and cost, the same output cost per report and
// the same balance on every account. Work in progress is used only by the manual order, and is
// back to zero when it closes.
func TestBackflushEqualsManualIssue(t *testing.T) {
	back := runBreadOrder(t, false)
	man := runBreadOrder(t, true)

	if !back.wo.Backflush || man.wo.Backflush || back.wo.Status != "closed" || man.wo.Status != "closed" {
		t.Fatalf("work orders: backflush %+v, manual %+v", back.wo, man.wo)
	}
	for name, b := range back.stock {
		m := man.stock[name]
		if !b[0].Equal(m[0]) || !b[1].Equal(m[1]) {
			t.Errorf("%s stock: backflush %s for %s, manual %s for %s", name, b[0], b[1], m[0], m[1])
		}
	}
	for name, b := range back.consumed {
		m := man.consumed[name]
		if !b[0].Equal(m[0]) || !b[1].Equal(m[1]) {
			t.Errorf("%s consumed: backflush %s for %s, manual %s for %s", name, b[0], b[1], m[0], m[1])
		}
	}
	eq(t, "flour consumed (22 kg with scrap)", back.consumed["Flour"][0], "22")
	eq(t, "flour consumed value", back.consumed["Flour"][1], "1100")
	eq(t, "yeast consumed", back.consumed["Yeast"][0], "150")
	for i := range back.outputs {
		if !back.outputs[i].Equal(man.outputs[i]) {
			t.Errorf("output report %d costs %s backflushed, %s issued by hand", i+1, back.outputs[i], man.outputs[i])
		}
	}
	eq(t, "first report (flour 440 + yeast 120 + 120 min)", back.outputs[0], "880")
	eq(t, "second report (flour 660 + yeast 180 + 210 min)", back.outputs[1], "1400")
	eq(t, "actual cost", back.wo.ActualCost, man.wo.ActualCost.String())
	eq(t, "variance", back.wo.Variance, man.wo.Variance.String())
	eq(t, "bread value", back.stock["Bread"][1], "2280")

	for code, b := range back.accounts {
		if m := man.accounts[code]; !b.Equal(m) {
			t.Errorf("account %s: backflush %s, manual %s", code, b, m)
		}
	}
	for code, m := range man.accounts {
		if _, ok := back.accounts[code]; !ok {
			t.Errorf("account %s: only the manual order has a balance (%s)", code, m)
		}
	}
	if _, ok := man.accounts["1410"]; ok {
		t.Errorf("work in progress left after close: %s", man.accounts["1410"])
	}
	eq(t, "wages payable", back.accounts["2200"], "-660")
}
