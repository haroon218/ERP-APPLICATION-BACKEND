package tax_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if apperr.Code(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func seeded(t *testing.T) (*testkit.Fixture, *tax.Service) {
	t.Helper()
	f := testkit.StandardCompany(t)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tax.SeedCompany(ctx, tx, f.TenantID, f.CompanyID) })
	return f, &tax.Service{Pool: f.Pool}
}

func code(t *testing.T, s *tax.Service, ctx context.Context, in tax.CodeInput) tax.Code {
	t.Helper()
	c, err := s.CreateCode(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ptr[T any](v T) *T { return &v }

func TestSeedCompanyIsIdempotent(t *testing.T) {
	t.Parallel()
	f, _ := seeded(t)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tax.SeedCompany(ctx, tx, f.TenantID, f.CompanyID) })
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		for role, want := range map[string]string{tax.RoleInputTax: "1450", tax.RoleWHTReceivable: "1460", tax.RoleWHTPayable: "2310", tax.RoleOutputTax: "2300"} {
			var got string
			if err := tx.QueryRow(ctx, `SELECT a.code FROM acct.account_roles r JOIN acct.accounts a ON a.id = r.account_id
				WHERE r.company_id = $1 AND r.role = $2 AND r.category_id IS NULL`, f.CompanyID, role).Scan(&got); err != nil {
				t.Errorf("role %s: %v", role, err)
				continue
			}
			if got != want {
				t.Errorf("role %s → %s, want %s", role, got, want)
			}
		}
		return nil
	})
}

func TestCodesRatesGroups(t *testing.T) {
	t.Parallel()
	f, s := seeded(t)
	ctx := f.Ctx
	gst := code(t, s, ctx, tax.CodeInput{Code: "gst", Name: "GST", Rate: dec.I(17)})
	if gst.Code != "GST" || gst.Kind != tax.KindTax || gst.Treatment != tax.TreatmentStandard || !gst.Recoverable || len(gst.Rates) != 1 {
		t.Fatalf("code = %+v", gst)
	}
	_, err := s.CreateCode(ctx, tax.CodeInput{Code: "GST", Name: "again", Rate: dec.I(1)})
	if err == nil {
		t.Fatal("a duplicate code was accepted")
	}
	_, err = s.CreateCode(ctx, tax.CodeInput{Code: "BAD", Name: "Bad", Rate: dec.I(101)})
	wantCode(t, err, "bad_rate")
	_, err = s.CreateCode(ctx, tax.CodeInput{Code: "WC", Name: "Withholding", Kind: tax.KindWithholding, Compound: true, Rate: dec.I(1)})
	if err == nil {
		t.Fatal("a compound withholding code was accepted")
	}

	// Rates by date: 17% always, 18% from day 10; the rate shown is the one of as_of.
	if _, err := s.AddRate(ctx, tax.RateInput{CodeID: gst.ID, EffectiveFrom: testkit.Day(10), Rate: dec.I(18)}); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListCodes(ctx, tax.CodeFilter{AsOf: testkit.Day(9)})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("codes: %v %+v", err, list)
	}
	testkit.Eq(t, "rate on day 9", *list.Items[0].Rate, "17")
	list, _ = s.ListCodes(ctx, tax.CodeFilter{AsOf: testkit.Day(10)})
	testkit.Eq(t, "rate on day 10", *list.Items[0].Rate, "18")
	got, err := s.GetCode(ctx, gst.ID)
	if err != nil || len(got.Rates) != 2 {
		t.Fatalf("rates: %v %+v", err, got.Rates)
	}
	if _, err := s.DeleteRate(ctx, gst.ID, got.Rates[len(got.Rates)-1].ID); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetCode(ctx, gst.ID)
	_, err = s.DeleteRate(ctx, gst.ID, got.Rates[0].ID)
	wantCode(t, err, "last_rate")

	// Update with the version read; a stale version is refused.
	got.Name = "General Sales Tax"
	in := tax.CodeInput{Code: got.Code, Name: "General Sales Tax", Recoverable: ptr(true)}
	upd, err := s.UpdateCode(ctx, gst.ID, got.Version, in)
	if err != nil || upd.Name != "General Sales Tax" {
		t.Fatalf("update: %v %+v", err, upd)
	}
	_, err = s.UpdateCode(ctx, gst.ID, got.Version, in)
	wantCode(t, err, "version_conflict")

	// Keyset pages ordered by code.
	ft := code(t, s, ctx, tax.CodeInput{Code: "FT", Name: "Further tax", Rate: dec.I(3), Recoverable: ptr(false)})
	wht := code(t, s, ctx, tax.CodeInput{Code: "WHT", Name: "Withholding", Kind: tax.KindWithholding, Rate: dec.S("4.5")})
	p1, err := s.ListCodes(ctx, tax.CodeFilter{Limit: 2})
	if err != nil || len(p1.Items) != 2 || p1.Next == nil || p1.Items[0].Code != "FT" || p1.Items[1].Code != "GST" {
		t.Fatalf("page 1: %v %+v", err, p1)
	}
	p2, err := s.ListCodes(ctx, tax.CodeFilter{Limit: 2, After: p1.Next})
	if err != nil || len(p2.Items) != 1 || p2.Next != nil || p2.Items[0].Code != "WHT" {
		t.Fatalf("page 2: %v %+v", err, p2)
	}
	if l, _ := s.ListCodes(ctx, tax.CodeFilter{Kind: tax.KindWithholding}); len(l.Items) != 1 {
		t.Errorf("withholding codes = %d", len(l.Items))
	}

	// Groups: components in order; a withholding code cannot be a component.
	g, err := s.CreateGroup(ctx, tax.GroupInput{Code: "STD", Name: "Standard", CodeIDs: []uuid.UUID{gst.ID, ft.ID}})
	if err != nil || len(g.Components) != 2 || g.Components[0].Code != "GST" {
		t.Fatalf("group: %v %+v", err, g)
	}
	_, err = s.CreateGroup(ctx, tax.GroupInput{Code: "BAD", Name: "Bad", CodeIDs: []uuid.UUID{gst.ID, wht.ID}})
	wantCode(t, err, "withholding_in_group")
	_, err = s.CreateGroup(ctx, tax.GroupInput{Code: "DUP", Name: "Dup", CodeIDs: []uuid.UUID{gst.ID, gst.ID}})
	wantCode(t, err, "duplicate_code")
	g, err = s.UpdateGroup(ctx, g.ID, g.Version, tax.GroupInput{Code: "STD", Name: "Standard", CodeIDs: []uuid.UUID{ft.ID}})
	if err != nil || len(g.Components) != 1 || g.Components[0].Code != "FT" {
		t.Fatalf("group update: %v %+v", err, g)
	}
	gl, err := s.ListGroups(ctx, tax.GroupFilter{})
	if err != nil || len(gl.Items) != 1 || len(gl.Items[0].Components) != 1 {
		t.Fatalf("groups: %v %+v", err, gl)
	}
}

