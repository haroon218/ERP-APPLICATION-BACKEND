package pos_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
)

func withCheckDigit(body string) string {
	return body + string(rune('0'+inventory.GS1CheckDigit(body)))
}

// A weighing-scale label scanned at the register: the weight label puts its weight on the line, the
// price label its price (sold by amount, so the receipt charges exactly the label).
func TestLookupScaleBarcode(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	inv := &inventory.Service{Pool: f.Pool}
	rice := f.Item(inventory.ItemInput{Code: "123", Name: "Rice loose", Uom: "kg", SalePrice: d("200")})
	f.Stock(rice.ID, uuid.Nil, d("50"), dec.Zero, d("7500"))
	must(inv.SaveScaleFormat(f.Ctx, inventory.ScaleFormat{CompanyID: f.CompanyID, Prefix: "21", ItemDigits: 5, ValueDigits: 5,
		ValueKind: "weight", Decimals: 3, HasCheckDigit: true}))
	must(inv.SaveScaleFormat(f.Ctx, inventory.ScaleFormat{CompanyID: f.CompanyID, Prefix: "22", ItemDigits: 5, ValueDigits: 5,
		ValueKind: "price", Decimals: 2, HasCheckDigit: true}))

	// Plain barcodes and codes still come first, with qty 1.
	plain := must(sh.s.Lookup(f.Ctx, sh.term.ID, "8901234567890"))
	if plain.Source != "barcode" || plain.Amount != nil {
		t.Fatalf("plain scan %+v", plain)
	}
	eq(t, "plain qty", plain.Qty, "1")
	if byCode := must(sh.s.Lookup(f.Ctx, sh.term.ID, "123")); byCode.Source != "code" || byCode.ItemID != rice.ID {
		t.Fatalf("code scan %+v", byCode)
	}

	// Weight label: 1.250 kg of item 00123.
	wcode := withCheckDigit("21" + "00123" + "01250")
	w := must(sh.s.Lookup(f.Ctx, sh.term.ID, wcode))
	if w.ItemID != rice.ID || w.Source != "scale" || w.UomCode != "kg" || w.Barcode != wcode || w.Amount != nil {
		t.Fatalf("weight label %+v", w)
	}
	eq(t, "weight qty", w.Qty, "1.25")
	eq(t, "weight unit price", w.Price, "200")
	eq(t, "weight stock", w.Stock, "50")

	// Price label: Rs 250.00 of item 00123 at 200/kg is 1.25 kg.
	pcode := withCheckDigit("22" + "00123" + "25000")
	p := must(sh.s.Lookup(f.Ctx, sh.term.ID, pcode))
	if p.ItemID != rice.ID || p.Source != "scale" || p.Amount == nil {
		t.Fatalf("price label %+v", p)
	}
	eq(t, "price label amount", *p.Amount, "250")
	eq(t, "price label qty", p.Qty, "1.25")

	// A misread check digit is an error, not another product; an unknown item is not found.
	bad := wcode[:12] + string(rune('0'+(int(wcode[12]-'0')+1)%10))
	_, err := sh.s.Lookup(f.Ctx, sh.term.ID, bad)
	wantCode(t, err, "bad_check_digit")
	_, err = sh.s.Lookup(f.Ctx, sh.term.ID, withCheckDigit("21"+"99999"+"01000"))
	wantCode(t, err, "not_found")

	// An ingredient is not offered at the till.
	f.Item(inventory.ItemInput{Code: "FLOUR", Name: "Flour", Uom: "kg", NotSold: true})
	_, err = sh.s.Lookup(f.Ctx, sh.term.ID, "FLOUR")
	wantCode(t, err, "not_for_sale")

	// Sell both labels: the weight line by qty, the price line by amount.
	shift := sh.open(t, "0")
	res := must(sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, ClientUUID: uuid.Must(uuid.NewV7()),
		Lines:   []sales.SaleLine{{ItemID: w.ItemID, Qty: w.Qty}, {ItemID: p.ItemID, Amount: *p.Amount}},
		Tenders: []sales.Tender{tender("cash", "500")}}))
	eq(t, "weight line", res.Lines[0].LineTotal, "250")
	eq(t, "price line qty", res.Lines[1].Qty, "1.25")
	eq(t, "price line", res.Lines[1].LineTotal, "250")
	eq(t, "receipt", res.Total, "500")
	eq(t, "cost", res.CostTotal, "375")
	eq(t, "rice left", f.StockQty(rice.ID), "47.5")
	f.AssertInvariants()

	// Over HTTP.
	api := client{t: t, h: sh.s.Routes(), ctx: context.WithoutCancel(f.Ctx)}
	var hit pos.LookupResult
	api.do("GET", "/lookup?terminal_id="+sh.term.ID.String()+"&code="+wcode, nil, http.StatusOK, &hit)
	if hit.ItemID != rice.ID || hit.Source != "scale" {
		t.Fatalf("HTTP weight label %+v", hit)
	}
	eq(t, "HTTP weight qty", hit.Qty, "1.25")
	api.do("GET", "/lookup?terminal_id="+sh.term.ID.String()+"&code="+bad, nil, http.StatusUnprocessableEntity, nil)
}
