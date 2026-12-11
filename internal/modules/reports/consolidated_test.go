package reports

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// secondCompany adds company SECOND (branch, warehouse, chart of accounts, units) to f's tenant and
// returns a fixture for it with the same user.
func secondCompany(t *testing.T, f *testkit.Fixture) *testkit.Fixture {
	t.Helper()
	g := *f
	g.CompanyID, g.BranchID, g.WarehouseID = ids.New(), ids.New(), ids.New()
	g.Ctx = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: g.CompanyID, UserID: f.UserID})
	g.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'SECOND', 'Second Traders')`, g.CompanyID, g.TenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'HQ', 'Head Office')`, g.BranchID, g.TenantID, g.CompanyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name) VALUES ($1, $2, $3, $4, 'MAIN', 'Main Warehouse')`,
			g.WarehouseID, g.TenantID, g.CompanyID, g.BranchID); err != nil {
			return err
		}
		if err := acct.SeedCompany(ctx, tx, g.TenantID, g.CompanyID); err != nil {
			return err
		}
		return inventory.SeedCompany(ctx, tx, g.TenantID, g.CompanyID)
	})
	return &g
}

func journal(t *testing.T, f *testkit.Fixture, day int, memo string, lines ...acct.ManualLine) {
	t.Helper()
	if _, err := (&acct.Service{Pool: f.Pool}).PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: testkit.Day(day),
		Kind: "manual", Memo: memo, Lines: lines}); err != nil {
		t.Fatalf("journal %s: %v", memo, err)
	}
}

// grantRole gives a user a role with the permissions in one company.
func grantRole(f *testkit.Fixture, userID, companyID uuid.UUID, perms ...string) {
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		role := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, $3, $3)`, role, f.TenantID, "r-"+role.String()[:8]); err != nil {
			return err
		}
		for _, p := range perms {
			if _, err := tx.Exec(ctx, `INSERT INTO core.role_permissions (tenant_id, role_id, permission) VALUES ($1, $2, $3)`, f.TenantID, role, p); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO core.user_roles (id, tenant_id, user_id, role_id, company_id) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), f.TenantID, userID, role, companyID)
		return err
	})
}

func rowOf(t *testing.T, c Consolidated, key string) ConsolidatedRow {
	t.Helper()
	for _, r := range c.Rows {
		if r.Key == key {
			return r
		}
	}
	t.Fatalf("no row %q in %+v", key, c.Rows)
	return ConsolidatedRow{}
}

// wantRow checks the per-company values and the total ("-" = hidden).
func wantRow(t *testing.T, c Consolidated, key string, want ...string) {
	t.Helper()
	r := rowOf(t, c, key)
	got := make([]string, 0, len(r.Values)+1)
	for _, v := range r.Values {
		if v == nil {
			got = append(got, "-")
		} else {
			got = append(got, v.String())
		}
	}
	if r.Total == nil {
		got = append(got, "-")
	} else {
		got = append(got, r.Total.String())
	}
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", key, got, want)
	}
	for i := range want {
		if !dec.S(orZero(got[i])).Equal(dec.S(orZero(want[i]))) || (got[i] == "-") != (want[i] == "-") {
			t.Fatalf("%s: got %v, want %v", key, got, want)
		}
	}
}

func orZero(s string) string {
	if s == "-" {
		return "0"
	}
	return s
}

