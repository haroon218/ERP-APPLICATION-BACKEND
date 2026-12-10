package inventory_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func lotWithExpiry(f *testkit.Fixture, itemID uuid.UUID, lotNo string, expiry time.Time) uuid.UUID {
	f.T.Helper()
	var id uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: itemID, LotNo: lotNo, ExpiryDate: &expiry})
		return err
	})
	return id
}

// Scenario 8: 5 gift boxes damaged and 2 Face Creams of an expired lot are written off with reasons;
// the losses land on their own accounts and stock drops at cost.
func TestScenario8WriteOffs(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	gift := f.Item(inventory.ItemInput{Name: "Gift box", SalePrice: dec.I(120)})
	f.Stock(gift.ID, uuid.Nil, dec.I(10), dec.Zero, dec.I(500)) // 10 @ 50
	cream := f.Item(inventory.ItemInput{Name: "Face Cream", Lots: true, Expiry: true, SalePrice: dec.I(450)})
	fc01 := lotWithExpiry(f, cream.ID, "FC-01", testkit.Day(10))
	f.Stock(cream.ID, fc01, dec.I(10), dec.Zero, dec.I(3000)) // 10 @ 300
	f.AssertInvariants()
	profitBefore := f.AccountBalance("5200").Add(f.AccountBalance("5210"))
	testkit.Eq(t, "losses before", profitBefore, "0")

	// The expiry list shows the lot before it is written off.
	exp, err := s.ExpiryList(f.Ctx, f.CompanyID, testkit.Day(15), 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(exp) != 1 || exp[0].LotNo != "FC-01" || exp[0].ItemID != cream.ID || exp[0].DaysLeft != -5 {
		t.Fatalf("expiry list = %+v", exp)
	}
	testkit.Eq(t, "expiring qty", exp[0].Qty, "10")
	testkit.Eq(t, "expiring value", exp[0].Value, "3000")

	// A write-off without a reason is refused.
	_, err = s.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(15),
		Lines: []inventory.AdjustLine{{ItemID: gift.ID, Qty: dec.I(5)}}})
	wantCode(t, "write-off without reason", err, "reason_required")

	// Step 1: 5 gift boxes damaged @ 50 → 250 to Loss–Damage.
	wo1, err := s.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(15), ReasonCode: "DAMAGED",
		Lines: []inventory.AdjustLine{{ItemID: gift.ID, Qty: dec.I(5), Note: "crushed in the store room"}}})
	if err != nil {
		t.Fatal(err)
	}
	if wo1.Status != "posted" || wo1.Kind != inventory.KindWriteOff || wo1.JournalID == nil {
		t.Fatalf("write-off 1 = %+v", wo1)
	}
	testkit.Eq(t, "write-off 1 value", wo1.TotalValue, "250")
	testkit.Eq(t, "Loss–Damage 5200", f.AccountBalance("5200"), "250")
	testkit.Eq(t, "gift boxes left", f.StockQty(gift.ID), "5")
	testkit.Eq(t, "gift box value", f.StockValue(gift.ID), "250")
	f.AssertInvariants()

	// Step 2: 2 Face Creams of lot FC-01 expired @ 300 → 600 to Loss–Expiry.
	wo2, err := s.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(15), ReasonCode: "EXPIRED",
		Lines: []inventory.AdjustLine{{ItemID: cream.ID, Qty: dec.I(2), LotNo: "FC-01"}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "write-off 2 value", wo2.TotalValue, "600")
	if len(wo2.Lines) != 1 || wo2.Lines[0].LotID != fc01 {
		t.Fatalf("write-off 2 lines = %+v", wo2.Lines)
	}
	testkit.Eq(t, "Loss–Expiry 5210", f.AccountBalance("5210"), "600")
	testkit.Eq(t, "Face Cream left", f.StockQty(cream.ID), "8")
	testkit.Eq(t, "Face Cream value", f.StockValue(cream.ID), "2400")
	testkit.Eq(t, "Inventory 1400", f.AccountBalance("1400"), "2650")
	// The period's profit drops by the two losses.
	testkit.Eq(t, "total losses", f.AccountBalance("5200").Add(f.AccountBalance("5210")), "850")
	f.AssertInvariants()

	// The loss documents are listed by kind.
	page, err := s.ListAdjustments(f.Ctx, inventory.AdjustmentFilter{CompanyID: f.CompanyID, Kind: inventory.KindWriteOff})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("write-off list: %v %d", err, len(page.Items))
	}
	// The lot is still on the expiry list with what is left.
	exp, _ = s.ExpiryList(f.Ctx, f.CompanyID, testkit.Day(15), 30)
	if len(exp) != 1 {
		t.Fatalf("expiry list after = %+v", exp)
	}
	testkit.Eq(t, "expiring qty after", exp[0].Qty, "8")
}

