package scenarios

import (
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// register is the POS screen: a register on the company's warehouse with one open shift. Receipts
// go through pos.Sell, which posts them with sales.CreateSaleTx as kind "pos" with the shift id.
type register struct {
	w     *world
	s     *pos.Service
	term  pos.Terminal
	shift pos.Shift
}

// openRegister creates register POS1 and opens a shift with no float on day. The float is part of
// the cash account, so opening a shift posts nothing and the scenario's numbers do not move.
func (w *world) openRegister(day int) *register {
	w.t.Helper()
	s := pos.New(w.f.Pool)
	term := ok(s.CreateTerminal(w.f.Ctx, pos.TerminalInput{Code: "POS1", Name: "Counter", WarehouseID: w.f.WarehouseID}))
	shift := ok(s.OpenShift(w.f.Ctx, pos.OpenShiftInput{TerminalID: term.ID, Date: testkit.Day(day)}))
	w.check()
	return &register{w: w, s: s, term: term, shift: shift}
}

// lookup is a scan at the register.
func (r *register) lookup(code string) pos.LookupResult {
	r.w.t.Helper()
	return ok(r.s.Lookup(r.w.f.Ctx, r.term.ID, code))
}

// sale rings up a walk-in receipt dated day. A cash tender with an amount is what the customer hands
// over; one without an amount pays the rest of the bill in cash.
func (r *register) sale(day int, lines []sales.SaleLine, tenders []sales.Tender) pos.SaleResult {
	r.w.t.Helper()
	res, err := r.s.Sell(r.w.f.Ctx, pos.SaleInput{ShiftID: r.shift.ID, ClientUUID: ids.New(),
		Date: testkit.Day(day).Format("2006-01-02"), Lines: lines, Tenders: tenders})
	if err != nil {
		r.w.t.Fatalf("POS sale: %v", err)
	}
	if res.Kind != "pos" || res.ShiftID != r.shift.ID || res.Status != "accepted" {
		r.w.t.Fatalf("POS receipt kind %q shift %s status %q", res.Kind, res.ShiftID, res.Status)
	}
	r.w.check()
	return res
}
