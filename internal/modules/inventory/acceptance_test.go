package inventory_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/testkit"
)

// M3 acceptance (docs/22): 100 concurrent issues of one item never oversell and never deadlock.
// Each of 100 goroutines issues one piece of each of two items in one document, half of them with the
// lines in the opposite order. Posting locks balances in item order, so no two transactions wait on
// each other in a cycle: exactly 50 documents post, 50 are refused for stock, none fail otherwise
// (a deadlock would surface as SQLSTATE 40P01).
func TestHundredConcurrentIssuesNeverOversellOrDeadlock(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	a := newItem(t, f, inventory.ItemInput{Name: "Hot item A"})
	b := newItem(t, f, inventory.ItemInput{Name: "Hot item B"})
	if _, err := post(f, in(a.ID, "50", "5000"), in(b.ID, "50", "2500")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, short := 0, 0
	start := make(chan struct{})
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			lines := []inventory.Move{out(a.ID, "1"), out(b.ID, "1")}
			if i%2 == 1 {
				lines[0], lines[1] = lines[1], lines[0]
			}
			_, err := post(f, lines...)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case apperr.Code(err) == "insufficient_stock":
				short++
			default:
				t.Errorf("issue %d: unexpected error: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if ok != 50 || short != 50 {
		t.Errorf("ok = %d, short = %d, want 50 and 50", ok, short)
	}
	testkit.Eq(t, "qty A", f.StockQty(a.ID), "0")
	testkit.Eq(t, "qty B", f.StockQty(b.ID), "0")
	testkit.Eq(t, "value A", f.StockValue(a.ID), "0")
	testkit.Eq(t, "value B", f.StockValue(b.ID), "0")
	f.AssertInvariants()
}

// M2 acceptance (docs/22): an import of 5,000 items reports its row errors and leaves no partial
// rows. Seven bad rows are spread through the file; the other 4,993 are imported whole (item and
// barcode), the bad ones leave nothing behind, and the job can be committed only once.
func TestImportFiveThousandItems(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	f.Item(inventory.ItemInput{Code: "TAKEN", Name: "Existing", Barcode: "9990000000001"})

	const n = 5000
	bad := map[int]string{ // data row number → column that is wrong
		17:   "name",          // no name
		512:  "unit",          // unknown unit
		1024: "cost_price",    // not a number
		2048: "code",          // code already used by an existing item
		3001: "barcode",       // barcode already used by an existing item
		4000: "code",          // same code as row 3999
		4999: "reorder_level", // not a number
	}
	var b strings.Builder
	b.WriteString("name,code,barcode,unit,cost_price,sale_price,category,reorder_level\n")
	for row := 1; row <= n; row++ {
		name, code, barcode, unit, cost, level := fmt.Sprintf("Item %d", row), fmt.Sprintf("IMP-%05d", row), fmt.Sprintf("88%011d", row), "pcs", "10.50", "5"
		switch row {
		case 17:
			name = ""
		case 512:
			unit = "crate-of-nothing"
		case 1024:
			cost = "ten"
		case 2048:
			code = "TAKEN"
		case 3001:
			barcode = "9990000000001"
		case 4000:
			code = fmt.Sprintf("IMP-%05d", 3999)
		case 4999:
			level = "x"
		}
		cat := []string{"Grocery", "Drinks", "Household"}[row%3]
		fmt.Fprintf(&b, "%s,%s,%s,%s,%s,15,%s,%s\n", name, code, barcode, unit, cost, cat, level)
	}

	t0 := time.Now()
	job, err := s.UploadImport(f.Ctx, f.CompanyID, "items", "five-thousand.csv", []byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("upload + validate of %d rows: %s", n, time.Since(t0).Round(time.Millisecond))
	if job.TotalRows != n || job.ErrorRows != len(bad) || job.OkRows != n-len(bad) {
		t.Fatalf("job: total %d ok %d errors %d", job.TotalRows, job.OkRows, job.ErrorRows)
	}
	for _, e := range job.Errors {
		if col, want := bad[e.Row]; !want || (e.Field != "" && e.Field != col) {
			t.Errorf("unexpected error %+v", e)
		}
	}

	t0 = time.Now()
	done, err := s.CommitImport(f.Ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("commit of %d rows: %s", n, time.Since(t0).Round(time.Millisecond))
	if done.Status != "committed" || done.OkRows != n-len(bad) || done.ErrorRows != len(bad) {
		t.Fatalf("committed job: ok %d errors %d status %s", done.OkRows, done.ErrorRows, done.Status)
	}
	_, err = s.CommitImport(f.Ctx, job.ID)
	wantCode(t, "commit twice", err, "already_committed")

	// Every good row is one item with its barcode; no bad row left an item, a barcode or a category behind.
	var items, barcodes, badItems int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM inventory.items WHERE company_id = $1 AND code LIKE 'IMP-%'),
			       (SELECT count(*) FROM inventory.item_barcodes bc JOIN inventory.items i ON i.id = bc.item_id
			        WHERE i.company_id = $1 AND i.code LIKE 'IMP-%' AND bc.barcode LIKE '88%'),
			       (SELECT count(*) FROM inventory.items WHERE company_id = $1 AND (code = ANY($2) OR name = ANY($3)))`,
			f.CompanyID, []string{"IMP-00017", "IMP-00512", "IMP-01024", "IMP-03001", "IMP-04999"}, []string{"Item 2048", "Item 4000"}).
			Scan(&items, &barcodes, &badItems)
	})
	if items != n-len(bad) || barcodes != n-len(bad) || badItems != 0 {
		t.Errorf("items %d, barcodes %d, items from bad rows %d; want %d, %d, 0", items, barcodes, badItems, n-len(bad), n-len(bad))
	}
	hit, err := s.Lookup(f.Ctx, f.CompanyID, fmt.Sprintf("88%011d", 4321))
	if err != nil || hit.Item.Code != "IMP-04321" {
		t.Fatalf("lookup of an imported barcode: %v %+v", err, hit.Item.Code)
	}
	testkit.Eq(t, "imported sale price", hit.Item.SalePrice, "15")
}
