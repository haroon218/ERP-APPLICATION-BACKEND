package testkit_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// recorder collects the errors AssertInvariants reports instead of failing the test.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// I16: every transformation adds up (input + charges = output + waste + loss + variance) and its
// header agrees with its lines. A break bulk with waste and a charge holds; a header changed behind
// the engine's back is reported.
func TestInvariantI16TransformationCost(t *testing.T) {
	f := testkit.StandardCompany(t)
	rice := f.Item(inventory.ItemInput{Name: "Rice Sack", Uom: "kg"})
	f.Stock(rice.ID, uuid.Nil, dec.I(100), dec.Zero, dec.I(10000))
	clean := f.Item(inventory.ItemInput{Name: "Cleaned Rice", Uom: "kg"})
	res, err := (&mfg.Service{Pool: f.Pool}).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, AllocMethod: mfg.AllocWeight,
		Input: mfg.InputLine{ItemID: rice.ID, Qty: dec.I(100)},
		Outputs: []mfg.OutputLine{{ItemID: clean.ID, Qty: dec.I(95)},
			{IsWaste: true, WasteAbsorbsCost: true, Qty: dec.I(5), Uom: "kg", ReasonCode: "WASTE"}},
		Charges: []mfg.ChargeLine{{Type: "labor", Amount: dec.I(500)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()

	// Tamper with the header through the owner role: I16 must notice both ways.
	if _, err := f.Owner.Exec(context.Background(), `UPDATE mfg.transformations SET output_cost = output_cost + 1 WHERE id = $1`, res.ID); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{TB: t}
	orig := f.T
	f.T = rec
	f.AssertInvariants()
	f.T = orig
	var i16 []string
	for _, e := range rec.errs {
		if strings.HasPrefix(e, "I16") {
			i16 = append(i16, e)
		}
	}
	if len(i16) != 2 {
		t.Fatalf("I16 should report the unbalanced header and the header/lines mismatch, got %v", rec.errs)
	}
}
