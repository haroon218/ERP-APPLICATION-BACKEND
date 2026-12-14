package server_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/core"
)

// TestReferenceDataPatch: a company made by an older release lacks rows a newer release seeds. The
// start-up patch (ADR-0033) adds them and leaves the account's own changes alone; a second run
// changes nothing.
func TestReferenceDataPatch(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()
	tn := a.provision("Patch")
	pharm := a.addCompany(tn, core.CompanyInput{Code: "PHARM", Name: "Pharmacy", IndustryTemplate: "pharmacy"})
	db := a.db.Owner

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	text := func(q string, args ...any) string {
		t.Helper()
		var s string
		if err := db.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}

	// Rows an older release did not have.
	exec(`DELETE FROM inventory.uoms WHERE tenant_id = $1 AND code IN ('hour', 'vial')`, tn.TenantID)
	exec(`DELETE FROM inventory.reason_codes WHERE company_id = ANY($1) AND code IN ('SAMPLE', 'NEAR-EXPIRY')`,
		[]uuid.UUID{tn.CompanyID, pharm.ID})
	exec(`DELETE FROM acct.account_roles WHERE company_id = $1 AND role = 'loyalty_expense'`, tn.CompanyID)
	exec(`DELETE FROM acct.accounts WHERE company_id = $1 AND code = '6390'`, tn.CompanyID)
	exec(`DELETE FROM core.role_permissions WHERE role_id IN (SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'cashier')`, tn.TenantID)
	exec(`DELETE FROM core.roles WHERE tenant_id = $1 AND code = 'cashier'`, tn.TenantID)
	// The pharmacy template's job role (S1, ADR-0044) an older release did not seed.
	exec(`DELETE FROM core.role_permissions WHERE role_id IN (SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'pharmacist')`, tn.TenantID)
	exec(`DELETE FROM core.roles WHERE tenant_id = $1 AND code = 'pharmacist'`, tn.TenantID)

	// Changes the account made, which the patch must keep.
	exec(`UPDATE inventory.uoms SET name = 'Kilo' WHERE tenant_id = $1 AND code = 'kg'`, tn.TenantID)
	exec(`UPDATE acct.accounts SET name = 'Till cash' WHERE company_id = $1 AND code = '1100'`, tn.CompanyID)
	exec(`UPDATE acct.accounts SET name = 'Licences' WHERE company_id = $1 AND code = '6370'`, pharm.ID)
	exec(`DELETE FROM core.role_permissions WHERE role_id IN (SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'manager')
	      AND permission = 'core.party.view'`, tn.TenantID)
	exec(`UPDATE inventory.item_categories SET deleted_at = now() WHERE company_id = $1 AND code IN ('GENERAL', 'TABLETS')`, pharm.ID)
	exec(`UPDATE core.companies SET settings = settings || '{"valuation_method": "wavg"}' WHERE id = $1`, pharm.ID)
	managerPerms := count(`SELECT count(*) FROM core.role_permissions WHERE role_id IN
		(SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'manager')`, tn.TenantID)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	nextYear := time.Now().AddDate(1, 0, 0)
	fyBefore := count(`SELECT count(*) FROM core.fiscal_years WHERE company_id = $1`, tn.CompanyID)
	for run := 1; run <= 2; run++ {
		res, err := core.PatchReferenceData(ctx, a.db.App, log, core.PatchOptions{Now: nextYear, Tenants: []uuid.UUID{tn.TenantID}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Tenants != 1 || res.Companies != 2 || res.Failed != 0 {
			t.Fatalf("run %d: %+v, want 1 account, 2 companies, 0 failed", run, res)
		}

		// Added back.
		if n := count(`SELECT count(*) FROM inventory.uoms WHERE tenant_id = $1 AND code IN ('hour', 'vial')`, tn.TenantID); n != 2 {
			t.Errorf("run %d: units hour + vial: %d of 2", run, n)
		}
		if n := count(`SELECT count(*) FROM inventory.reason_codes WHERE company_id = $1 AND code = 'SAMPLE'`, tn.CompanyID); n != 1 {
			t.Errorf("run %d: reason SAMPLE: %d", run, n)
		}
		if n := count(`SELECT count(*) FROM inventory.reason_codes WHERE company_id = $1 AND code = 'NEAR-EXPIRY'`, pharm.ID); n != 1 {
			t.Errorf("run %d: pharmacy reason NEAR-EXPIRY: %d", run, n)
		}
		if n := count(`SELECT count(*) FROM acct.account_roles r JOIN acct.accounts x ON x.id = r.account_id
			WHERE r.company_id = $1 AND r.role = 'loyalty_expense' AND x.code = '6390'`, tn.CompanyID); n != 1 {
			t.Errorf("run %d: account 6390 mapped to loyalty_expense: %d", run, n)
		}
		if n := count(`SELECT count(*) FROM core.role_permissions WHERE role_id IN
			(SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'cashier')`, tn.TenantID); n == 0 {
			t.Errorf("run %d: cashier role not restored with its permissions", run)
		}
		if n := count(`SELECT count(*) FROM core.role_permissions WHERE permission = 'inventory.lot.view' AND role_id IN
			(SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'pharmacist' AND is_system)`, tn.TenantID); n != 1 {
			t.Errorf("run %d: pharmacist role from the pharmacy template not restored: %d", run, n)
		}
		if n := count(`SELECT count(*) FROM core.roles WHERE tenant_id = $1 AND code IN ('waiter', 'production')`, tn.TenantID); n != 0 {
			t.Errorf("run %d: roles of templates the account does not use: %d", run, n)
		}
		if n := count(`SELECT count(*) FROM core.fiscal_years WHERE company_id = $1`, tn.CompanyID); n != fyBefore+1 {
			t.Errorf("run %d: fiscal years %d, want %d (the year containing %s added once)", run, n, fyBefore+1, nextYear.Format("2006-01-02"))
		}
		if n := count(`SELECT count(*) FROM core.fiscal_periods p JOIN core.fiscal_years y ON y.id = p.fiscal_year_id
			WHERE y.company_id = $1 AND $2::date BETWEEN p.start_date AND p.end_date`, tn.CompanyID, nextYear); n != 1 {
			t.Errorf("run %d: period containing %s: %d", run, nextYear.Format("2006-01-02"), n)
		}

		// Kept as the account left them.
		if s := text(`SELECT name FROM inventory.uoms WHERE tenant_id = $1 AND code = 'kg'`, tn.TenantID); s != "Kilo" {
			t.Errorf("run %d: unit kg renamed back to %q", run, s)
		}
		if s := text(`SELECT name FROM acct.accounts WHERE company_id = $1 AND code = '1100'`, tn.CompanyID); s != "Till cash" {
			t.Errorf("run %d: account 1100 renamed back to %q", run, s)
		}
		if s := text(`SELECT name FROM acct.accounts WHERE company_id = $1 AND code = '6370'`, pharm.ID); s != "Licences" {
			t.Errorf("run %d: template account 6370 renamed back to %q", run, s)
		}
		if n := count(`SELECT count(*) FROM core.role_permissions WHERE role_id IN
			(SELECT id FROM core.roles WHERE tenant_id = $1 AND code = 'manager')`, tn.TenantID); n != managerPerms {
			t.Errorf("run %d: manager permissions %d, want %d (the super admin's edit kept)", run, n, managerPerms)
		}
		if n := count(`SELECT count(*) FROM inventory.item_categories WHERE company_id = $1 AND code IN ('GENERAL', 'TABLETS') AND deleted_at IS NULL`, pharm.ID); n != 0 {
			t.Errorf("run %d: deleted categories came back: %d", run, n)
		}
		if s := text(`SELECT settings->>'valuation_method' FROM core.companies WHERE id = $1`, pharm.ID); s != "wavg" {
			t.Errorf("run %d: template setting re-applied: valuation %q", run, s)
		}
	}
}
