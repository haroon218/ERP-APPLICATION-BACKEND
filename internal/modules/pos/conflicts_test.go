package pos_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// cashier adds a user and returns it with a context holding only perms.
func (sh *shop) cashier(t *testing.T, perms ...string) (uuid.UUID, context.Context) {
	t.Helper()
	f := sh.f
	uid := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, $3, 'x', 'Cashier')`,
			uid, f.TenantID, "cashier-"+uid.String()+"@test.local")
		return err
	})
	p := map[string]bool{}
	for _, x := range perms {
		p[x] = true
	}
	return uid, tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: uid, Permissions: p})
}

// approve issues a supervisor override token for the cashier, as POST /auth/overrides does after
// checking the PIN (the owner is the supervisor).
func (sh *shop) approve(t *testing.T, cashierID uuid.UUID, action string, doc uuid.UUID, amount string) string {
	t.Helper()
	f := sh.f
	tok := "tok-" + ids.New().String()
	var docID *uuid.UUID
	if doc != uuid.Nil {
		docID = &doc
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO core.override_tokens (id, tenant_id, company_id, branch_id, token_hash, action, document_id, amount, supervisor_id, requested_by, expires_at)
			VALUES ($1, $2, $3, $4, encode(sha256(convert_to($5::text, 'UTF8')), 'hex'), $6, $7, $8, $9, $10, now() + interval '60 seconds')`,
			ids.New(), f.TenantID, f.CompanyID, f.BranchID, tok, action, docID, dec.S(amount), f.UserID, cashierID)
		return err
	})
	return tok
}

func fields(t *testing.T, err error) map[string]string {
	t.Helper()
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("not an apperr: %v", err)
	}
	return ae.Fields
}

type line = map[string]any

func offlineSale(client, customer uuid.UUID, date string, lines []line, tenders ...line) json.RawMessage {
	m := map[string]any{"client_uuid": client, "lines": lines, "tenders": tenders, "offline_at": "2027-01-02T11:00:00Z"}
	if date != "" {
		m["date"] = date
	}
	if customer != uuid.Nil {
		m["customer_id"] = customer
	}
	if len(tenders) == 0 {
		m["tenders"] = []line{}
	}
	return raw(m)
}

func codes(cs []pos.Conflict) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, c.Code)
	}
	return out
}

func wantCodes(t *testing.T, what string, cs []pos.Conflict, want ...string) {
	t.Helper()
	got := codes(cs)
	if len(got) != len(want) {
		t.Fatalf("%s: conflicts %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: conflicts %v, want %v", what, got, want)
		}
	}
}

