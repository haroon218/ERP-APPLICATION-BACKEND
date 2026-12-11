package reports

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// realDays is the range around the real date, for reports over timestamps the database sets
// (task completion, audit rows): test documents are dated January 2027, their clocks are now.
func realDays() Range {
	now := time.Now().UTC()
	return Range{From: day(now.AddDate(0, 0, -1)), To: day(now.AddDate(0, 0, 1))}
}

func wmsBin(t *testing.T, f *testkit.Fixture, s *wms.Service, code, binType string, seq int, capQty *dec.Decimal) wms.Bin {
	t.Helper()
	b, err := s.CreateBin(f.Ctx, wms.BinInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Level: "bin", Code: code, BinType: binType,
		PickSequence: seq, CapacityQty: capQty})
	if err != nil {
		t.Fatalf("bin %s: %v", code, err)
	}
	return b
}

func placeIn(f *testkit.Fixture, binID, itemID uuid.UUID, qty string) {
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return wms.ReceiveIntoBin(ctx, tx, wms.PlaceInput{CompanyID: f.CompanyID, BinID: binID, ItemID: itemID, Qty: d(qty)})
	})
}

// TestWarehouseReports: a short pick, two cartons shipped and delivered, a putaway waiting, a
// cycle count that finds 3 missing.
func TestWarehouseReports(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	ws := &wms.Service{Pool: f.Pool}
	s := &Service{Pool: f.Pool}
	p1 := wmsBin(t, f, ws, "P-01", wms.BinPick, 1, pd("20"))
	stg := wmsBin(t, f, ws, "STG", wms.BinStaging, 99, nil)
	rcv := wmsBin(t, f, ws, "RCV", wms.BinReceiving, 0, nil)
	b1 := wmsBin(t, f, ws, "B-01", wms.BinBulk, 2, pd("100"))
	wmsBin(t, f, ws, "B-02", wms.BinBulk, 3, nil) // the empty bin putaway goes to

	sp := f.Item(inventory.ItemInput{Code: "SP", Name: "Spice pack", Uom: "pcs", CostPrice: d("10")})
	pa := f.Item(inventory.ItemInput{Code: "PA", Name: "Pasta", Uom: "pcs", CostPrice: d("10")})
	cb := f.Item(inventory.ItemInput{Code: "CB", Name: "Cooking butter", Uom: "pcs", CostPrice: d("4")})
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.items SET weight = 2 WHERE id = $1`, sp.ID)
		return err
	})
	f.Stock(sp.ID, uuid.Nil, d("10"), dec.Zero, d("100"))
	placeIn(f, p1.ID, sp.ID, "10")
	f.Stock(pa.ID, uuid.Nil, d("20"), dec.Zero, d("200"))
	placeIn(f, rcv.ID, pa.ID, "20")
	f.Stock(cb.ID, uuid.Nil, d("50"), dec.Zero, d("200"))
	placeIn(f, b1.ID, cb.ID, "50")

	// Pick 12, only 10 there, the picker finds 7: short.
	order := ids.New()
	plan := must(ws.CreatePicks(f.Ctx, wms.PickRequest{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, StagingBinID: stg.ID,
		Orders: []wms.PickOrder{{SourceType: "sales.order", SourceID: order, Lines: []wms.PickLine{{LineID: ids.New(), ItemID: sp.ID, Qty: d("12")}}}}}))
	must(ws.ConfirmTask(f.Ctx, wms.ConfirmInput{TaskID: plan.Tasks[0].ID, Qty: d("7"), Short: true}))
	pack := func(qty string, weight *dec.Decimal) wms.Package {
		return must(ws.Pack(f.Ctx, wms.PackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, SourceType: "sales.order", SourceID: order, BinID: stg.ID,
			CartonType: "BOX-M", Weight: weight, Lines: []wms.PackLine{{ItemID: sp.ID, Qty: d(qty)}}}))
	}
	c1, c2 := pack("4", nil), pack("3", pd("7.5")) // 8 kg + 7.5 kg
	shp := must(ws.Ship(f.Ctx, wms.ShipInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), SourceType: "sales.order", SourceID: order,
		Carrier: "TCS", VehicleNo: "LEB-77", TrackingNo: "TRK-1001", PackageIDs: []uuid.UUID{c1.ID, c2.ID}}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		posted, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{{Date: testkit.Day(5), ItemID: sp.ID, WarehouseID: f.WarehouseID, Qty: d("-7"),
			MoveType: "sale", SourceType: "sales.delivery", SourceID: order}})
		if err != nil {
			return err
		}
		// The cost of the delivered goods leaves the Inventory account in the same transaction (I3).
		cost := posted[0].Value.Neg()
		_, err = acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(5), SourceType: "sales.delivery", SourceID: order,
			Memo: "Delivery cost", Lines: []acct.Line{acct.Dr(acct.RoleCOGS, cost), acct.Cr(acct.RoleInventory, cost)}})
		return err
	})
	if err := ws.ConfirmDelivery(f.Ctx, wms.PODInput{ShipmentID: shp.ID, PODRef: "POD-55", ReceivedBy: "Bilal"}); err != nil {
		t.Fatal(err)
	}

	// 12 of the 20 pasta in receiving get putaway tasks; nobody has done them yet.
	must(ws.CreatePutawayTasks(f.Ctx, wms.PutawayInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, FromBinID: rcv.ID,
		Lines: []wms.PutawayLine{{ItemID: pa.ID, Qty: d("12")}}}))

	// Cycle count of B-01: 47 butter found of 50 (loss 3 × 4 = 12).
	cnt := must(ws.CreateCount(f.Ctx, wms.CountInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(10), Kind: "cycle",
		TolerancePct: d("10"), BinIDs: []uuid.UUID{b1.ID}}))
	sheet := must(ws.CountSheet(f.Ctx, cnt.ID))
	must(ws.RecordCount(f.Ctx, wms.CountEntry{CountID: cnt.ID, LineID: sheet[0].LineID, Qty: d("47")}))
	must(ws.PostCount(f.Ctx, cnt.ID, testkit.Day(10)))
	f.AssertInvariants()

	// Inbound / outbound: one shipment of two cartons (7 units) on day 5, nothing received.
	io := must(s.InboundOutbound(f.Ctx, WMSFilter{Range: jan()}, PageReq{}))
	if len(io.Items) != 1 || io.Items[0].Date != "2027-01-05" || io.Items[0].Shipments != 1 || io.Items[0].LinesOut != 2 || io.Items[0].Receipts != 0 {
		t.Fatalf("inbound/outbound %+v", io.Items)
	}
	eq(t, "qty out", io.Items[0].QtyOut, "7")
	iot := io.Totals.(InOutTotals)
	eq(t, "total qty out", iot.QtyOut, "7")

	// Productivity: the owner finished one pick task, short, 7 units.
	pr := must(s.Productivity(f.Ctx, ProductivityFilter{Range: realDays()}, PageReq{}))
	if len(pr.Items) != 1 || pr.Items[0].WorkerName != "Owner" || pr.Items[0].TaskType != "pick" || pr.Items[0].Tasks != 1 || pr.Items[0].Short != 1 {
		t.Fatalf("productivity %+v", pr.Items)
	}
	eq(t, "picked", pr.Items[0].Qty, "7")
	if none := must(s.Productivity(f.Ctx, ProductivityFilter{Range: realDays(), TaskType: "putaway"}, PageReq{})); len(none.Items) != 0 {
		t.Errorf("putaway productivity %+v", none.Items)
	}

	// Putaway pending: 12 pasta from RCV.
	pp := must(s.PutawayPending(f.Ctx, PutawayPendingFilter{}, PageReq{}))
	sum := dec.Zero
	for _, x := range pp.Items {
		if x.ItemCode != "PA" || x.FromBin == nil || *x.FromBin != "RCV" {
			t.Errorf("putaway row %+v", x)
		}
		sum = sum.Add(x.Qty)
	}
	eq(t, "waiting putaway", sum, "12")
	if pt := pp.Totals.(PutawayPendingTotals); pt.Tasks != int64(len(pp.Items)) || pt.Tasks == 0 {
		t.Errorf("putaway totals %+v", pt)
	}

	// Bin utilization, in path order: B-01 47 of 100, B-02 empty, P-01 3 of 20 (6 kg), RCV 20, STG empty.
	bu := must(s.BinUtilization(f.Ctx, BinUtilizationFilter{}, PageReq{Limit: 2}))
	all := bu.Items
	for next := bu.NextCursor; next != ""; {
		pg := must(s.BinUtilization(f.Ctx, BinUtilizationFilter{}, PageReq{Cursor: next, Limit: 2}))
		all, next = append(all, pg.Items...), pg.NextCursor
	}
	if len(all) != 5 || all[0].Code != "B-01" || all[1].Code != "B-02" || all[2].Code != "P-01" || all[3].Code != "RCV" || all[4].Code != "STG" {
		t.Fatalf("bins %+v", all)
	}
	eq(t, "B-01 used", all[0].UsedQty, "47")
	eq(t, "B-01 %", *all[0].UsedQtyPct, "47")
	eq(t, "P-01 used", all[2].UsedQty, "3")
	eq(t, "P-01 %", *all[2].UsedQtyPct, "15")
	eq(t, "P-01 weight", all[2].UsedWeight, "6")
	eq(t, "RCV used", all[3].UsedQty, "20")
	if all[1].UsedQtyPct != nil || !all[1].UsedQty.IsZero() {
		t.Errorf("B-02 %+v", all[1])
	}
	if bt := bu.Totals.(BinUtilizationTotals); bt != (BinUtilizationTotals{Bins: 5, BinsInUse: 3, Empty: 2, Full: 0}) {
		t.Errorf("bin totals %+v", bt)
	}

	// Count variance.
	cv := must(s.CountVariance(f.Ctx, CountVarianceFilter{Range: jan()}, PageReq{}))
	if len(cv.Items) != 1 || cv.Items[0].DocNo != cnt.DocNo || cv.Items[0].BinCode == nil || *cv.Items[0].BinCode != "B-01" {
		t.Fatalf("count variance %+v", cv.Items)
	}
	x := cv.Items[0]
	eq(t, "system", x.SystemQty, "50")
	eq(t, "counted", *x.CountedQty, "47")
	eq(t, "variance", x.Variance, "-3")
	eq(t, "variance value", *x.VarianceValue, "-12")
	ct := cv.Totals.(CountVarianceTotals)
	eq(t, "loss value", *ct.LossValue, "12")
	eq(t, "gain value", *ct.GainValue, "0")

	// Dispatch.
	dp := must(s.Dispatch(f.Ctx, DispatchFilter{Range: jan(), Carrier: "tcs"}, PageReq{}))
	if len(dp.Items) != 1 || dp.Items[0].Status != "delivered" || dp.Items[0].Packages != 2 || dp.Items[0].PODRef == nil || *dp.Items[0].PODRef != "POD-55" {
		t.Fatalf("dispatch %+v", dp.Items)
	}
	eq(t, "weight", *dp.Items[0].Weight, "15.5")
	dt := dp.Totals.(DispatchTotals)
	if dt.Shipments != 1 || dt.Delivered != 1 || dt.Packages != 2 {
		t.Errorf("dispatch totals %+v", dt)
	}
	eq(t, "total weight", dt.Weight, "15.5")
	if other := must(s.Dispatch(f.Ctx, DispatchFilter{Range: jan(), Carrier: "DHL"}, PageReq{})); len(other.Items) != 0 {
		t.Errorf("DHL %+v", other.Items)
	}
}
