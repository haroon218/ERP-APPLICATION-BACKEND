package sales_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

var eq = testkit.Eq

func d(s string) dec.Decimal { return dec.S(s) }

func p(s string) *dec.Decimal { v := dec.S(s); return &v }

func cash(amount string) []sales.Tender { return []sales.Tender{{Method: "cash", Amount: d(amount)}} }

func svc(f *testkit.Fixture) *sales.Service { return &sales.Service{Pool: f.Pool} }

// sell posts a sale for the fixture's company and warehouse, fails the test on error and checks
// the invariants.
func sell(t *testing.T, f *testkit.Fixture, s *sales.Service, in sales.SaleInput) sales.SaleResult {
	t.Helper()
	in.CompanyID = f.CompanyID
	if in.WarehouseID == uuid.Nil {
		in.WarehouseID = f.WarehouseID
	}
	res, err := s.CreateSale(f.Ctx, in)
	if err != nil {
		t.Fatalf("sale: %v", err)
	}
	f.AssertInvariants()
	return res
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got nil", code)
	}
	if got := apperr.Code(err); got != code {
		t.Fatalf("expected error %q, got %q (%v)", code, got, err)
	}
}

// must returns v or panics: Go cannot pass a (value, error) call next to a *testing.T argument,
// and a panic still fails the test with the error and its stack.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func count(t *testing.T, f *testkit.Fixture, q string, args ...any) int {
	t.Helper()
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
	return n
}

func scalar(t *testing.T, f *testkit.Fixture, q string, args ...any) dec.Decimal {
	t.Helper()
	var v dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&v) })
	return v
}

func setCreditPolicy(f *testkit.Fixture, partyID uuid.UUID, policy string) {
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.customer_profiles SET credit_policy = $2 WHERE party_id = $1`, partyID, policy)
		return err
	})
}

func errCode(err error) string { return apperr.Code(err) }
