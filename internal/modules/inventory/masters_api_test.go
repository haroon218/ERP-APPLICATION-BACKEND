package inventory_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func svc(f *testkit.Fixture) *inventory.Service { return &inventory.Service{Pool: f.Pool} }

func dp(s string) *dec.Decimal { d := dec.S(s); return &d }

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %s, got nil", what, code)
	}
	if got := apperr.Code(err); got != code {
		t.Fatalf("%s: expected error %s, got %q (%v)", what, code, got, err)
	}
}

func sections(t *testing.T, f *testkit.Fixture, itemID uuid.UUID) []string {
	t.Helper()
	ss, err := svc(f).GetFormSchema(f.Ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, len(ss))
	for i, s := range ss {
		keys[i] = s.Key
	}
	return keys
}

// Scenario 0, steps 1 and 5: a simple item needs only the basic form, and is found by its barcode.
func TestSimpleItemBasicFormOnly(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Shampoo 200ml", Barcode: "8901234567890",
		Uom: "pcs", CostPrice: dec.I(250), SalePrice: dec.I(320), ReorderLevel: dp("75")})
	if err != nil {
		t.Fatal(err)
	}
	if got := sections(t, f, it.ID); len(got) != 1 || got[0] != "basic" {
		t.Fatalf("simple item form sections = %v, want only [basic]", got)
	}
	if it.Tracking != "none" || it.HasExpiry || it.TrackMode != "qty_only" || it.BaseUom != "pcs" {
		t.Fatalf("simple item has advanced settings: tracking %s expiry %v mode %s uom %s", it.Tracking, it.HasExpiry, it.TrackMode, it.BaseUom)
	}
	testkit.Eq(t, "sale price", it.SalePrice, "320")
	testkit.Eq(t, "cost price", it.LastCost, "250")

	hit, err := s.Lookup(f.Ctx, f.CompanyID, "8901234567890")
	if err != nil {
		t.Fatal(err)
	}
	if hit.Item.ID != it.ID || hit.Source != "barcode" || hit.Uom != "pcs" {
		t.Fatalf("lookup = %+v", hit)
	}
	testkit.Eq(t, "scanned qty", hit.Qty, "1")

	// Search: exact barcode first, then by name.
	page, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Query: "8901234567890"})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != it.ID {
		t.Fatalf("search by barcode: %v %+v", err, page.Items)
	}
	page, err = s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Query: "shamp"})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != it.ID {
		t.Fatalf("search by name: %v %+v", err, page.Items)
	}
}

func TestItemKeysetListAndSoftDelete(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	var all []uuid.UUID
	for _, n := range []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo"} {
		it, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: n})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, it.ID)
	}
	var seen []string
	cursor := ""
	for i := 0; i < 5; i++ {
		page, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range page.Items {
			seen = append(seen, it.Name)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if strings.Join(seen, ",") != "Alpha,Bravo,Charlie,Delta,Echo" {
		t.Fatalf("keyset pages = %v", seen)
	}
	_, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Cursor: "not-a-cursor"})
	wantCode(t, "bad cursor", err, "invalid_cursor")

	// An item with stock cannot be deleted; one without can, and comes back with restore.
	f.Stock(all[0], uuid.Nil, dec.I(1), dec.Zero, dec.I(10))
	d0, _ := s.GetItemDetail(f.Ctx, all[0])
	wantCode(t, "delete with stock", s.DeleteItem(f.Ctx, all[0], d0.Version), "has_stock")
	d1, _ := s.GetItemDetail(f.Ctx, all[1])
	wantCode(t, "delete stale version", s.DeleteItem(f.Ctx, all[1], d1.Version-1), "version_conflict")
	if err := s.DeleteItem(f.Ctx, all[1], d1.Version); err != nil {
		t.Fatal(err)
	}
	page, _ := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID})
	if len(page.Items) != 4 {
		t.Fatalf("after delete %d items listed, want 4", len(page.Items))
	}
	page, _ = s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Deleted: true})
	if len(page.Items) != 1 || page.Items[0].ID != all[1] {
		t.Fatalf("deleted list = %+v", page.Items)
	}
	if err := s.RestoreItem(f.Ctx, all[1]); err != nil {
		t.Fatal(err)
	}
	page, _ = s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID})
	if len(page.Items) != 5 {
		t.Fatalf("after restore %d items listed, want 5", len(page.Items))
	}
	f.AssertInvariants()
}

