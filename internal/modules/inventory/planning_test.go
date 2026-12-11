package inventory_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Planning data is set field by field; the preferred vendor's lead time is what a purchase takes.
func TestItemPlanning(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &inventory.Service{Pool: f.Pool}
	it := newItem(t, f, inventory.ItemInput{Name: "Motor"})
	intp := func(n int) *int { return &n }
	decp := func(v string) *dec.Decimal { x := dec.S(v); return &x }
	strp := func(v string) *string { return &v }

	p, err := s.SetItemPlanning(f.Ctx, it.ID, inventory.ItemPlanningInput{LeadTimeDays: intp(10), MinOrderQty: decp("50"), Multiple: decp("25"), SafetyStock: decp("5")})
	if err != nil {
		t.Fatal(err)
	}
	if p.LeadTimeDays != 10 || p.LotSizing != inventory.LotForLot || p.PurchaseLeadTime() != 10 || p.VendorID != nil {
		t.Errorf("planning: %+v", p)
	}
	testkit.Eq(t, "minimum order", p.MinOrderQty, "50")
	testkit.Eq(t, "multiple", p.Multiple, "25")
	testkit.Eq(t, "safety stock", p.SafetyStock, "5")

	// Only the fields given change.
	p, err = s.SetItemPlanning(f.Ctx, it.ID, inventory.ItemPlanningInput{LotSizing: strp(inventory.OrderUpTo), MaxQty: decp("200")})
	if err != nil {
		t.Fatal(err)
	}
	if p.LotSizing != inventory.OrderUpTo || p.LeadTimeDays != 10 {
		t.Errorf("after the second change: %+v", p)
	}
	testkit.Eq(t, "maximum", p.MaxQty, "200")
	testkit.Eq(t, "minimum order kept", p.MinOrderQty, "50")

	v := f.Vendor("Acme")
	if err := s.SetItemVendor(f.Ctx, it.ID, inventory.ItemVendorInput{PartyID: v, LeadTimeDays: intp(21), Preferred: true}); err != nil {
		t.Fatal(err)
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		p, err = inventory.LoadItemPlanning(ctx, tx, it.ID)
		return err
	})
	if p.VendorID == nil || *p.VendorID != v || p.PurchaseLeadTime() != 21 {
		t.Errorf("with a preferred vendor: %+v", p)
	}

	for _, bad := range []inventory.ItemPlanningInput{
		{Multiple: decp("0")},
		{MinOrderQty: decp("-1")},
		{LeadTimeDays: intp(-1)},
		{LotSizing: strp("weekly")},
	} {
		if _, err := s.SetItemPlanning(f.Ctx, it.ID, bad); apperr.Code(err) == "" {
			t.Errorf("accepted %+v", bad)
		}
	}
}
