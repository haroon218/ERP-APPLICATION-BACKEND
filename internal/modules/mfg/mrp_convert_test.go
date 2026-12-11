package mfg_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/jobs/registry"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func mrpBySuggestedItem(res mfg.MRPResult) map[uuid.UUID]mfg.Suggestion {
	out := map[uuid.UUID]mfg.Suggestion{}
	for _, sg := range res.Suggestions {
		out[sg.ItemID] = sg
	}
	return out
}

// Low-level codes: a component used both by a product and by one of its sub-assemblies is
// planned once, after both have added their demand. A chair takes a frame and a screw; a frame
// takes two screws. Screws are ordered up to 100: 10 chairs need 10 + 20 = 30 screws, so 130 are
// bought. Planning the screws before the frames had exploded (as passes in item order could)
// would order up to 100 against 10 and come out at 110.
func TestMRPLowLevelCodes(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	inv := &inventory.Service{Pool: f.Pool}
	hundredQty := d("100")
	upTo := inventory.OrderUpTo
	screw := f.Item(inventory.ItemInput{Name: "Screw", Uom: "pcs"})
	ok(inv.SetItemPlanning(f.Ctx, screw.ID, inventory.ItemPlanningInput{LotSizing: &upTo, MaxQty: &hundredQty}))
	frame := f.Item(inventory.ItemInput{Name: "Frame", Uom: "pcs"})
	ten := d("10")
	chair := f.Item(inventory.ItemInput{Name: "Chair", Uom: "pcs", ReorderLevel: &ten})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: frame.ID, Lines: []mfg.BomLineInput{{ItemID: screw.ID, Qty: d("2")}}}))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: chair.ID,
		Lines: []mfg.BomLineInput{{ItemID: frame.ID, Qty: d("1")}, {ItemID: screw.ID, Qty: d("1")}}}))

	res := ok(s.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1)}))
	got := mrpBySuggestedItem(res)
	if len(res.Suggestions) != 3 {
		t.Fatalf("suggestions: %+v", res.Suggestions)
	}
	for _, c := range []struct {
		item  uuid.UUID
		kind  string
		level int
		qty   string
		dem   string
	}{
		{chair.ID, "produce", 0, "10", "0"},
		{frame.ID, "produce", 1, "10", "10"},
		{screw.ID, "purchase", 2, "130", "30"},
	} {
		sg := got[c.item]
		if sg.Kind != c.kind || sg.LowLevelCode != c.level || sg.ID == uuid.Nil {
			t.Errorf("%s: %+v", sg.ItemName, sg)
		}
		eq(t, sg.ItemName+" qty", sg.Qty, c.qty)
		eq(t, sg.ItemName+" demand", sg.Demand, c.dem)
		var level int
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT low_level_code FROM mfg.mrp_suggestions WHERE id = $1`, sg.ID).Scan(&level)
		})
		if level != c.level {
			t.Errorf("%s: stored low-level code %d, want %d", sg.ItemName, level, c.level)
		}
	}
	eq(t, "screws short", got[screw.ID].NetQty, "30")
	var source string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT source FROM mfg.mrp_runs WHERE id = $1`, res.RunID).Scan(&source)
	})
	if source != mfg.MRPSourceManual {
		t.Errorf("run source %q", source)
	}
}

