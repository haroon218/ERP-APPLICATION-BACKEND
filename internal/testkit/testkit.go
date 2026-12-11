// Package testkit builds a fresh tenant and company for integration tests and checks the
// accounting and stock invariants (docs/20-testing-strategy.md).
package testkit

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Fixture is one isolated tenant with one company, branch and warehouse.
type Fixture struct {
	T           testing.TB
	Ctx         context.Context // carries the identity; pass it to services
	Pool        *pgxpool.Pool   // application role, RLS applies
	Owner       *pgxpool.Pool   // owner role, bypasses RLS
	TenantID    uuid.UUID
	CompanyID   uuid.UUID
	BranchID    uuid.UUID
	WarehouseID uuid.UUID
	UserID      uuid.UUID
}

// Options change how the company is set up.
type Options struct {
	Valuation     string // wavg (default), fifo, fefo
	NegativeStock string // block (default), warn, allow
	UnpackLabor   string // loss (default), spread
	// OpeningCash and OpeningBank are posted as an opening journal on Day(1) against Owner's Capital.
	OpeningCash dec.Decimal
	OpeningBank dec.Decimal
}

// Day returns day n of the test month (January 2027; day 31+ rolls into later months).
func Day(n int) time.Time {
	return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n-1)
}

// NewCompany creates a tenant, company, branch and MAIN warehouse, and seeds the chart of accounts,
// units and reason codes.
func NewCompany(t testing.TB, opt Options) *Fixture {
	t.Helper()
	d := testdb.Get(t)
	f := &Fixture{T: t, Pool: d.App, Owner: d.Owner, TenantID: ids.New(), CompanyID: ids.New(), BranchID: ids.New(), WarehouseID: ids.New(), UserID: ids.New()}
	bg := context.Background()
	if _, err := d.Owner.Exec(bg, `INSERT INTO platform.tenants (id, name, slug) VALUES ($1, 'Test tenant', $2)`, f.TenantID, "t-"+f.TenantID.String()); err != nil {
		t.Fatal(err)
	}
	f.Ctx = tenancy.WithIdentity(bg, tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID})
	settings, _ := json.Marshal(map[string]string{"valuation_method": opt.Valuation, "negative_stock": opt.NegativeStock, "unpack_labor": opt.UnpackLabor})
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name, settings) VALUES ($1, $2, 'DEMO', 'Demo Traders', $3)`, f.CompanyID, f.TenantID, settings); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, 'owner@test.local', 'x', 'Owner')`, f.UserID, f.TenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'HQ', 'Head Office')`, f.BranchID, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name) VALUES ($1, $2, $3, $4, 'MAIN', 'Main Warehouse')`, f.WarehouseID, f.TenantID, f.CompanyID, f.BranchID); err != nil {
			return err
		}
		if err := acct.SeedCompany(ctx, tx, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		return inventory.SeedCompany(ctx, tx, f.TenantID, f.CompanyID)
	})
	if opt.OpeningCash.IsPositive() || opt.OpeningBank.IsPositive() {
		svc := &acct.Service{Pool: f.Pool}
		if _, err := svc.PostManualJournal(f.Ctx, acct.ManualJournalInput{
			CompanyID: f.CompanyID, Date: Day(1), Kind: "opening", Memo: "Opening balances",
			Lines: []acct.ManualLine{
				{AccountCode: "1100", Debit: opt.OpeningCash},
				{AccountCode: "1200", Debit: opt.OpeningBank},
				{AccountCode: "3100", Credit: opt.OpeningCash.Add(opt.OpeningBank)},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// StandardCompany is the company every business scenario starts from: Cash 100,000 and Bank 100,000.
func StandardCompany(t testing.TB) *Fixture {
	return NewCompany(t, Options{OpeningCash: dec.I(100000), OpeningBank: dec.I(100000)})
}

// Tx runs fn in a tenant transaction and fails the test on error.
func (f *Fixture) Tx(fn func(ctx context.Context, tx pgx.Tx) error) {
	f.T.Helper()
	if err := tenancy.WithTx(f.Ctx, f.Pool, fn); err != nil {
		f.T.Fatal(err)
	}
}

// Party creates a customer and/or vendor and returns its id.
func (f *Fixture) Party(name string, customer, vendor bool, creditLimit dec.Decimal, creditDays int) uuid.UUID {
	f.T.Helper()
	id := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.parties (id, tenant_id, company_id, code, name, is_customer, is_vendor) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, f.TenantID, f.CompanyID, "P-"+id.String()[24:], name, customer, vendor); err != nil {
			return err
		}
		if customer {
			if _, err := tx.Exec(ctx, `INSERT INTO core.customer_profiles (party_id, tenant_id, credit_limit, credit_days) VALUES ($1, $2, $3, $4)`, id, f.TenantID, creditLimit, creditDays); err != nil {
				return err
			}
		}
		if vendor {
			if _, err := tx.Exec(ctx, `INSERT INTO core.vendor_profiles (party_id, tenant_id, credit_days) VALUES ($1, $2, $3)`, id, f.TenantID, creditDays); err != nil {
				return err
			}
		}
		return nil
	})
	return id
}

// Vendor creates a vendor.
func (f *Fixture) Vendor(name string) uuid.UUID { return f.Party(name, false, true, dec.Zero, 30) }

// Customer creates a customer with a credit limit and credit days.
func (f *Fixture) Customer(name string, creditLimit dec.Decimal, creditDays int) uuid.UUID {
	return f.Party(name, true, false, creditLimit, creditDays)
}

func (f *Fixture) scalar(q string, args ...any) dec.Decimal {
	f.T.Helper()
	var v dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&v) })
	return v
}

