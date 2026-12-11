// Package scenarios holds the acceptance tests of spec Section 6A, worked out in
// docs/23-business-scenarios.md. Each test drives the real services in the order a user would
// (Quick Purchase, POS, Assembly, Receive Payment, …) and asserts the numbers of doc 23 exactly.
// The accounting and stock invariants are checked after every step.
package scenarios

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// cur is the running test. newWorld sets it; ok fails it. The tests in this package do not run in
// parallel, so one variable is enough, and it lets ok unwrap a (value, error) call directly.
var cur testing.TB

// ok returns v, or stops the running test on an error.
func ok[T any](v T, err error) T {
	cur.Helper()
	if err != nil {
		cur.Fatalf("unexpected error: %v", err)
	}
	return v
}

func d(s string) dec.Decimal { return dec.S(s) }

func pd(s string) *dec.Decimal { v := dec.S(s); return &v }

// world is one fresh company (doc 23 conventions: Cash 100,000 and Bank 100,000 against Owner's
// Capital) with the services a user reaches from the screens.
type world struct {
	t    *testing.T
	f    *testkit.Fixture
	buy  *purchase.Service
	sell *sales.Service
	mfg  *mfg.Service
	inv  *inventory.Service
	acct *acct.Service
}

// newWorld creates the company. Settings in opt (valuation, unpack labor, negative stock) are kept;
// the opening balances are always the standard ones.
func newWorld(t *testing.T, opt testkit.Options) *world {
	t.Helper()
	cur = t
	opt.OpeningCash, opt.OpeningBank = dec.I(100000), dec.I(100000)
	f := testkit.NewCompany(t, opt)
	w := &world{t: t, f: f,
		buy:  &purchase.Service{Pool: f.Pool},
		sell: &sales.Service{Pool: f.Pool, Combos: sales.MfgCombos},
		mfg:  &mfg.Service{Pool: f.Pool},
		inv:  &inventory.Service{Pool: f.Pool},
		acct: &acct.Service{Pool: f.Pool},
	}
	w.check()
	return w
}

// check asserts invariants I1–I5 (testkit.AssertInvariants), and that the trial balance and the
// balance sheet of the accounting module balance over everything posted so far.
func (w *world) check() {
	w.t.Helper()
	w.f.AssertInvariants()
	from, to := w.ledgerRange()
	tb := ok(w.acct.TrialBalance(w.f.Ctx, w.f.CompanyID, from, to))
	if !tb.Balanced {
		w.t.Fatalf("trial balance does not balance: %+v", tb.Totals)
	}
	bs := ok(w.acct.BalanceSheet(w.f.Ctx, w.f.CompanyID, to))
	if !bs.Balanced {
		w.t.Fatalf("balance sheet does not balance: assets %s, liabilities %s, equity %s, difference %s",
			bs.TotalAssets, bs.TotalLiabilities, bs.TotalEquity, bs.Difference)
	}
}

