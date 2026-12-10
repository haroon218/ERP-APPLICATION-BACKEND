package mfg_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/testkit"
)

// call sends a request to the mfg router as the fixture's user and decodes the JSON answer into T.
func call[T any](t *testing.T, f *testkit.Fixture, h http.Handler, method, path string, body any) (int, T) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf).WithContext(f.Ctx)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out T
	if rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body.String())
		}
	}
	return rec.Code, out
}

// pages follows next_cursor until the last page and returns every page.
func pages[T any](t *testing.T, f *testkit.Fixture, h http.Handler, path string) [][]T {
	t.Helper()
	var out [][]T
	cursor := ""
	for i := 0; i < 20; i++ {
		p := path
		if cursor != "" {
			sep := "&"
			if !bytes.ContainsRune([]byte(p), '?') {
				sep = "?"
			}
			p += sep + "cursor=" + url.QueryEscape(cursor)
		}
		code, page := call[httpx.Page[T]](t, f, h, http.MethodGet, p, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d", p, code)
		}
		out = append(out, page.Items)
		if page.NextCursor == "" {
			return out
		}
		cursor = page.NextCursor
	}
	t.Fatalf("GET %s: more than 20 pages", path)
	return nil
}

func day(n int) string { return testkit.Day(n).Format("2006-01-02") }

type docRef struct {
	id   uuid.UUID
	date time.Time
}

// newestFirst orders documents the way the lists must: (doc_date, id) DESC.
func newestFirst(in ...docRef) []uuid.UUID {
	docs := append([]docRef(nil), in...) // never reorder the caller's slice
	sort.Slice(docs, func(a, b int) bool {
		if !docs[a].date.Equal(docs[b].date) {
			return docs[a].date.After(docs[b].date)
		}
		return docs[a].id.String() > docs[b].id.String()
	})
	out := make([]uuid.UUID, len(docs))
	for i, d := range docs {
		out[i] = d.id
	}
	return out
}

func idsOf(rows []mfg.TransformationSummary) []uuid.UUID {
	out := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

func sameIDs(t *testing.T, what string, got, want []uuid.UUID) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d rows, want %d", what, len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: row %d is %s, want %s", what, i, got[i], want[i])
		}
	}
}