// docs/10 §8.3: receipts rung up offline are posted as rung up; every rule they broke waits in the
// review queue. Only stock the "block" policy will not let go negative holds a receipt back.
func TestOfflineConflicts(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	limit := d("10")
	must(sh.s.UpdateTerminal(f.Ctx, sh.term.ID, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID,
		MaxLineDiscountPct: &limit, Version: sh.term.Version}))
	shift := sh.open(t, "1000")
	_, cashier := sh.cashier(t, pos.PermSaleCreate)

	soap := f.Item(inventory.ItemInput{Name: "Old soap", SalePrice: d("50")})
	f.Stock(soap.ID, uuid.Nil, d("10"), dec.Zero, d("300"))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.items SET status = 'blocked' WHERE id = $1`, soap.ID)
		return err
	})
	lastOne := f.Item(inventory.ItemInput{Name: "Last one", SalePrice: d("100")})
	f.Stock(lastOne.ID, uuid.Nil, d("1"), dec.Zero, d("60"))
	none := f.Item(inventory.ItemInput{Name: "Not in yet", SalePrice: d("70")})
	ali := f.Customer("Ali", d("500"), 30)

	exact := line{"method": "cash"}
	r1, r2, r3, r4, r5, r6, r7 := ids.New(), ids.New(), ids.New(), ids.New(), ids.New(), ids.New(), ids.New()
	shampoo := sh.shampoo.ID
	res := must(sh.s.Sync(cashier, pos.SyncInput{TerminalID: sh.term.ID, ShiftID: shift.ID, DeviceID: "till-1", Sales: []json.RawMessage{
		offlineSale(r1, uuid.Nil, "", []line{{"item_id": shampoo, "qty": "1", "unit_price": "300"}}, exact),                 // price changed
		offlineSale(r2, uuid.Nil, "", []line{{"item_id": soap.ID, "qty": "1"}}, exact),                                      // item blocked
		offlineSale(r3, uuid.Nil, "", []line{{"item_id": shampoo, "qty": "1", "discount": "80"}}, exact),                    // discount
		offlineSale(r4, ali, "", []line{{"item_id": shampoo, "qty": "3"}}),                                                  // credit limit
		offlineSale(r5, uuid.Nil, "", []line{{"item_id": lastOne.ID, "qty": "2"}}, line{"method": "cash", "amount": "200"}), // held
		offlineSale(r6, uuid.Nil, "", []line{{"item_id": none.ID, "qty": "1"}}, exact),                                      // held
		offlineSale(r7, uuid.Nil, "", []line{{"item_id": none.ID, "qty": "1"}}, exact),                                      // held
	}}))
	f.AssertInvariants()
	if res.Accepted != 4 || res.WithConflicts != 4 || res.Held != 3 || res.Failed != 0 {
		t.Fatalf("batch: accepted %d with conflicts %d held %d failed %d", res.Accepted, res.WithConflicts, res.Held, res.Failed)
	}
	for i, want := range []string{"accepted_with_conflict", "accepted_with_conflict", "accepted_with_conflict", "accepted_with_conflict", "held", "held", "held"} {
		if res.Results[i].Status != want {
			t.Errorf("receipt %d: %s, want %s (%+v)", i+1, res.Results[i].Status, want, res.Results[i].Error)
		}
	}

	// 1. Taken at the price charged, flagged with both prices.
	wantCodes(t, "price", res.Results[0].Conflicts, pos.ConflictPriceChanged)
	c := res.Results[0].Conflicts[0]
	if c.LineNo != 1 || c.Details["charged"] != "300" || c.Details["server_price"] != "320" {
		t.Errorf("price conflict %+v", c)
	}
	eq(t, "receipt 1 total", res.Results[0].Total, "300")
	// 2. Blocked item sold.
	wantCodes(t, "blocked", res.Results[1].Conflicts, pos.ConflictItemBlocked)
	if res.Results[1].Conflicts[0].Details["status"] != "blocked" {
		t.Errorf("blocked conflict %+v", res.Results[1].Conflicts[0])
	}
	// 3. A cashier who may give no discount gave 80.
	wantCodes(t, "discount", res.Results[2].Conflicts, pos.ConflictDiscountLimit)
	eq(t, "receipt 3 total", res.Results[2].Total, "240")
	// 4. Ali's 960 on credit is over the 500 limit: posted to the khata, flagged.
	wantCodes(t, "credit", res.Results[3].Conflicts, pos.ConflictCreditLimit)
	eq(t, "Ali owes", f.PartyBalance(ali, "ar"), "960")
	// 5–7. Held: stock would go negative under the "block" policy. Nothing posted.
	for i := 4; i < 7; i++ {
		r := res.Results[i]
		wantCodes(t, "held", r.Conflicts, pos.ConflictNegativeStock)
		if r.InvoiceID != nil || !r.Conflicts[0].Held || r.Conflicts[0].Details["policy"] != "block" {
			t.Errorf("held receipt %d: %+v", i+1, r)
		}
	}
	eq(t, "nothing taken from Last one", f.StockQty(lastOne.ID), "1")
	var heldN, conflictN int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT held, conflicts FROM pos.sync_batches WHERE id = $1`, res.BatchID).Scan(&heldN, &conflictN)
	})
	if heldN != 3 || conflictN != 4 {
		t.Errorf("batch counters: held %d conflicts %d", heldN, conflictN)
	}
	// The posted receipts carry their conflicts.
	if n := count(t, f, `SELECT count(*) FROM sales.invoices WHERE company_id = $1 AND sync_conflicts IS NOT NULL AND shift_id = $2`, f.CompanyID, shift.ID); n != 4 {
		t.Errorf("invoices with sync_conflicts: %d", n)
	}

	// Sending a held receipt again while the stock is still missing queues nothing new.
	again := must(sh.s.Sync(cashier, pos.SyncInput{ShiftID: shift.ID, Sales: []json.RawMessage{
		offlineSale(r5, uuid.Nil, "", []line{{"item_id": lastOne.ID, "qty": "2"}}, line{"method": "cash", "amount": "200"})}}))
	if again.Held != 1 || len(again.Results[0].Conflicts) != 1 {
		t.Fatalf("resend while short: %+v", again.Results)
	}
	if n := count(t, f, `SELECT count(*) FROM pos.sync_conflicts WHERE client_uuid = $1`, r5); n != 1 {
		t.Errorf("conflicts for the held receipt after a resend: %d", n)
	}
	// Stock arrives; the register sends it again and it posts. Its queue entry closes itself.
	f.Stock(lastOne.ID, uuid.Nil, d("5"), dec.Zero, d("300"))
	posted := must(sh.s.Sync(cashier, pos.SyncInput{ShiftID: shift.ID, Sales: []json.RawMessage{
		offlineSale(r5, uuid.Nil, "", []line{{"item_id": lastOne.ID, "qty": "2"}}, line{"method": "cash", "amount": "200"})}}))
	if posted.Accepted != 1 || posted.Results[0].Status != "accepted" {
		t.Fatalf("resend with stock: %+v", posted.Results)
	}
	f.AssertInvariants()
	eq(t, "Last one after the held sale", f.StockQty(lastOne.ID), "4")
	if n := count(t, f, `SELECT count(*) FROM pos.sync_conflicts WHERE client_uuid = $1 AND status = 'resolved' AND resolution = 'posted' AND invoice_id IS NOT NULL`, r5); n != 1 {
		t.Errorf("held conflict not closed by the resend")
	}
	if n := count(t, f, `SELECT count(*) FROM pos.sync_items WHERE client_uuid = $1 AND status = 'held'`, r5); n != 0 {
		t.Errorf("held sync items left: %d", n)
	}

	// The review queue, oldest first, in pages.
	all := must2(sh.s.ListConflicts(f.Ctx, pos.ConflictFilter{}))
	wantCodes(t, "queue", all, pos.ConflictPriceChanged, pos.ConflictItemBlocked, pos.ConflictDiscountLimit, pos.ConflictCreditLimit,
		pos.ConflictNegativeStock, pos.ConflictNegativeStock)
	if all[0].DocNo == "" || all[0].ClientUUID == nil || *all[0].ClientUUID != r1 || all[4].Held != true {
		t.Errorf("queue entry %+v", all[0])
	}
	page1, next, err := sh.s.ListConflicts(f.Ctx, pos.ConflictFilter{Limit: 4})
	if err != nil || len(page1) != 4 || next == nil {
		t.Fatalf("page 1: %d %v %v", len(page1), next, err)
	}
	page2, next2, err := sh.s.ListConflicts(f.Ctx, pos.ConflictFilter{Limit: 4, After: next})
	if err != nil || len(page2) != 2 || next2 != nil || page2[0].ID != all[4].ID {
		t.Fatalf("page 2: %d %v %v", len(page2), next2, err)
	}
	if only := must2(sh.s.ListConflicts(f.Ctx, pos.ConflictFilter{Code: pos.ConflictCreditLimit})); len(only) != 1 {
		t.Errorf("filter by code: %d", len(only))
	}

	// Resolve: accept a posted receipt's conflict, once.
	acc := must(sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[0].ID, Action: "accept", Note: "price list was late"}))
	if acc.Conflict.Status != "resolved" || acc.Conflict.Resolution != "accepted" || acc.Conflict.ResolvedBy == nil {
		t.Errorf("accepted %+v", acc.Conflict)
	}
	_, err = sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[0].ID, Action: "accept"})
	wantCode(t, err, "conflict_resolved")
	_, err = sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[1].ID, Action: "post"})
	wantCode(t, err, "receipt_posted")
	_, err = sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[4].ID, Action: "accept"})
	wantCode(t, err, "receipt_held")
	_, err = sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[4].ID, Action: "dismiss"})
	wantCode(t, err, "note_required")
	if n := count(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'pos.sync_conflict' AND entity_id = $1`, all[0].ID); n != 1 {
		t.Errorf("audit rows for the resolution: %d", n)
	}

	// A supervisor posts held receipt 6 from the queue: refused while the stock is missing, then
	// posted once it is there.
	_, err = sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[4].ID, Action: "post"})
	wantCode(t, err, "insufficient_stock")
	f.Stock(none.ID, uuid.Nil, d("3"), dec.Zero, d("120"))
	pr := must(sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[4].ID, Action: "post"}))
	f.AssertInvariants()
	if pr.Receipt == nil || pr.Conflict.Resolution != "posted" || pr.Conflict.InvoiceID == nil || *pr.Conflict.InvoiceID != pr.Receipt.ID {
		t.Fatalf("posted from the queue: %+v", pr)
	}
	eq(t, "posted receipt total", pr.Receipt.Total, "70")
	eq(t, "Not in yet after the posted receipt", f.StockQty(none.ID), "2")
	// Receipt 7 was rung up twice by mistake: dismissed, nothing posts.
	dis := must(sh.s.ResolveConflict(f.Ctx, pos.ResolveInput{ConflictID: all[5].ID, Action: "dismiss", Note: "rung up twice"}))
	if dis.Conflict.Resolution != "dismissed" {
		t.Errorf("dismissed %+v", dis.Conflict)
	}
	if n := count(t, f, `SELECT count(*) FROM pos.sync_items WHERE client_uuid = $1 AND status = 'dismissed'`, r7); n != 1 {
		t.Errorf("dismissed sync item: %d", n)
	}
	eq(t, "Not in yet after the dismissal", f.StockQty(none.ID), "2")
	if open := must2(sh.s.ListConflicts(f.Ctx, pos.ConflictFilter{})); len(open) != 3 {
		t.Errorf("open entries left: %d", len(open))
	}

	// A duplicate brings back the receipt's conflicts.
	dup := must(sh.s.Sync(cashier, pos.SyncInput{ShiftID: shift.ID, Sales: []json.RawMessage{
		offlineSale(r1, uuid.Nil, "", []line{{"item_id": shampoo, "qty": "1", "unit_price": "300"}}, exact)}}))
	if dup.Duplicates != 1 || len(dup.Results[0].Conflicts) != 1 || dup.Results[0].Conflicts[0].Status != "resolved" {
		t.Errorf("duplicate %+v", dup.Results)
	}

	// January is closed: an offline receipt dated in it posts on 1 February and keeps its date.
	closeJanuary(t, f)
	late := must(sh.s.Sync(cashier, pos.SyncInput{ShiftID: shift.ID, Sales: []json.RawMessage{
		offlineSale(ids.New(), uuid.Nil, "2027-01-02", []line{{"item_id": shampoo, "qty": "1"}}, exact)}}))
	wantCodes(t, "period", late.Results[0].Conflicts, pos.ConflictPeriodClosed)
	var docDate time.Time
	var offlineDate string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT doc_date, custom->>'offline_date' FROM sales.invoices WHERE id = $1`, *late.Results[0].InvoiceID).Scan(&docDate, &offlineDate)
	})
	if docDate.Format("2006-01-02") != "2027-02-01" || offlineDate != "2027-01-02" {
		t.Errorf("period closed: posted %s, offline date %q", docDate.Format("2006-01-02"), offlineDate)
	}
	f.AssertInvariants()
	// Online, a receipt dated in a closed period is refused.
	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{{Method: "cash"}}})
	wantCode(t, err, "period_closed")
}