// Resolution order: line, item, category (nearest parent), party, company default; exempt parties;
// withholding from the party or the document; errors for inactive groups and missing rates.
func TestResolve(t *testing.T) {
	t.Parallel()
	f, s := seeded(t)
	ctx := f.Ctx
	gst := code(t, s, ctx, tax.CodeInput{Code: "GST", Name: "GST", Rate: dec.I(17)})
	red := code(t, s, ctx, tax.CodeInput{Code: "RED", Name: "Reduced", Rate: dec.I(5)})
	zero := code(t, s, ctx, tax.CodeInput{Code: "ZR", Name: "Zero rated", Treatment: tax.TreatmentZeroRated})
	wht := code(t, s, ctx, tax.CodeInput{Code: "WHT", Name: "Withholding", Kind: tax.KindWithholding, Rate: dec.I(10), WithholdingBase: tax.BaseNet})
	later := code(t, s, ctx, tax.CodeInput{Code: "NEW", Name: "Starts later", Rate: dec.I(1), EffectiveFrom: testkit.Day(20)})
	mk := func(c string, ids ...uuid.UUID) uuid.UUID {
		g, err := s.CreateGroup(ctx, tax.GroupInput{Code: c, Name: c, CodeIDs: ids})
		if err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	gStd, gRed, gZero, gLater := mk("STD", gst.ID), mk("RED", red.ID), mk("ZERO", zero.ID), mk("LATER", later.ID)

	var parent, child inventory.Category
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if parent, err = inventory.CreateCategoryTx(ctx, tx, inventory.CategoryInput{CompanyID: f.CompanyID, Code: "FOOD", Name: "Food"}); err != nil {
			return err
		}
		child, err = inventory.CreateCategoryTx(ctx, tx, inventory.CategoryInput{CompanyID: f.CompanyID, Code: "BAKERY", Name: "Bakery", ParentID: &parent.ID})
		return err
	})
	bread := f.Item(inventory.ItemInput{Name: "Bread", Uom: "pcs", CategoryID: child.ID})
	cake := f.Item(inventory.ItemInput{Name: "Cake", Uom: "pcs", CategoryID: child.ID})
	plain := f.Item(inventory.ItemInput{Name: "Plain", Uom: "pcs"})
	v := f.Vendor("Vendor")
	exempt := f.Vendor("Exempt")

	resolve := func(side string, l tax.LineRef) tax.Resolved {
		t.Helper()
		var out tax.Resolved
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			out, err = tax.ResolveLine(ctx, tx, f.CompanyID, side, testkit.Day(5), l)
			return err
		})
		return out
	}
	expect := func(what string, r tax.Resolved, group uuid.UUID, source string) {
		t.Helper()
		if r.GroupID != group || r.Source != source {
			t.Errorf("%s: group %s from %q, want %s from %q", what, r.GroupID, r.Source, group, source)
		}
	}
	line := func(item inventory.Item, party uuid.UUID) tax.LineRef {
		return tax.LineRef{ItemID: item.ID, CategoryID: item.CategoryID, PartyID: party}
	}

	// Nothing set up: no tax.
	expect("nothing", resolve(tax.Purchase, line(bread, v)), uuid.Nil, "")

	save := func(a tax.Assignment) {
		t.Helper()
		if _, err := s.SaveAssignment(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := s.GetSettings(ctx)
	st.DefaultPurchaseGroupID, st.DefaultSalesGroupID = &gStd, &gStd
	if _, err := s.SaveSettings(ctx, st); err != nil {
		t.Fatal(err)
	}
	expect("company default", resolve(tax.Purchase, line(plain, v)), gStd, "company")
	save(tax.Assignment{TargetType: tax.TargetParty, TargetID: v, PurchaseGroupID: &gZero})
	expect("party", resolve(tax.Purchase, line(plain, v)), gZero, tax.TargetParty)
	expect("party group is for purchases only", resolve(tax.Sales, line(plain, v)), gStd, "company")
	save(tax.Assignment{TargetType: tax.TargetCategory, TargetID: parent.ID, PurchaseGroupID: &gRed, SalesGroupID: &gRed})
	expect("parent category", resolve(tax.Purchase, line(bread, v)), gRed, tax.TargetCategory)
	save(tax.Assignment{TargetType: tax.TargetItem, TargetID: cake.ID, PurchaseGroupID: &gStd})
	expect("item", resolve(tax.Purchase, line(cake, v)), gStd, tax.TargetItem)
	l := line(cake, v)
	l.GroupID = &gZero
	expect("line", resolve(tax.Purchase, l), gZero, "line")
	l.GroupID = ptr(uuid.Nil)
	expect("explicit no tax", resolve(tax.Purchase, l), uuid.Nil, "")

	// An exempt party keeps the group for the register but is charged nothing.
	save(tax.Assignment{TargetType: tax.TargetParty, TargetID: exempt, Exempt: true, ExemptionRef: "CERT-9"})
	r := resolve(tax.Purchase, line(cake, exempt))
	if !r.Exempt || r.GroupID != gStd {
		t.Errorf("exempt: %+v", r)
	}
	res := tax.Calc([]tax.LineInput{r.Input(dec.I(100), false)}, tax.Mode{Rounding: tax.RoundLine, Decimals: 2})
	testkit.Eq(t, "exempt tax", res.Tax, "0")
	_, err := s.SaveAssignment(ctx, tax.Assignment{TargetType: tax.TargetItem, TargetID: cake.ID, Exempt: true})
	wantCode(t, err, "party_only")

	// Withholding: the party's code, the document's own, or none.
	save(tax.Assignment{TargetType: tax.TargetParty, TargetID: v, PurchaseGroupID: &gZero, WithholdingCodeID: &wht.ID, Version: 1})
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		rz, err := tax.NewResolver(ctx, tx, f.CompanyID, tax.Purchase, testkit.Day(5))
		if err != nil {
			return err
		}
		w, err := rz.Withholding(ctx, v, nil)
		if err != nil {
			return err
		}
		if w == nil || w.Code != "WHT" || w.Base != tax.BaseNet {
			t.Errorf("party withholding = %+v", w)
		}
		if w, err = rz.Withholding(ctx, v, ptr(uuid.Nil)); err != nil || w != nil {
			t.Errorf("document without withholding = %+v %v", w, err)
		}
		_, err = rz.Withholding(ctx, v, &gst.ID)
		wantCode(t, err, "not_withholding")
		// A group whose code has no rate yet on the date.
		_, err = rz.Group(ctx, gLater)
		wantCode(t, err, "no_tax_rate")
		return nil
	})

	// An inactive group cannot be used.
	g, _ := s.GetGroup(ctx, gRed)
	if _, err := s.UpdateGroup(ctx, gRed, g.Version, tax.GroupInput{Code: g.Code, Name: g.Name, Active: ptr(false), CodeIDs: []uuid.UUID{red.ID}}); err != nil {
		t.Fatal(err)
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tax.ResolveLine(ctx, tx, f.CompanyID, tax.Purchase, testkit.Day(5), line(bread, v))
		wantCode(t, err, "tax_group_inactive")
		return nil
	})
}

