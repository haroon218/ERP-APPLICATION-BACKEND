package pos_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
)

// Restaurant (ADR-0035): tables, one open order per table resumed anywhere, and a bill that is a normal
// POS sale with the register's service charge as a service-item line.
func TestRestaurantTables(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	t1 := must(sh.s.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T1", Area: "Hall"}))
	if t1.Seats != 4 || !t1.IsActive || t1.HeldCartID != nil {
		t.Fatalf("new table = %+v, want 4 seats, active, free", t1)
	}
	must(sh.s.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T2", Area: "Hall", Seats: 2}))
	_, err := sh.s.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T1"})
	wantCode(t, err, "table_code_taken")

	cart := json.RawMessage(`{"lines":[{"item_id":"x","qty":"2","sent":"2"}]}`)
	h := must(sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: sh.term.ID, TableID: t1.ID, Label: "Table T1", Cart: cart}))
	_, err = sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: sh.term.ID, TableID: t1.ID, Label: "Table T1", Cart: cart})
	wantCode(t, err, "table_busy")

	tables := must(sh.s.ListTables(f.Ctx, false))
	if len(tables) != 2 || tables[0].Code != "T1" || tables[0].HeldCartID == nil || *tables[0].HeldCartID != h.ID || tables[1].HeldCartID != nil {
		t.Fatalf("tables = %+v, want T1 open with the held cart, T2 free", tables)
	}
	// Another register of the company opens the table; the table is free again.
	r2 := must(sh.s.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R2", Name: "Register 2", WarehouseID: f.WarehouseID, ServiceChargePct: d("10")}))
	eq(t, "register service charge", r2.ServiceChargePct, "10")
	must(sh.s.Resume(f.Ctx, h.ID))
	if tables = must(sh.s.ListTables(f.Ctx, false)); tables[0].HeldCartID != nil {
		t.Fatalf("T1 after resume = %+v, want free", tables[0])
	}

	// The bill: 2 shampoos (640) and the 10% service charge (64) as a service line.
	svc := f.Item(inventory.ItemInput{Code: "SERVICE-CHARGE", Name: "Service charge", ItemType: "service"})
	shift := sh.open(t, "0")
	price := d("64")
	res := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d("2")}, {ItemID: svc.ID, Qty: d("1"), UnitPrice: &price}},
		Tenders: []sales.Tender{tender("cash", "704")}})
	eq(t, "bill total", res.Total, "704")

	inactive := false
	must(sh.s.SaveTable(f.Ctx, t1.ID, pos.TableInput{Code: "T1", Area: "Hall", IsActive: &inactive}))
	if tables = must(sh.s.ListTables(f.Ctx, false)); len(tables) != 1 || tables[0].Code != "T2" {
		t.Fatalf("active tables = %+v, want T2 only", tables)
	}
	_, err = sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: sh.term.ID, TableID: t1.ID, Label: "Table T1", Cart: cart})
	wantCode(t, err, "table_inactive")
}
