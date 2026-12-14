package pos_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Promotions at the till (X1, ADR-0047): shampoo 10% off, juice buy 2 get 1, snacks any 3 for 200. The quote
// gives each line its promotion; a cashier with no discount right sells with exactly those discounts and no
// supervisor; one rupee more still needs one; every promoted line is recorded.
func TestPromotionsAtTheTill(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	inv := &inventory.Service{Pool: f.Pool}
	item := func(code, name, price string) inventory.Item {
		it := f.Item(inventory.ItemInput{Code: code, Name: name, SalePrice: d(price)})
		f.Stock(it.ID, uuid.Nil, d("50"), dec.Zero, d("1000"))
		return it
	}
	juice, chips, soda := item("JU1", "Juice", "80"), item("CH1", "Chips", "100"), item("SO1", "Soda", "60")
	promo := func(name, kind string, rule inventory.PromoRule) {
		must(inv.CreatePromotion(f.Ctx, inventory.Promotion{CompanyID: f.CompanyID, Name: name, Kind: kind, Rule: rule, Active: true}))
	}
	promo("Shampoo 10%", "percent", inventory.PromoRule{ItemIDs: []uuid.UUID{sh.shampoo.ID}, Percent: d("10")})
	promo("Juice 2+1", "buy_x_get_y", inventory.PromoRule{ItemIDs: []uuid.UUID{juice.ID}, BuyQty: d("2"), GetQty: d("1")})
	promo("Snacks 3 for 200", "mix_match", inventory.PromoRule{ItemIDs: []uuid.UUID{chips.ID, soda.ID}, MixQty: d("3"), MixPrice: d("200")})
	_, err := inv.CreatePromotion(f.Ctx, inventory.Promotion{CompanyID: f.CompanyID, Name: "Bad", Kind: "mix_match", Rule: inventory.PromoRule{MixQty: d("1"), MixPrice: d("5")}})
	wantCode(t, err, "bad_quantities")

	cart := []pos.QuoteLine{{ItemID: sh.shampoo.ID, Qty: d("2"), UnitPrice: d("320")}, {ItemID: juice.ID, Qty: d("3"), UnitPrice: d("80")},
		{ItemID: chips.ID, Qty: d("2"), UnitPrice: d("100")}, {ItemID: soda.ID, Qty: d("1"), UnitPrice: d("60")}}
	q := must(sh.s.QuotePromotions(f.Ctx, pos.QuoteInput{Lines: cart}))
	for i, w := range []string{"64", "80", "46.16", "13.84"} {
		eq(t, "quote line "+q.Lines[i].Name, q.Lines[i].Discount, w)
	}
	eq(t, "quote total", q.Total, "204")

	shift := sh.open(t, "0")
	_, cashier := sh.cashier(t, pos.PermSaleCreate)
	sale := func(discounts []string, cash string) (pos.SaleResult, error) {
		var lines []sales.SaleLine
		for i, c := range cart {
			lines = append(lines, sales.SaleLine{ItemID: c.ItemID, Qty: c.Qty, Discount: d(discounts[i])})
		}
		return sh.s.Sell(cashier, pos.SaleInput{ShiftID: shift.ID, ClientUUID: ids.New(), Lines: lines, Tenders: []sales.Tender{tender("cash", cash)}})
	}
	_, err = sale([]string{"65", "80", "46.16", "13.84"}, "935")
	wantCode(t, err, "discount_over_limit")
	r := must(sale([]string{"64", "80", "46.16", "13.84"}, "936"))
	eq(t, "bill", r.Total, "936")
	f.AssertInvariants()

	var n int
	var given dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(discount), 0) FROM pos.promotion_uses WHERE invoice_id = $1`, r.ID).Scan(&n, &given)
	})
	if n != 4 || !given.Equal(d("204")) {
		t.Fatalf("promotion uses = %d, %s", n, given)
	}
}