// With the "allow" policy an offline receipt takes stock below zero and is flagged.
func TestOfflineNegativeStockAllowed(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{NegativeStock: "allow", OpeningCash: dec.I(100000), OpeningBank: dec.I(100000)})
	s := pos.New(f.Pool)
	it := f.Item(inventory.ItemInput{Name: "Bread", SalePrice: d("40")})
	f.Stock(it.ID, uuid.Nil, d("1"), dec.Zero, d("25"))
	term := must(s.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID}))
	shift := must(s.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: term.ID, Date: testkit.Day(2)}))
	res := must(s.Sync(f.Ctx, pos.SyncInput{ShiftID: shift.ID, Sales: []json.RawMessage{
		offlineSale(ids.New(), uuid.Nil, "", []line{{"item_id": it.ID, "qty": "3"}}, line{"method": "cash"})}}))
	wantCodes(t, "negative", res.Results[0].Conflicts, pos.ConflictNegativeStock)
	c := res.Results[0].Conflicts[0]
	if c.LineNo != 1 || c.ItemID == nil || *c.ItemID != it.ID || c.Details["balance"] != "-2" {
		t.Errorf("negative stock conflict %+v", c)
	}
	eq(t, "stock", f.StockQty(it.ID), "-2")
	f.AssertInvariants()
}

