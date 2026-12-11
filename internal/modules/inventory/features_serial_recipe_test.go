package inventory_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// The serial switch changes how stock is keyed: it is refused while the item has stock, and on/off
// sets tracking and the form section.
func TestFeatureSwitchSerial(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)

	stocked, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Phone"})
	f.Stock(stocked.ID, uuid.Nil, dec.I(3), dec.Zero, dec.I(3000))
	_, err := s.SetFeature(f.Ctx, stocked.ID, inventory.FeatureSerial, true, inventory.FeatureOptions{})
	wantCode(t, "serial on with stock", err, "has_stock")

	it, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Laptop"})
	d, err := s.SetFeature(f.Ctx, it.ID, inventory.FeatureSerial, true, inventory.FeatureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Tracking != "serial" {
		t.Fatalf("serial on: tracking %s", d.Tracking)
	}
	if got := strings.Join(sections(t, f, it.ID), ","); got != "basic,serial" {
		t.Fatalf("sections with serial on = %s", got)
	}
	d, err = s.SetFeature(f.Ctx, it.ID, inventory.FeatureSerial, false, inventory.FeatureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Tracking != "none" {
		t.Fatalf("serial off: tracking %s", d.Tracking)
	}
	if got := strings.Join(sections(t, f, it.ID), ","); got != "basic" {
		t.Fatalf("sections with serial off = %s", got)
	}
	f.AssertInvariants()
}

// The recipe switch shows the recipe section; it cannot go off while the item has a recipe, and
// can once it has none.
func TestFeatureSwitchRecipe(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	part, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Screw"})

	kit, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Repair Kit", ItemType: "kit"})
	if _, err := s.SetFeature(f.Ctx, kit.ID, inventory.FeatureRecipe, true, inventory.FeatureOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sections(t, f, kit.ID), ","); got != "basic,recipe" {
		t.Fatalf("sections with recipe on = %s", got)
	}
	if _, err := (&mfg.Service{Pool: f.Pool}).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: kit.ID,
		Lines: []mfg.BomLineInput{{ItemID: part.ID, Qty: dec.I(4)}}}); err != nil {
		t.Fatal(err)
	}
	_, err := s.SetFeature(f.Ctx, kit.ID, inventory.FeatureRecipe, false, inventory.FeatureOptions{})
	wantCode(t, "recipe off with a recipe", err, "in_use")
	if got := strings.Join(sections(t, f, kit.ID), ","); got != "basic,recipe" {
		t.Fatalf("a refused switch changed the sections: %s", got)
	}

	// Without a recipe it switches off; recipe does not change how stock is keyed, so stock is fine.
	other, _ := s.AddItem(f.Ctx, inventory.ItemInput{CompanyID: f.CompanyID, Name: "Gift Box"})
	f.Stock(other.ID, uuid.Nil, dec.I(2), dec.Zero, dec.I(100))
	if _, err := s.SetFeature(f.Ctx, other.ID, inventory.FeatureRecipe, true, inventory.FeatureOptions{}); err != nil {
		t.Fatal(err)
	}
	d, err := s.SetFeature(f.Ctx, other.ID, inventory.FeatureRecipe, false, inventory.FeatureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Tracking != "none" {
		t.Errorf("recipe switch changed tracking: %s", d.Tracking)
	}
	if got := strings.Join(sections(t, f, other.ID), ","); got != "basic" {
		t.Fatalf("sections with recipe off = %s", got)
	}
	f.AssertInvariants()
}
