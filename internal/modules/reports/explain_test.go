package reports

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// recorder is a pgx tracer that keeps the report queries a service call runs, with their arguments
// and timings, so the test can EXPLAIN exactly those statements.
type recorder struct {
	mu      sync.Mutex
	queries []traced
}

type traced struct {
	sql  string
	args []any
	took time.Duration
}

type startKey struct{}

func (r *recorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, startKey{}, traced{sql: d.SQL, args: d.Args, took: time.Duration(time.Now().UnixNano())})
}

func (r *recorder) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	q, ok := ctx.Value(startKey{}).(traced)
	s := strings.TrimSpace(q.sql)
	if !ok || d.Err != nil || strings.Contains(s, "set_config") || !(strings.HasPrefix(s, "SELECT") || strings.HasPrefix(s, "WITH")) {
		return
	}
	q.took = time.Duration(time.Now().UnixNano()) - q.took
	r.mu.Lock()
	r.queries = append(r.queries, q)
	r.mu.Unlock()
}

func (r *recorder) take() []traced {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := r.queries
	r.queries = nil
	return q
}

// TestExplainPlans seeds a company with more than 5,000 stock moves and 1,000 invoices through the
// real services, runs every report and records EXPLAIN (ANALYZE, BUFFERS) of each statement it ran.
// It is slow, so it runs only with ERP_EXPLAIN=1; ERP_EXPLAIN_OUT names the file for the plans.
func TestExplainPlans(t *testing.T) {
	if os.Getenv("ERP_EXPLAIN") == "" {
		t.Skip("set ERP_EXPLAIN=1 to seed a large company and record the report query plans")
	}
	f := testkit.StandardCompany(t)
	start := time.Now()
	const nItems, nLotItems, nBills, linesPerBill, nSales = 200, 10, 50, 40, 1100

	items := make([]inventory.Item, nItems)
	for i := range items {
		items[i] = f.Item(inventory.ItemInput{Name: fmt.Sprintf("Item %03d", i), Uom: "pcs", SalePrice: dec.I(int64(200 + i)),
			ReorderLevel: pd(fmt.Sprint(900 + i%200))})
	}
	lotItems := make([]inventory.Item, nLotItems)
	for i := range lotItems {
		lotItems[i] = f.Item(inventory.ItemInput{Name: fmt.Sprintf("Fresh %02d", i), Uom: "pcs", Lots: true, Expiry: true})
	}
	vendors := []uuid.UUID{f.Vendor("V1"), f.Vendor("V2"), f.Vendor("V3"), f.Vendor("V4"), f.Vendor("V5")}
	customers := make([]uuid.UUID, 20)
	for i := range customers {
		customers[i] = f.Customer(fmt.Sprintf("Customer %02d", i), dec.I(10000000), 30)
	}
	pay := &purchase.PaymentInput{Method: "bank"}
	ps := &purchase.Service{Pool: f.Pool}
	for b := 0; b < nBills; b++ {
		lines := make([]purchase.QuickPurchaseLine, linesPerBill)
		for l := range lines {
			it := items[(b*linesPerBill+l)%nItems]
			lines[l] = purchase.QuickPurchaseLine{ItemID: it.ID, Qty: dec.I(100), UnitPrice: dec.I(int64(100 + b%7 + l%5))}
		}
		var p *purchase.PaymentInput
		if b%3 == 0 {
			p = pay
		}
		if _, err := ps.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{CompanyID: f.CompanyID, VendorID: vendors[b%len(vendors)],
			WarehouseID: f.WarehouseID, Date: testkit.Day(1 + b/5), Lines: lines, Payment: p}); err != nil {
			t.Fatal(err)
		}
	}
	for i, it := range lotItems {
		exp := testkit.Day(30 + i*20)
		if _, err := ps.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{CompanyID: f.CompanyID, VendorID: vendors[i%5], WarehouseID: f.WarehouseID,
			Date: testkit.Day(2), Payment: pay, Lines: []purchase.QuickPurchaseLine{{ItemID: it.ID, Qty: dec.I(50), UnitPrice: dec.I(80), LotNo: fmt.Sprintf("L-%02d", i), ExpiryDate: &exp}}}); err != nil {
			t.Fatal(err)
		}
	}
	kit := f.Item(inventory.ItemInput{Name: "Kit", ItemType: "kit", SalePrice: dec.I(5000)})
	mf := &mfg.Service{Pool: f.Pool}
	must(mf.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: kit.ID,
		Lines: []mfg.BomLineInput{{ItemID: items[0].ID, Qty: dec.I(1)}, {ItemID: items[1].ID, Qty: dec.I(2)}}}))
	for i := 0; i < 10; i++ {
		must(mf.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(11 + i), ItemID: kit.ID, Qty: dec.I(5)}))
	}
	ss := &sales.Service{Pool: f.Pool}
	for n := 0; n < nSales; n++ {
		lines := make([]sales.SaleLine, 3)
		total := dec.Zero
		for l := range lines {
			it := items[(n*7+l*13)%nItems]
			qty := dec.I(int64(1 + (n+l)%3))
			price := dec.I(int64(200 + (n*7+l*13)%nItems))
			lines[l] = sales.SaleLine{ItemID: it.ID, Qty: qty, UnitPrice: &price}
			total = total.Add(qty.Mul(price))
		}
		in := sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(11 + n%90), Lines: lines}
		if n%4 == 0 {
			in.Kind, in.CustomerID = "invoice", customers[n%len(customers)]
		} else {
			in.Kind, in.Payments = "pos", []sales.Tender{{Method: []string{"cash", "card", "bank"}[n%3], Amount: total}}
		}
		if _, err := ss.CreateSale(f.Ctx, in); err != nil {
			t.Fatalf("sale %d: %v", n, err)
		}
	}
	var moves, invoices int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.stock_moves WHERE company_id = $1`, f.CompanyID).Scan(&moves); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM sales.invoices WHERE company_id = $1`, f.CompanyID).Scan(&invoices)
	})
	if moves < 5000 || invoices < 1000 {
		t.Fatalf("seeded %d moves, %d invoices", moves, invoices)
	}
	seeded := time.Since(start)
	if _, err := f.Owner.Exec(context.Background(), `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	rec := &recorder{}
	cfg := f.Pool.Config()
	cfg.ConnConfig.Tracer = rec
	tracedPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()
	s := &Service{Pool: tracedPool}
	ctx := f.Ctx
	q1 := Range{From: testkit.Day(1), To: testkit.Day(90)}
	feb := Range{From: testkit.Day(32), To: testkit.Day(59)}
	pg := PageReq{Limit: 100}
	reports := []struct {
		name string
		run  func() error
	}{
		{"Owner dashboard (Jan–Mar)", func() error { _, err := s.Dashboard(ctx, f.CompanyID, q1); return err }},
		{"Item Story (busy item)", func() error {
			_, err := s.ItemStory(ctx, StoryFilter{CompanyID: f.CompanyID, ItemID: items[0].ID})
			return err
		}},
		{"Stock on hand (first page)", func() error { _, err := s.StockOnHand(ctx, StockFilter{CompanyID: f.CompanyID}, pg); return err }},
		{"Stock valuation as of day 40", func() error {
			_, err := s.StockValuation(ctx, ValuationFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(40)}, pg)
			return err
		}},
		{"Stock movement (February)", func() error {
			_, err := s.StockMovement(ctx, MovementFilter{CompanyID: f.CompanyID, Range: feb}, pg)
			return err
		}},
		{"Expiry (365 days)", func() error {
			_, err := s.Expiry(ctx, ExpiryFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(20), Days: 365, IncludeExpired: true}, pg)
			return err
		}},
		{"Slow / dead stock", func() error {
			_, err := s.SlowStock(ctx, SlowFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(100)}, pg)
			return err
		}},
		{"Reorder suggestions", func() error { _, err := s.Reorder(ctx, ReorderFilter{CompanyID: f.CompanyID}, pg); return err }},
		{"Sales by item (Jan–Mar)", func() error {
			_, err := s.SalesBy(ctx, DimItem, SalesFilter{CompanyID: f.CompanyID, Range: q1}, pg)
			return err
		}},
		{"Sales by customer", func() error {
			_, err := s.SalesBy(ctx, DimCustomer, SalesFilter{CompanyID: f.CompanyID, Range: q1}, pg)
			return err
		}},
		{"Sales by day", func() error {
			_, err := s.SalesBy(ctx, DimDay, SalesFilter{CompanyID: f.CompanyID, Range: q1}, pg)
			return err
		}},
		{"Sales by payment method", func() error {
			_, err := s.SalesBy(ctx, DimPaymentMethod, SalesFilter{CompanyID: f.CompanyID, Range: q1}, pg)
			return err
		}},
		{"Sales heatmap", func() error {
			_, err := s.SalesHeatmap(ctx, SalesFilter{CompanyID: f.CompanyID, Range: q1})
			return err
		}},
		{"Purchases by vendor", func() error {
			_, err := s.PurchasesByVendor(ctx, PurchaseFilter{CompanyID: f.CompanyID, Range: q1}, pg)
			return err
		}},
		{"Purchases by item", func() error {
			_, err := s.PurchasesByItem(ctx, PurchaseFilter{CompanyID: f.CompanyID, Range: q1}, pg)
			return err
		}},
		{"Price history", func() error {
			_, err := s.PriceHistory(ctx, PriceFilter{CompanyID: f.CompanyID, ItemID: items[0].ID}, pg)
			return err
		}},
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Seeded %d stock moves, %d invoices, %d items in %s.\n\n", moves, invoices, nItems+nLotItems+1, seeded.Round(time.Second))
	for _, r := range reports {
		rec.take()
		t0 := time.Now()
		if err := r.run(); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		wall := time.Since(t0)
		qs := rec.take()
		fmt.Fprintf(&out, "### %s — %d statement(s), %s wall\n\n", r.name, len(qs), wall.Round(time.Millisecond))
		for i, q := range qs {
			var plan []string
			if err := tenancy.WithTx(ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+q.sql, q.args...)
				if err != nil {
					return err
				}
				plan, err = pgx.CollectRows(rows, pgx.RowTo[string])
				return err
			}); err != nil {
				t.Fatalf("%s explain %d: %v", r.name, i, err)
			}
			fmt.Fprintf(&out, "statement %d (%s client time)\n```\n%s\n```\n\n", i+1, q.took.Round(10*time.Microsecond), strings.Join(plan, "\n"))
		}
	}
	if path := os.Getenv("ERP_EXPLAIN_OUT"); path != "" {
		if err := os.WriteFile(path, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Log(out.String())
	}
}
