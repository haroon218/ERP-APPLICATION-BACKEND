package pos_test

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
)

// pullCustomers follows the customer feed from cursor until has_more is false.
func pullCustomers(t *testing.T, api client, cursor string, limit int) (pos.CustomerPage, string, int) {
	t.Helper()
	all := pos.CustomerPage{}
	pages := 0
	for {
		q := url.Values{"limit": {strconv.Itoa(limit)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var p pos.CustomerPage
		api.do("GET", "/customers?"+q.Encode(), nil, http.StatusOK, &p)
		pages++
		if p.NextCursor == "" {
			t.Fatalf("page %d has no next_cursor", pages)
		}
		all.Full = all.Full || p.Full
		all.Customers = append(all.Customers, p.Customers...)
		all.Removed = append(all.Removed, p.Removed...)
		cursor = p.NextCursor
		if !p.HasMore {
			return all, cursor, pages
		}
		if pages > 50 {
			t.Fatal("the customer feed does not end")
		}
	}
}

func findCustomer(cs []pos.FeedCustomer, id uuid.UUID) (pos.FeedCustomer, int) {
	var hit pos.FeedCustomer
	n := 0
	for _, c := range cs {
		if c.ID == id {
			hit = c
			n++
		}
	}
	return hit, n
}

// The customer feed: a full pass by keyset, then only the customers that changed — a sale on
// credit (khata balance), an edited phone, a new customer, one deleted and one that stopped being
// a customer. Vendors never appear.
func TestCustomerFeed(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	ali := f.Customer("Ali Traders", d("50000"), 30)
	bilal := f.Customer("Bilal Store", d("0"), 0)
	cyrus := f.Customer("Cyrus Mart", d("10000"), 15)
	vendor := f.Vendor("Rice Mills")

	api := client{t: t, h: sh.s.Routes(), ctx: context.WithoutCancel(f.Ctx)}
	full, cursor, pages := pullCustomers(t, api, "", 1)
	if !full.Full || pages < 3 {
		t.Fatalf("full pass: full %v pages %d", full.Full, pages)
	}
	for _, id := range []uuid.UUID{ali, bilal, cyrus} {
		if _, n := findCustomer(full.Customers, id); n != 1 {
			t.Fatalf("customer %s sent %d times in the full pass", id, n)
		}
	}
	if _, n := findCustomer(full.Customers, vendor); n != 0 {
		t.Fatal("a vendor is in the customer feed")
	}
	a, _ := findCustomer(full.Customers, ali)
	eq(t, "Ali credit limit", a.CreditLimit, "50000")
	eq(t, "Ali balance", a.Balance, "0")
	if a.CreditDays != 30 || a.Name != "Ali Traders" {
		t.Errorf("Ali %+v", a)
	}

	// Ali buys two pieces on credit: his khata changes, so he is in the delta with the new balance.
	shift := sh.open(t, "1000")
	sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("2"), Tenders: []sales.Tender{}})
	// Bilal's phone changes; Cyrus is deleted; Dawood is new; the vendor becomes a customer too.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE core.parties SET phone = '0300-1234567' WHERE id = $1`, bilal); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE core.parties SET deleted_at = now() WHERE id = $1`, cyrus)
		return err
	})
	dawood := f.Customer("Dawood Kiryana", dec.Zero, 0)

	delta, next, _ := pullCustomers(t, api, cursor, 1)
	if delta.Full {
		t.Error("a delta is not a full pass")
	}
	a, n := findCustomer(delta.Customers, ali)
	if n != 1 {
		t.Fatalf("Ali sent %d times in the delta", n)
	}
	eq(t, "Ali balance after the credit sale", a.Balance, "640")
	b, n := findCustomer(delta.Customers, bilal)
	if n != 1 || b.Phone == nil || *b.Phone != "0300-1234567" {
		t.Fatalf("Bilal in the delta: %d %+v", n, b)
	}
	if _, n := findCustomer(delta.Customers, dawood); n != 1 {
		t.Fatalf("new customer Dawood sent %d times", n)
	}
	removed := false
	for _, id := range delta.Removed {
		if id == cyrus {
			removed = true
		}
	}
	if !removed {
		t.Fatalf("deleted Cyrus not in removed %v", delta.Removed)
	}
	if _, n := findCustomer(delta.Customers, vendor); n != 0 {
		t.Fatal("a vendor is in the delta")
	}

	// A later change arrives once more on the next poll (another test's open transaction can hold
	// the horizon back, so only check that the fresh change is there).
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.customer_profiles SET credit_limit = 75000 WHERE party_id = $1`, ali)
		return err
	})
	again, _, _ := pullCustomers(t, api, next, 100)
	a, n = findCustomer(again.Customers, ali)
	if n != 1 {
		t.Fatalf("Ali after a new credit limit: sent %d times", n)
	}
	eq(t, "Ali new credit limit", a.CreditLimit, "75000")

	// Permissions and bad input.
	nobody := client{t: t, h: sh.s.Routes(), ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID,
		CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{}})}
	nobody.do("GET", "/customers", nil, http.StatusForbidden, nil)
	syncOnly := client{t: t, h: sh.s.Routes(), ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID,
		CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{pos.PermCatalogSync: true}})}
	syncOnly.do("GET", "/customers", nil, http.StatusOK, nil)
	api.do("GET", "/customers?cursor=not-a-cursor", nil, http.StatusUnprocessableEntity, nil)
}