// The register records entries with their document; returns reverse them; the summary adds up
// per code; PostingLines books them.
func TestRegisterSummaryAndPosting(t *testing.T) {
	t.Parallel()
	f, s := seeded(t)
	ctx := f.Ctx
	gst := code(t, s, ctx, tax.CodeInput{Code: "GST", Name: "GST", Rate: dec.I(17)})
	wht := code(t, s, ctx, tax.CodeInput{Code: "WHT", Name: "Withholding", Kind: tax.KindWithholding, Rate: dec.I(10)})
	g, err := s.CreateGroup(ctx, tax.GroupInput{Code: "STD", Name: "Standard", CodeIDs: []uuid.UUID{gst.ID}})
	if err != nil {
		t.Fatal(err)
	}
	c := f.Customer("Customer", dec.Zero, 0)

	// A sale of 1,000 + 170 output tax, the customer withholding 10% of the gross: posted with the
	// tax lines PostingLines gives (Cr Sales Tax Payable 170, Dr WHT Receivable 117).
	var saleID, journalID uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		rz, err := tax.NewResolver(ctx, tx, f.CompanyID, tax.Sales, testkit.Day(3))
		if err != nil {
			return err
		}
		r, err := rz.Line(ctx, tax.LineRef{PartyID: c, GroupID: &g.ID})
		if err != nil {
			return err
		}
		w, err := rz.Withholding(ctx, c, &wht.ID)
		if err != nil {
			return err
		}
		res := tax.Calc([]tax.LineInput{r.Input(dec.I(1000), false)}, rz.Mode(false, w))
		saleID = ids.New()
		lineID := ids.New()
		entries := res.Entries(tax.DirectionOutput, []uuid.UUID{lineID})
		lines := append(tax.PostingLines(entries),
			acct.Dr(acct.RoleCash, res.Payable),
			acct.Cr(acct.RoleSales, res.Net))
		if journalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(3), SourceType: "test.sale", SourceID: saleID, Memo: "sale", Lines: lines}); err != nil {
			return err
		}
		if err := tax.Record(ctx, tx, tax.Doc{CompanyID: f.CompanyID, Date: testkit.Day(3), SourceType: "test.sale", SourceID: saleID, DocNo: "S-1", PartyID: c, JournalID: journalID}, entries); err != nil {
			return err
		}
		// A return of 3 of 10 reverses 30% of every entry.
		back, err := tax.JournalEntries(ctx, tx, journalID)
		if err != nil {
			return err
		}
		rev := tax.Reversal(back, dec.Zero, dec.I(3), dec.I(10), nil)
		retLines := append(tax.PostingLines(rev), acct.Cr(acct.RoleCash, dec.S("315.9")), acct.Dr(acct.RoleSales, dec.I(300)))
		retJournal, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(4), SourceType: "test.return", SourceID: ids.New(), Memo: "return", Lines: retLines})
		if err != nil {
			return err
		}
		return tax.Record(ctx, tx, tax.Doc{CompanyID: f.CompanyID, Date: testkit.Day(4), SourceType: "test.return", SourceID: ids.New(), DocNo: "R-1", PartyID: c, JournalID: retJournal}, rev)
	})
	f.AssertInvariants()
	testkit.Eq(t, "sales tax payable", f.AccountBalance("2300"), "-119")
	testkit.Eq(t, "withholding receivable", f.AccountBalance("1460"), "81.9")

	l, err := s.Register(ctx, tax.RegisterFilter{SourceID: saleID})
	if err != nil || len(l.Items) != 2 {
		t.Fatalf("register: %v %+v", err, l)
	}
	for _, e := range l.Items {
		if e.DocNo != "S-1" || e.PartyID != c || e.JournalID != journalID || e.Direction != tax.DirectionOutput {
			t.Errorf("entry = %+v", e)
		}
	}
	all, err := s.Register(ctx, tax.RegisterFilter{Direction: tax.DirectionOutput, Kind: tax.KindTax})
	if err != nil || len(all.Items) != 2 || !all.Items[0].Amount.IsNegative() {
		t.Fatalf("output tax entries, newest first: %v %+v", err, all.Items)
	}
	sum, err := s.Summarise(ctx, testkit.Day(1), testkit.Day(31))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "output", sum.Output, "119")
	testkit.Eq(t, "net payable", sum.Payable, "119")
	// The register cannot be changed, not even by the owner role.
	if _, err := f.Owner.Exec(context.Background(), `UPDATE acct.tax_entries SET amount = 0 WHERE source_id = $1`, saleID); err == nil {
		t.Error("tax entries could be updated")
	}
	if _, err := f.Owner.Exec(context.Background(), `DELETE FROM acct.tax_entries WHERE source_id = $1`, saleID); err == nil {
		t.Error("tax entries could be deleted")
	}
}