// docs/15 "POS PIN override": a cashier without the permission needs a supervisor's single-use
// token, bound to the action, the document and the amount.
func TestSupervisorOverrides(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	limit := d("10")
	must(sh.s.UpdateTerminal(f.Ctx, sh.term.ID, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID,
		MaxLineDiscountPct: &limit, Version: sh.term.Version}))
	shift := sh.open(t, "1000")
	cid, cashier := sh.cashier(t, pos.PermSaleCreate, sales.PermDiscountApply)

	// Discount 50 on 320 (15.6%) is over the 10% limit.
	cart := ids.New()
	disc := pos.SaleInput{ShiftID: shift.ID, ClientUUID: cart, Lines: []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d("1"), Discount: d("50")}},
		Tenders: []sales.Tender{{Method: "cash"}}}
	_, err := sh.s.Sell(cashier, disc)
	wantCode(t, err, "discount_over_limit")
	fl := fields(t, err)
	if fl["override_action"] != pos.PermDiscountOverride || fl["override_amount"] != "50" || fl["override_document_id"] != cart.String() {
		t.Errorf("override request fields %v", fl)
	}
	// A token for another amount does not fit, and is not used up by the failed sale.
	disc.Overrides = map[string]string{pos.PermDiscountOverride: sh.approve(t, cid, pos.PermDiscountOverride, cart, "40")}
	_, err = sh.s.Sell(cashier, disc)
	wantCode(t, err, "override_mismatch")
	eq(t, "nothing posted", f.StockQty(sh.shampoo.ID), "100")
	tok := sh.approve(t, cid, pos.PermDiscountOverride, cart, "50")
	disc.Overrides = map[string]string{pos.PermDiscountOverride: tok}
	r1, err := sh.s.Sell(cashier, disc)
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	eq(t, "discounted total", r1.Total, "270")
	if n := count(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity_id = $1 AND action = 'override'`, r1.ID); n != 1 {
		t.Errorf("override audit rows on the receipt: %d", n)
	}
	if n := count(t, f, `SELECT count(*) FROM core.override_tokens WHERE consumed_at IS NOT NULL`); n != 1 {
		t.Errorf("consumed tokens: %d", n)
	}
	// Single use.
	again := disc
	again.ClientUUID = ids.New()
	_, err = sh.s.Sell(cashier, again)
	wantCode(t, err, "override_used")

	// An entered price that is not the list price.
	pc := pos.SaleInput{ShiftID: shift.ID, ClientUUID: ids.New(), Lines: []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d("2"), UnitPrice: pd("300")}},
		Tenders: []sales.Tender{{Method: "cash"}}}
	_, err = sh.s.Sell(cashier, pc)
	wantCode(t, err, "price_override_required")
	if fl := fields(t, err); fl["override_action"] != sales.PermPriceOverride || fl["override_amount"] != "600" {
		t.Errorf("price override fields %v", fl)
	}
	pc.Overrides = map[string]string{sales.PermPriceOverride: sh.approve(t, cid, sales.PermPriceOverride, pc.ClientUUID, "600")}
	r2 := must(sh.s.Sell(cashier, pc))
	eq(t, "re-priced total", r2.Total, "600")
	// Below the item's minimum price the stronger approval is asked for.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.items SET min_price = 290 WHERE id = $1`, sh.shampoo.ID)
		return err
	})
	bm := pos.SaleInput{ShiftID: shift.ID, ClientUUID: ids.New(), Lines: []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d("1"), UnitPrice: pd("250")}},
		Tenders: []sales.Tender{{Method: "cash"}}}
	_, err = sh.s.Sell(cashier, bm)
	wantCode(t, err, "price_override_required")
	if fl := fields(t, err); fl["override_action"] != sales.PermPriceBelowMin || fl["override_amount"] != "250" {
		t.Errorf("below-min override fields %v", fl)
	}
	bm.Overrides = map[string]string{sales.PermPriceBelowMin: sh.approve(t, cid, sales.PermPriceBelowMin, bm.ClientUUID, "250")}
	must(sh.s.Sell(cashier, bm))
	f.AssertInvariants()

	// Void: bound to the receipt and its total.
	err = sh.s.Void(cashier, pos.VoidInput{InvoiceID: r1.ID, Reason: "wrong item"})
	wantCode(t, err, "override_required")
	if fl := fields(t, err); fl["override_action"] != pos.PermSaleVoid || fl["override_amount"] != "270" {
		t.Errorf("void override fields %v", fl)
	}
	if err := sh.s.Void(cashier, pos.VoidInput{InvoiceID: r1.ID, Reason: "wrong item",
		OverrideToken: sh.approve(t, cid, pos.PermSaleVoid, r1.ID, "270")}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if n := count(t, f, `SELECT count(*) FROM pos.voids WHERE invoice_id = $1 AND approved_by = $2 AND override_id IS NOT NULL`, r1.ID, f.UserID); n != 1 {
		t.Errorf("void approval not recorded")
	}

	// No-sale drawer opening.
	_, err = sh.s.OpenDrawer(cashier, pos.DrawerOpenInput{ShiftID: shift.ID, Reason: "change for the till next door"})
	wantCode(t, err, "override_required")
	do := must(sh.s.OpenDrawer(cashier, pos.DrawerOpenInput{ShiftID: shift.ID, Reason: "change for the till next door",
		OverrideToken: sh.approve(t, cid, pos.PermDrawerOpen, uuid.Nil, "0")}))
	if do.ApprovedBy == nil || *do.ApprovedBy != f.UserID {
		t.Errorf("drawer approval %+v", do)
	}
	must(sh.s.OpenDrawer(f.Ctx, pos.DrawerOpenInput{ShiftID: shift.ID, Reason: "count check"})) // holds pos.drawer.open
	_, err = sh.s.OpenDrawer(f.Ctx, pos.DrawerOpenInput{ShiftID: shift.ID})
	wantCode(t, err, "reason_required")
	x := must(sh.s.XReport(f.Ctx, shift.ID))
	if x.DrawerOpens != 2 || x.Voids != 1 {
		t.Errorf("x report: drawer opens %d voids %d", x.DrawerOpens, x.Voids)
	}
}

