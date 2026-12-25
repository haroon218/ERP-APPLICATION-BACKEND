package acct_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func on(s string) acct.Date { return must(acct.ParseDate(s)) }

// assetCats seeds the starter categories (what the module hook does) and returns them by name.
func assetCats(f *testkit.Fixture) map[string]uuid.UUID {
	out := map[string]uuid.UUID{}
	for _, c := range must(svc(f).ListAssetCategories(f.Ctx, f.CompanyID)) {
		out[c.Name] = c.ID
	}
	return out
}

// TestFixedAssetsLifeCycle follows four assets of one company; every figure is worked by hand.
//
//	Truck    60,000 paid from the bank on 1 January, 6,000 left at the end, 36 months: 54,000 / 36 = 1,500 a month
//	Machine  24,000 on credit on 16 January, 20% reducing: January 16 of 31 days = 24,000 × 20% / 12 × 16/31 = 206.45, then 400
//	Office   opening on 1 January: cost 120,000 in use since 1 January 2022 over 240 months, 40,000 so far:
//	         80,000 / 180 months left = 444.44
//	Land     opening, 500,000, never depreciated
//
// January 1,500 + 206.45 + 444.44 = 2,150.89; February 1,500 + 400 + 444.44 = 2,344.44.
// The machine is scrapped on 28 February: 24,000 - 606.45 = 23,393.55 lost. The truck is sold for 58,000 on
// 15 March: 15 of 31 days = 725.81, book value 60,000 - 3,725.81 = 56,274.19, gain 1,725.81.
func TestFixedAssetsLifeCycle(t *testing.T) {
	f := testkit.StandardCompany(t)
	s, cats := svc(f), assetCats(f)
	if len(cats) != 6 {
		t.Fatalf("starter categories = %v", cats)
	}
	vendor := f.Vendor("Machines Ltd")
	bank := accountID(t, f, "1200")

	truck := must(s.AddAsset(f.Ctx, acct.AssetInput{CompanyID: f.CompanyID, Name: "Truck", CategoryID: cats["Vehicles"], PurchaseDate: on("2027-01-01"), Cost: d("60000"), Salvage: d("6000"),
		Method: acct.MethodStraight, LifeMonths: 36, Acquisition: acct.AcquiredPaid, PaidFromAccountID: bank, SerialNo: "TRK-9", WarehouseID: f.WarehouseID, BranchID: f.BranchID, Custodian: "Ali"}))
	machine := must(s.AddAsset(f.Ctx, acct.AssetInput{CompanyID: f.CompanyID, Name: "Press", CategoryID: cats["Vehicles"], PurchaseDate: on("2027-01-16"), Cost: d("24000"),
		Acquisition: acct.AcquiredCredit, VendorID: vendor, DueDate: on("2027-02-15")}))
	office := must(s.AddAsset(f.Ctx, acct.AssetInput{CompanyID: f.CompanyID, Name: "Office", CategoryID: cats["Buildings"], PurchaseDate: on("2022-01-01"), Cost: d("120000"),
		Acquisition: acct.AcquiredOpening, OpeningDate: on("2027-01-01"), OpeningAccum: d("40000")}))
	must(s.AddAsset(f.Ctx, acct.AssetInput{CompanyID: f.CompanyID, Name: "Plot", CategoryID: cats["Land"], PurchaseDate: on("2020-01-01"), Cost: d("500000"),
		Acquisition: acct.AcquiredOpening, OpeningDate: on("2027-01-01")}))
	if truck.Code != "FA-000001" || machine.Code != "FA-000002" || truck.Status != "active" || truck.WarehouseName != "Main Warehouse" || truck.BranchName != "Head Office" {
		t.Fatalf("truck = %+v", truck)
	}
	if machine.Method != acct.MethodReducing || !machine.YearlyRate.Equal(d("20")) {
		t.Fatalf("method of the category not taken: %+v", machine)
	}
	eq(t, "assets account", f.AccountBalance("1500"), "704000")
	eq(t, "opening depreciation", f.AccountBalance("1510"), "-40000")
	eq(t, "opening equity", f.AccountBalance("3200"), "-580000")
	eq(t, "bank", f.AccountBalance("1200"), "40000")
	eq(t, "owed to the vendor", f.PartyBalance(vendor, acct.SideAP), "-24000")

	// ---- January and February ----
	prev := must(s.PreviewDepreciation(f.Ctx, f.CompanyID, day(1)))
	eq(t, "january preview", prev.Total, "2150.89")
	eq(t, "preview posts nothing", f.AccountBalance("6330"), "0")
	jan := must(s.RunDepreciation(f.Ctx, f.CompanyID, day(1)))
	eq(t, "january", jan.Amount, "2150.89")
	want := map[string]string{truck.Code: "1500/58500", machine.Code: "206.45/23793.55", office.Code: "444.44/79555.56"}
	for _, l := range jan.Lines {
		w := strings.Split(want[l.Code], "/")
		if len(w) != 2 {
			t.Fatalf("unexpected line %+v", l)
		}
		eq(t, l.Name+" january", l.Amount, w[0])
		eq(t, l.Name+" book value", l.BookValue, w[1])
	}
	if len(jan.Lines) != 3 || jan.PostedOn.Format("2006-01-02") != "2027-01-31" {
		t.Errorf("january run = %+v", jan)
	}
	_, err := s.RunDepreciation(f.Ctx, f.CompanyID, day(20))
	wantCode(t, err, "nothing_to_depreciate")
	feb := must(s.RunDepreciation(f.Ctx, f.CompanyID, day(32)))
	eq(t, "february", feb.Amount, "2344.44")
	_, err = s.RunDepreciation(f.Ctx, f.CompanyID, day(1))
	wantCode(t, err, "later_month_posted")
	eq(t, "depreciation so far", f.AccountBalance("1510"), "-44495.33")
	eq(t, "depreciation expense", f.AccountBalance("6330"), "4495.33")

	// ---- only the latest run can be undone; run again it charges the same ----
	_, err = s.UndoDepreciation(f.Ctx, f.CompanyID, jan.ID, "wrong")
	wantCode(t, err, "not_latest_run")
	undone := must(s.UndoDepreciation(f.Ctx, f.CompanyID, feb.ID, "missed an asset"))
	if undone.Status != "undone" || undone.ReversalJournalID == nil || undone.CanUndo {
		t.Errorf("undone = %+v", undone)
	}
	eq(t, "after undo", f.AccountBalance("1510"), "-42150.89")
	_, err = s.UndoDepreciation(f.Ctx, f.CompanyID, feb.ID, "again")
	wantCode(t, err, "already_undone")
	feb = must(s.RunDepreciation(f.Ctx, f.CompanyID, day(32)))
	eq(t, "february again", feb.Amount, "2344.44")

	// ---- what is posted does not change ----
	_, err = s.UpdateAsset(f.Ctx, truck.ID, acct.AssetInput{CompanyID: f.CompanyID, Name: "Truck", Cost: d("61000")})
	wantCode(t, err, "asset_posted")
	upd := must(s.UpdateAsset(f.Ctx, truck.ID, acct.AssetInput{CompanyID: f.CompanyID, Name: "Red truck", Cost: d("60000"), Custodian: "Bilal", Version: truck.Version}))
	if upd.Name != "Red truck" || upd.Custodian != "Bilal" || upd.SerialNo != "" {
		t.Errorf("updated = %+v", upd)
	}
	_, err = s.UpdateAsset(f.Ctx, truck.ID, acct.AssetInput{CompanyID: f.CompanyID, Name: "x", Version: truck.Version})
	wantCode(t, err, "version_conflict")
	_, err = s.CancelAsset(f.Ctx, f.CompanyID, truck.ID, "mistake")
	wantCode(t, err, "asset_depreciated")

	// ---- scrapped at a loss, sold at a gain ----
	_, err = s.PreviewDisposal(f.Ctx, f.CompanyID, machine.ID, on("2027-02-27"), d("0"))
	wantCode(t, err, "depreciated_past_date")
	gone := must(s.DisposeAsset(f.Ctx, acct.DisposalInput{CompanyID: f.CompanyID, AssetID: machine.ID, Kind: "scrap", Date: on("2027-02-28"), Note: "burnt"}))
	eq(t, "scrap gain", gone.Gain, "-23393.55")
	eq(t, "loss account", f.AccountBalance("6335"), "23393.55")
	fig := must(s.PreviewDisposal(f.Ctx, f.CompanyID, truck.ID, on("2027-03-15"), d("58000")))
	eq(t, "march part", fig.Depreciation, "725.81")
	eq(t, "book value at the sale", fig.BookValue, "56274.19")
	eq(t, "gain before", fig.Gain, "1725.81")
	sale := acct.DisposalInput{CompanyID: f.CompanyID, AssetID: truck.ID, Kind: "sale", Date: on("2027-03-15"), Proceeds: d("58000"), AccountID: accountID(t, f, "1100")}
	sold := must(s.DisposeAsset(f.Ctx, sale))
	eq(t, "gain", sold.Gain, "1725.81")
	eq(t, "gain account", f.AccountBalance("4310"), "-1725.81")
	eq(t, "cash", f.AccountBalance("1100"), "158000")
	eq(t, "expense with the last days", f.AccountBalance("6330"), "5221.14") // 4,495.33 + 725.81
	if kinds := len(sold.History); kinds != 5 || sold.History[4].Kind != "disposed" || sold.History[3].JournalNo == "" {
		t.Errorf("history = %+v", sold.History)
	}
	_, err = s.DisposeAsset(f.Ctx, sale)
	wantCode(t, err, "not_active")
	_, err = s.UndoDepreciation(f.Ctx, f.CompanyID, feb.ID, "too late")
	wantCode(t, err, "asset_disposed")

	// ---- the register as at a day agrees with the ledger ----
	for _, c := range []struct{ asOf, cost, accum string }{
		{"2027-01-15", "680000", "40000"},
		{"2027-01-31", "704000", "42150.89"},
		{"2027-02-27", "704000", "42150.89"},
		{"2027-02-28", "680000", "43888.88"}, // without the machine: 44,495.33 - 606.45
		{"2027-03-14", "680000", "43888.88"},
		{"2027-03-31", "620000", "40888.88"}, // without the truck: - 3,000
	} {
		r := must(s.AssetRegister(f.Ctx, f.CompanyID, on(c.asOf).Time))
		eq(t, c.asOf+" cost", r.Cost, c.cost)
		eq(t, c.asOf+" accumulated", r.Accumulated, c.accum)
		eq(t, c.asOf+" book value", r.BookValue, d(c.cost).Sub(d(c.accum)).String())
		if !r.Agrees {
			t.Errorf("%s: register and ledger disagree: %+v", c.asOf, r.Accounts)
		}
	}
	r := must(s.AssetRegister(f.Ctx, f.CompanyID, on("2027-03-31").Time))
	if len(r.Categories) != 2 || r.Categories[0].Name != "Buildings" || !r.Categories[0].BookValue.Equal(d("79111.12")) {
		t.Errorf("categories = %+v", r.Categories)
	}
	// Something posted to the account by hand is shown as a difference.
	must(s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(90), Lines: []acct.ManualLine{{AccountCode: "1500", Debit: d("10")}, {AccountCode: "1100", Credit: d("10")}}}))
	r = must(s.AssetRegister(f.Ctx, f.CompanyID, on("2027-03-31").Time))
	if r.Agrees || r.Accounts[0].Code != "1500" || !r.Accounts[0].Difference.Equal(d("10")) {
		t.Errorf("manual posting not shown: %+v", r.Accounts)
	}
	f.AssertInvariants()

	// Audit and events.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var audits, evs int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM audit.audit_log WHERE entity IN ('acct.fixed_asset', 'acct.depreciation_run')),
			(SELECT count(*) FROM core.outbox WHERE event_type LIKE 'acct.fixed_asset.%' OR event_type LIKE 'acct.depreciation.%')`).Scan(&audits, &evs); err != nil {
			return err
		}
		// 4 assets created and posted, 3 runs, 1 undo, 1 edit, 2 disposals = 15; events: 4 + 3 + 1 + 2 = 10.
		if audits != 15 || evs != 10 {
			t.Errorf("audit rows %d, events %d; want 15 and 10", audits, evs)
		}
		return nil
	})
}

// A draft posts nothing and can change; an asset added by mistake is cancelled, and the vendor is square again.
func TestFixedAssetDraftAndCancel(t *testing.T) {
	f := testkit.StandardCompany(t)
	s, cats := svc(f), assetCats(f)
	vendor := f.Vendor("Machines Ltd")
	in := acct.AssetInput{CompanyID: f.CompanyID, Name: "Laptop", CategoryID: cats["Computers"], PurchaseDate: on("2027-01-05"), Cost: d("3000"),
		Acquisition: acct.AcquiredCredit, VendorID: vendor, Draft: true}
	a := must(s.AddAsset(f.Ctx, in))
	if a.Status != "draft" || a.JournalID != nil || a.LifeMonths != 36 {
		t.Fatalf("draft = %+v", a)
	}
	eq(t, "draft posts nothing", f.AccountBalance("1500"), "0")
	if p := must(s.PreviewDepreciation(f.Ctx, f.CompanyID, day(1))); len(p.Lines) != 0 {
		t.Errorf("a draft is depreciated: %+v", p.Lines)
	}
	in.Cost = d("3600")
	a = must(s.UpdateAsset(f.Ctx, a.ID, in))
	eq(t, "changed cost", a.Cost, "3600")
	a = must(s.PostAsset(f.Ctx, f.CompanyID, a.ID))
	eq(t, "owed", f.PartyBalance(vendor, acct.SideAP), "-3600")
	_, err := s.PostAsset(f.Ctx, f.CompanyID, a.ID)
	wantCode(t, err, "not_draft")

	// Part of it was paid: the payment is in the way.
	must(s.ReceivePayment(f.Ctx, acct.PaymentInput{CompanyID: f.CompanyID, PartyID: vendor, Direction: "out", Method: "cash", Amount: d("100"), Date: day(6)}))
	_, err = s.CancelAsset(f.Ctx, f.CompanyID, a.ID, "wrong vendor")
	wantCode(t, err, "vendor_paid")

	in.Draft = false
	b := must(s.AddAsset(f.Ctx, in))
	eq(t, "two owed", f.PartyBalance(vendor, acct.SideAP), "-7100")
	b = must(s.CancelAsset(f.Ctx, f.CompanyID, b.ID, "entered twice"))
	if b.Status != "cancelled" || b.ReversalJournalID == nil || !b.BookValue.IsZero() {
		t.Errorf("cancelled = %+v", b)
	}
	eq(t, "one owed", f.PartyBalance(vendor, acct.SideAP), "-3500")
	eq(t, "assets account", f.AccountBalance("1500"), "3600")
	r := must(s.AssetRegister(f.Ctx, f.CompanyID, day(31)))
	eq(t, "register", r.Cost, "3600")
	if !r.Agrees {
		t.Errorf("register = %+v", r.Accounts)
	}
	f.AssertInvariants()
}

// A category with its own accounts posts there, and a later change of the category leaves the asset where it is.
func TestFixedAssetCategoryAccounts(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	acc := func(code, name, typ, sub string) uuid.UUID {
		return must(s.CreateAccount(f.Ctx, acct.AccountInput{CompanyID: f.CompanyID, Code: code, Name: name, Type: typ, Subtype: sub})).ID
	}
	cost, accum, exp := acc("1520", "Tools", "asset", "fixed"), acc("1521", "Tools depreciation", "asset", "fixed"), acc("6331", "Tools depreciation", "expense", "operating")
	in := acct.AssetCategoryInput{CompanyID: f.CompanyID, Name: "Tools", Method: acct.MethodStraight, LifeMonths: 10, AssetAccountID: cost, AccumulatedAccountID: accum, ExpenseAccountID: exp}
	cat := must(s.SaveAssetCategory(f.Ctx, uuid.Nil, in))
	a := must(s.AddAsset(f.Ctx, acct.AssetInput{CompanyID: f.CompanyID, Name: "Drill", CategoryID: cat.ID, PurchaseDate: on("2027-01-01"), Cost: d("1000"),
		Acquisition: acct.AcquiredPaid, PaidFromAccountID: accountID(t, f, "1100")}))
	in.AssetAccountID, in.AccumulatedAccountID, in.ExpenseAccountID, in.LifeMonths = uuid.Nil, uuid.Nil, uuid.Nil, 5
	cat = must(s.SaveAssetCategory(f.Ctx, cat.ID, in))
	if cat.LifeMonths != 5 || cat.AssetAccountID != nil || cat.Assets != 1 {
		t.Errorf("category = %+v", cat)
	}
	run := must(s.RunDepreciation(f.Ctx, f.CompanyID, day(32))) // January and February in one go
	eq(t, "two months of 100", run.Amount, "200")
	if run.Lines[0].Months != 2 {
		t.Errorf("run = %+v", run.Lines)
	}
	eq(t, "own cost account", f.AccountBalance("1520"), "1000")
	eq(t, "own depreciation account", f.AccountBalance("1521"), "-200")
	eq(t, "own expense account", f.AccountBalance("6331"), "200")
	eq(t, "company accounts untouched", f.AccountBalance("1500").Add(f.AccountBalance("1510")).Add(f.AccountBalance("6330")), "0")
	if r := must(s.AssetRegister(f.Ctx, f.CompanyID, day(60))); !r.Agrees || len(r.Accounts) != 4 {
		t.Errorf("register = %+v", r)
	}

	// What a category refuses.
	for code, c := range map[string]acct.AssetCategoryInput{
		"bad_life":     {Name: "A", Method: acct.MethodStraight},
		"bad_rate":     {Name: "A", Method: acct.MethodReducing, YearlyRate: d("101")},
		"bad_method":   {Name: "A", Method: "units"},
		"duplicate":    {Name: "tools", Method: acct.MethodNone},
		"bad_account":  {Name: "A", Method: acct.MethodNone, AssetAccountID: accountID(t, f, "1100")},
		"same_account": {Name: "A", Method: acct.MethodNone, AssetAccountID: cost, AccumulatedAccountID: cost},
	} {
		c.CompanyID = f.CompanyID
		_, err := s.SaveAssetCategory(f.Ctx, uuid.Nil, c)
		wantCode(t, err, code)
	}
	// What an asset refuses.
	base := acct.AssetInput{CompanyID: f.CompanyID, Name: "X", CategoryID: cat.ID, PurchaseDate: on("2027-01-10"), Cost: d("100"), Acquisition: acct.AcquiredPaid, PaidFromAccountID: accountID(t, f, "1100")}
	for code, change := range map[string]func(*acct.AssetInput){
		"cost_required":       func(in *acct.AssetInput) { in.Cost = d("0") },
		"bad_salvage":         func(in *acct.AssetInput) { in.Salvage = d("101") },
		"bad_date":            func(in *acct.AssetInput) { in.InServiceDate = on("2027-01-09") },
		"not_a_money_account": func(in *acct.AssetInput) { in.PaidFromAccountID = accountID(t, f, "1500") },
		"vendor_required":     func(in *acct.AssetInput) { in.Acquisition = acct.AcquiredCredit },
		"bad_opening": func(in *acct.AssetInput) {
			in.Acquisition, in.OpeningDate, in.OpeningAccum, in.Salvage = acct.AcquiredOpening, on("2027-01-10"), d("91"), d("10")
		},
	} {
		in := base
		change(&in)
		_, err := s.AddAsset(f.Ctx, in)
		wantCode(t, err, code)
	}
	_ = a
}

// A locked month refuses the run, the purchase, the sale and the undo; nothing is left behind.
func TestFixedAssetsLockedPeriod(t *testing.T) {
	f := testkit.StandardCompany(t)
	s, cats := svc(f), assetCats(f)
	cash := accountID(t, f, "1100")
	in := acct.AssetInput{CompanyID: f.CompanyID, Name: "Desk", CategoryID: cats["Furniture and fixtures"], PurchaseDate: on("2027-01-01"), Cost: d("1200"), Acquisition: acct.AcquiredPaid, PaidFromAccountID: cash}
	a := must(s.AddAsset(f.Ctx, in))
	run := must(s.RunDepreciation(f.Ctx, f.CompanyID, day(1)))
	eq(t, "1,200 over 120 months", run.Amount, "10")
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		year := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO core.fiscal_years (id, tenant_id, company_id, name, start_date, end_date) VALUES ($1, $2, $3, 'FY27', '2027-01-01', '2027-12-31')`, year, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO core.fiscal_periods (id, tenant_id, company_id, fiscal_year_id, period_no, start_date, end_date, status)
			SELECT gen_random_uuid(), $1, $2, $3, extract(month FROM m)::int, m::date, (m + interval '1 month - 1 day')::date, 'closed'
			FROM generate_series('2027-01-01'::date, '2027-02-01'::date, interval '1 month') m`, f.TenantID, f.CompanyID, year)
		return err
	})
	if p := must(s.PreviewDepreciation(f.Ctx, f.CompanyID, day(32))); !p.Locked || len(p.Lines) != 1 {
		t.Errorf("preview of a locked month = %+v", p)
	}
	_, err := s.RunDepreciation(f.Ctx, f.CompanyID, day(32))
	wantCode(t, err, "period_closed")
	_, err = s.UndoDepreciation(f.Ctx, f.CompanyID, run.ID, "x")
	wantCode(t, err, "period_closed")
	_, err = s.AddAsset(f.Ctx, in)
	wantCode(t, err, "period_closed")
	_, err = s.DisposeAsset(f.Ctx, acct.DisposalInput{CompanyID: f.CompanyID, AssetID: a.ID, Kind: "scrap", Date: on("2027-02-10")})
	wantCode(t, err, "period_closed")
	if got := must(s.GetAsset(f.Ctx, f.CompanyID, a.ID)); got.Status != "active" || !got.Accumulated.Equal(d("10")) {
		t.Errorf("asset after refusals = %+v", got)
	}
	// March is open: February comes along in it, and the February part of a March sale too.
	mar := must(s.RunDepreciation(f.Ctx, f.CompanyID, day(60)))
	eq(t, "february and march", mar.Amount, "20")
	f.AssertInvariants()
}

// Two people run the same month together: it is posted once.
func TestDepreciationRunsOnce(t *testing.T) {
	f := testkit.StandardCompany(t)
	s, cats := svc(f), assetCats(f)
	must(s.AddAsset(f.Ctx, acct.AssetInput{CompanyID: f.CompanyID, Name: "Desk", CategoryID: cats["Furniture and fixtures"], PurchaseDate: on("2027-01-01"), Cost: d("1200"),
		Acquisition: acct.AcquiredPaid, PaidFromAccountID: accountID(t, f, "1100")}))
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = s.RunDepreciation(f.Ctx, f.CompanyID, day(1)) }()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else {
			wantCode(t, err, "nothing_to_depreciate")
		}
	}
	if ok != 1 {
		t.Errorf("%d runs posted, want 1", ok)
	}
	eq(t, "charged once", f.AccountBalance("6330"), "10")
}

// Another account sees and touches nothing, by service and by naming ids.
func TestFixedAssetsOtherTenant(t *testing.T) {
	f, g := testkit.StandardCompany(t), testkit.StandardCompany(t)
	s, cats := svc(f), assetCats(f)
	in := acct.AssetInput{CompanyID: f.CompanyID, Name: "Desk", CategoryID: cats["Computers"], PurchaseDate: on("2027-01-01"), Cost: d("3600"), Acquisition: acct.AcquiredPaid, PaidFromAccountID: accountID(t, f, "1100")}
	a := must(s.AddAsset(f.Ctx, in))
	run := must(s.RunDepreciation(f.Ctx, f.CompanyID, day(1)))

	assetCats(g)
	for _, company := range []uuid.UUID{f.CompanyID, g.CompanyID} { // even naming the other company
		if l, _, err := s.ListAssets(g.Ctx, acct.AssetFilter{CompanyID: company, Limit: 50}); err != nil || len(l) != 0 {
			t.Errorf("the other account sees %d assets (%v)", len(l), err)
		}
		_, err := s.GetAsset(g.Ctx, company, a.ID)
		wantCode(t, err, "not_found")
		_, err = s.UndoDepreciation(g.Ctx, company, run.ID, "x")
		wantCode(t, err, "not_found")
		_, err = s.DisposeAsset(g.Ctx, acct.DisposalInput{CompanyID: company, AssetID: a.ID, Kind: "scrap", Date: on("2027-02-01")})
		wantCode(t, err, "not_found")
	}
	// Ids of the other account are not accepted as references.
	in.CompanyID, in.PaidFromAccountID = g.CompanyID, accountID(t, g, "1100")
	_, err := s.AddAsset(g.Ctx, in)
	wantCode(t, err, "not_found")
	in.CategoryID = assetCats(g)["Computers"]
	in.WarehouseID = f.WarehouseID
	_, err = s.AddAsset(g.Ctx, in)
	wantCode(t, err, "not_found")
	in.WarehouseID, in.PaidFromAccountID = uuid.Nil, accountID(t, f, "1100")
	_, err = s.AddAsset(g.Ctx, in)
	wantCode(t, err, "account_not_found")
	in.Acquisition, in.VendorID = acct.AcquiredCredit, f.Vendor("Theirs")
	_, err = s.AddAsset(g.Ctx, in)
	wantCode(t, err, "not_found")

	// Row-level security itself, on every new table.
	for _, table := range []string{"acct.asset_categories", "acct.fixed_assets", "acct.depreciation_runs", "acct.depreciation_entries"} {
		g.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, f.TenantID).Scan(&n); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE `+table+` SET company_id = company_id WHERE tenant_id = $1`, f.TenantID)
			if n != 0 || tag.RowsAffected() != 0 {
				t.Errorf("%s: the other account reads %d rows and changes %d", table, n, tag.RowsAffected())
			}
			return err
		})
	}
}
