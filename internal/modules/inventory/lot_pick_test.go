package inventory_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// stockedLot creates a lot with an expiry date and puts qty of it in stock at 10 each.
func stockedLot(f *testkit.Fixture, itemID uuid.UUID, lotNo string, expiry time.Time, qty int64) uuid.UUID {
	f.T.Helper()
	lot := lotWithExpiry(f, itemID, lotNo, expiry)
	if qty > 0 {
		f.Stock(itemID, lot, dec.I(qty), dec.Zero, dec.I(qty*10))
	}
	return lot
}

func setLotStatus(f *testkit.Fixture, lot uuid.UUID, status string) {
	f.T.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.lots SET status = $2 WHERE id = $1`, lot, status)
		return err
	})
}

func lotStock(f *testkit.Fixture, lot uuid.UUID) dec.Decimal {
	f.T.Helper()
	var q dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE lot_id = $1`, lot).Scan(&q)
	})
	return q
}

func allocate(f *testkit.Fixture, it inventory.Item, qty int64, pick inventory.LotPick) ([]inventory.LotAlloc, error) {
	var out []inventory.LotAlloc
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = inventory.AllocateLotsWith(ctx, tx, f.CompanyID, it, f.WarehouseID, inventory.StateAvailable, dec.I(qty), pick)
		return err
	})
	return out, err
}

func wantAllocs(t *testing.T, what string, got []inventory.LotAlloc, want ...any) {
	t.Helper()
	if len(got) != len(want)/2 {
		t.Fatalf("%s: %d allocations %+v, want %d", what, len(got), got, len(want)/2)
	}
	for i := range got {
		if got[i].LotID != want[2*i].(uuid.UUID) || !got[i].Qty.Equal(dec.I(int64(want[2*i+1].(int)))) {
			t.Errorf("%s: allocation %d = %+v, want %v %v", what, i, got[i], want[2*i], want[2*i+1])
		}
	}
}

func TestAllocationSkipsHeldQuarantinedAndExpiredLots(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Name: "Syrup", Lots: true, Expiry: true})
	a := stockedLot(f, it.ID, "A", testkit.Day(10), 5) // expires day 10, ok
	q := stockedLot(f, it.ID, "Q", testkit.Day(20), 5) // quarantined
	h := stockedLot(f, it.ID, "H", testkit.Day(30), 5) // on hold
	x := stockedLot(f, it.ID, "X", testkit.Day(40), 5) // expired by status
	e := stockedLot(f, it.ID, "E", testkit.Day(50), 5) // ok
	setLotStatus(f, q, inventory.LotQuarantine)
	setLotStatus(f, h, inventory.LotBlocked)
	setLotStatus(f, x, inventory.LotExpired)

	// AllocateLots (no date): only ok lots, first expiring first.
	var got []inventory.LotAlloc
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		got, err = inventory.AllocateLots(ctx, tx, f.CompanyID, it, f.WarehouseID, "", dec.I(8))
		return err
	})
	wantAllocs(t, "no date", got, a, 5, e, 3)

	// On day 15 lot A has passed its date: it is skipped although its status is still ok.
	got, err := allocate(f, it, 4, inventory.LotPick{AsOf: testkit.Day(15)})
	if err != nil {
		t.Fatal(err)
	}
	wantAllocs(t, "day 15", got, e, 4)
	// A lot expiring on the document date is still usable that day.
	got, err = allocate(f, it, 2, inventory.LotPick{AsOf: testkit.Day(10)})
	if err != nil {
		t.Fatal(err)
	}
	wantAllocs(t, "day 10", got, a, 2)

	// Short: the error says how much sits in lots it may not take (A 5, Q 5, H 5, X 5).
	_, err = allocate(f, it, 6, inventory.LotPick{AsOf: testkit.Day(15)})
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != "insufficient_stock" || !strings.Contains(ae.Detail, "Syrup: 1 ") || !strings.Contains(ae.Detail, "20 more is in lots on hold") {
		t.Fatalf("short allocation: %v", err)
	}

	// An expiry write-off takes expired lots too (by date and by status), never held or quarantined ones.
	got, err = allocate(f, it, 12, inventory.LotPick{AsOf: testkit.Day(45), IncludeExpired: true})
	if err != nil {
		t.Fatal(err)
	}
	wantAllocs(t, "expiry write-off", got, a, 5, x, 5, e, 2)
}