// ledgerRange is the first and last journal date of the company, so a statement over it covers
// every posting of the scenario.
func (w *world) ledgerRange() (from, to time.Time) {
	w.t.Helper()
	w.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(min(doc_date), $2::date), coalesce(max(doc_date), $2::date) FROM acct.journals WHERE company_id = $1`,
			w.f.CompanyID, testkit.Day(1)).Scan(&from, &to)
	})
	return from, to
}

func (w *world) eq(what string, got dec.Decimal, want string) {
	w.t.Helper()
	testkit.Eq(w.t, what, got, want)
}

// acc is the balance of an account (debit − credit).
func (w *world) acc(code string) dec.Decimal { return w.f.AccountBalance(code) }

// cr is the credit balance of an account (credit − debit): sales, payables, equity.
func (w *world) cr(code string) dec.Decimal { return w.f.AccountBalance(code).Neg() }

func (w *world) item(in inventory.ItemInput) inventory.Item {
	w.t.Helper()
	return w.f.Item(in)
}

func (w *world) vendor(name string) uuid.UUID { return w.f.Vendor(name) }

func (w *world) customer(name string, limit string, days int) uuid.UUID {
	return w.f.Customer(name, d(limit), days)
}

func payCash() *purchase.PaymentInput { return &purchase.PaymentInput{Method: "cash"} }
func payBank() *purchase.PaymentInput { return &purchase.PaymentInput{Method: "bank"} }

func cash(amount string) []sales.Tender { return []sales.Tender{{Method: "cash", Amount: d(amount)}} }

// cashInFull pays the whole sale in cash.
func cashInFull() []sales.Tender { return []sales.Tender{{Method: "cash"}} }

// purchase is the Quick Purchase screen.
func (w *world) purchase(in purchase.QuickPurchaseInput) purchase.PurchaseResult {
	w.t.Helper()
	in.CompanyID, in.WarehouseID = w.f.CompanyID, w.f.WarehouseID
	res, err := w.buy.QuickPurchase(w.f.Ctx, in)
	if err != nil {
		w.t.Fatalf("quick purchase: %v", err)
	}
	w.check()
	return res
}

// sale is the POS / Quick Sale screen.
func (w *world) sale(in sales.SaleInput) sales.SaleResult {
	w.t.Helper()
	in.CompanyID, in.WarehouseID = w.f.CompanyID, w.f.WarehouseID
	res, err := w.sell.CreateSale(w.f.Ctx, in)
	if err != nil {
		w.t.Fatalf("sale: %v", err)
	}
	w.check()
	return res
}

// assemble is the Assembly screen: components and charges load from the recipe.
func (w *world) assemble(itemID uuid.UUID, qty string, day int) mfg.Result {
	w.t.Helper()
	res, err := w.mfg.Assemble(w.f.Ctx, mfg.AssembleInput{CompanyID: w.f.CompanyID, WarehouseID: w.f.WarehouseID, Date: testkit.Day(day), ItemID: itemID, Qty: d(qty)})
	if err != nil {
		w.t.Fatalf("assembly: %v", err)
	}
	w.check()
	return res
}

// expense is the Expense screen paid in cash.
func (w *world) expense(code, amount, memo string, day int) {
	w.t.Helper()
	if _, err := w.acct.RecordExpense(w.f.Ctx, acct.ExpenseInput{CompanyID: w.f.CompanyID, Date: testkit.Day(day), Method: "cash",
		Lines: []acct.ExpenseLine{{AccountCode: code, Amount: d(amount), Memo: memo}}}); err != nil {
		w.t.Fatalf("expense: %v", err)
	}
	w.check()
}

func (w *world) scalar(q string, args ...any) dec.Decimal {
	w.t.Helper()
	var v dec.Decimal
	w.f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&v) })
	return v
}

func (w *world) count(q string, args ...any) int {
	w.t.Helper()
	var n int
	w.f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
	return n
}

// lot returns the quantity and value of one lot's cost pool.
func (w *world) lot(itemID, lotID uuid.UUID) (qty, value dec.Decimal) {
	w.t.Helper()
	w.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(sum(qty), 0), coalesce(sum(value), 0) FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3`,
			w.f.CompanyID, itemID, lotID).Scan(&qty, &value)
	})
	return
}

// pl is the profit and loss of the whole scenario. Net profit is income minus expenses.
type pl struct {
	income, expenses, net dec.Decimal
	statement             acct.ProfitLoss
}

// profitLoss reads the Profit and Loss statement of the accounting module (the report the owner
// sees) over every posting, and checks it against the raw ledger: income and expense accounts.
func (w *world) profitLoss() pl {
	w.t.Helper()
	inc := w.scalar(`SELECT coalesce(sum(l.credit - l.debit), 0) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id WHERE l.company_id = $1 AND a.type = 'income'`, w.f.CompanyID)
	exp := w.scalar(`SELECT coalesce(sum(l.debit - l.credit), 0) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id WHERE l.company_id = $1 AND a.type = 'expense'`, w.f.CompanyID)
	from, to := w.ledgerRange()
	st := ok(w.acct.ProfitLoss(w.f.Ctx, w.f.CompanyID, from, to))
	if !st.NetProfit.Equal(inc.Sub(exp)) {
		w.t.Fatalf("P&L statement net profit %s, ledger income − expenses %s", st.NetProfit, inc.Sub(exp))
	}
	if gp := st.NetSales.Sub(st.CostOfSales); !st.GrossProfit.Equal(gp) {
		w.t.Fatalf("P&L gross profit %s, net sales − cost of sales %s", st.GrossProfit, gp)
	}
	return pl{income: inc, expenses: exp, net: st.NetProfit, statement: st}
}

// profitByProduct returns the Profit by product report keyed by item.
func (w *world) profitByProduct() map[uuid.UUID]sales.ProfitRow {
	w.t.Helper()
	out := map[uuid.UUID]sales.ProfitRow{}
	for _, r := range ok(w.sell.ProfitByProduct(w.f.Ctx, sales.ProfitFilter{CompanyID: w.f.CompanyID})) {
		out[r.ItemID] = r
	}
	return out
}

