package parties_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/parties"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %s, got nil", what, code)
	}
	if got := apperr.Code(err); got != code {
		t.Fatalf("%s: expected error %s, got %q (%v)", what, code, got, err)
	}
}

func names(ps []parties.Party) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Name
	}
	return strings.Join(out, ",")
}

func boolp(b bool) *bool { return &b }

func TestPartyCRUDSearchAndLocking(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &parties.Service{Pool: f.Pool}
	city := "Lahore"
	ali, err := s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Ali Traders", Kind: "organisation", IsCustomer: true,
		Phone: "0300-1234567", Email: "ali@example.com",
		Customer:  &parties.CustomerProfile{CreditLimit: dec.I(50000), CreditDays: 30},
		Addresses: []parties.Address{{Label: "Shop", Line1: "12 Main Bazaar", City: &city, IsDefault: true}},
		Contacts:  []parties.Contact{{Name: "Ali Raza"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ali.Code, "CUS") || ali.Version != 1 {
		t.Fatalf("customer code %q version %d", ali.Code, ali.Version)
	}
	bilal, err := s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Bilal Supplies", IsVendor: true, Phone: "0321-7654321",
		Vendor: &parties.VendorProfile{CreditDays: 45, LeadTimeDays: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(bilal.Code, "VEN") {
		t.Fatalf("vendor code %q", bilal.Code)
	}
	chand, err := s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Code: "CH-1", Name: "Chand Wholesale", IsCustomer: true, IsVendor: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Code: "CH-1", Name: "Copy", IsCustomer: true})
	wantCode(t, "duplicate code", err, "duplicate")
	_, err = s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Nobody"})
	wantCode(t, "no role", err, "role_required")
	_, err = s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Bad mail", IsCustomer: true, Email: "not-an-email"})
	wantCode(t, "bad email", err, "bad_email")
	_, err = s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Neg", IsCustomer: true, Customer: &parties.CustomerProfile{CreditLimit: dec.I(-1)}})
	wantCode(t, "negative credit", err, "bad_credit")

	got, err := s.Get(f.Ctx, ali.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Customer == nil || len(got.Addresses) != 1 || len(got.Contacts) != 1 || got.Customer.CreditDays != 30 {
		t.Fatalf("customer = %+v", got)
	}
	testkit.Eq(t, "credit limit", got.Customer.CreditLimit, "50000")
	if b, _ := s.Get(f.Ctx, bilal.ID); b.Vendor == nil || b.Vendor.LeadTimeDays != 3 || b.Customer != nil {
		t.Fatalf("vendor = %+v", b)
	}

	// Search by phone digits, by name, by code prefix; filter by role.
	list := func(fl parties.Filter) string {
		t.Helper()
		fl.CompanyID = f.CompanyID
		p, err := s.List(f.Ctx, fl)
		if err != nil {
			t.Fatal(err)
		}
		return names(p.Items)
	}
	if n := list(parties.Filter{Query: "1234567"}); n != "Ali Traders" {
		t.Fatalf("search by phone = %s", n)
	}
	if n := list(parties.Filter{Query: "bilal"}); n != "Bilal Supplies" {
		t.Fatalf("search by name = %s", n)
	}
	if n := list(parties.Filter{Query: "CH-"}); n != "Chand Wholesale" {
		t.Fatalf("search by code = %s", n)
	}
	if n := list(parties.Filter{IsVendor: boolp(true)}); n != "Bilal Supplies,Chand Wholesale" {
		t.Fatalf("vendors = %s", n)
	}
	if n := list(parties.Filter{IsCustomer: boolp(true)}); n != "Ali Traders,Chand Wholesale" {
		t.Fatalf("customers = %s", n)
	}
	// Keyset pages of 2.
	p1, err := s.List(f.Ctx, parties.Filter{CompanyID: f.CompanyID, Limit: 2})
	if err != nil || len(p1.Items) != 2 || p1.NextCursor == "" {
		t.Fatalf("page 1: %v %s %q", err, names(p1.Items), p1.NextCursor)
	}
	p2, err := s.List(f.Ctx, parties.Filter{CompanyID: f.CompanyID, Limit: 2, Cursor: p1.NextCursor})
	if err != nil || names(p2.Items) != "Chand Wholesale" || p2.NextCursor != "" {
		t.Fatalf("page 2: %v %s %q", err, names(p2.Items), p2.NextCursor)
	}
	_, err = s.List(f.Ctx, parties.Filter{CompanyID: f.CompanyID, Cursor: "%%%"})
	wantCode(t, "bad cursor", err, "invalid_cursor")

	// Optimistic locking.
	newName := "Ali Traders & Sons"
	upd, err := s.Update(f.Ctx, ali.ID, parties.Patch{Version: ali.Version, Name: &newName,
		Customer: &parties.CustomerProfile{CreditLimit: dec.I(75000), CreditDays: 45}})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Name != newName || upd.Version != ali.Version+1 || upd.Customer == nil || upd.Customer.CreditDays != 45 {
		t.Fatalf("updated = %+v", upd)
	}
	testkit.Eq(t, "new credit limit", upd.Customer.CreditLimit, "75000")
	stale := "Someone else's edit"
	_, err = s.Update(f.Ctx, ali.ID, parties.Patch{Version: ali.Version, Name: &stale})
	wantCode(t, "stale update", err, "version_conflict")

	// Addresses and contacts.
	addr, err := s.AddAddress(f.Ctx, ali.ID, parties.Address{Label: "Warehouse", Line1: "Plot 7, Industrial Area"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AddAddress(f.Ctx, ali.ID, parties.Address{Label: "Empty"})
	wantCode(t, "address without line 1", err, "address_required")
	if err := s.RemoveAddress(f.Ctx, ali.ID, addr.ID); err != nil {
		t.Fatal(err)
	}
	c, err := s.AddContact(f.Ctx, ali.ID, parties.Contact{Name: "Accounts desk"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveContact(f.Ctx, ali.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(f.Ctx, ali.ID); len(got.Addresses) != 1 || len(got.Contacts) != 1 {
		t.Fatalf("after removals: %d addresses %d contacts", len(got.Addresses), len(got.Contacts))
	}

	// Soft delete: stale version refused; a party without ledger rows can be deleted and restored.
	b, _ := s.Get(f.Ctx, bilal.ID)
	wantCode(t, "stale delete", s.Delete(f.Ctx, bilal.ID, b.Version-1), "version_conflict")
	if err := s.Delete(f.Ctx, bilal.ID, b.Version); err != nil {
		t.Fatal(err)
	}
	if n := list(parties.Filter{}); n != "Ali Traders & Sons,Chand Wholesale" {
		t.Fatalf("after delete = %s", n)
	}
	if n := list(parties.Filter{Deleted: true}); n != "Bilal Supplies" {
		t.Fatalf("deleted = %s", n)
	}
	if err := s.Restore(f.Ctx, bilal.ID); err != nil {
		t.Fatal(err)
	}
	if n := list(parties.Filter{}); n != "Ali Traders & Sons,Bilal Supplies,Chand Wholesale" {
		t.Fatalf("after restore = %s", n)
	}

	// A party with ledger rows cannot be deleted and cannot stop being a customer.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: f.CompanyID, PartyID: ali.ID, Side: acct.SideAR, Date: testkit.Day(2),
			SourceType: "test", SourceID: uuid.New(), DocNo: "INV-1", Debit: dec.I(1000), JournalID: uuid.New()})
	})
	cur, _ := s.Get(f.Ctx, ali.ID)
	wantCode(t, "delete with ledger", s.Delete(f.Ctx, ali.ID, cur.Version), "has_ledger")
	_, err = s.Update(f.Ctx, ali.ID, parties.Patch{Version: cur.Version, IsCustomer: boolp(false), IsVendor: boolp(true)})
	wantCode(t, "stop being a customer with ledger", err, "has_ledger")
	// Becoming a vendor as well is fine.
	both, err := s.Update(f.Ctx, ali.ID, parties.Patch{Version: cur.Version, IsVendor: boolp(true)})
	if err != nil {
		t.Fatal(err)
	}
	if !both.IsCustomer || !both.IsVendor || both.Vendor == nil {
		t.Fatalf("customer and vendor = %+v", both)
	}
	_ = chand

	var audits int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity_id = $1`, bilal.ID).Scan(&audits)
	})
	if audits < 3 {
		t.Fatalf("audit rows for the vendor = %d, want create, delete and restore", audits)
	}
}

func TestCustomerGroupsAndPaymentTerms(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &parties.Service{Pool: f.Pool}
	g, err := s.SaveCustomerGroup(f.Ctx, parties.CustomerGroup{CompanyID: f.CompanyID, Code: "WHOLESALE", Name: "Wholesale"})
	if err != nil {
		t.Fatal(err)
	}
	term, err := s.SavePaymentTerm(f.Ctx, parties.PaymentTerm{CompanyID: f.CompanyID, Code: "NET30", Name: "30 days", DueDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SavePaymentTerm(f.Ctx, parties.PaymentTerm{CompanyID: f.CompanyID, Code: "BAD", Name: "Bad", DueDays: -1})
	wantCode(t, "negative due days", err, "bad_days")
	p, err := s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Dawood Mart", IsCustomer: true,
		Customer: &parties.CustomerProfile{CustomerGroupID: &g.ID, PaymentTermID: &term.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(f.Ctx, parties.Input{CompanyID: f.CompanyID, Name: "Other Shop", IsCustomer: true}); err != nil {
		t.Fatal(err)
	}
	page, err := s.List(f.Ctx, parties.Filter{CompanyID: f.CompanyID, GroupID: g.ID})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != p.ID {
		t.Fatalf("group filter: %v %s", err, names(page.Items))
	}
	wantCode(t, "delete group in use", s.DeleteCustomerGroup(f.Ctx, g.ID), "in_use")
	groups, _ := s.ListCustomerGroups(f.Ctx, f.CompanyID)
	terms, _ := s.ListPaymentTerms(f.Ctx, f.CompanyID)
	if len(groups) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	found := false
	for _, x := range terms {
		found = found || x.Code == "NET30"
	}
	if !found {
		t.Fatalf("terms = %+v", terms)
	}
}

func TestPartyCSVImport(t *testing.T) {
	f := testkit.StandardCompany(t)
	inv := &inventory.Service{Pool: f.Pool}
	csv := "name,code,type,phone,email,credit_limit,credit_days\n" +
		"Eman Store,EM-1,customer,0300-1111111,eman@example.com,20000,15\n" +
		"Faisal Mills,,supplier,0321-2222222,,,\n" +
		",X-1,customer,,,,\n" + // no name
		"Ghani,G-1,alien,,,,\n" + // bad type
		"Hamid,H-1,both,,not-mail,,\n" + // bad email
		"Iqbal,I-1,customer,,,-5,\n" + // negative credit
		"Javed,EM-1,customer,,,,\n" // code twice in the file
	job, err := inv.UploadImport(f.Ctx, f.CompanyID, "parties", "parties.csv", []byte(csv))
	if err != nil {
		t.Fatal(err)
	}
	if job.TotalRows != 7 || job.OkRows != 2 || job.ErrorRows != 5 {
		t.Fatalf("job = %+v", job)
	}
	done, err := inv.CommitImport(f.Ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.OkRows != 2 || done.Status != "committed" {
		t.Fatalf("committed = %+v", done)
	}
	s := &parties.Service{Pool: f.Pool}
	page, err := s.List(f.Ctx, parties.Filter{CompanyID: f.CompanyID})
	if err != nil {
		t.Fatal(err)
	}
	if names(page.Items) != "Eman Store,Faisal Mills" {
		t.Fatalf("imported = %s", names(page.Items))
	}
	eman, _ := s.Get(f.Ctx, page.Items[0].ID)
	if eman.Customer == nil || eman.Customer.CreditDays != 15 {
		t.Fatalf("Eman = %+v", eman)
	}
	testkit.Eq(t, "imported credit limit", eman.Customer.CreditLimit, "20000")
	if fm := page.Items[1]; !fm.IsVendor || fm.IsCustomer {
		t.Fatalf("supplier imported as %+v", fm)
	}
}
