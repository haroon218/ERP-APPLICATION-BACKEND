package templates

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	posmod "github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/testkit"
)

// TestOpsBuiltins renders the built-in X report, Z report, kitchen ticket and packing slip from
// their sample data as HTML and as ESC/POS. (They are not in the golden list yet: run
// go test -run Golden -update after adding them there.)
func TestOpsBuiltins(t *testing.T) {
	cases := []struct {
		docType, paper string
		html           []string
		escpos         []string
		absent         []string // in neither
	}{
		{DocXReport, PaperThermal80,
			[]string{">X Report<", "X-T1-0031", "Till 1", "149,996.50", "98,496.50", "21,736.50", "Grocery", "Snapshot only"},
			[]string{"X REPORT", "X-T1-0031", "NET SALES", "149,996.50", "EXPECTED CASH", "21,736.50", "Cash x61"},
			[]string{"Counted cash", "21,686.50"}},
		{DocZReport, PaperThermal80,
			[]string{">Z Report<", "Z-T1-0031", "21,686.50", "-50.00", "POS-2027-000901", "Poultry"},
			[]string{"Z REPORT", "Z-T1-0031", "Counted cash", "21,686.50", "Variance (short)", "-50.00"},
			[]string{"Snapshot only"}},
		{DocZReport, PaperThermal58, []string{"Z-T1-0031", "paper-thermal58"}, nil, nil},
		{DocKOT, PaperThermal80,
			[]string{"KITCHEN", "T-12", "DINE IN", "Chicken Karahi (half)", "+ Less oil", "** One without mint", "Birthday table"},
			[]string{"KITCHEN", "Table T-12", "DINE IN", "Chicken Karahi (half)", "+ Less oil", "** One without mint", "Covers 4"},
			[]string{"1,850.00"}},
		{DocPackingSlip, PaperA4,
			[]string{">Packing Slip<", "DN-2027-000071", "SO-2027-000098", "Rahim General Store", "PKG-2027-000210", "Basmati Rice 5 kg", "L-0107", "TCS-77120034", "87.3"},
			[]string{"Packing Slip", "DN-2027-000071", "Order: SO-2027-000098", "Carton 1/2 PKG-2027-000210", "Carton 2/2", "lot L-0107", "Cartons 2", "Received by"},
			[]string{"1,850.00"}},
		{DocPackingSlip, PaperThermal80, []string{"Carton 1/2", "PKG-2027-000211", "Rahim General Store"}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.docType+"/"+c.paper, func(t *testing.T) {
			src, _, ok := BuiltinTemplate(c.docType, c.paper)
			if !ok {
				t.Fatalf("no built-in template")
			}
			data, ok := SampleData(c.docType, "en")
			if !ok {
				t.Fatal("no sample")
			}
			out, err := RenderBuiltin(c.docType, c.paper, "en", data)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(out, "<!DOCTYPE html>") || strings.Contains(out, "{{") || strings.Contains(out, "<script") || UnsafeHTML(src) != "" {
				t.Errorf("not a clean document")
			}
			for _, s := range c.html {
				if !strings.Contains(out, s) {
					t.Errorf("html is missing %q", s)
				}
			}
			if c.escpos == nil {
				return
			}
			job, err := ESCPOSFor(c.docType, data, ESCPOSOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(job, []byte{0x1B, 0x40}) || !bytes.Contains(job, []byte{0x1D, 0x56}) {
				t.Errorf("escpos job does not start with ESC @ or has no cut")
			}
			for _, s := range c.escpos {
				if !bytes.Contains(job, []byte(s)) {
					t.Errorf("escpos job is missing %q", s)
				}
			}
			for _, s := range c.absent {
				if strings.Contains(out, s) || bytes.Contains(job, []byte(s)) {
					t.Errorf("%q should not be printed", s)
				}
			}
		})
	}

	// The kitchen does not get the company block, the drawer is never kicked, and a voided line is marked.
	k := sampleKOT("en")
	k.Lines[1].Void = true
	job := KOTESCPOS(k, ESCPOSOptions{OpenDrawer: true})
	if bytes.Contains(job, []byte("Demo Traders")) || bytes.Contains(job, []byte{0x1B, 0x70}) {
		t.Error("kitchen ticket printed the company block or kicked the drawer")
	}
	if !bytes.Contains(job, []byte("VOID 4 x Garlic Naan")) {
		t.Errorf("voided line is not marked: %q", job)
	}
	// Urdu labels and right-to-left for the shift report.
	ur, _ := SampleData(DocZReport, "ur")
	out, err := RenderBuiltin(DocZReport, PaperThermal80, "ur", ur)
	if err != nil || !strings.Contains(out, `dir="rtl"`) || !strings.Contains(out, "زیڈ رپورٹ") || !strings.Contains(out, "خالص فروخت") {
		t.Errorf("urdu z report: %v", err)
	}

	for _, d := range []string{DocXReport, DocZReport, DocKOT, DocPackingSlip} {
		if !hasESCPOS(d) || len(PrintPermissions(d)) == 0 || !ValidDocType(d) {
			t.Errorf("%s: escpos %v, permissions %v, valid %v", d, hasESCPOS(d), PrintPermissions(d), ValidDocType(d))
		}
		if f, ok := Schema(d); !ok || len(f) < 10 {
			t.Errorf("%s schema: %d fields", d, len(f))
		}
	}
	if _, ok := LoaderFor(DocKOT); ok {
		t.Error("KOT has no loader until restaurant mode exists")
	}
	for _, d := range []string{DocXReport, DocZReport, DocPackingSlip} {
		if _, ok := LoaderFor(d); !ok {
			t.Errorf("%s has no loader", d)
		}
	}
}

// TestPrintShiftReportsAndPackingSlip prints the X and Z reports of a real POS shift and the
// packing slip of a real delivery and of a sales order packed in the warehouse.
func TestPrintShiftReportsAndPackingSlip(t *testing.T) {
	defer failOnPanic(t)
	f := testkit.StandardCompany(t)
	x := postDocuments(t, f)
	api := newAPI(t, f, nil)
	ctx := f.Ctx

	var shiftID, taskID, stagingID uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT id FROM pos.shifts WHERE company_id = $1 AND status = 'open'`, f.CompanyID).Scan(&shiftID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM wms.tasks WHERE wave_id = $1 AND task_type = 'pick'`, x.wave.ID).Scan(&taskID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT id FROM wms.bins WHERE company_id = $1 AND code = 'STG'`, f.CompanyID).Scan(&stagingID)
	})

	// X report of the open shift: one POS receipt of 3 bags at 200.
	var xr ShiftReport
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		v, err := loadXReport(ctx, tx, shiftID)
		if err != nil {
			return err
		}
		xr = v.(ShiftReport)
		// No Z report while the shift is open.
		_, err = loadZReport(ctx, tx, shiftID)
		if ae, ok := err.(*apperr.Error); !ok || ae.Code != "shift_open" {
			t.Errorf("z report of an open shift: %v", err)
		}
		return nil
	})
	if xr.Receipts != 1 || !xr.NetSales.Equal(dm("600")) || xr.Status != "open" || xr.Register != x.registerName || xr.Counted ||
		!strings.HasPrefix(xr.DocNo, "X-T1-") || xr.FirstReceipt != x.posSale.DocNo || xr.Company.Name == "" {
		t.Fatalf("x report: %+v", xr)
	}
	if len(xr.Tenders) != 1 || xr.Tenders[0].Method != "Cash" {
		t.Errorf("x report tenders: %+v", xr.Tenders)
	}

	// Close the shift counting 50 less than expected; the Z report keeps the count.
	counted := xr.ExpectedCash.Sub(dm("50"))
	ps := &posmod.Service{Pool: f.Pool}
	must(ps.CloseShift(ctx, posmod.CloseShiftInput{ShiftID: shiftID, Denominations: []posmod.Denomination{{Value: counted, Count: 1}}}))
	var zr ShiftReport
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		v, err := loadZReport(ctx, tx, shiftID)
		zr, _ = v.(ShiftReport)
		return err
	})
	if !zr.Counted || !zr.CountedCash.Equal(counted) || !zr.Variance.Equal(dm("-50")) || !zr.NetSales.Equal(xr.NetSales) ||
		zr.Status != "closed" || zr.ClosedAt.IsZero() || !strings.HasPrefix(zr.DocNo, "Z-T1-") {
		t.Fatalf("z report: %+v", zr)
	}

	// Pack the wave's 4 bags into one carton for the sales order.
	ws := &wms.Service{Pool: f.Pool}
	must(ws.ConfirmTask(ctx, wms.ConfirmInput{TaskID: taskID, Qty: dm("4")}))
	weight := dm("21")
	pkg := must(ws.Pack(ctx, wms.PackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, SourceType: "sales.order", SourceID: x.pickOrder.ID,
		BinID: stagingID, CartonType: "BOX-L", Weight: &weight, Lines: []wms.PackLine{{ItemID: x.riceID, Qty: dm("4")}}}))

	cases := []printCase{
		{name: "x report", docType: DocXReport, id: shiftID,
			html:   []string{"X Report", x.registerName, "600.00", x.posSale.DocNo},
			escpos: []string{"X REPORT", "NET SALES", "600.00", "EXPECTED CASH"}},
		{name: "z report", docType: DocZReport, id: shiftID,
			html:   []string{"Z Report", x.registerName, "600.00", "-50.00"},
			escpos: []string{"Z REPORT", "Counted cash", "Variance (short)", "-50.00"}},
		{name: "packing slip of an order", docType: DocPackingSlip, id: x.pickOrder.ID,
			html:   []string{"Packing Slip", x.pickOrder.DocNo, pkg.DocNo, "Rahim Store", "Basmati Rice 5kg", "BOX-L", "21"},
			escpos: []string{x.pickOrder.DocNo, "Carton 1/1 " + pkg.DocNo, "RICE-5KG", "Cartons 1"}},
		// The delivery went out without warehouse shipping: its lines print as one carton.
		{name: "packing slip of a delivery", docType: DocPackingSlip, id: x.delivery.ID,
			html:   []string{x.delivery.DocNo, x.order.DocNo, "Rahim Store", "Basmati Rice 5kg"},
			escpos: []string{x.delivery.DocNo, "Order: " + x.order.DocNo, "Carton 1/1", "Cartons 1"}},
	}
	other := testkit.NewCompany(t, testkit.Options{})
	stranger := newAPI(t, other, nil)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := map[string]any{"doc_type": c.docType, "id": c.id}
			w := api.do("POST", "/print", body)
			if w.Code != http.StatusOK {
				t.Fatalf("html: %d %s", w.Code, w.Body)
			}
			out := w.Body.String()
			for _, s := range c.html {
				if !strings.Contains(out, s) {
					t.Errorf("html is missing %q", s)
				}
			}
			body["output"] = "escpos"
			w = api.do("POST", "/print", body)
			if w.Code != http.StatusOK || !bytes.HasPrefix(w.Body.Bytes(), []byte{0x1B, 0x40}) {
				t.Fatalf("escpos: %d %s", w.Code, w.Body)
			}
			for _, s := range c.escpos {
				if !strings.Contains(w.Body.String(), s) {
					t.Errorf("escpos job is missing %q", s)
				}
			}
			delete(body, "output")
			if w := stranger.do("POST", "/print", body); w.Code != http.StatusNotFound {
				t.Errorf("other tenant: %d %s", w.Code, w.Body)
			}
		})
	}

	// A sales order with nothing packed has no packing slip.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := loadPackingSlip(ctx, tx, uuid.New())
		if ae, ok := err.(*apperr.Error); !ok || ae.Status != http.StatusNotFound {
			t.Errorf("unknown id: %v", err)
		}
		return nil
	})
}