// giftShop is Scenario 1 steps 1–6: four vendors, five components, the recipe and 10 assembled
// Bridal Gift Sets. Scenarios 1, 5 and 9 start from it.
type giftShop struct {
	a, b, c, dv                                uuid.UUID
	necklace, earrings, ring, box, ribbon, set inventory.Item
	billB                                      purchase.PurchaseResult
	assembly                                   mfg.Result
}

func (w *world) giftSetSteps1to6() giftShop {
	w.t.Helper()
	inv0 := w.acc("1400")
	g := giftShop{a: w.vendor("Vendor A"), b: w.vendor("Vendor B"), c: w.vendor("Vendor C"), dv: w.vendor("Vendor D")}
	g.necklace = w.item(inventory.ItemInput{Name: "Necklace", Uom: "pcs", SalePrice: d("1800")})
	g.earrings = w.item(inventory.ItemInput{Name: "Earrings", Uom: "pair"})
	g.ring = w.item(inventory.ItemInput{Name: "Ring", Uom: "pcs"})
	g.box = w.item(inventory.ItemInput{Name: "Gift Box", Uom: "pcs"})
	g.ribbon = w.item(inventory.ItemInput{Name: "Ribbon", Uom: "pcs"})
	g.set = w.item(inventory.ItemInput{Name: "Bridal Gift Set", ItemType: "kit", Uom: "pcs", SalePrice: d("3500")})

	// Step 1: Vendor A, 10 Necklace @ 1,200, cash.
	r := w.purchase(purchase.QuickPurchaseInput{VendorID: g.a, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: g.necklace.ID, Qty: d("10"), UnitPrice: d("1200")}}})
	w.eq("step 1 bill", r.Total, "12000")
	// Step 2: Vendor B, 10 Earrings @ 400, on credit, due day 31.
	g.billB = w.purchase(purchase.QuickPurchaseInput{VendorID: g.b, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: g.earrings.ID, Qty: d("10"), UnitPrice: d("400")}}})
	w.eq("step 2 bill", g.billB.Total, "4000")
	w.eq("step 2 open", g.billB.Open, "4000")
	if !g.billB.DueDate.Equal(testkit.Day(31)) {
		w.t.Errorf("step 2: vendor B due %s, want day 31", g.billB.DueDate.Format("2006-01-02"))
	}
	// Step 3: Vendor C, 10 Ring @ 600, bank.
	r = w.purchase(purchase.QuickPurchaseInput{VendorID: g.c, Date: testkit.Day(1), Payment: payBank(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: g.ring.ID, Qty: d("10"), UnitPrice: d("600")}}})
	w.eq("step 3 bill", r.Total, "6000")
	// Step 4: Vendor D, 10 Gift Box @ 50 and 10 Ribbon @ 10, cash.
	r = w.purchase(purchase.QuickPurchaseInput{VendorID: g.dv, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: g.box.ID, Qty: d("10"), UnitPrice: d("50")}, {ItemID: g.ribbon.ID, Qty: d("10"), UnitPrice: d("10")}}})
	w.eq("step 4 bill", r.Total, "600")
	w.eq("components bought", w.acc("1400").Sub(inv0), "22600")

	// Step 5: the recipe, labor 40 per set credited to Wages Payable.
	bom := ok(w.mfg.CreateBom(w.f.Ctx, mfg.BomInput{CompanyID: w.f.CompanyID, ItemID: g.set.ID,
		Lines: []mfg.BomLineInput{
			{ItemID: g.necklace.ID, Qty: d("1")}, {ItemID: g.earrings.ID, Qty: d("1")}, {ItemID: g.ring.ID, Qty: d("1")},
			{ItemID: g.box.ID, Qty: d("1"), IsPacking: true}, {ItemID: g.ribbon.ID, Qty: d("1"), IsPacking: true},
		},
		Charges: []mfg.BomChargeInput{{Type: "labor", Description: "Labor", AmountPerUnit: d("40")}}}))
	if len(bom.Lines) != 5 || len(bom.Charges) != 1 || bom.Charges[0].CreditRole != acct.RoleWagesPayable {
		w.t.Fatalf("step 5 recipe: %+v", bom)
	}
	w.check()

	// Step 6, day 2: assemble 10.
	g.assembly = w.assemble(g.set.ID, "10", 2)
	return g
}

// Short names for the arguments of fixture transactions.
type (
	ctxT = context.Context
	txT  = pgx.Tx
)