func TestItemOptimisticLock(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Soap", SalePrice: dec.I(50)})
	if err != nil {
		t.Fatal(err)
	}
	name := "Soap 100g"
	a, err := s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: it.Version, Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != name || a.Version != it.Version+1 {
		t.Fatalf("update: name %q version %d", a.Name, a.Version)
	}
	// A second user still holds the old version.
	other := "Soap X"
	_, err = s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: it.Version, Name: &other})
	wantCode(t, "stale update", err, "version_conflict")

	// Min price above the sale price is refused; a valid one is stored.
	_, err = s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: a.Version, MinPrice: dp("60")})
	wantCode(t, "min above sale", err, "min_above_sale")
	b, err := s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: a.Version, MinPrice: dp("45"), SalePrice: dp("55")})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "sale price", b.SalePrice, "55")
	testkit.Eq(t, "min price", *b.MinPrice, "45")
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity_id = $1`, it.ID).Scan(&n)
	})
	if n < 3 {
		t.Fatalf("audit rows for item = %d, want at least 3 (create + 2 updates)", n)
	}
}

func TestFeatureSwitching(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	stocked, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Lotion"})
	f.Stock(stocked.ID, uuid.Nil, dec.I(10), dec.Zero, dec.I(1000))
	_, err := s.SetFeature(f.Ctx, stocked.ID, inventory.FeatureLot, true, inventory.FeatureOptions{})
	wantCode(t, "lot on with stock", err, "has_stock")
	_, err = s.SetFeature(f.Ctx, stocked.ID, inventory.FeatureDualUnit, true, inventory.FeatureOptions{SecondaryUom: "kg", StdQty2PerQty: dec.I(1)})
	wantCode(t, "dual unit on with stock", err, "has_stock")
	// Bins and multi-unit do not change how stock is keyed: allowed with stock.
	if _, err := s.SetFeature(f.Ctx, stocked.ID, inventory.FeatureBins, true, inventory.FeatureOptions{}); err != nil {
		t.Fatal(err)
	}

	it, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Serum"})
	if _, err := s.SetFeature(f.Ctx, it.ID, inventory.FeatureExpiry, true, inventory.FeatureOptions{}); err != nil {
		t.Fatal(err)
	}
	d, _ := s.GetItemDetail(f.Ctx, it.ID)
	if d.Tracking != "lot" || !d.HasExpiry {
		t.Fatalf("expiry on: tracking %s expiry %v", d.Tracking, d.HasExpiry)
	}
	if got := strings.Join(sections(t, f, it.ID), ","); got != "basic,lot,expiry" {
		t.Fatalf("sections = %s", got)
	}
	// With an expiring lot in stock, expiry cannot be switched off and lots cannot change.
	exp := testkit.Day(30)
	var lot uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		lot, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: it.ID, LotNo: "S-1", ExpiryDate: &exp})
		return err
	})
	f.Stock(it.ID, lot, dec.I(2), dec.Zero, dec.I(200))
	_, err = s.SetFeature(f.Ctx, it.ID, inventory.FeatureExpiry, false, inventory.FeatureOptions{})
	wantCode(t, "expiry off with expiring stock", err, "in_use")
	_, err = s.SetFeature(f.Ctx, it.ID, inventory.FeatureLot, false, inventory.FeatureOptions{})
	wantCode(t, "lot off with stock", err, "has_stock")

	// Multi-unit: adding a unit switches it on; it cannot go off while the unit exists.
	plain, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Juice"})
	if err := s.SetItemUom(f.Ctx, plain.ID, inventory.AltUom{UomCode: "carton", Factor: dec.I(12), SalePrice: dec.I(1100)}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sections(t, f, plain.ID), ","); got != "basic,multi_unit" {
		t.Fatalf("sections after adding a unit = %s", got)
	}
	_, err = s.SetFeature(f.Ctx, plain.ID, inventory.FeatureMultiUnit, false, inventory.FeatureOptions{})
	wantCode(t, "multi unit off with units", err, "in_use")
	if err := s.RemoveItemUom(f.Ctx, plain.ID, "carton"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFeature(f.Ctx, plain.ID, inventory.FeatureMultiUnit, false, inventory.FeatureOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sections(t, f, plain.ID), ","); got != "basic" {
		t.Fatalf("sections after multi-unit off = %s", got)
	}
	_, err = s.SetFeature(f.Ctx, plain.ID, "nonsense", true, inventory.FeatureOptions{})
	if err == nil {
		t.Fatal("unknown feature accepted")
	}
	f.AssertInvariants()
}

func TestVariantsMatrix(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	// The Apparel template's item default: a new item starts with the Sizes and colours flag on.
	if _, err := f.Owner.Exec(context.Background(), `UPDATE core.companies SET settings = settings || '{"item_defaults": {"features": ["variants"], "mandatory": []}}' WHERE id = $1`, f.CompanyID); err != nil {
		t.Fatal(err)
	}
	tpl, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Code: "TSHIRT", Name: "T-Shirt", SalePrice: dec.I(500)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tpl.Features), `"variants": true`) {
		t.Fatalf("apparel item features = %s, want variants on", tpl.Features)
	}
	in := inventory.VariantInput{
		Axes: []inventory.VariantAxis{{Attribute: "size", Values: []string{"S", "M"}}, {Attribute: "color", Values: []string{"Red", "Blue"}}},
		Overrides: map[string]inventory.VariantOverride{
			"M/Blue": {Barcode: "2000000000017", SalePrice: dp("550")},
		},
	}
	vs, err := s.GenerateVariants(f.Ctx, tpl.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 4 {
		t.Fatalf("variants = %d, want 4", len(vs))
	}
	codes := map[string]inventory.ItemDetail{}
	for _, v := range vs {
		codes[v.Code] = v
		if v.TemplateID == nil || *v.TemplateID != tpl.ID {
			t.Fatalf("variant %s has no template", v.Code)
		}
	}
	for _, c := range []string{"TSHIRT-S-RED", "TSHIRT-S-BLUE", "TSHIRT-M-RED", "TSHIRT-M-BLUE"} {
		if _, ok := codes[c]; !ok {
			t.Fatalf("missing variant %s in %v", c, codes)
		}
	}
	testkit.Eq(t, "override price", codes["TSHIRT-M-BLUE"].SalePrice, "550")
	testkit.Eq(t, "copied price", codes["TSHIRT-S-RED"].SalePrice, "500")
	hit, err := s.Lookup(f.Ctx, f.CompanyID, "2000000000017")
	if err != nil || hit.Item.Code != "TSHIRT-M-BLUE" {
		t.Fatalf("variant barcode lookup: %v %+v", err, hit.Item.Code)
	}
	// Running again with one more size adds only the missing combinations.
	in.Axes[0].Values = []string{"S", "M", "L"}
	vs, err = s.GenerateVariants(f.Ctx, tpl.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 6 {
		t.Fatalf("after adding L: %d variants, want 6", len(vs))
	}
	if got := strings.Join(sections(t, f, tpl.ID), ","); got != "basic,variants" {
		t.Fatalf("template sections = %s", got)
	}
	_, err = s.SetFeature(f.Ctx, tpl.ID, inventory.FeatureVariants, false, inventory.FeatureOptions{})
	wantCode(t, "variants off with variants", err, "in_use")
	attrs, err := s.ListAttributes(f.Ctx, f.CompanyID)
	if err != nil || len(attrs) != 2 {
		t.Fatalf("attributes: %v %+v", err, attrs)
	}
	// A variant cannot be a template.
	if _, err := s.GenerateVariants(f.Ctx, codes["TSHIRT-S-RED"].ID, in); err == nil {
		t.Fatal("variants of a variant accepted")
	}
}

func TestScaleBarcodes(t *testing.T) {
	// GS1 check digit of a known EAN-13.
	if got := inventory.GS1CheckDigit("400638133393"); got != 1 {
		t.Fatalf("check digit = %d, want 1", got)
	}
	weight := inventory.ScaleFormat{Prefix: "21", ItemDigits: 5, ValueDigits: 5, ValueKind: "weight", Decimals: 3, HasCheckDigit: true}
	price := inventory.ScaleFormat{Prefix: "22", ItemDigits: 5, ValueDigits: 5, ValueKind: "price", Decimals: 2, HasCheckDigit: true}
	withCheck := func(body string) string { return body + string(rune('0'+inventory.GS1CheckDigit(body))) }

	wcode := withCheck("21" + "00123" + "01250")
	p, ok, err := inventory.ParseScaleBarcode([]inventory.ScaleFormat{weight, price}, wcode)
	if err != nil || !ok || p.ItemCode != "00123" {
		t.Fatalf("parse weight: %v %v %+v", err, ok, p)
	}
	testkit.Eq(t, "weight", p.Value, "1.25")
	bad := wcode[:12] + string(rune('0'+(int(wcode[12]-'0')+1)%10))
	_, _, err = inventory.ParseScaleBarcode([]inventory.ScaleFormat{weight}, bad)
	wantCode(t, "bad check digit", err, "bad_check_digit")
	if _, ok, _ := inventory.ParseScaleBarcode([]inventory.ScaleFormat{weight}, "4006381333931"); ok {
		t.Fatal("ordinary EAN parsed as a scale barcode")
	}

	f := testkit.StandardCompany(t)
	s := svc(f)
	rice, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Code: "123", Name: "Rice loose", Uom: "kg", SalePrice: dec.I(200)})
	if err != nil {
		t.Fatal(err)
	}
	weight.CompanyID, price.CompanyID = f.CompanyID, f.CompanyID
	if _, err := s.SaveScaleFormat(f.Ctx, weight); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveScaleFormat(f.Ctx, price); err != nil {
		t.Fatal(err)
	}
	hit, err := s.Lookup(f.Ctx, f.CompanyID, wcode)
	if err != nil {
		t.Fatal(err)
	}
	if hit.Item.ID != rice.ID || hit.Source != "scale" || hit.Uom != "kg" {
		t.Fatalf("weight scan = %+v", hit)
	}
	testkit.Eq(t, "scanned weight", hit.Qty, "1.25")

	hit, err = s.Lookup(f.Ctx, f.CompanyID, withCheck("22"+"00123"+"00500"))
	if err != nil {
		t.Fatal(err)
	}
	if hit.Amount == nil {
		t.Fatal("price scan has no amount")
	}
	testkit.Eq(t, "printed price", *hit.Amount, "5")
	testkit.Eq(t, "qty from price", hit.Qty, "0.025")

	_, err = s.Lookup(f.Ctx, f.CompanyID, withCheck("21"+"09999"+"01000"))
	wantCode(t, "unknown scale item", err, "not_found")
}

func TestPriceResolutionOrder(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Cola", SalePrice: dec.I(100),
		AltUoms: []inventory.AltUom{{UomCode: "carton", Factor: dec.I(12)}, {UomCode: "packet", Factor: dec.I(6), SalePrice: dec.I(570)}}})
	carton, _ := uomID(f, "carton")
	packet, _ := uomID(f, "packet")
	day := testkit.Day(10)
	price := func(uom uuid.UUID, qty string, customer uuid.UUID) inventory.Price {
		t.Helper()
		p, err := s.GetPrice(f.Ctx, it.ID, uom, dec.S(qty), customer, day)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	walkIn := uuid.Nil
	// 5. item price × factor; 4. unit price.
	if p := price(uuid.Nil, "1", walkIn); p.Source != "item_price" || !p.UnitPrice.Equal(dec.I(100)) {
		t.Fatalf("base unit price = %+v", p)
	}
	if p := price(carton, "1", walkIn); p.Source != "item_price" || !p.UnitPrice.Equal(dec.I(1200)) {
		t.Fatalf("carton price = %+v", p)
	}
	if p := price(packet, "1", walkIn); p.Source != "unit_price" || !p.UnitPrice.Equal(dec.I(570)) {
		t.Fatalf("packet price = %+v", p)
	}

	// 3. the default list, with quantity breaks.
	def, err := s.SavePriceList(f.Ctx, inventory.PriceList{CompanyID: f.CompanyID, Code: "RETAIL", Name: "Retail", Kind: "sale", IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []inventory.PriceListItem{
		{ItemID: it.ID, MinQty: dec.I(1), Price: dec.I(95)},
		{ItemID: it.ID, MinQty: dec.I(10), Price: dec.I(90)},
		{ItemID: it.ID, MinQty: dec.I(50), Price: dec.I(85)},
		{ItemID: it.ID, Uom: "carton", MinQty: dec.I(1), Price: dec.I(1000)},
	} {
		if _, err := s.SetPrice(f.Ctx, def.ID, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ qty, want string }{{"1", "95"}, {"9", "95"}, {"10", "90"}, {"49", "90"}, {"50", "85"}, {"500", "85"}} {
		if p := price(uuid.Nil, c.qty, walkIn); p.Source != "default_price_list" || !p.UnitPrice.Equal(dec.S(c.want)) {
			t.Fatalf("qty %s: price %+v, want %s from the default list", c.qty, p, c.want)
		}
	}
	if p := price(carton, "2", walkIn); !p.UnitPrice.Equal(dec.I(1000)) {
		t.Fatalf("carton list price = %+v", p)
	}
	// A packet has no list price of its own: base list price × 6 at the base-unit break (2 packets = 12 pcs → 90).
	if p := price(packet, "2", walkIn); p.Source != "default_price_list" || !p.UnitPrice.Equal(dec.I(540)) {
		t.Fatalf("packet from base list = %+v", p)
	}

	// 2. the customer's group list beats the default list; 1. the customer's own list beats both.
	cust := f.Customer("Hotel One", dec.Zero, 0)
	group, err := s.SavePriceList(f.Ctx, inventory.PriceList{CompanyID: f.CompanyID, Code: "HORECA", Name: "Hotels", Kind: "sale"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPrice(f.Ctx, group.ID, inventory.PriceListItem{ItemID: it.ID, MinQty: dec.I(1), Price: dec.I(88)}); err != nil {
		t.Fatal(err)
	}
	own, err := s.SavePriceList(f.Ctx, inventory.PriceList{CompanyID: f.CompanyID, Code: "HOTEL1", Name: "Hotel One", Kind: "sale"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPrice(f.Ctx, own.ID, inventory.PriceListItem{ItemID: it.ID, MinQty: dec.I(100), Price: dec.I(80)}); err != nil {
		t.Fatal(err)
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		gid := uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO core.customer_groups (id, tenant_id, company_id, code, name, price_list_id) VALUES ($1, $2, $3, 'HORECA', 'Hotels', $4)`,
			gid, f.TenantID, f.CompanyID, group.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE core.customer_profiles SET customer_group_id = $2, price_list_id = $3 WHERE party_id = $1`, cust, gid, own.ID)
		return err
	})
	// The own list only has a break from 100: below that the group list applies.
	if p := price(uuid.Nil, "5", cust); p.Source != "group_price_list" || !p.UnitPrice.Equal(dec.I(88)) {
		t.Fatalf("group price = %+v", p)
	}
	if p := price(uuid.Nil, "100", cust); p.Source != "customer_price_list" || !p.UnitPrice.Equal(dec.I(80)) {
		t.Fatalf("customer price = %+v", p)
	}
	// A walk-in customer still gets the default list.
	if p := price(uuid.Nil, "5", walkIn); p.Source != "default_price_list" {
		t.Fatalf("walk-in = %+v", p)
	}

	// Validity: an entry that starts later is ignored before its date.
	later := testkit.Day(20)
	if _, err := s.SetPrice(f.Ctx, def.ID, inventory.PriceListItem{ItemID: it.ID, MinQty: dec.I(1), Price: dec.I(70), ValidFrom: &later}); err != nil {
		t.Fatal(err)
	}
	if p := price(uuid.Nil, "1", walkIn); !p.UnitPrice.Equal(dec.I(95)) {
		t.Fatalf("future price applied early: %+v", p)
	}
	p, err := s.GetPrice(f.Ctx, it.ID, uuid.Nil, dec.I(1), walkIn, testkit.Day(21))
	if err != nil || !p.UnitPrice.Equal(dec.I(70)) {
		t.Fatalf("price on day 21: %v %+v", err, p)
	}

	// Minimum price guard.
	d, _ := s.GetItemDetail(f.Ctx, it.ID)
	if _, err := s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: d.Version, MinPrice: dp("75")}); err != nil {
		t.Fatal(err)
	}
	p = price(carton, "1", walkIn)
	if p.MinPrice == nil || !p.MinPrice.Equal(dec.I(900)) {
		t.Fatalf("carton min price = %+v", p.MinPrice)
	}
	wantCode(t, "below min", inventory.CheckMinPrice(p, dec.I(899), "Cola"), "below_min_price")
	if err := inventory.CheckMinPrice(p, dec.I(900), "Cola"); err != nil {
		t.Fatal(err)
	}
}

func uomID(f *testkit.Fixture, code string) (uuid.UUID, error) {
	var id uuid.UUID
	err := pgxTx(f, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = inventory.UomID(ctx, tx, code)
		return err
	})
	return id, err
}

func pgxTx(f *testkit.Fixture, fn func(ctx context.Context, tx pgx.Tx) error) error {
	var err error
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { err = fn(ctx, tx); return nil })
	return err
}

func TestPromotions(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Chocolate", SalePrice: dec.I(40)})
	other := f.Item(inventory.ItemInput{Name: "Biscuit", SalePrice: dec.I(20)})

	pct := inventory.Promotion{Name: "10% off", Kind: "percent", Rule: inventory.PromoRule{Percent: dec.I(10)}}
	testkit.Eq(t, "percent", pct.Apply(dec.I(3), dec.I(40)).Discount, "12")
	fixed := inventory.Promotion{Name: "5 off", Kind: "fixed", Rule: inventory.PromoRule{Amount: dec.I(5), MinQty: dec.I(2)}}
	testkit.Eq(t, "fixed below min qty", fixed.Apply(dec.I(1), dec.I(40)).Discount, "0")
	testkit.Eq(t, "fixed", fixed.Apply(dec.I(4), dec.I(40)).Discount, "20")
	bxgy := inventory.Promotion{Name: "Buy 2 get 1", Kind: "buy_x_get_y", Rule: inventory.PromoRule{BuyQty: dec.I(2), GetQty: dec.I(1)}}
	r := bxgy.Apply(dec.I(7), dec.I(40))
	testkit.Eq(t, "free qty of 7", r.FreeQty, "2")
	testkit.Eq(t, "buy 2 get 1 discount", r.Discount, "80")

	from, to := testkit.Day(1), testkit.Day(10)
	for _, p := range []inventory.Promotion{
		{CompanyID: f.CompanyID, Name: "10% off chocolate", Kind: "percent", Rule: inventory.PromoRule{ItemIDs: []uuid.UUID{it.ID}, Percent: dec.I(10)}, ValidFrom: &from, ValidTo: &to},
		{CompanyID: f.CompanyID, Name: "Buy 2 get 1", Kind: "buy_x_get_y", Rule: inventory.PromoRule{ItemIDs: []uuid.UUID{it.ID}, BuyQty: dec.I(2), GetQty: dec.I(1)}, ValidFrom: &from, ValidTo: &to},
	} {
		if _, err := s.CreatePromotion(f.Ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.CreatePromotion(f.Ctx, inventory.Promotion{CompanyID: f.CompanyID, Name: "Bad", Kind: "percent", Rule: inventory.PromoRule{Percent: dec.I(150)}})
	wantCode(t, "percent over 100", err, "bad_percent")

	best := func(item inventory.Item, qty string, day time.Time) inventory.PromoResult {
		t.Helper()
		var res inventory.PromoResult
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			res, err = inventory.BestPromotion(ctx, tx, item, dec.S(qty), item.SalePrice, day)
			return err
		})
		return res
	}
	// 2 bars: 10% = 8; buy-2-get-1 gives nothing → percent wins.
	if r := best(it, "2", testkit.Day(5)); r.Name != "10% off chocolate" || !r.Discount.Equal(dec.I(8)) {
		t.Fatalf("2 bars: %+v", r)
	}
	// 6 bars: 10% = 24; buy-2-get-1 = 2 free = 80 → buy-2-get-1 wins.
	if r := best(it, "6", testkit.Day(5)); r.Name != "Buy 2 get 1" || !r.Discount.Equal(dec.I(80)) || !r.FreeQty.Equal(dec.I(2)) {
		t.Fatalf("6 bars: %+v", r)
	}
	if r := best(it, "6", testkit.Day(11)); !r.Discount.IsZero() {
		t.Fatalf("expired promotion applied: %+v", r)
	}
	if r := best(other, "6", testkit.Day(5)); !r.Discount.IsZero() {
		t.Fatalf("promotion applied to another item: %+v", r)
	}
}

func TestCustomFields(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	if _, err := s.SaveCustomField(f.Ctx, inventory.CustomFieldDef{Entity: "item", Key: "shade", Label: "Shade", DataType: "dropdown", Options: []string{"Light", "Dark"}, Required: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveCustomField(f.Ctx, inventory.CustomFieldDef{Entity: "item", Key: "ml", Label: "Volume", DataType: "number"}); err != nil {
		t.Fatal(err)
	}
	_, err := s.SaveCustomField(f.Ctx, inventory.CustomFieldDef{Entity: "item", Key: "ml", Label: "Volume", DataType: "text"})
	if err == nil {
		t.Fatal("changing the data type of a field was accepted")
	}
	it, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Foundation"})
	_, err = s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: it.Version, Custom: map[string]any{"shade": "Purple", "ml": "abc"}})
	wantCode(t, "bad custom values", err, "custom_fields_invalid")
	var ae *apperr.Error
	if e, ok := err.(*apperr.Error); ok {
		ae = e
	}
	if ae == nil || ae.Fields["shade"] == "" || ae.Fields["ml"] == "" {
		t.Fatalf("field errors = %+v", ae)
	}
	d, err := s.UpdateItem(f.Ctx, it.ID, inventory.ItemPatch{Version: it.Version, Custom: map[string]any{"shade": "Dark", "ml": 30}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(d.Custom), `"shade": "Dark"`) && !strings.Contains(string(d.Custom), `"shade":"Dark"`) {
		t.Fatalf("custom = %s", d.Custom)
	}
}

func TestCategoriesTree(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	beauty, err := s.CreateCategory(f.Ctx, inventory.CategoryInput{CompanyID: f.CompanyID, Name: "Beauty"})
	if err != nil {
		t.Fatal(err)
	}
	hair, err := s.CreateCategory(f.Ctx, inventory.CategoryInput{CompanyID: f.CompanyID, ParentID: &beauty.ID, Name: "Hair care"})
	if err != nil {
		t.Fatal(err)
	}
	f.Item(inventory.ItemInput{Name: "Shampoo", CategoryID: hair.ID})
	if err := s.DeleteCategory(f.Ctx, beauty.ID); err == nil {
		t.Fatal("deleted a category with children")
	}
	if err := s.DeleteCategory(f.Ctx, hair.ID); err == nil {
		t.Fatal("deleted a category with items")
	}
	page, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, CategoryID: hair.ID})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("filter by category: %v %d", err, len(page.Items))
	}
}

// Pickers offer the units a line may use: the item's own conversions first (default marked), then
// the other sizes of its unit's kind. Same-size names (pair, set for pcs) are not offered.
func TestItemSearchOffersUnits(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	rice, err := s.CreateItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Rice", Uom: "kg",
		AltUoms: []inventory.AltUom{{UomCode: "bag", Factor: dec.S("25"), PurchaseDefault: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Ribbon", Uom: "pcs"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Rhubarb tray", Uom: "tray"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"Rice": "bag=25/true g=0.001/false", "Ribbon": "dozen=12/false", "Rhubarb tray": ""} {
		page, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Query: name})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("search %q: %v %d items", name, err, len(page.Items))
		}
		var parts []string
		for _, u := range page.Items[0].Uoms {
			parts = append(parts, fmt.Sprintf("%s=%s/%v", u.Code, u.Factor.String(), u.IsPurchaseDefault))
		}
		if got := strings.Join(parts, " "); got != want {
			t.Errorf("%s units = %q, want %q", name, got, want)
		}
	}
	// The exact-code path fills them too.
	page, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Query: rice.Code})
	if err != nil || len(page.Items) != 1 || len(page.Items[0].Uoms) != 2 {
		t.Fatalf("search by code: %v %+v", err, page.Items)
	}
}

// An ingredient is bought and used, not sold: it keeps its cost, needs no price and stays out of what the till lists.
func TestIngredientIsNotListedForSale(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Zz flour", Barcode: "7770001", Uom: "kg", CostPrice: dec.I(120), NotSold: true})
	if err != nil {
		t.Fatal(err)
	}
	if flour.IsSold {
		t.Fatal("an ingredient came back as sold")
	}
	naan, err := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Zz naan", Uom: "pcs", SalePrice: dec.I(40)})
	if err != nil {
		t.Fatal(err)
	}
	count := func(q string, sold bool) int {
		t.Helper()
		page, err := s.ListItems(f.Ctx, inventory.ItemFilter{CompanyID: f.CompanyID, Query: q, Sold: sold})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Items)
	}
	if all, sold := count("Zz", false), count("Zz", true); all != 2 || sold != 1 {
		t.Fatalf("listed %d, for sale %d; want 2 and 1", all, sold)
	}
	if n := count("7770001", true); n != 0 {
		t.Fatalf("the barcode of an ingredient found %d items for sale", n)
	}
	no, yes := false, true
	if got, err := s.UpdateItem(f.Ctx, naan.ID, inventory.ItemPatch{Version: naan.Version, IsSold: &no}); err != nil || got.IsSold {
		t.Fatalf("switched off: %v, %v", got.IsSold, err)
	}
	got, err := s.UpdateItem(f.Ctx, flour.ID, inventory.ItemPatch{Version: flour.Version, IsSold: &yes})
	if err != nil || !got.IsSold {
		t.Fatalf("switched on: %v, %v", got.IsSold, err)
	}
	// A patch that does not name it leaves it alone.
	name := "Zz flour fine"
	if got, err = s.UpdateItem(f.Ctx, flour.ID, inventory.ItemPatch{Version: got.Version, Name: &name}); err != nil || !got.IsSold {
		t.Fatalf("renamed: %v, %v", got.IsSold, err)
	}
}
