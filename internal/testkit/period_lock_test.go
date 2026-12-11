package testkit_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// fiscalYear2027 creates fiscal year 2027 with 12 open monthly periods, as provisioning does, and
// returns the id of the January period.
func fiscalYear2027(t *testing.T, f *testkit.Fixture) uuid.UUID {
	t.Helper()
	var jan uuid.UUID
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		fy := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO core.fiscal_years (id, tenant_id, company_id, name, start_date, end_date) VALUES ($1, $2, $3, 'FY 2027', $4, $5)`,
			fy, f.TenantID, f.CompanyID, start, start.AddDate(1, 0, -1)); err != nil {
			return err
		}
		for i := 0; i < 12; i++ {
			id := ids.New()
			if i == 0 {
				jan = id
			}
			ps := start.AddDate(0, i, 0)
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.fiscal_periods (id, tenant_id, company_id, fiscal_year_id, period_no, start_date, end_date)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, f.TenantID, f.CompanyID, fy, i+1, ps, ps.AddDate(0, 1, -1)); err != nil {
				return err
			}
		}
		return nil
	})
	return jan
}

// A closed period refuses every ledger row dated inside it (core.assert_period_open, called by the
// stock-move and journal-line triggers): a stock move with its journal, an automatic journal and a
// manual journal. Reopening the period lets the same postings through.
func TestPeriodLockClosedPeriodRefusesPosting(t *testing.T) {
	f := testkit.StandardCompany(t) // the opening journal is dated day 1, before January is closed
	item := f.Item(inventory.ItemInput{Name: "Widget", Uom: "pcs"})
	jan := fiscalYear2027(t, f)
	periods := &core.Service{Pool: f.Pool}
	if p, err := periods.SetPeriodStatus(f.Ctx, jan, "closed"); err != nil || p.Status != "closed" {
		t.Fatalf("close January: %+v, %v", p, err)
	}

	// stockIn is a stock move with its journal in one transaction, posted as testkit.Stock posts
	// opening stock: 5 Widgets worth 500, Dr Inventory / Cr Opening Equity.
	stockIn := func(day int) error {
		return tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			src, value := ids.New(), dec.I(500)
			if _, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{{
				Date: testkit.Day(day), ItemID: item.ID, WarehouseID: f.WarehouseID, Qty: dec.I(5), Value: &value,
				MoveType: "opening", SourceType: "inventory.adjustment", SourceID: src,
			}}); err != nil {
				return err
			}
			_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(day), Kind: "opening",
				SourceType: "inventory.adjustment", SourceID: src, Memo: "Opening stock",
				Lines: []acct.Line{acct.Dr(acct.RoleInventory, value).WithItem(item.ID, uuid.Nil), acct.Cr(acct.RoleOpeningEquity, value)}})
			return err
		})
	}
	// autoJournal is a journal without a stock move, so the journal-line trigger is what checks it.
	autoJournal := func(day int) error {
		return tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(day), SourceType: "test", SourceID: ids.New(),
				Lines: []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(100)), acct.Cr(acct.RoleCash, dec.I(100))}})
			return err
		})
	}
	// manual is the Journal Entry screen: Rent 2,000 paid in cash.
	manual := func(day int) error {
		_, err := (&acct.Service{Pool: f.Pool}).PostManualJournal(f.Ctx, acct.ManualJournalInput{
			CompanyID: f.CompanyID, Date: testkit.Day(day), Kind: "manual", Memo: "Rent",
			Lines: []acct.ManualLine{{AccountCode: "6200", Debit: dec.I(2000)}, {AccountCode: "1100", Credit: dec.I(2000)}}})
		return err
	}
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "is closed") {
			t.Errorf("%s in a closed period: err = %v, want \"period containing … is closed\"", what, err)
		}
	}

	refused("stock move with journal, day 10", stockIn(10))
	refused("automatic journal, day 10", autoJournal(10))
	refused("manual journal, day 10", manual(10))
	refused("manual journal, day 31 (last day of the period)", manual(31))
	testkit.Eq(t, "Widget qty while closed", f.StockQty(item.ID), "0")
	testkit.Eq(t, "Inventory while closed", f.AccountBalance("1400"), "0")
	testkit.Eq(t, "COGS while closed", f.AccountBalance("5100"), "0")
	testkit.Eq(t, "Rent while closed", f.AccountBalance("6200"), "0")
	testkit.Eq(t, "Cash while closed", f.AccountBalance("1100"), "100000")

	// February is open: a posting dated 1 February goes through while January is closed.
	if err := manual(32); err != nil {
		t.Fatalf("manual journal on 1 February (open period): %v", err)
	}
	f.AssertInvariants()

	// Reopen January: the same postings now succeed.
	if p, err := periods.SetPeriodStatus(f.Ctx, jan, "open"); err != nil || p.Status != "open" {
		t.Fatalf("reopen January: %+v, %v", p, err)
	}
	for what, err := range map[string]error{"stock move with journal": stockIn(10), "automatic journal": autoJournal(10), "manual journal": manual(10)} {
		if err != nil {
			t.Errorf("%s after reopening: %v", what, err)
		}
	}
	testkit.Eq(t, "Widget qty", f.StockQty(item.ID), "5")
	testkit.Eq(t, "Inventory", f.AccountBalance("1400"), "500")
	testkit.Eq(t, "COGS", f.AccountBalance("5100"), "100")
	testkit.Eq(t, "Rent (January and February)", f.AccountBalance("6200"), "4000")
	testkit.Eq(t, "Cash", f.AccountBalance("1100"), "95900")
	f.AssertInvariants()
}