func TestTransformationListDetailAndCancelEndpoints(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	s := svc(f)
	h := s.Routes()
	assemble := func(qty string, n int) docRef {
		r := ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(n), ItemID: g.set.ID, Qty: d(qty)}))
		return docRef{r.ID, testkit.Day(n)}
	}
	a1, a2, a3 := assemble("2", 3), assemble("3", 5), assemble("1", 5)
	rice := stocked(f, "Rice Sack", "kg", "50", "5000")
	clean := f.Item(inventory.ItemInput{Name: "Cleaned Rice", Uom: "kg"})
	br := ok(s.BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6),
		Input: mfg.InputLine{ItemID: rice.ID, Qty: d("50")}, Outputs: []mfg.OutputLine{{ItemID: clean.ID, Qty: d("50")}}}))
	b := docRef{br.ID, testkit.Day(6)}
	ur := ok(s.Unpack(f.Ctx, mfg.UnpackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(7), ItemID: g.set.ID, Qty: d("1")}))
	u := docRef{ur.ID, testkit.Day(7)}
	f.AssertInvariants()

	// All documents, two per page, newest first.
	got := pages[mfg.TransformationSummary](t, f, h, "/transformations?limit=2")
	if len(got) != 3 || len(got[0]) != 2 || len(got[1]) != 2 || len(got[2]) != 1 {
		t.Fatalf("page sizes: %v", got)
	}
	var all []mfg.TransformationSummary
	for _, p := range got {
		all = append(all, p...)
	}
	sameIDs(t, "all transformations", idsOf(all), newestFirst(a1, a2, a3, b, u))
	if all[0].Kind != mfg.KindDisassemble || all[0].MainItemName != "Bridal Gift Set" || all[0].DocNo == "" {
		t.Errorf("unpack row: %+v", all[0])
	}
	eq(t, "unpack row qty", all[0].MainQty, "1")

	// Filters.
	sameIDs(t, "kind=assemble", idsOf(pages[mfg.TransformationSummary](t, f, h, "/transformations?kind=assemble")[0]), newestFirst(a1, a2, a3))
	sameIDs(t, "item=rice", idsOf(pages[mfg.TransformationSummary](t, f, h, "/transformations?item_id="+rice.ID.String())[0]), newestFirst(b))
	sameIDs(t, "item=necklace (input of assemblies, output of the unpack)",
		idsOf(pages[mfg.TransformationSummary](t, f, h, "/transformations?item_id="+g.necklace.ID.String())[0]), newestFirst(a1, a2, a3, u))
	sameIDs(t, "date range", idsOf(pages[mfg.TransformationSummary](t, f, h, "/transformations?from="+day(5)+"&to="+day(6))[0]), newestFirst(a2, a3, b))
	if code, _ := call[map[string]any](t, f, h, http.MethodGet, "/transformations?kind=melt", nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad kind: %d", code)
	}
	if code, _ := call[map[string]any](t, f, h, http.MethodGet, "/transformations?cursor=garbage", nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad cursor: %d", code)
	}

	// Detail.
	code, doc := call[mfg.TransformationDoc](t, f, h, http.MethodGet, "/transformations/"+u.id.String(), nil)
	if code != http.StatusOK || doc.Kind != mfg.KindDisassemble || len(doc.Inputs) != 1 || len(doc.Outputs) != 5 {
		t.Fatalf("GET unpack: %d %+v", code, doc)
	}
	if doc.Inputs[0].ItemCode != g.set.Code || doc.Outputs[0].ItemName != "Necklace" || doc.RefTransformationID == uuid.Nil {
		t.Errorf("unpack detail: %+v", doc)
	}
	eq(t, "unpack loss", doc.LossCost, "40")
	if code, _ := call[map[string]any](t, f, h, http.MethodGet, "/transformations/"+uuid.New().String(), nil); code != http.StatusNotFound {
		t.Fatalf("unknown document: %d", code)
	}

	// Cancel with a reason, and without a body.
	code, doc = call[mfg.TransformationDoc](t, f, h, http.MethodPost, "/transformations/"+u.id.String()+"/cancel", map[string]any{"reason": "kept as a set", "date": testkit.Day(8)})
	if code != http.StatusOK || doc.Status != "cancelled" || doc.CancelReason != "kept as a set" {
		t.Fatalf("POST cancel: %d %+v", code, doc.TransformationSummary)
	}
	f.AssertInvariants()
	code, doc = call[mfg.TransformationDoc](t, f, h, http.MethodPost, "/transformations/"+b.id.String()+"/cancel", nil)
	if code != http.StatusOK || doc.Status != "cancelled" {
		t.Fatalf("POST cancel without a body: %d", code)
	}
	f.AssertInvariants()
	eq(t, "rice back", f.StockQty(rice.ID), "50")
	if code, _ := call[map[string]any](t, f, h, http.MethodPost, "/transformations/"+b.id.String()+"/cancel", nil); code != http.StatusConflict {
		t.Fatalf("cancel twice: %d", code)
	}
	sameIDs(t, "status=cancelled", idsOf(pages[mfg.TransformationSummary](t, f, h, "/transformations?status=cancelled")[0]), newestFirst(b, u))
	sameIDs(t, "status=posted", idsOf(pages[mfg.TransformationSummary](t, f, h, "/transformations?status=posted")[0]), newestFirst(a1, a2, a3))

	// Sets 6 − 1 unpacked + 1 back = 6; cancelling the newest assembly leaves 5.
	if code, _ := call[mfg.TransformationDoc](t, f, h, http.MethodPost, "/transformations/"+a3.id.String()+"/cancel", map[string]any{}); code != http.StatusOK {
		t.Fatalf("cancel a3: %d", code)
	}
	f.AssertInvariants()
	eq(t, "sets", f.StockQty(g.set.ID), "5")
	eq(t, "sets value", f.StockValue(g.set.ID), "11500")
}

func TestWorkOrderAndSubcontractLists(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	s := svc(f)
	h := s.Routes()
	var wos []docRef
	for _, n := range []int{2, 3, 3, 4} {
		wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(n), ItemID: g.set.ID, Qty: d("2")}))
		wos = append(wos, docRef{wo.ID, testkit.Day(n)})
	}
	ok(s.ReleaseWorkOrder(f.Ctx, wos[1].id))
	ok(s.CancelWorkOrder(f.Ctx, wos[0].id))
	woIDs := func(rows []mfg.WorkOrderSummary) []uuid.UUID {
		out := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			out[i] = r.ID
		}
		return out
	}
	got := pages[mfg.WorkOrderSummary](t, f, h, "/work-orders?limit=3")
	if len(got) != 2 {
		t.Fatalf("work order pages: %d", len(got))
	}
	sameIDs(t, "work orders", woIDs(append(got[0], got[1]...)), newestFirst(wos...))
	if got[0][0].ItemName != "Bridal Gift Set" || got[0][0].DocNo == "" {
		t.Errorf("work order row: %+v", got[0][0])
	}
	eq(t, "standard cost on the row", got[0][0].StandardCost, "4600")
	sameIDs(t, "released", woIDs(pages[mfg.WorkOrderSummary](t, f, h, "/work-orders?status=released")[0]), []uuid.UUID{wos[1].id})
	sameIDs(t, "planned", woIDs(pages[mfg.WorkOrderSummary](t, f, h, "/work-orders?status=planned")[0]), newestFirst(wos[2], wos[3]))
	sameIDs(t, "date range", woIDs(pages[mfg.WorkOrderSummary](t, f, h, "/work-orders?from="+day(3)+"&to="+day(3))[0]), newestFirst(wos[1], wos[2]))
	if code, _ := call[map[string]any](t, f, h, http.MethodGet, "/work-orders?status=lost", nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad status: %d", code)
	}

	tailor := f.Vendor("Tailor")
	weaver := f.Vendor("Weaver")
	fabric := stocked(f, "Fabric", "m", "30", "3000")
	shirt := f.Item(inventory.ItemInput{Name: "Shirt"})
	send := func(vendor uuid.UUID, n int) docRef {
		o := ok(s.SendSubcontract(f.Ctx, mfg.SubcontractInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(n), VendorID: vendor,
			ItemID: shirt.ID, Qty: d("5"), FeePerUnit: d("50"), Materials: []mfg.InputLine{{ItemID: fabric.ID, Qty: d("10")}}}))
		return docRef{o.ID, testkit.Day(n)}
	}
	o1, o2, o3 := send(tailor, 2), send(weaver, 3), send(tailor, 4)
	ok(s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: o1.id, Date: testkit.Day(5), Qty: d("5")}))
	f.AssertInvariants()
	scIDs := func(rows []mfg.SubcontractOrder) []uuid.UUID {
		out := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			out[i] = r.ID
		}
		return out
	}
	sp := pages[mfg.SubcontractOrder](t, f, h, "/subcontract-orders?limit=2")
	sameIDs(t, "subcontract orders", scIDs(append(sp[0], sp[1]...)), newestFirst(o1, o2, o3))
	first := sp[0][0]
	if first.VendorName != "Tailor" || first.ItemName != "Shirt" || first.Status != "sent" {
		t.Errorf("subcontract row: %+v", first)
	}
	eq(t, "fee on the row", first.FeePerUnit, "50")
	sameIDs(t, "vendor=tailor", scIDs(pages[mfg.SubcontractOrder](t, f, h, "/subcontract-orders?vendor_id="+tailor.String())[0]), newestFirst(o1, o3))
	sameIDs(t, "status=received", scIDs(pages[mfg.SubcontractOrder](t, f, h, "/subcontract-orders?status=received")[0]), []uuid.UUID{o1.id})
}