func TestConsolidatedFinancials(t *testing.T) {
	a := testkit.StandardCompany(t) // cash 100,000 + bank 100,000 against capital
	b := secondCompany(t, a)
	journal(t, b, 1, "Opening", acct.ManualLine{AccountCode: "1100", Debit: d("50000")}, acct.ManualLine{AccountCode: "3100", Credit: d("50000")})
	journal(t, a, 5, "Cash sales", acct.ManualLine{AccountCode: "1100", Debit: d("5000")}, acct.ManualLine{AccountCode: "4100", Credit: d("5000")})
	journal(t, a, 9, "Rent", acct.ManualLine{AccountCode: "6200", Debit: d("2000")}, acct.ManualLine{AccountCode: "1100", Credit: d("2000")})
	journal(t, b, 7, "Cash sales", acct.ManualLine{AccountCode: "1100", Debit: d("3000")}, acct.ManualLine{AccountCode: "4100", Credit: d("3000")})
	s := &Service{Pool: a.Pool}
	jan := Params{"from": "2027-01-01", "to": "2027-01-31"}

	// Trusted caller: every company, ordered by code (DEMO, SECOND).
	c := must(s.ConsolidatedFinancials(a.Ctx, jan))
	if len(c.Companies) != 2 || c.Companies[0].ID != a.CompanyID || c.Companies[1].ID != b.CompanyID || c.Currency != "PKR" {
		t.Fatalf("companies %+v", c.Companies)
	}
	wantRow(t, c, "sales", "5000", "3000", "8000")
	wantRow(t, c, "expenses", "2000", "0", "2000")
	wantRow(t, c, "net_profit", "3000", "3000", "6000")
	wantRow(t, c, "assets", "203000", "53000", "256000")
	wantRow(t, c, "cash_bank", "203000", "53000", "256000")
	wantRow(t, c, "liabilities", "0", "0", "0")
	wantRow(t, c, "equity", "203000", "53000", "256000")
	for _, ch := range c.Checks {
		if !ch.OK {
			t.Fatalf("check %+v", ch)
		}
	}

	tb := must(s.ConsolidatedFinancials(a.Ctx, Params{"to": "2027-01-31", "view": "trial_balance"}))
	wantRow(t, tb, "1100", "103000", "53000", "156000")
	wantRow(t, tb, "1200", "100000", "0", "100000")
	wantRow(t, tb, "4100", "-5000", "-3000", "-8000")
	if r := rowOf(t, tb, "1100"); !strings.HasPrefix(r.Label, "1100 ") || r.Section != "asset" {
		t.Fatalf("label %q", r.Label)
	}
	if len(tb.Checks) != 2 || !tb.Checks[0].OK || !tb.Checks[1].OK {
		t.Fatalf("tb checks %+v", tb.Checks)
	}

	// One company asked for by id.
	only := must(s.ConsolidatedFinancials(a.Ctx, Params{"from": "2027-01-01", "to": "2027-01-31", "companies": b.CompanyID.String()}))
	if len(only.Companies) != 1 {
		t.Fatalf("companies %+v", only.Companies)
	}
	wantRow(t, only, "sales", "3000", "3000")

	// A user with roles: the consolidated permission and acct reports in DEMO only.
	clerk := addUser(a, "clerk@test.local")
	grantRole(a, clerk, a.CompanyID, PermConsolidated, PermAcct)
	ctx := asUser(a, clerk, PermConsolidated, PermAcct) // the active company's permissions, as the middleware sets them
	mine := must(s.ConsolidatedFinancials(ctx, jan))
	if len(mine.Companies) != 1 || mine.Companies[0].ID != a.CompanyID {
		t.Fatalf("clerk sees %+v", mine.Companies)
	}
	if _, err := s.ConsolidatedFinancials(ctx, Params{"companies": a.CompanyID.String() + "," + b.CompanyID.String()}); status(err) != http.StatusForbidden {
		t.Fatalf("company without access: %v", err)
	}
	// A role in SECOND without the acct permission does not open it either.
	grantRole(a, clerk, b.CompanyID, PermSales)
	if mine = must(s.ConsolidatedFinancials(ctx, jan)); len(mine.Companies) != 1 {
		t.Fatalf("clerk sees %+v", mine.Companies)
	}
	if _, err := s.ConsolidatedFinancials(asUser(a, clerk, PermAcct), jan); status(err) != http.StatusForbidden {
		t.Fatalf("without %s: %v", PermConsolidated, err)
	}

	// HTTP: the route needs the permission.
	h := s.Routes()
	if rec := call(t, h, ctx, "/consolidated/financial?from=2027-01-01&to=2027-01-31"); rec.Code != http.StatusOK {
		t.Fatalf("http: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, h, asUser(a, clerk, PermAcct), "/consolidated/financial"); rec.Code != http.StatusForbidden {
		t.Fatalf("http without permission: %d", rec.Code)
	}

	// Companies in different currencies are not added up.
	if _, err := a.Owner.Exec(context.Background(), `UPDATE core.companies SET base_currency = 'USD' WHERE id = $1`, b.CompanyID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsolidatedFinancials(a.Ctx, jan); status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("mixed currencies: %v", err)
	}
}

func TestConsolidatedOperations(t *testing.T) {
	a := testkit.StandardCompany(t)
	b := secondCompany(t, a)
	soap := a.Item(inventory.ItemInput{Name: "Soap", Uom: "pcs"})
	buy(t, a, a.Vendor("Vendor A"), 2, nil, line(soap.ID, "10", "100"))
	price := d("150")
	sell(t, a, sales.SaleInput{Kind: "quick", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: soap.ID, Qty: d("4"), UnitPrice: &price}}, Payments: cash("600")})
	tea := b.Item(inventory.ItemInput{Name: "Tea", Uom: "pcs"})
	buy(t, b, b.Vendor("Vendor B"), 2, nil, line(tea.ID, "5", "40"))
	s := &Service{Pool: a.Pool}
	jan := Params{"from": "2027-01-01", "to": "2027-01-31"}

	c := must(s.ConsolidatedOperations(a.Ctx, jan))
	wantRow(t, c, "sales_revenue", "600", "0", "600")
	wantRow(t, c, "sales_cost", "400", "0", "400")
	wantRow(t, c, "sales_profit", "200", "0", "200")
	wantRow(t, c, "stock_value", "600", "200", "800")
	wantRow(t, c, "items_in_stock", "1", "1", "2")

	// Without cost and profit permissions those rows are hidden, totals too.
	clerk := addUser(a, "clerk@test.local")
	grantRole(a, clerk, a.CompanyID, PermConsolidated, PermSales, PermInventory)
	grantRole(a, clerk, b.CompanyID, PermSales, PermInventory, PermCostView)
	ctx := asUser(a, clerk, PermConsolidated, PermSales, PermInventory)
	c = must(s.ConsolidatedOperations(ctx, jan))
	if len(c.Companies) != 2 {
		t.Fatalf("companies %+v", c.Companies)
	}
	wantRow(t, c, "sales_revenue", "600", "0", "600")
	wantRow(t, c, "sales_cost", "-", "0", "-")
	wantRow(t, c, "sales_profit", "-", "-", "-")
	wantRow(t, c, "stock_value", "-", "200", "-")

	// A warehouse-scoped role in SECOND: only that warehouse's stock (none in the other one).
	other := ids.New()
	b.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name) VALUES ($1, $2, $3, $4, 'SHOP', 'Shop')`,
			other, b.TenantID, b.CompanyID, b.BranchID)
		return err
	})
	keeper := addUser(a, "keeper@test.local")
	grantRole(a, keeper, a.CompanyID, PermConsolidated, PermSales, PermInventory, PermCostView)
	a.Tx(func(ctx context.Context, tx pgx.Tx) error {
		role := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, 'shop', 'Shop')`, role, a.TenantID); err != nil {
			return err
		}
		for _, p := range []string{PermSales, PermInventory, PermCostView} {
			if _, err := tx.Exec(ctx, `INSERT INTO core.role_permissions (tenant_id, role_id, permission) VALUES ($1, $2, $3)`, a.TenantID, role, p); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO core.user_roles (id, tenant_id, user_id, role_id, company_id, branch_id, warehouse_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), a.TenantID, keeper, role, b.CompanyID, b.BranchID, other)
		return err
	})
	c = must(s.ConsolidatedOperations(asUser(a, keeper, PermConsolidated, PermSales, PermInventory, PermCostView), jan))
	wantRow(t, c, "stock_value", "600", "0", "600")
}