func TestAdjustInAndCancelReversal(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Candle"})
	f.Stock(it.ID, uuid.Nil, dec.I(10), dec.Zero, dec.I(1000)) // 10 @ 100

	// Found 2 at the average cost: Dr Inventory / Cr Inventory Gain.
	found, err := s.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ReasonCode: "FOUND",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(2)}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "found value", found.TotalValue, "200")
	testkit.Eq(t, "Inventory Gain 4210", f.AccountBalance("4210"), "-200")
	testkit.Eq(t, "qty", f.StockQty(it.ID), "12")
	f.AssertInvariants()

	// Theft of 3, posted, then cancelled: stock and accounts return to where they were.
	theft, err := s.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), ReasonCode: "THEFT",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(-3)}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "theft value", theft.TotalValue, "300")
	testkit.Eq(t, "qty after theft", f.StockQty(it.ID), "9")
	f.AssertInvariants()
	_, err = s.CancelAdjustment(f.Ctx, theft.ID, "")
	wantCode(t, "cancel without reason", err, "reason_required")
	c, err := s.CancelAdjustment(f.Ctx, theft.ID, "counted twice")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != "cancelled" {
		t.Fatalf("status = %s", c.Status)
	}
	testkit.Eq(t, "qty after cancel", f.StockQty(it.ID), "12")
	testkit.Eq(t, "value after cancel", f.StockValue(it.ID), "1200")
	testkit.Eq(t, "Inventory 1400", f.AccountBalance("1400"), "1200")
	f.AssertInvariants()
	_, err = s.CancelAdjustment(f.Ctx, theft.ID, "again")
	wantCode(t, "cancel twice", err, "wrong_status")
	// The original moves are kept: the ledger has the move and its counter-move.
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM inventory.stock_moves WHERE source_id = $1`, theft.ID).Scan(&n)
	})
	if n != 2 {
		t.Fatalf("moves of the cancelled document = %d, want 2", n)
	}

	// A draft does not move stock until it is posted.
	draft, err := s.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ReasonCode: "CORRECTION", Draft: true,
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(1), UnitCost: dp("100")}}})
	if err != nil {
		t.Fatal(err)
	}
	if draft.Status != "draft" {
		t.Fatalf("draft status = %s", draft.Status)
	}
	testkit.Eq(t, "qty with draft", f.StockQty(it.ID), "12")
	if _, err := s.PostAdjustment(f.Ctx, draft.ID); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "qty after posting draft", f.StockQty(it.ID), "13")
	f.AssertInvariants()

	// Removing more than is in stock is refused (negative stock is blocked).
	_, err = s.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6), ReasonCode: "THEFT",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(-100)}}})
	if err == nil {
		t.Fatal("negative stock accepted")
	}
	f.AssertInvariants()
}

func TestOpeningStockDocument(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Lipstick", Lots: true, Expiry: true})
	_, err := s.OpeningStock(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(1),
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(5)}}})
	wantCode(t, "opening without cost", err, "cost_required")
	exp := testkit.Day(200)
	doc, err := s.OpeningStock(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(1),
		Lines: []inventory.AdjustLine{
			{ItemID: it.ID, Qty: dec.I(5), UnitCost: dp("150"), LotNo: "L-A", ExpiryDate: &exp},
			{ItemID: it.ID, Qty: dec.I(3), UnitCost: dp("160"), LotNo: "L-B", ExpiryDate: &exp},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if doc.Kind != inventory.KindOpening || doc.Status != "posted" {
		t.Fatalf("opening doc = %+v", doc)
	}
	testkit.Eq(t, "opening value", doc.TotalValue, "1230")
	testkit.Eq(t, "Opening equity 3200", f.AccountBalance("3200"), "-1230")
	testkit.Eq(t, "qty", f.StockQty(it.ID), "8")
	f.AssertInvariants()
}

func TestReservations(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Name: "Perfume"})
	f.Stock(it.ID, uuid.Nil, dec.I(10), dec.Zero, dec.I(10000))
	order, line := uuid.New(), uuid.New()
	avail := func() dec.Decimal {
		var q dec.Decimal
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			q, err = inventory.Available(ctx, tx, f.CompanyID, it.ID, f.WarehouseID)
			return err
		})
		return q
	}
	reserve := func(qty string, src uuid.UUID) error {
		return pgxTx(f, func(ctx context.Context, tx pgx.Tx) error {
			_, err := inventory.Reserve(ctx, tx, inventory.ReserveInput{CompanyID: f.CompanyID, ItemID: it.ID, WarehouseID: f.WarehouseID,
				Qty: dec.S(qty), SourceType: "sales.order", SourceID: src, SourceLineID: line})
			return err
		})
	}
	if err := reserve("6", order); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "available after reserving 6", avail(), "4")
	testkit.Eq(t, "on hand unchanged", f.StockQty(it.ID), "10")
	wantCode(t, "over-reserve", reserve("5", uuid.New()), "insufficient_stock")
	if err := pgxTx(f, func(ctx context.Context, tx pgx.Tx) error {
		rs, err := inventory.Release(ctx, tx, "sales.order", order, line)
		if err == nil && len(rs) != 1 {
			t.Errorf("released %d reservations, want 1", len(rs))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "available after release", avail(), "10")

	// Expired reservations are released by the clean-up job.
	past := time.Now().Add(-time.Hour)
	if err := pgxTx(f, func(ctx context.Context, tx pgx.Tx) error {
		_, err := inventory.Reserve(ctx, tx, inventory.ReserveInput{CompanyID: f.CompanyID, ItemID: it.ID, WarehouseID: f.WarehouseID,
			Qty: dec.I(3), SourceType: "sales.quote", SourceID: uuid.New(), SourceLineID: uuid.New(), ExpiresAt: &past})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "available with a quote hold", avail(), "7")
	if err := pgxTx(f, func(ctx context.Context, tx pgx.Tx) error {
		n, err := inventory.ReleaseExpired(ctx, tx, f.CompanyID, time.Now())
		if err == nil && n != 1 {
			t.Errorf("expired released = %d, want 1", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "available after expiry", avail(), "10")
}

// Scenario 0: Shampoo at 70 with reorder level 75 is listed; an item at 100 is not.
func TestReorderList(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	shampoo := f.Item(inventory.ItemInput{Name: "Shampoo 200ml", CostPrice: dec.I(250), SalePrice: dec.I(320), ReorderLevel: dp("75")})
	cond := f.Item(inventory.ItemInput{Name: "Conditioner", ReorderLevel: dp("75")})
	soap := f.Item(inventory.ItemInput{Name: "Soap"}) // no reorder level
	f.Stock(shampoo.ID, uuid.Nil, dec.I(70), dec.Zero, dec.I(17500))
	f.Stock(cond.ID, uuid.Nil, dec.I(100), dec.Zero, dec.I(10000))
	f.Stock(soap.ID, uuid.Nil, dec.I(1), dec.Zero, dec.I(10))
	vendor := f.Vendor("Hair Supplies Ltd")
	if err := s.SetItemVendor(f.Ctx, shampoo.ID, inventory.ItemVendorInput{PartyID: vendor, LastPrice: dp("245"), Preferred: true}); err != nil {
		t.Fatal(err)
	}

	rows, err := s.ReorderList(f.Ctx, f.CompanyID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ItemID != shampoo.ID {
		t.Fatalf("reorder list = %+v", rows)
	}
	testkit.Eq(t, "on hand", rows[0].OnHand, "70")
	testkit.Eq(t, "suggested (2 × 75 − 70)", rows[0].SuggestedQty, "80")
	if rows[0].VendorID == nil || *rows[0].VendorID != vendor {
		t.Fatalf("preferred vendor = %v", rows[0].VendorID)
	}

	n, err := s.GenerateReorderSuggestions(f.Ctx, f.CompanyID)
	if err != nil || n != 1 {
		t.Fatalf("suggestions created = %d, %v", n, err)
	}
	countNotes := func() int {
		var c int
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM core.notifications WHERE company_id = $1 AND kind = 'inventory.stock.low' AND entity_id = $2`, f.CompanyID, shampoo.ID).Scan(&c)
		})
		return c
	}
	if c := countNotes(); c != 1 {
		t.Fatalf("low-stock notifications = %d, want 1", c)
	}
	// Running again does not notify twice.
	if n, err := s.GenerateReorderSuggestions(f.Ctx, f.CompanyID); err != nil || n != 0 {
		t.Fatalf("second run created %d, %v", n, err)
	}
	if c := countNotes(); c != 1 {
		t.Fatalf("notifications after second run = %d", c)
	}
	// Stock above the level again: off the list, the open suggestion is dismissed.
	if _, err := s.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ReasonCode: "FOUND",
		Lines: []inventory.AdjustLine{{ItemID: shampoo.ID, Qty: dec.I(10)}}}); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.ReorderList(f.Ctx, f.CompanyID)
	if len(rows) != 0 {
		t.Fatalf("reorder list after restock = %+v", rows)
	}
	if _, err := s.GenerateReorderSuggestions(f.Ctx, f.CompanyID); err != nil {
		t.Fatal(err)
	}
	var open int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM inventory.reorder_suggestions WHERE company_id = $1 AND status = 'open'`, f.CompanyID).Scan(&open)
	})
	if open != 0 {
		t.Fatalf("open suggestions = %d", open)
	}
	f.AssertInvariants()
}

func TestStockLedgerRunningBalance(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Notebook"})
	f.Stock(it.ID, uuid.Nil, dec.I(10), dec.Zero, dec.I(1000))
	if _, err := s.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ReasonCode: "FOUND",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(5), UnitCost: dp("100")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ReasonCode: "DAMAGED",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(3)}}}); err != nil {
		t.Fatal(err)
	}
	var rows []inventory.LedgerRow
	cursor := ""
	for i := 0; i < 5; i++ {
		page, err := s.StockLedger(f.Ctx, inventory.LedgerFilter{CompanyID: f.CompanyID, ItemID: it.ID, Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, page.Items...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(rows) != 3 {
		t.Fatalf("ledger rows = %d, want 3", len(rows))
	}
	for i, w := range []struct{ qty, bal, val string }{{"10", "10", "1000"}, {"5", "15", "1500"}, {"-3", "12", "1200"}} {
		testkit.Eq(t, "move qty", rows[i].Qty, w.qty)
		testkit.Eq(t, "running qty", rows[i].Balance, w.bal)
		testkit.Eq(t, "running value", rows[i].BalanceVal, w.val)
	}

	// Stock summary and detail agree with the ledger.
	sum, err := s.StockSummary(f.Ctx, inventory.StockFilter{CompanyID: f.CompanyID})
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Items) != 1 {
		t.Fatalf("summary rows = %+v", sum.Items)
	}
	testkit.Eq(t, "summary qty", sum.Items[0].Qty, "12")
	testkit.Eq(t, "summary value", sum.Items[0].Value, "1200")

	// The daily snapshot stores the balance per warehouse.
	var n int64
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		n, err = inventory.SnapshotDaily(ctx, tx, f.CompanyID, testkit.Day(3))
		return err
	})
	if n != 1 {
		t.Fatalf("snapshot rows = %d, want 1", n)
	}
}

func TestWeightCorrection(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	// Fish is counted in pieces and weighed in kg.
	fish := f.Item(inventory.ItemInput{Name: "Fish", Uom: "pcs", SecondaryUom: "kg", StdQty2PerQty: dec.S("1.5")})
	f.Stock(fish.ID, uuid.Nil, dec.I(10), dec.I(15), dec.I(5000))
	res, err := s.CorrectWeight(f.Ctx, inventory.WeightCorrection{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: fish.ID,
		Date: testkit.Day(2), ActualWeight: dec.I(14)})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "weight diff", res.Diff, "-1")
	testkit.Eq(t, "pieces unchanged", f.StockQty(fish.ID), "10")
	testkit.Eq(t, "kg after", f.StockQty2(fish.ID), "14")
	testkit.Eq(t, "value unchanged", f.StockValue(fish.ID), "5000")
	f.AssertInvariants()

	plain := f.Item(inventory.ItemInput{Name: "Plain"})
	_, err = s.CorrectWeight(f.Ctx, inventory.WeightCorrection{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: plain.ID,
		Date: testkit.Day(2), ActualWeight: dec.I(1)})
	wantCode(t, "weight of a single-unit item", err, "not_dual_unit")
}

// CSV import: good rows are imported, bad rows are reported and skipped.
func TestCSVImportItemsAndOpeningStock(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	f.Item(inventory.ItemInput{Code: "EXIST", Name: "Existing"})
	csv := "\xef\xbb\xbfname,code,barcode,unit,cost_price,sale_price,category,reorder_level\n" +
		"Hair Oil,HO-1,111,pcs,100,150,Hair,10\n" +
		",NO-NAME,,pcs,1,1,,\n" + // name missing
		"Face Wash,EXIST,,pcs,80,120,,\n" + // code already used
		"Body Lotion,BL-1,,litre,90,130,,\n" + // unknown unit
		"Lip Balm,LB-1,222,pcs,abc,60,Lips,\n" + // bad number
		"Hand Cream,HC-1,,pcs,70,99,Hair,5\n"
	job, err := s.UploadImport(f.Ctx, f.CompanyID, "items", "items.csv", []byte(csv))
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "validated" || job.TotalRows != 6 || job.OkRows != 2 || job.ErrorRows != 4 {
		t.Fatalf("job = %+v", job)
	}
	prev, err := s.PreviewImport(f.Ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prev.Rows) != 6 || prev.Rows[1].Errors["name"] == "" || prev.Rows[2].Errors["code"] == "" ||
		prev.Rows[3].Errors["unit"] == "" || prev.Rows[4].Errors["cost_price"] == "" || len(prev.Rows[5].Errors) != 0 {
		t.Fatalf("preview rows = %+v", prev.Rows)
	}
	done, err := s.CommitImport(f.Ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "committed" || done.OkRows != 2 || done.ErrorRows != 4 || len(done.Errors) < 4 {
		t.Fatalf("committed job = %+v", done)
	}
	_, err = s.CommitImport(f.Ctx, job.ID)
	wantCode(t, "commit twice", err, "already_committed")
	hit, err := s.Lookup(f.Ctx, f.CompanyID, "111")
	if err != nil || hit.Item.Code != "HO-1" {
		t.Fatalf("imported item lookup: %v %+v", err, hit.Item.Code)
	}
	testkit.Eq(t, "imported sale price", hit.Item.SalePrice, "150")
	cats, _ := s.ListCategories(f.Ctx, f.CompanyID)
	found := false
	for _, c := range cats {
		found = found || c.Name == "Hair"
	}
	if !found {
		t.Fatal("category Hair was not created by the import")
	}

	// Opening stock import.
	open := "item_code,qty,unit_cost,date\n" +
		"HO-1,20,100,2027-01-02\n" +
		"HC-1,10,70,2027-01-02\n" +
		"NOPE,5,1,2027-01-02\n" + // unknown item
		"HO-1,0,100,2027-01-02\n" // zero qty, and the same item twice
	job, err = s.UploadImport(f.Ctx, f.CompanyID, "opening_stock", "opening.csv", []byte(open))
	if err != nil {
		t.Fatal(err)
	}
	if job.OkRows != 2 || job.ErrorRows != 2 {
		t.Fatalf("opening job = %+v", job)
	}
	if done, err = s.CommitImport(f.Ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if done.OkRows != 2 {
		t.Fatalf("opening committed = %+v", done)
	}
	testkit.Eq(t, "Hair Oil stock", f.StockQty(hit.Item.ID), "20")
	testkit.Eq(t, "Hair Oil value", f.StockValue(hit.Item.ID), "2000")
	testkit.Eq(t, "Opening equity", f.AccountBalance("3200"), "-2700")
	f.AssertInvariants()

	// Excel files are refused with a clear message.
	_, err = s.UploadImport(f.Ctx, f.CompanyID, "items", "items.xlsx", []byte("PK\x03\x04rest-of-zip"))
	wantCode(t, "excel upload", err, "not_csv")
	_, err = s.UploadImport(f.Ctx, f.CompanyID, "widgets", "w.csv", []byte("a\n1\n"))
	if err == nil {
		t.Fatal("unknown import entity accepted")
	}
}

func TestRepostIsIdempotent(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Name: "Pen"})
	if _, err := post(f, in(it.ID, "10", "1000")); err != nil {
		t.Fatal(err)
	}
	if _, err := post(f, out(it.ID, "4")); err != nil {
		t.Fatal(err)
	}
	var poolID uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2`, f.CompanyID, it.ID).Scan(&poolID)
	})
	for i := 0; i < 2; i++ {
		var res inventory.RepostResult
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			res, err = inventory.Repost(ctx, tx, poolID, testkit.Day(1))
			return err
		})
		if !res.Delta.IsZero() {
			t.Fatalf("run %d: repost of consistent history changed value by %s", i, res.Delta)
		}
	}
	testkit.Eq(t, "value", f.StockValue(it.ID), "600")
}