func TestWriteOffTakesExpiredLotsOnlyForExpiry(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Yogurt", Lots: true, Expiry: true})
	old := stockedLot(f, it.ID, "OLD", testkit.Day(5), 4)
	fresh := stockedLot(f, it.ID, "FRESH", testkit.Day(60), 6)

	// Damage on day 10: the expired lot is not touched, the fresh one is.
	if _, err := s.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(10), ReasonCode: "DAMAGED",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(2)}}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "expired lot untouched", lotStock(f, old), "4")
	testkit.Eq(t, "fresh lot damaged", lotStock(f, fresh), "4")
	// Expiry write-off on day 10 without naming a lot: it removes the expired lot first.
	if _, err := s.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(10), ReasonCode: "EXPIRED",
		Lines: []inventory.AdjustLine{{ItemID: it.ID, Qty: dec.I(4)}}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "expired lot written off", lotStock(f, old), "0")
	testkit.Eq(t, "fresh lot kept", lotStock(f, fresh), "4")
	testkit.Eq(t, "loss – expiry", f.AccountBalance("5210"), "40")
	testkit.Eq(t, "loss – damage", f.AccountBalance("5200"), "20")
	f.AssertInvariants()
}

func TestExpireLotsAndHold(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	it := f.Item(inventory.ItemInput{Name: "Vaccine", Lots: true, Expiry: true})
	withStock := stockedLot(f, it.ID, "V1", testkit.Day(5), 3)
	empty := stockedLot(f, it.ID, "V2", testkit.Day(6), 0)
	later := stockedLot(f, it.ID, "V3", testkit.Day(90), 7)

	expire := func(day int) int64 {
		var n int64
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			n, err = inventory.ExpireLots(ctx, tx, f.CompanyID, testkit.Day(day))
			return err
		})
		return n
	}
	if n := expire(10); n != 2 {
		t.Fatalf("expired %d lots, want 2", n)
	}
	if n := expire(11); n != 0 {
		t.Fatalf("expired again: %d", n)
	}
	status := func(lot uuid.UUID) string {
		var st string
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT status FROM inventory.lots WHERE id = $1`, lot).Scan(&st)
		})
		return st
	}
	if status(withStock) != inventory.LotExpired || status(empty) != inventory.LotExpired || status(later) != inventory.LotOK {
		t.Fatalf("statuses %s %s %s", status(withStock), status(empty), status(later))
	}
	var notes int
	var title string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*), max(title) FROM core.notifications WHERE company_id = $1 AND kind = $2`, f.CompanyID, inventory.EventLotExpired).Scan(&notes, &title)
	})
	if notes != 1 || title != "1 lot(s) with stock have expired" {
		t.Errorf("notifications %d %q", notes, title)
	}

	// On hold: no pick takes the lot until it is released.
	if err := s.SetLotStatus(f.Ctx, inventory.LotStatusInput{LotID: later, Status: inventory.LotBlocked, Reason: "recall check"}); err != nil {
		t.Fatal(err)
	}
	if _, err := allocate(f, it, 1, inventory.LotPick{}); err == nil {
		t.Fatal("a lot on hold was allocated")
	}
	if err := s.SetLotStatus(f.Ctx, inventory.LotStatusInput{LotID: later, Status: inventory.LotOK}); err != nil {
		t.Fatal(err)
	}
	got, err := allocate(f, it, 7, inventory.LotPick{})
	if err != nil {
		t.Fatal(err)
	}
	wantAllocs(t, "released", got, later, 7)
	err = s.SetLotStatus(f.Ctx, inventory.LotStatusInput{LotID: later, Status: inventory.LotExpired})
	wantCode(t, "set expired by hand", err, "bad_status")
	// A lot past its date (by the real clock) cannot be released.
	gone := stockedLot(f, it.ID, "V0", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), 1)
	if err := s.SetLotStatus(f.Ctx, inventory.LotStatusInput{LotID: gone, Status: inventory.LotBlocked}); err != nil {
		t.Fatal(err)
	}
	err = s.SetLotStatus(f.Ctx, inventory.LotStatusInput{LotID: gone, Status: inventory.LotOK})
	wantCode(t, "release an expired lot", err, "lot_expired")
	var audits int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity = 'inventory.lot' AND entity_id = $1`, later).Scan(&audits)
	})
	if audits != 2 {
		t.Errorf("audit rows for the held lot: %d, want 2", audits)
	}
}

// secondCompany adds a second company with a warehouse to the fixture's tenant.
func secondCompany(f *testkit.Fixture) (companyID, warehouseID uuid.UUID, ctx context.Context) {
	f.T.Helper()
	companyID, warehouseID = ids.New(), ids.New()
	branchID := ids.New()
	ctx = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: companyID, UserID: f.UserID})
	if err := tenancy.WithTx(ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'SECOND', 'Second Co')`, companyID, f.TenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'HQ2', 'Branch 2')`, branchID, f.TenantID, companyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name) VALUES ($1, $2, $3, $4, 'W2', 'Warehouse 2')`,
			warehouseID, f.TenantID, companyID, branchID); err != nil {
			return err
		}
		if err := acct.SeedCompany(ctx, tx, f.TenantID, companyID); err != nil {
			return err
		}
		return inventory.SeedCompany(ctx, tx, f.TenantID, companyID)
	}); err != nil {
		f.T.Fatal(err)
	}
	return companyID, warehouseID, ctx
}