// AccountBalance returns debit minus credit of an account by code.
func (f *Fixture) AccountBalance(code string) dec.Decimal {
	return f.scalar(`SELECT coalesce(sum(l.debit - l.credit), 0) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id WHERE l.company_id = $1 AND a.code = $2`, f.CompanyID, code)
}

// StockQty returns the quantity on hand of an item across all locations and states.
func (f *Fixture) StockQty(itemID uuid.UUID) dec.Decimal {
	return f.scalar(`SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2`, f.CompanyID, itemID)
}

// StockQtyState returns the quantity on hand of an item in one state.
func (f *Fixture) StockQtyState(itemID uuid.UUID, state string) dec.Decimal {
	return f.scalar(`SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2 AND state = $3`, f.CompanyID, itemID, state)
}

// StockQty2 returns the secondary quantity on hand of a dual-unit item.
func (f *Fixture) StockQty2(itemID uuid.UUID) dec.Decimal {
	return f.scalar(`SELECT coalesce(sum(qty2), 0) FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2`, f.CompanyID, itemID)
}

// StockValue returns the value of an item's stock.
func (f *Fixture) StockValue(itemID uuid.UUID) dec.Decimal {
	return f.scalar(`SELECT coalesce(sum(value), 0) FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2`, f.CompanyID, itemID)
}

// PartyBalance returns debit minus credit of a party on one side (ar, ap, loan).
func (f *Fixture) PartyBalance(partyID uuid.UUID, side string) dec.Decimal {
	return f.scalar(`SELECT coalesce(sum(debit - credit), 0) FROM acct.party_ledger WHERE company_id = $1 AND party_id = $2 AND side = $3`, f.CompanyID, partyID, side)
}

// Eq fails the test when got differs from want (given as a decimal literal).
func Eq(t testing.TB, what string, got dec.Decimal, want string) {
	t.Helper()
	if !got.Equal(dec.S(want)) {
		t.Errorf("%s = %s, want %s", what, got.String(), want)
	}
}

