package reports

import (
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// mrpShortageRows indexes a page of the report by item name.
func mrpShortageRows(p Page[MRPShortageRow]) map[string]MRPShortageRow {
	out := map[string]MRPShortageRow{}
	for _, r := range p.Items {
		out[r.ItemName] = r
	}
	return out
}

func mrpShortageNames(p Page[MRPShortageRow]) []string {
	out := make([]string, len(p.Items))
	for i, r := range p.Items {
		out[i] = r.ItemName
	}
	return out
}

// mfg.mrp_shortage lists the suggestions of an MRP run (the latest finished run by default):
// demand against stock on hand and coming, the quantity to buy or make, and its status.
//
// 8 fans are ordered for 10 January and 2 are in stock: 6 are made, each with a motor (none in
// stock). Gears have a reorder level of 10 and 4 in stock: 6 are bought now.
func TestMRPShortageReport(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &Service{Pool: f.Pool}
	mf := &mfg.Service{Pool: f.Pool}

	empty, err := s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID}, PageReq{})
	if err != nil || len(empty.Items) != 0 {
		t.Fatalf("before any run: %+v %v", empty, err)
	}

	ten := d("10")
	motor := f.Item(inventory.ItemInput{Name: "Motor", Uom: "pcs"})
	gear := f.Item(inventory.ItemInput{Name: "Gear", Uom: "pcs", ReorderLevel: &ten})
	f.Stock(gear.ID, uuid.Nil, d("4"), dec.Zero, d("40"))
	fan := f.Item(inventory.ItemInput{Name: "Fan", Uom: "pcs", SalePrice: d("2000")})
	f.Stock(fan.ID, uuid.Nil, d("2"), dec.Zero, d("2000"))
	must(mf.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: fan.ID, Lines: []mfg.BomLineInput{{ItemID: motor.ID, Qty: d("1")}}}))
	kamran := f.Customer("Kamran", d("1000000"), 30)
	price := d("2000")
	must((&sales.Service{Pool: f.Pool}).CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: kamran, WarehouseID: f.WarehouseID,
		Date: testkit.Day(1), ExpectedDate: testkit.Day(10), AllowBackorder: true, OverrideCredit: true,
		Lines: []sales.OrderLine{{ItemID: fan.ID, Qty: d("8"), UnitPrice: &price}}}))
	run1 := must(mf.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1)}))

	page := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID}, PageReq{}))
	if got := mrpShortageNames(page); len(got) != 3 || got[0] != "Gear" { // needed now, before the fans and motors of 10 January
		t.Fatalf("rows %v", got)
	}
	rows := mrpShortageRows(page)
	for _, c := range []struct {
		name, need, required, onHand, available, reorder, shortage, kind string
	}{
		{"Gear", "2027-01-01", "0", "4", "4", "10", "6", "purchase"},
		{"Fan", "2027-01-10", "8", "2", "2", "0", "6", "produce"},
		{"Motor", "2027-01-10", "6", "0", "0", "0", "6", "purchase"},
	} {
		r := rows[c.name]
		if r.NeedDate != c.need || r.Suggestion != c.kind || r.Status != "open" || r.Uom != "pcs" || r.SuggestionID == uuid.Nil {
			t.Errorf("%s: %+v", c.name, r)
		}
		eq(t, c.name+" required", r.Demand, c.required)
		eq(t, c.name+" on hand", r.OnHand, c.onHand)
		eq(t, c.name+" incoming", r.Incoming, "0")
		eq(t, c.name+" available", r.Available, c.available)
		eq(t, c.name+" reorder level", r.ReorderLevel, c.reorder)
		eq(t, c.name+" shortage", r.Shortage, c.shortage)
	}
	tot, _ := page.Totals.(MRPShortageTotals)
	if tot.RunID == nil || *tot.RunID != run1.RunID || tot.RunDate == nil || *tot.RunDate != "2027-01-01" ||
		tot.Suggestions != 3 || tot.Purchase != 2 || tot.Produce != 1 {
		t.Fatalf("totals %+v", page.Totals)
	}

	// Filters and keyset paging.
	if p := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID, Kind: "purchase"}, PageReq{})); len(p.Items) != 2 ||
		p.Totals.(MRPShortageTotals).Suggestions != 2 {
		t.Errorf("purchases only: %v", mrpShortageNames(p))
	}
	if _, err := s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID, Kind: "repair"}, PageReq{}); apperr.Code(err) != "invalid_query" {
		t.Errorf("unknown kind: %v", err)
	}
	p1 := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID}, PageReq{Limit: 2}))
	if len(p1.Items) != 2 || p1.NextCursor == "" {
		t.Fatalf("first page: %v next %q", mrpShortageNames(p1), p1.NextCursor)
	}
	p2 := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID}, PageReq{Limit: 2, Cursor: p1.NextCursor}))
	if len(p2.Items) != 1 || p2.NextCursor != "" || p2.Items[0].SuggestionID == p1.Items[1].SuggestionID {
		t.Fatalf("second page: %v next %q", mrpShortageNames(p2), p2.NextCursor)
	}

	// The gears are converted into a draft purchase order: their suggestion is accepted.
	acme := f.Vendor("Acme")
	must(mf.ConvertSuggestions(f.Ctx, mfg.ConvertInput{CompanyID: f.CompanyID, SuggestionIDs: []uuid.UUID{rows["Gear"].SuggestionID}, VendorID: acme}))
	if p := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID, Status: "accepted"}, PageReq{})); len(p.Items) != 1 || p.Items[0].ItemName != "Gear" {
		t.Errorf("accepted: %v", mrpShortageNames(p))
	}
	if p := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID, Status: "open"}, PageReq{})); len(p.Items) != 2 {
		t.Errorf("open: %v", mrpShortageNames(p))
	}

	// A later run is the default; the earlier one can still be asked for by id.
	run2 := must(mf.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(2)}))
	latest := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID}, PageReq{}))
	if lt := latest.Totals.(MRPShortageTotals); *lt.RunID != run2.RunID || *lt.RunDate != "2027-01-02" || lt.Suggestions != int64(len(run2.Suggestions)) {
		t.Errorf("latest run totals %+v", lt)
	}
	for _, r := range latest.Items {
		if r.Status != "open" {
			t.Errorf("a suggestion of the new run is %s: %+v", r.Status, r)
		}
	}
	if p := must(s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID, RunID: run1.RunID}, PageReq{})); len(p.Items) != 3 ||
		mrpShortageRows(p)["Gear"].Status != "accepted" {
		t.Errorf("first run by id: %+v", p.Items)
	}
	if _, err := s.MRPShortage(f.Ctx, MRPShortageFilter{CompanyID: f.CompanyID, RunID: uuid.New()}, PageReq{}); apperr.Code(err) != "not_found" {
		t.Errorf("unknown run: %v", err)
	}

	// Through the catalog: CSV with the report's columns, and the manufacturing reports permission.
	h := s.Routes()
	recs := runCSV(t, h, f.Ctx, "/run/mfg.mrp_shortage?format=csv&run_id="+run1.RunID.String())
	if len(recs) != 4 {
		t.Fatalf("csv %v", recs)
	}
	if r := rowWith(recs, "Item", "Motor"); r < 0 || cell(t, recs, r, "Need date") != "2027-01-10" || cell(t, recs, r, "Required") != "6" ||
		cell(t, recs, r, "Shortage") != "6" || cell(t, recs, r, "Suggestion") != "purchase" || cell(t, recs, r, "Status") != "open" || cell(t, recs, r, "Unit") != "pcs" {
		t.Errorf("motor csv %v", recs)
	}
	if r := rowWith(recs, "Item", "Gear"); r < 0 || cell(t, recs, r, "Reorder level") != "10" || cell(t, recs, r, "Status") != "accepted" {
		t.Errorf("gear csv %v", recs)
	}
	if recs := runCSV(t, h, f.Ctx, "/run/mfg.mrp_shortage?format=csv&kind=produce"); len(recs) != 2 || cell(t, recs, 1, "Item") != "Fan" {
		t.Errorf("produce csv %v", recs)
	}
	if rec := call(t, h, as(f, PermInventory, PermExport), "/run/mfg.mrp_shortage?format=csv"); rec.Code != http.StatusForbidden {
		t.Errorf("without %s: %d", PermMfg, rec.Code)
	}
	if rec := call(t, h, as(f, PermMfg, PermExport), "/run/mfg.mrp_shortage?format=csv"); rec.Code != http.StatusOK {
		t.Errorf("with %s: %d %s", PermMfg, rec.Code, rec.Body.String())
	}
}