func TestHTTP(t *testing.T) {
	t.Parallel()
	f, s := seeded(t)
	call := func(ctx context.Context, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	rec, out := call(f.Ctx, http.MethodPost, "/codes", `{"code":"GST","name":"GST","rate":"17","effective_from":"2027-01-01"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create code: %d %s", rec.Code, rec.Body.String())
	}
	codeID, _ := out["id"].(string)
	rec, _ = call(f.Ctx, http.MethodPost, "/codes", `{"code":"GST","name":"GST again","rate":"17"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("duplicate code: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(f.Ctx, http.MethodPost, "/groups", `{"code":"STD","name":"Standard","tax_code_ids":["`+codeID+`"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create group: %d %s", rec.Code, rec.Body.String())
	}
	groupID, _ := out["id"].(string)
	item := f.Item(inventory.ItemInput{Name: "Lamp", Uom: "pcs"})
	rec, out = call(f.Ctx, http.MethodPost, "/calc", `{"side":"purchase","doc_date":"2027-01-05","prices_include_tax":true,
		"lines":[{"item_id":"`+item.ID.String()+`","tax_group_id":"`+groupID+`","amount":"117"}]}`)
	if rec.Code != http.StatusOK || out["tax"] != "17" || out["net"] != "100" {
		t.Fatalf("calc: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = call(f.Ctx, http.MethodGet, "/codes?limit=1", "")
	if rec.Code != http.StatusOK {
		t.Errorf("list codes: %d %s", rec.Code, rec.Body.String())
	}

	// A clerk who can only buy may calculate but not change tax codes or read the register.
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"purchase.quick_purchase.create": true}})
	rec, _ = call(clerk, http.MethodPost, "/calc", `{"side":"purchase","lines":[{"item_id":"`+item.ID.String()+`","amount":"100"}]}`)
	if rec.Code != http.StatusOK {
		t.Errorf("clerk calc: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/codes", `{"code":"X","name":"X","rate":"1"}`},
		{http.MethodGet, "/register", ""},
		{http.MethodPut, "/settings", `{"rounding":"document","decimals":2,"version":0}`},
	} {
		if rec, _ := call(clerk, c.method, c.path, c.body); rec.Code != http.StatusForbidden {
			t.Errorf("clerk %s %s: %d, want 403", c.method, c.path, rec.Code)
		}
	}
	// An accountant with reports.acct.view reads the register and the summary.
	accountant := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"reports.acct.view": true}})
	if rec, _ := call(accountant, http.MethodGet, "/summary?from=2027-01-01&to=2027-01-31", ""); rec.Code != http.StatusOK {
		t.Errorf("summary: %d %s", rec.Code, rec.Body.String())
	}
	// Settings round trip with the version.
	rec, out = call(f.Ctx, http.MethodPut, "/settings", `{"rounding":"document","decimals":2,"version":0}`)
	if rec.Code != http.StatusOK || out["rounding"] != "document" {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := call(f.Ctx, http.MethodPut, "/settings", `{"rounding":"line","decimals":2,"version":0}`); rec.Code != http.StatusConflict {
		t.Errorf("stale settings: %d %s", rec.Code, rec.Body.String())
	}
	// Assignments by target.
	v := f.Vendor("Vendor")
	rec, _ = call(f.Ctx, http.MethodPut, "/assignments/party/"+v.String(), `{"purchase_group_id":"`+groupID+`","exempt":false,"version":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("assignment: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := call(f.Ctx, http.MethodGet, "/assignments/party/"+v.String(), ""); rec.Code != http.StatusOK {
		t.Errorf("get assignment: %d %s", rec.Code, rec.Body.String())
	}
}