// A receipt posted back-dated before a sale: the queue re-costs the pool at the right average and
// posts the difference to COGS against Inventory.
func TestRepostQueueRecostsBackdatedReceipt(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Name: "Ink"})
	move := func(day int, qty, value string) inventory.Move {
		m := inventory.Move{Date: testkit.Day(day), ItemID: it.ID, WarehouseID: f.WarehouseID, Qty: dec.S(qty), MoveType: "purchase",
			SourceType: "test", SourceID: uuid.New()}
		if value != "" {
			v := dec.S(value)
			m.Value = &v
		} else {
			m.MoveType = "sale"
		}
		return m
	}
	var poolID uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{move(1, "10", "1000")}); err != nil {
			return err
		}
		if _, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{move(3, "-4", "")}); err != nil { // costed at 100
			return err
		}
		// Day 2 receipt entered late: on day 3 the average should have been (1000 + 3000) / 20 = 200.
		if _, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{move(2, "10", "3000")}); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2`, f.CompanyID, it.ID).Scan(&poolID); err != nil {
			return err
		}
		return inventory.EnqueueRepost(ctx, tx, f.CompanyID, poolID, testkit.Day(2))
	})
	testkit.Eq(t, "value before repost", f.StockValue(it.ID), "3600")
	n, err := inventory.RunRepostQueue(f.Ctx, f.Pool, 10)
	if err != nil || n != 1 {
		t.Fatalf("repost queue ran %d jobs, %v", n, err)
	}
	testkit.Eq(t, "value after repost (16 @ 200)", f.StockValue(it.ID), "3200")
	testkit.Eq(t, "qty unchanged", f.StockQty(it.ID), "16")
	testkit.Eq(t, "Inventory credited with the difference", f.AccountBalance("1400"), "-400")
	if n, err := inventory.RunRepostQueue(f.Ctx, f.Pool, 10); err != nil || n != 0 {
		t.Fatalf("second run ran %d jobs, %v", n, err)
	}
}