// A sales order drives MRP, and the planner converts the suggestions: purchases become draft
// purchase orders, one per vendor, production becomes planned work orders. Approving the orders
// covers the plan, so the next run suggests nothing.
//
// 6 tables are ordered for 20 January and 1 is in stock. A table (2 days to make) takes a top, 4
// legs and 8 screws; a top (3 days) takes 2 boards. Legs come from Acme at 50, boards from Timber
// at 30; screws have no preferred vendor.
func TestMRPFromSalesOrderToDraftOrders(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	inv := &inventory.Service{Pool: f.Pool}
	ps := &purchase.Service{Pool: f.Pool}
	intp := func(n int) *int { return &n }
	decp := func(s string) *dec.Decimal { v := d(s); return &v }
	leg := f.Item(inventory.ItemInput{Name: "Leg", Uom: "pcs"})
	board := f.Item(inventory.ItemInput{Name: "Board", Uom: "pcs"})
	screw := f.Item(inventory.ItemInput{Name: "Screw", Uom: "pcs"})
	top := f.Item(inventory.ItemInput{Name: "Top", Uom: "pcs"})
	table := f.Item(inventory.ItemInput{Name: "Table", Uom: "pcs", SalePrice: d("900")})
	f.Stock(table.ID, uuid.Nil, d("1"), dec.Zero, d("500"))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: top.ID, Lines: []mfg.BomLineInput{{ItemID: board.ID, Qty: d("2")}}}))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: table.ID,
		Lines: []mfg.BomLineInput{{ItemID: top.ID, Qty: d("1")}, {ItemID: leg.ID, Qty: d("4")}, {ItemID: screw.ID, Qty: d("8")}}}))
	ok(inv.SetItemPlanning(f.Ctx, table.ID, inventory.ItemPlanningInput{LeadTimeDays: intp(2)}))
	ok(inv.SetItemPlanning(f.Ctx, top.ID, inventory.ItemPlanningInput{LeadTimeDays: intp(3)}))
	acme, timber := f.Vendor("Acme"), f.Vendor("Timber")
	if err := inv.SetItemVendor(f.Ctx, leg.ID, inventory.ItemVendorInput{PartyID: acme, LastPrice: decp("50"), LeadTimeDays: intp(5), Preferred: true}); err != nil {
		t.Fatal(err)
	}
	if err := inv.SetItemVendor(f.Ctx, board.ID, inventory.ItemVendorInput{PartyID: timber, LastPrice: decp("30"), Preferred: true}); err != nil {
		t.Fatal(err)
	}
	kamran := f.Customer("Kamran", d("1000000"), 30)
	price := d("900")
	ok((&sales.Service{Pool: f.Pool}).CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: kamran, WarehouseID: f.WarehouseID,
		Date: testkit.Day(1), ExpectedDate: testkit.Day(20), AllowBackorder: true, OverrideCredit: true,
		Lines: []sales.OrderLine{{ItemID: table.ID, Qty: d("6"), UnitPrice: &price}}}))

	res := ok(s.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1), HorizonDays: 30}))
	got := mrpBySuggestedItem(res)
	if len(res.Suggestions) != 5 {
		t.Fatalf("suggestions: %+v", res.Suggestions)
	}
	for _, c := range []struct {
		item  uuid.UUID
		kind  string
		level int
		qty   string
		need  int
	}{
		{table.ID, "produce", 0, "5", 20},
		{top.ID, "produce", 1, "5", 18},
		{leg.ID, "purchase", 1, "20", 18},
		{screw.ID, "purchase", 1, "40", 18},
		{board.ID, "purchase", 2, "10", 15},
	} {
		sg := got[c.item]
		if sg.Kind != c.kind || sg.LowLevelCode != c.level || !sg.NeedDate.Equal(testkit.Day(c.need)) {
			t.Errorf("%s: %+v", sg.ItemName, sg)
		}
		eq(t, sg.ItemName+" qty", sg.Qty, c.qty)
	}
	all := make([]uuid.UUID, 0, len(res.Suggestions))
	for _, sg := range res.Suggestions {
		all = append(all, sg.ID)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
		return n
	}

	// Screws have no preferred vendor: without a vendor nothing is converted.
	if _, err := s.ConvertSuggestions(f.Ctx, mfg.ConvertInput{CompanyID: f.CompanyID, SuggestionIDs: all, Date: testkit.Day(2)}); apperr.Code(err) != "no_vendor" {
		t.Fatalf("converting a purchase without a vendor: got %v", err)
	}
	if n := count(`SELECT count(*) FROM purchase.purchase_orders WHERE company_id = $1`, f.CompanyID); n != 0 {
		t.Fatalf("%d purchase orders after a failed conversion", n)
	}
	if n := count(`SELECT count(*) FROM mfg.work_orders WHERE company_id = $1`, f.CompanyID); n != 0 {
		t.Fatalf("%d work orders after a failed conversion", n)
	}
	if _, err := s.ConvertSuggestions(f.Ctx, mfg.ConvertInput{CompanyID: f.CompanyID}); apperr.Code(err) != "no_suggestions" {
		t.Fatalf("converting nothing: got %v", err)
	}
	if _, err := s.ConvertSuggestions(f.Ctx, mfg.ConvertInput{CompanyID: f.CompanyID, SuggestionIDs: []uuid.UUID{uuid.New()}}); apperr.Code(err) != "not_found" {
		t.Fatalf("converting an unknown suggestion: got %v", err)
	}

	conv := ok(s.ConvertSuggestions(f.Ctx, mfg.ConvertInput{CompanyID: f.CompanyID, SuggestionIDs: all, Date: testkit.Day(2), VendorID: acme}))
	f.AssertInvariants()
	if len(conv.PurchaseOrders) != 2 || len(conv.WorkOrders) != 2 {
		t.Fatalf("converted: %+v", conv)
	}
	// Timber's order comes first: boards are needed earliest.
	type poLine struct{ qty, price string }
	for i, want := range []struct {
		vendor   uuid.UUID
		expected int
		lines    map[uuid.UUID]poLine
	}{
		{timber, 15, map[uuid.UUID]poLine{board.ID: {"10", "30"}}},
		{acme, 18, map[uuid.UUID]poLine{leg.ID: {"20", "50"}, screw.ID: {"40", "0"}}},
	} {
		doc := conv.PurchaseOrders[i]
		if doc.VendorID == nil || *doc.VendorID != want.vendor || len(doc.SuggestionIDs) != len(want.lines) {
			t.Fatalf("purchase order %d: %+v", i, doc)
		}
		po := ok(ps.GetOrder(f.Ctx, doc.ID))
		if po.Status != "draft" || po.DocNo != doc.DocNo || po.VendorID != want.vendor || po.WarehouseID != f.WarehouseID ||
			po.ExpectedDate == nil || !po.ExpectedDate.Equal(testkit.Day(want.expected)) || len(po.Lines) != len(want.lines) {
			t.Fatalf("purchase order %s: %+v", doc.DocNo, po)
		}
		for _, l := range po.Lines {
			w, found := want.lines[l.ItemID]
			if !found {
				t.Fatalf("purchase order %s has an unexpected line %+v", doc.DocNo, l)
			}
			eq(t, doc.DocNo+" "+l.ItemName+" qty", l.Qty, w.qty)
			eq(t, doc.DocNo+" "+l.ItemName+" price", l.UnitPrice, w.price)
		}
	}
	for i, want := range []struct {
		item       uuid.UUID
		start, end int
	}{{top.ID, 15, 18}, {table.ID, 18, 20}} {
		doc := conv.WorkOrders[i]
		wo := ok(s.GetWorkOrder(f.Ctx, doc.ID))
		if doc.ItemID == nil || *doc.ItemID != want.item || wo.ItemID != want.item || wo.Status != "planned" || wo.DocNo != doc.DocNo {
			t.Fatalf("work order %d: %+v / %+v", i, doc, wo)
		}
		eq(t, wo.DocNo+" qty", wo.QtyPlanned, "5")
		var start, end time.Time
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT planned_start, planned_end FROM mfg.work_orders WHERE id = $1`, wo.ID).Scan(&start, &end)
		})
		if !start.Equal(testkit.Day(want.start)) || !end.Equal(testkit.Day(want.end)) {
			t.Errorf("%s planned %s – %s", wo.DocNo, start.Format("2006-01-02"), end.Format("2006-01-02"))
		}
	}
	if n := count(`SELECT count(*) FROM mfg.mrp_suggestions WHERE mrp_run_id = $1 AND status = 'accepted' AND converted_at IS NOT NULL
		AND (purchase_order_id IS NOT NULL) <> (work_order_id IS NOT NULL)`, res.RunID); n != 5 {
		t.Fatalf("%d suggestions accepted with their document, want 5", n)
	}
	if n := count(`SELECT count(*) FROM mfg.mrp_suggestions WHERE id = $1 AND vendor_id = $2`, got[screw.ID].ID, acme); n != 1 {
		t.Fatal("the screw suggestion does not record the vendor it was bought from")
	}
	if _, err := s.ConvertSuggestions(f.Ctx, mfg.ConvertInput{CompanyID: f.CompanyID, SuggestionIDs: all[:1], VendorID: acme}); apperr.Code(err) != "not_open" {
		t.Fatalf("converting twice: got %v", err)
	}

	// Approved, the purchase orders are supply and the planned work orders incoming: nothing is left to plan.
	for _, doc := range conv.PurchaseOrders {
		ok(ps.SetOrderStatus(f.Ctx, doc.ID, purchase.ActionApprove, 0, ""))
	}
	res = ok(s.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(2), HorizonDays: 30}))
	if len(res.Suggestions) != 0 {
		t.Fatalf("suggestions after converting the plan: %+v", res.Suggestions)
	}
	f.AssertInvariants()
}

// The nightly MRP job (registry name mfg.mrp) plans every company that makes things: none
// without a recipe, one run recorded as source 'job' once there is one, and none again after
// manufacturing is switched off.
func TestMRPNightlyJob(t *testing.T) {
	f := testkit.StandardCompany(t)
	var job jobs.Job
	for _, j := range registry.Standard(f.Pool) {
		if j.Name == registry.MRP {
			job = j
		}
	}
	if job.Name != mfg.MRPJob || job.Scope != jobs.PerCompany || job.DailyAt == "" {
		t.Fatalf("MRP job = %+v, want a daily per-company job", job)
	}
	sched := jobs.New(f.Pool, nil)
	now := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC) // 14:00 in Karachi: the night's slot is due
	sched.Now = func() time.Time { return now }
	sched.Filter = func(id uuid.UUID) bool { return id == f.TenantID }
	if err := sched.Register(job); err != nil {
		t.Fatal(err)
	}
	tick := func(day string) {
		t.Helper()
		r, err := sched.Tick(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if r.Ran != 1 || r.Failed != 0 {
			t.Fatalf("%s: %+v", day, r)
		}
	}
	type jobRun struct {
		status string
		rows   int64
	}
	jobRuns := func() []jobRun {
		t.Helper()
		rows, err := f.Owner.Query(context.Background(),
			`SELECT status, rows FROM core.job_runs WHERE tenant_id = $1 AND job = $2 ORDER BY started_at, id`, f.TenantID, mfg.MRPJob)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (jobRun, error) {
			var x jobRun
			err := r.Scan(&x.status, &x.rows)
			return x, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	mrpRuns := func() (n int) {
		t.Helper()
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM mfg.mrp_runs WHERE company_id = $1 AND source = 'job'`, f.CompanyID).Scan(&n)
		})
		return n
	}

	// No recipe yet: the job succeeds and plans nothing.
	tick("day 1")
	if n := mrpRuns(); n != 0 {
		t.Fatalf("%d MRP runs for a company without recipes", n)
	}

	// A widget (reorder level 5, none in stock) takes two bolts.
	five := d("5")
	bolt := f.Item(inventory.ItemInput{Name: "Bolt", Uom: "pcs"})
	widget := f.Item(inventory.ItemInput{Name: "Widget", Uom: "pcs", ReorderLevel: &five})
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: widget.ID, Lines: []mfg.BomLineInput{{ItemID: bolt.ID, Qty: d("2")}}}))
	now = now.Add(24 * time.Hour)
	tick("day 2")
	if n := mrpRuns(); n != 1 {
		t.Fatalf("%d MRP runs by the job, want 1", n)
	}
	var widgets, bolts dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT coalesce(sum(s.qty) FILTER (WHERE s.item_id = $2 AND s.kind = 'produce'), 0), coalesce(sum(s.qty) FILTER (WHERE s.item_id = $3 AND s.kind = 'purchase'), 0)
			FROM mfg.mrp_suggestions s JOIN mfg.mrp_runs r ON r.id = s.mrp_run_id
			WHERE r.company_id = $1 AND r.source = 'job' AND r.run_date = '2027-03-02'`, f.CompanyID, widget.ID, bolt.ID).Scan(&widgets, &bolts)
	})
	eq(t, "widgets to make", widgets, "5")
	eq(t, "bolts to buy", bolts, "10")

	// Manufacturing switched off: nothing is planned.
	if _, err := f.Owner.Exec(context.Background(), `UPDATE core.companies SET settings = jsonb_set(settings, '{modules}', coalesce(settings->'modules', '{}') || '{"manufacturing": false}') WHERE id = $1`, f.CompanyID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	tick("day 3")
	if n := mrpRuns(); n != 1 {
		t.Fatalf("%d MRP runs after manufacturing was switched off, want still 1", n)
	}
	want := []jobRun{{jobs.StatusSucceeded, 0}, {jobs.StatusSucceeded, 2}, {jobs.StatusSucceeded, 0}}
	runs := jobRuns()
	if len(runs) != len(want) {
		t.Fatalf("job runs: %+v", runs)
	}
	for i := range want {
		if runs[i] != want[i] {
			t.Fatalf("job runs: %+v, want %+v", runs, want)
		}
	}
}