func pd(s string) *dec.Decimal {
	v := dec.S(s)
	return &v
}

func must2[T any, C any](v T, _ C, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// closeJanuary closes the accounting period of January 2027, creating the year if needed.
func closeJanuary(t *testing.T, f *testkit.Fixture) {
	t.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.fiscal_periods WHERE company_id = $1 AND '2027-01-15'::date BETWEEN start_date AND end_date`, f.CompanyID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			fy := ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO core.fiscal_years (id, tenant_id, company_id, name, start_date, end_date) VALUES ($1, $2, $3, 'FY 2027', '2027-01-01', '2027-12-31')`,
				fy, f.TenantID, f.CompanyID); err != nil {
				return err
			}
			for m := 0; m < 12; m++ {
				start := time.Date(2027, time.Month(m+1), 1, 0, 0, 0, 0, time.UTC)
				if _, err := tx.Exec(ctx, `INSERT INTO core.fiscal_periods (id, tenant_id, company_id, fiscal_year_id, period_no, start_date, end_date) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
					ids.New(), f.TenantID, f.CompanyID, fy, m+1, start, start.AddDate(0, 1, -1)); err != nil {
					return err
				}
			}
		}
		_, err := tx.Exec(ctx, `UPDATE core.fiscal_periods SET status = 'closed' WHERE company_id = $1 AND '2027-01-15'::date BETWEEN start_date AND end_date`, f.CompanyID)
		return err
	})
}