func TestBomList(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	s := svc(f)
	h := s.Routes()
	v1 := ok(s.DefaultBom(f.Ctx, f.CompanyID, g.set.ID))
	v2 := ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: g.set.ID,
		Lines:   []mfg.BomLineInput{{ItemID: g.necklace.ID, Qty: d("1")}, {ItemID: g.box.ID, Qty: d("1"), IsPacking: true}},
		Charges: []mfg.BomChargeInput{{AmountPerUnit: d("25")}}}))
	alpha := f.Item(inventory.ItemInput{Name: "Alpha Kit", ItemType: "kit"})
	ak := ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: alpha.ID, Lines: []mfg.BomLineInput{{ItemID: g.ring.ID, Qty: d("2")}}}))
	bomIDs := func(rows []mfg.Bom) []uuid.UUID {
		out := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			out[i] = r.ID
		}
		return out
	}

	// The assembly screen: current recipes, one per page, with component codes and names.
	act := pages[mfg.Bom](t, f, h, "/boms?status=active&limit=1")
	if len(act) != 2 {
		t.Fatalf("active recipe pages: %d", len(act))
	}
	sameIDs(t, "active recipes by product name", bomIDs(append(act[0], act[1]...)), []uuid.UUID{ak.ID, v2.ID})
	b := act[1][0]
	if b.ItemName != "Bridal Gift Set" || b.ItemCode != g.set.Code || b.Version != 2 || !b.IsDefault || len(b.Lines) != 2 || len(b.Charges) != 1 {
		t.Fatalf("active gift set recipe: %+v", b)
	}
	if b.Lines[0].ItemName != "Necklace" || b.Lines[0].ItemCode != g.necklace.Code || b.Lines[1].ItemName != "Gift Box" || !b.Lines[1].IsPacking {
		t.Errorf("recipe lines: %+v", b.Lines)
	}
	eq(t, "labor per set", b.Charges[0].AmountPerUnit, "25")
	if a := act[0][0]; len(a.Lines) != 1 || a.Lines[0].ItemName != "Ring" {
		t.Errorf("alpha kit lines: %+v", a.Lines)
	}

	sameIDs(t, "gift set, all versions", bomIDs(pages[mfg.Bom](t, f, h, "/boms?item_id="+g.set.ID.String())[0]), []uuid.UUID{v1.ID, v2.ID})
	sameIDs(t, "gift set, active", bomIDs(pages[mfg.Bom](t, f, h, "/boms?status=active&item_id="+g.set.ID.String())[0]), []uuid.UUID{v2.ID})
	old := pages[mfg.Bom](t, f, h, "/boms?status=inactive")[0]
	sameIDs(t, "older versions", bomIDs(old), []uuid.UUID{v1.ID})
	if len(old[0].Lines) != 5 || old[0].IsDefault {
		t.Errorf("version 1: %+v", old[0])
	}
	if code, _ := call[map[string]any](t, f, h, http.MethodGet, "/boms?status=draft", nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad status: %d", code)
	}
	// Quick Assembly uses the active version.
	res := ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: g.set.ID, Qty: d("2")}))
	f.AssertInvariants()
	eq(t, "cost with version 2", res.Outputs[0].UnitCost, "1275") // necklace 1,200 + box 50 + labor 25
}