// AssertInvariants checks the rules that must hold after every business step:
//
//	I1 every journal balances and the trial balance nets to zero
//	I2 per item: sum of ledger moves = sum of balances = cost pool quantity
//	I3 sum of move values = sum of pool values = Inventory account balance
//	I4 sub-ledgers agree with their control accounts (AR net of customer advances, AP net of vendor
//	   advances, loans), and open items agree with the ledgers
//	I5 GL period balances agree with journal lines
//	I16 every transformation (assembly, unpack, break bulk, work-order output, ...) adds up:
//	    input + charges = output + waste + loss + variance, and agrees with its lines
//	FIFO layers: a pool with FIFO/FEFO layers holds exactly what its layers have left
//
// The labels above are this package's own. In the numbering of docs/20 §"Invariants" they are:
// I1 here = docs I6; I2 = docs I1 + I2; I3 = docs I3 + I5 + I7; I4 = docs I8 + I9 + I10;
// I5 = docs I11; I16 = docs I16; FIFO layers = docs I4. Not checked here yet: docs I12, I13, I14,
// I15, I17, I18 (see NEXT.md).
func (f *Fixture) AssertInvariants() {
	t := f.T
	t.Helper()
	c := f.CompanyID
	// I1
	if n := f.scalar(`SELECT count(*) FROM (SELECT journal_id FROM acct.journal_lines WHERE company_id = $1 GROUP BY journal_id HAVING sum(debit) <> sum(credit)) x`, c); !n.IsZero() {
		t.Errorf("I1: %s unbalanced journals", n)
	}
	Eq(t, "I1 trial balance net", f.scalar(`SELECT coalesce(sum(debit - credit), 0) FROM acct.journal_lines WHERE company_id = $1`, c), "0")
	// I2
	if n := f.scalar(`
		WITH m AS (SELECT item_id, sum(qty) q FROM inventory.stock_moves WHERE company_id = $1 GROUP BY item_id),
		     b AS (SELECT item_id, sum(qty) q FROM inventory.stock_balances WHERE company_id = $1 GROUP BY item_id),
		     p AS (SELECT item_id, sum(qty) q FROM inventory.cost_pools WHERE company_id = $1 GROUP BY item_id)
		SELECT count(*) FROM m FULL JOIN b USING (item_id) FULL JOIN p USING (item_id)
		WHERE coalesce(m.q, 0) <> coalesce(b.q, 0) OR coalesce(m.q, 0) <> coalesce(p.q, 0)`, c); !n.IsZero() {
		t.Errorf("I2: %s items where moves, balances and pools disagree on quantity", n)
	}
	// I3
	moves := f.scalar(`SELECT coalesce(sum(value), 0) FROM inventory.stock_moves WHERE company_id = $1 AND NOT pool_neutral`, c)
	pools := f.scalar(`SELECT coalesce(sum(value), 0) FROM inventory.cost_pools WHERE company_id = $1`, c)
	inv := f.AccountBalance("1400")
	if !moves.Equal(pools) || !pools.Equal(inv) {
		t.Errorf("I3: stock value disagrees: moves %s, pools %s, Inventory account %s", moves, pools, inv)
	}
	if n := f.scalar(`SELECT count(*) FROM inventory.cost_pools WHERE company_id = $1 AND (value < 0 OR (qty = 0 AND value <> 0))`, c); !n.IsZero() {
		t.Errorf("I3: %s cost pools with negative or stranded value", n)
	}
	// FIFO layers (docs/20 I4): only FIFO/FEFO postings write layers; where a pool has them, what
	// they have left is the pool.
	if n := f.scalar(`
		SELECT count(*) FROM inventory.cost_pools p
		JOIN LATERAL (SELECT sum(l.qty_left) q, sum(l.value_left) v FROM inventory.cost_layers l WHERE l.cost_pool_id = p.id) l ON l.q IS NOT NULL
		WHERE p.company_id = $1 AND (p.qty <> l.q OR p.value <> l.v)`, c); !n.IsZero() {
		t.Errorf("FIFO layers: %s cost pools whose layers do not add up to the pool's quantity and value", n)
	}
	// I4
	ledger := func(side string) dec.Decimal {
		return f.scalar(`SELECT coalesce(sum(debit - credit), 0) FROM acct.party_ledger WHERE company_id = $1 AND side = $2`, c, side)
	}
	open := func(side string) dec.Decimal {
		return f.scalar(`SELECT coalesce(sum(open_amount), 0) FROM acct.open_items WHERE company_id = $1 AND side = $2`, c, side)
	}
	arGL := f.AccountBalance("1300").Add(f.AccountBalance("2120"))
	if l := ledger("ar"); !l.Equal(arGL) || !open("ar").Equal(l) {
		t.Errorf("I4: AR disagrees: GL (AR net of advances) %s, party ledger %s, open items %s", arGL, l, open("ar"))
	}
	apGL := f.AccountBalance("2100").Add(f.AccountBalance("1320"))
	if l := ledger("ap"); !l.Equal(apGL) || !open("ap").Neg().Equal(l) {
		t.Errorf("I4: AP disagrees: GL (AP net of advances) %s, party ledger %s, open items %s", apGL, l, open("ap").Neg())
	}
	if l := ledger("loan"); !l.Equal(f.AccountBalance("1310")) || !open("loan").Equal(l) {
		t.Errorf("I4: loans disagree: GL %s, party ledger %s, open items %s", f.AccountBalance("1310"), l, open("loan"))
	}
	// I5
	if n := f.scalar(`
		WITH j AS (SELECT account_id, date_trunc('month', doc_date)::date p, sum(debit) d, sum(credit) c FROM acct.journal_lines WHERE company_id = $1 GROUP BY 1, 2),
		     g AS (SELECT account_id, period_start p, sum(debit) d, sum(credit) c FROM acct.gl_period_balances WHERE company_id = $1 GROUP BY 1, 2)
		SELECT count(*) FROM j FULL JOIN g USING (account_id, p) WHERE coalesce(j.d, 0) <> coalesce(g.d, 0) OR coalesce(j.c, 0) <> coalesce(g.c, 0)`, c); !n.IsZero() {
		t.Errorf("I5: %s account periods where gl_period_balances disagree with journal lines", n)
	}
	// I16 (docs/20): every transformation adds up — input cost + charges = output cost + waste cost
	// + loss cost + variance (the variance of a work order valued at standard, migration 0052) —
	// and its header agrees with its input and output lines.
	if n := f.scalar(`
		SELECT count(*) FROM mfg.transformations
		WHERE company_id = $1 AND input_cost + charge_cost <> output_cost + waste_cost + loss_cost + variance`, c); !n.IsZero() {
		t.Errorf("I16: %s transformations where input + charges <> output + waste + loss + variance", n)
	}
	if n := f.scalar(`
		SELECT count(*) FROM mfg.transformations t
		WHERE t.company_id = $1
		  AND (t.input_cost <> (SELECT coalesce(sum(i.cost_total), 0) FROM mfg.transformation_inputs i WHERE i.transformation_id = t.id)
		    OR t.output_cost + t.waste_cost <> (SELECT coalesce(sum(o.cost_total), 0) FROM mfg.transformation_outputs o WHERE o.transformation_id = t.id))`, c); !n.IsZero() {
		t.Errorf("I16: %s transformations whose costs disagree with their input or output lines", n)
	}
}

