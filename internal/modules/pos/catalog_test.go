package pos_test

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// feedXid is the transaction id the catalog feed holds for an entity (0 when it has no row).
func feedXid(t *testing.T, f *testkit.Fixture, entity string, id uuid.UUID) int64 {
	t.Helper()
	var x int64
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT xid FROM pos.catalog_feed WHERE entity = $1 AND entity_id = $2`, entity, id).Scan(&x)
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	})
	return x
}

func itemVersion(t *testing.T, f *testkit.Fixture, id uuid.UUID) int {
	t.Helper()
	return count(t, f, `SELECT version FROM inventory.items WHERE id = $1`, id)
}

// pullCatalog follows the feed from cursor until has_more is false, with pages of limit. It returns
// the merged page and the cursor to poll with next time.
func pullCatalog(t *testing.T, api client, terminalID uuid.UUID, cursor string, limit int) (pos.CatalogPage, string, int) {
	t.Helper()
	all := pos.CatalogPage{}
	pages := 0
	for {
		q := url.Values{"terminal_id": {terminalID.String()}, "limit": {strconv.Itoa(limit)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var p pos.CatalogPage
		api.do("GET", "/catalog?"+q.Encode(), nil, http.StatusOK, &p)
		pages++
		if p.NextCursor == "" {
			t.Fatalf("page %d has no next_cursor", pages)
		}
		all.Full = all.Full || p.Full
		all.Items = append(all.Items, p.Items...)
		all.Promotions = append(all.Promotions, p.Promotions...)
		all.ScaleFormats = append(all.ScaleFormats, p.ScaleFormats...)
		all.PriceLists = append(all.PriceLists, p.PriceLists...)
		all.Removed = append(all.Removed, p.Removed...)
		cursor = p.NextCursor
		if !p.HasMore {
			return all, cursor, pages
		}
		if pages > 50 {
			t.Fatal("the catalog feed does not end")
		}
	}
}

func findItem(items []pos.CatalogItem, id uuid.UUID) (pos.CatalogItem, int) {
	var hit pos.CatalogItem
	n := 0
	for _, it := range items {
		if it.ID == id {
			hit = it
			n++
		}
	}
	return hit, n
}

// The register bootstrap returns settings, tenders, cashier limits and the first page of a full
// catalog pass; the feed pages by keyset to the end, then returns only what changed. Stock posting
// (which rewrites items.last_cost) does not touch the feed.
func TestRegisterBootstrapAndCatalogFeed(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	inv := &inventory.Service{Pool: f.Pool}
	rice := f.Item(inventory.ItemInput{Code: "RICE", Name: "Basmati Rice", Uom: "kg", SalePrice: d("260"),
		AltUoms: []inventory.AltUom{{UomCode: "bag", Factor: d("25"), SalePrice: d("6250")}}})
	soap := f.Item(inventory.ItemInput{Code: "SOAP", Name: "Soap", Barcode: "8900000000019", SalePrice: d("90")})
	must(inv.SaveScaleFormat(f.Ctx, inventory.ScaleFormat{CompanyID: f.CompanyID, Prefix: "21", ItemDigits: 5, ValueDigits: 5,
		ValueKind: "weight", Decimals: 3, HasCheckDigit: true}))
	promo := must(inv.CreatePromotion(f.Ctx, inventory.Promotion{CompanyID: f.CompanyID, Name: "Soap 10% off", Kind: "percent",
		Rule: inventory.PromoRule{ItemIDs: []uuid.UUID{soap.ID}, Percent: d("10")}, Active: true}))
	pl := must(inv.SavePriceList(f.Ctx, inventory.PriceList{CompanyID: f.CompanyID, Code: "RETAIL", Name: "Retail", IsDefault: true}))
	must(inv.SetPrice(f.Ctx, pl.ID, inventory.PriceListItem{ItemID: sh.shampoo.ID, MinQty: d("6"), Price: d("300")}))

	api := client{t: t, h: sh.s.Routes(), ctx: context.WithoutCancel(f.Ctx)}

	// Bootstrap with pages of one item.
	var boot pos.Bootstrap
	api.do("GET", "/registers/"+sh.term.ID.String()+"/bootstrap?limit=1", nil, http.StatusOK, &boot)
	if boot.Terminal.ID != sh.term.ID || boot.Company.ID != f.CompanyID || boot.OpenShift != nil {
		t.Fatalf("bootstrap header %+v %+v %+v", boot.Terminal, boot.Company, boot.OpenShift)
	}
	if len(boot.Tenders) != 8 || boot.Tenders[0].Method != "cash" || !boot.Tenders[0].GivesChange {
		t.Fatalf("tenders %+v", boot.Tenders)
	}
	if !boot.Cashier.Permissions[pos.PermSaleCreate] || !boot.Cashier.Permissions[pos.PermDiscountOverride] {
		t.Fatalf("the owner's limits %+v", boot.Cashier.Permissions)
	}
	c := boot.Catalog
	if !c.Full || !c.HasMore || len(c.Items) != 1 || c.NextCursor == "" {
		t.Fatalf("first page: full %v more %v items %d", c.Full, c.HasMore, len(c.Items))
	}
	if len(c.Promotions) != 1 || c.Promotions[0].ID != promo.ID || len(c.ScaleFormats) != 1 || c.ScaleFormats[0].Prefix != "21" ||
		len(c.PriceLists) != 1 || c.PriceLists[0].ID != pl.ID {
		t.Fatalf("first page masters: promotions %+v scale %+v price lists %+v", c.Promotions, c.ScaleFormats, c.PriceLists)
	}

	// The rest of the full pass, one item per page.
	rest, cursor, pages := pullCatalog(t, api, sh.term.ID, c.NextCursor, 1)
	if pages < 2 {
		t.Errorf("three items in pages of one took %d more pages", pages)
	}
	all := append(append([]pos.CatalogItem{}, c.Items...), rest.Items...)
	for _, id := range []uuid.UUID{sh.shampoo.ID, rice.ID, soap.ID} {
		if _, n := findItem(all, id); n != 1 {
			t.Fatalf("item %s sent %d times in the full pass", id, n)
		}
	}
	if len(rest.Promotions) != 0 {
		t.Errorf("promotions are sent once, on the first page")
	}
	shampoo, _ := findItem(all, sh.shampoo.ID)
	eq(t, "shampoo price", shampoo.SalePrice, "320")
	if len(shampoo.Barcodes) != 1 || shampoo.Barcodes[0].Barcode != "8901234567890" {
		t.Errorf("shampoo barcodes %+v", shampoo.Barcodes)
	}
	if len(shampoo.Prices) != 1 || shampoo.Prices[0].PriceListID != pl.ID {
		t.Fatalf("shampoo prices %+v", shampoo.Prices)
	}
	eq(t, "price list price", shampoo.Prices[0].Price, "300")
	eq(t, "price list min qty", shampoo.Prices[0].MinQty, "6")
	r, _ := findItem(all, rice.ID)
	if len(r.Units) != 1 || r.Units[0].Uom != "bag" {
		t.Fatalf("rice units %+v", r.Units)
	}
	eq(t, "bag factor", r.Units[0].Factor, "25")

	// Posting stock rewrites items.last_cost and updated_at but not the feed.
	before := feedXid(t, f, "item", sh.shampoo.ID)
	if before == 0 {
		t.Fatal("creating an item wrote no feed row")
	}
	f.Stock(sh.shampoo.ID, uuid.Nil, d("10"), dec.Zero, d("2600"))
	if after := feedXid(t, f, "item", sh.shampoo.ID); after != before {
		t.Errorf("stock posting touched the catalog feed: xid %d → %d", before, after)
	}

	// Changes: a new price, a promotion switched off, an item deleted, a new barcode.
	v := itemVersion(t, f, sh.shampoo.ID)
	price := d("330")
	must(inv.UpdateItem(f.Ctx, sh.shampoo.ID, inventory.ItemPatch{Version: v, SalePrice: &price}))
	if err := inv.SetPromotionActive(f.Ctx, promo.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := inv.DeleteItem(f.Ctx, rice.ID, itemVersion(t, f, rice.ID)); err != nil {
		t.Fatal(err)
	}
	if err := inv.AddBarcode(f.Ctx, soap.ID, inventory.BarcodeInput{Barcode: "8900000000026"}); err != nil {
		t.Fatal(err)
	}

	delta, next, _ := pullCatalog(t, api, sh.term.ID, cursor, 1)
	if delta.Full {
		t.Errorf("a delta is not a full pass")
	}
	got, n := findItem(delta.Items, sh.shampoo.ID)
	if n != 1 {
		t.Fatalf("shampoo sent %d times in the delta", n)
	}
	eq(t, "new shampoo price", got.SalePrice, "330")
	gone, n := findItem(delta.Items, rice.ID)
	if n != 1 || !gone.Deleted {
		t.Fatalf("deleted rice: sent %d times, deleted %v", n, gone.Deleted)
	}
	so, n := findItem(delta.Items, soap.ID)
	if n != 1 || len(so.Barcodes) != 2 {
		t.Fatalf("soap with the new barcode: sent %d times, barcodes %+v", n, so.Barcodes)
	}
	off := false
	for _, p := range delta.Promotions {
		if p.ID == promo.ID && !p.IsActive {
			off = true
		}
	}
	if !off {
		t.Errorf("the switched-off promotion is missing from the delta: %+v", delta.Promotions)
	}

	// The next poll sends none of these again unless they change (another test's open transaction
	// can hold the horizon back, so only check that a fresh change arrives exactly once).
	if err := inv.AddBarcode(f.Ctx, sh.shampoo.ID, inventory.BarcodeInput{Barcode: "8901234567906"}); err != nil {
		t.Fatal(err)
	}
	again, _, _ := pullCatalog(t, api, sh.term.ID, next, 100)
	got, n = findItem(again.Items, sh.shampoo.ID)
	if n != 1 || len(got.Barcodes) != 2 {
		t.Fatalf("shampoo after its second barcode: sent %d times, barcodes %+v", n, got.Barcodes)
	}

	// Minimum prices are hidden without sales.profit.view; a cashier may read the feed; nobody may not.
	cashier := client{t: t, h: sh.s.Routes(), ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID,
		CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{pos.PermSaleCreate: true}})}
	var cb pos.Bootstrap
	cashier.do("GET", "/registers/"+sh.term.ID.String()+"/bootstrap", nil, http.StatusOK, &cb)
	if cb.Cashier.Permissions[pos.PermDiscountOverride] || !cb.Cashier.Permissions[pos.PermSaleCreate] {
		t.Errorf("cashier limits %+v", cb.Cashier.Permissions)
	}
	for _, it := range cb.Catalog.Items {
		if it.MinPrice != nil {
			t.Errorf("min price shown to a cashier for %s", it.Code)
		}
	}
	nobody := client{t: t, h: sh.s.Routes(), ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID,
		CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{}})}
	nobody.do("GET", "/registers/"+sh.term.ID.String()+"/bootstrap", nil, http.StatusForbidden, nil)
	nobody.do("GET", "/catalog?terminal_id="+sh.term.ID.String(), nil, http.StatusForbidden, nil)
	syncOnly := client{t: t, h: sh.s.Routes(), ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID,
		CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{pos.PermCatalogSync: true}})}
	syncOnly.do("GET", "/catalog?terminal_id="+sh.term.ID.String(), nil, http.StatusOK, nil)

	// Bad input.
	api.do("GET", "/catalog?terminal_id="+sh.term.ID.String()+"&cursor=not-a-cursor", nil, http.StatusUnprocessableEntity, nil)
	api.do("GET", "/catalog", nil, http.StatusUnprocessableEntity, nil)
	api.do("GET", "/registers/"+uuid.Must(uuid.NewV7()).String()+"/bootstrap", nil, http.StatusNotFound, nil)

	// An open shift is part of the bootstrap.
	shift := sh.open(t, "500")
	api.do("GET", "/registers/"+sh.term.ID.String()+"/bootstrap", nil, http.StatusOK, &boot)
	if boot.OpenShift == nil || boot.OpenShift.ID != shift.ID {
		t.Fatalf("bootstrap open shift %+v, want %s", boot.OpenShift, shift.ID)
	}
}