func TestRepostQueuePerCompany(t *testing.T) {
	f := testkit.StandardCompany(t)
	c2, wh2, ctx2 := secondCompany(f)

	// In each company: 10 @ 100 on day 1, 4 out on day 3, then 10 @ 300 dated day 2 entered late.
	backdated := func(ctx context.Context, companyID, warehouseID uuid.UUID, name string) uuid.UUID {
		it, err := svc(f).CreateItem(ctx, inventory.ItemInput{CompanyID: companyID, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		move := func(day int, qty, value string) inventory.Move {
			m := inventory.Move{Date: testkit.Day(day), ItemID: it.ID, WarehouseID: warehouseID, Qty: dec.S(qty), MoveType: "sale", SourceType: "test", SourceID: ids.New()}
			if value != "" {
				v := dec.S(value)
				m.Value, m.MoveType = &v, "purchase"
			}
			return m
		}
		if err := tenancy.WithTx(ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			for _, m := range []inventory.Move{move(1, "10", "1000"), move(3, "-4", ""), move(2, "10", "3000")} {
				if _, err := inventory.Post(ctx, tx, companyID, []inventory.Move{m}); err != nil {
					return err
				}
			}
			var poolID uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT id FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2`, companyID, it.ID).Scan(&poolID); err != nil {
				return err
			}
			return inventory.EnqueueRepost(ctx, tx, companyID, poolID, testkit.Day(2))
		}); err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	a := backdated(f.Ctx, f.CompanyID, f.WarehouseID, "Item A")
	b := backdated(ctx2, c2, wh2, "Item B")
	value := func(itemID uuid.UUID) dec.Decimal {
		var v dec.Decimal
		if err := f.Owner.QueryRow(context.Background(), `SELECT value FROM inventory.cost_pools WHERE item_id = $1`, itemID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	n, err := inventory.RunRepostQueueForCompany(f.Ctx, f.Pool, f.CompanyID, 10)
	if err != nil || n != 1 {
		t.Fatalf("company 1: %d reposts, %v", n, err)
	}
	testkit.Eq(t, "company 1 reposted (16 @ 200)", value(a), "3200")
	testkit.Eq(t, "company 2 untouched", value(b), "3600")
	if n, err := inventory.RunRepostQueueForCompany(f.Ctx, f.Pool, f.CompanyID, 10); err != nil || n != 0 {
		t.Fatalf("company 1 again: %d, %v", n, err)
	}
	_, err = inventory.RunRepostQueueForCompany(f.Ctx, f.Pool, uuid.Nil, 10)
	wantCode(t, "no company", err, "company_required")
	// The tenant-wide form still takes every company's requests.
	if n, err := inventory.RunRepostQueue(f.Ctx, f.Pool, 10); err != nil || n != 1 {
		t.Fatalf("tenant-wide: %d, %v", n, err)
	}
	testkit.Eq(t, "company 2 reposted", value(b), "3200")
	// No invariant check: the moves above are posted without journals, as in TestRepostQueueRecostsBackdatedReceipt.
}