// Stock puts opening stock of an item into the MAIN warehouse at a total value, without going
// through the purchase module: Dr Inventory / Cr Opening Balance Equity. lotID may be uuid.Nil.
// qty2 is the secondary quantity of a dual-unit item (zero otherwise).
func (f *Fixture) Stock(itemID, lotID uuid.UUID, qty, qty2, value dec.Decimal) {
	f.T.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		src := ids.New()
		if _, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{{
			Date: Day(1), ItemID: itemID, LotID: lotID, WarehouseID: f.WarehouseID, Qty: qty, Qty2: qty2, Value: &value,
			MoveType: "opening", SourceType: "inventory.adjustment", SourceID: src,
		}}); err != nil {
			return err
		}
		_, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: f.CompanyID, Date: Day(1), Kind: "opening", SourceType: "inventory.adjustment", SourceID: src, Memo: "Opening stock",
			Lines: []acct.Line{acct.Dr(acct.RoleInventory, value).WithItem(itemID, uuid.Nil), acct.Cr(acct.RoleOpeningEquity, value)},
		})
		return err
	})
}

// Item creates an item and fails the test on error.
func (f *Fixture) Item(in inventory.ItemInput) inventory.Item {
	f.T.Helper()
	in.CompanyID = f.CompanyID
	it, err := (&inventory.Service{Pool: f.Pool}).CreateItem(f.Ctx, in)
	if err != nil {
		f.T.Fatal(err)
	}
	return it
}

// Lot creates (or finds) a lot of an item and returns its id.
func (f *Fixture) Lot(itemID uuid.UUID, lotNo string, avgQty2PerQty dec.Decimal) uuid.UUID {
	f.T.Helper()
	var lotID uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		lotID, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: itemID, LotNo: lotNo, AvgQty2PerQty: avgQty2PerQty})
		return err
	})
	return lotID
}
