package inventory_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/dec"
)

// EvaluatePromotions (X1, ADR-0047): best line promotion per line, no stacking; mix and match over the lines
// left, most expensive units first; happy hour by weekday and time, also past midnight.
func TestEvaluatePromotions(t *testing.T) {
	chips, soda, juice, soap := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	snacks := uuid.New()
	line := func(id, cat uuid.UUID, qty, price string) inventory.PromoLine {
		q := dec.S(qty)
		return inventory.PromoLine{ItemID: id, CategoryID: cat, Qty: q, Gross: q.Mul(dec.S(price))}
	}
	promos := []inventory.Promotion{
		{ID: uuid.New(), Name: "Juice 2+1", Kind: "buy_x_get_y", Active: true, Rule: inventory.PromoRule{ItemIDs: []uuid.UUID{juice}, BuyQty: dec.I(2), GetQty: dec.I(1)}},
		{ID: uuid.New(), Name: "Juice 5%", Kind: "percent", Active: true, Rule: inventory.PromoRule{ItemIDs: []uuid.UUID{juice}, Percent: dec.I(5)}},
		{ID: uuid.New(), Name: "Snacks 3 for 200", Kind: "mix_match", Active: true, Rule: inventory.PromoRule{CategoryIDs: []uuid.UUID{snacks}, ItemIDs: []uuid.UUID{juice}, MixQty: dec.I(3), MixPrice: dec.I(200)}},
		{ID: uuid.New(), Name: "Soap happy hour 50%", Kind: "percent", Active: true, Rule: inventory.PromoRule{ItemIDs: []uuid.UUID{soap}, Percent: dec.I(50), Days: 1, FromTime: "17:00", ToTime: "19:00"}},
	}
	monday6pm := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC) // a Monday
	lines := []inventory.PromoLine{
		line(juice, uuid.Nil, "3", "80"), // 2+1 beats 5%: 80 off; not in the mix
		line(chips, snacks, "2", "100"),
		line(soda, snacks, "1", "60"),
		line(soap, uuid.Nil, "1", "90"),
	}
	got := inventory.EvaluatePromotions(promos, lines, monday6pm)
	want := []struct{ name, disc string }{{"Juice 2+1", "80"}, {"Snacks 3 for 200", "46.16"}, {"Snacks 3 for 200", "13.84"}, {"Soap happy hour 50%", "45"}}
	for i, w := range want {
		if got[i].Name != w.name || !got[i].Discount.Equal(dec.S(w.disc)) {
			t.Errorf("line %d = %s %s, want %s %s", i+1, got[i].Name, got[i].Discount, w.name, w.disc)
		}
	}
	// Four snacks: one set of three (the dearest), the cheapest unit pays full price.
	got = inventory.EvaluatePromotions(promos, []inventory.PromoLine{line(chips, snacks, "2", "100"), line(soda, snacks, "2", "60")}, monday6pm)
	if !got[0].Discount.Equal(dec.S("46.16")) || !got[1].Discount.Equal(dec.S("13.84")) {
		t.Errorf("four snacks = %s, %s", got[0].Discount, got[1].Discount)
	}
	// Happy hour: 19:00 is over, Tuesday is not a day of it; a 22:00–02:00 window is open at 01:00.
	for _, at := range []time.Time{monday6pm.Add(time.Hour), monday6pm.Add(24 * time.Hour)} {
		if g := inventory.EvaluatePromotions(promos, []inventory.PromoLine{line(soap, uuid.Nil, "1", "90")}, at); g[0].Discount.IsPositive() {
			t.Errorf("soap at %s = %s, want none", at, g[0].Discount)
		}
	}
	late := promos[3]
	late.Rule.Days, late.Rule.FromTime, late.Rule.ToTime = 0, "22:00", "02:00"
	if g := inventory.EvaluatePromotions([]inventory.Promotion{late}, []inventory.PromoLine{line(soap, uuid.Nil, "1", "90")}, time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)); !g[0].Discount.Equal(dec.I(45)) {
		t.Errorf("past midnight = %s", g[0].Discount)
	}
}
