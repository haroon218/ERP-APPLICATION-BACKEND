package reports

import (
	"context"
	"encoding/csv"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// The catalog of list reports: each can be read as JSON pages, exported as CSV (?format=csv) and
// scheduled. Every entry reads its filters from Params, so the HTTP handler, the CSV writer and the
// scheduler share one parser per report.

// listReport is one list report of the catalog.
type listReport struct {
	ID         string
	Title      string
	Permission string
	Header     []string
	// Path, when set, is the API path of the report's own page (reports owned by another module,
	// such as the acct statements). The Reports page opens it instead of /reports/run/{id}.
	Path string
	// HeaderFor, when set, names the columns from the parameters (columns that depend on a filter,
	// such as the age buckets of inventory.stock_aging).
	HeaderFor func(Params) []string
	// row is the Go type of the report's rows (the drill definitions name its JSON fields).
	row  reflect.Type
	json func(ctx context.Context, s *Service, p Params, pg PageReq) (any, error)
	csv  func(ctx context.Context, s *Service, p Params, pg PageReq) ([][]string, string, error)
}

func (r *listReport) header(p Params) []string {
	if r.HeaderFor != nil {
		return r.HeaderFor(p)
	}
	return r.Header
}

var catalog = map[string]*listReport{}

func register[T any](r listReport, page func(context.Context, *Service, Params, PageReq) (Page[T], error), cells func(T) []string) {
	r.row = reflect.TypeOf((*T)(nil)).Elem()
	r.json = func(ctx context.Context, s *Service, p Params, pg PageReq) (any, error) { return page(ctx, s, p, pg) }
	r.csv = func(ctx context.Context, s *Service, p Params, pg PageReq) ([][]string, string, error) {
		res, err := page(ctx, s, p, pg)
		if err != nil {
			return nil, "", err
		}
		recs := make([][]string, len(res.Items))
		for i, x := range res.Items {
			recs[i] = cells(x)
		}
		return recs, res.NextCursor, nil
	}
	catalog[r.ID] = &r
}

// ReportInfo describes a report of the catalog with its definition (doc 13 §1.3): the filters it
// reads, the other reports that group the same figures differently, where its rows drill to and
// the reconciliation checks it answers (engine_meta.go).
type ReportInfo struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Permission string   `json:"permission"`
	Columns    []string `json:"columns"`
	Path       string   `json:"path,omitempty"`
	Group      string   `json:"group"`
	Filters    []Filter `json:"filters"`
	// Groupings are the reports a "group by" choice switches to.
	Groupings []Grouping `json:"groupings,omitempty"`
	DrillDown *DrillDown `json:"drill_down,omitempty"`
	// Checks names the reconciliation checks the first page carries (Page.Checks).
	Checks []string `json:"checks,omitempty"`
}

// Catalog lists the list reports the caller may run, by id, with their definitions.
func Catalog(ctx context.Context) []ReportInfo {
	out := []ReportInfo{}
	for _, r := range catalog {
		if can(ctx, r.Permission) {
			out = append(out, r.info())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func lookup(id string) (*listReport, error) {
	r, ok := catalog[id]
	if !ok {
		return nil, apperr.NotFound("The report")
	}
	return r, nil
}

// RunPage runs one page of a catalog report, checking its permission. The page carries each
// row's drill target (Page.Drill) and, on the first page, the report's reconciliation checks
// (Page.Checks); see engine_run.go.
func (s *Service) RunPage(ctx context.Context, id string, p Params, pg PageReq) (any, error) {
	r, err := lookup(id)
	if err != nil {
		return nil, err
	}
	if !can(ctx, r.Permission) {
		return nil, apperr.Forbidden("forbidden", "You do not have permission %s.", r.Permission)
	}
	out, err := r.json(ctx, s, p, pg)
	if err != nil {
		return nil, err
	}
	if d, ok := out.(decorator); ok {
		return d.decorate(ctx, s, r.ID, p, pg.first())
	}
	return out, nil
}

const exportPage = 1000

// exportSink receives an export: the sheet title and header once, then the rows page by page, then
// close.
type exportSink interface {
	start(title string, header []string) error
	rows(recs [][]string) error
	close() error
}

// WriteCSV writes a whole catalog report as CSV (UTF-8 with BOM, header row first), page by page,
// calling flush after each page. The caller needs the report's permission and reports.export. The
// export is recorded in the audit log. It returns the number of data rows written.
func (s *Service) WriteCSV(ctx context.Context, w io.Writer, flush func(), id string, p Params) (int, error) {
	return s.export(ctx, &csvSink{w: w}, flush, id, "csv", p)
}

// export runs a whole catalog report into sink, checking the permissions and auditing the export.
func (s *Service) export(ctx context.Context, sink exportSink, flush func(), id, format string, p Params) (int, error) {
	r, err := lookup(id)
	if err != nil {
		return 0, err
	}
	if !can(ctx, r.Permission) {
		return 0, apperr.Forbidden("forbidden", "You do not have permission %s.", r.Permission)
	}
	if !can(ctx, PermExport) {
		return 0, apperr.Forbidden("forbidden", "You do not have permission %s.", PermExport)
	}
	ctx = withTimeout(ctx, exportTimeout)
	sink = projectFrom(ctx, sink) // a saved view's column choice
	// The first page is read before anything is written, so a bad filter is still a clean 4xx.
	recs, next, err := r.csv(ctx, s, p, PageReq{Limit: exportPage})
	if err != nil {
		return 0, err
	}
	if err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		return audit.Write(ctx, tx, "report", uuid.Nil, "export", nil, map[string]any{"report": id, "format": format, "params": p})
	}); err != nil {
		return 0, err
	}
	if err := sink.start(r.Title, r.header(p)); err != nil {
		return 0, err
	}
	n := 0
	for {
		if err := sink.rows(recs); err != nil {
			return n, err
		}
		n += len(recs)
		if flush != nil {
			flush()
		}
		if next == "" {
			return n, sink.close()
		}
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if recs, next, err = r.csv(ctx, s, p, PageReq{Cursor: next, Limit: exportPage}); err != nil {
			return n, err
		}
	}
}

// csvSink writes UTF-8 CSV with a byte order mark, so spreadsheet programs read the text right.
type csvSink struct {
	w  io.Writer
	cw *csv.Writer
}

func (c *csvSink) start(_ string, header []string) error {
	if _, err := io.WriteString(c.w, "\xEF\xBB\xBF"); err != nil {
		return err
	}
	c.cw = csv.NewWriter(c.w)
	return c.cw.Write(header)
}

func (c *csvSink) rows(recs [][]string) error { return c.cw.WriteAll(recs) } // WriteAll flushes

func (c *csvSink) close() error { return nil }

// ---- cell formatting ----

func ds(d dec.Decimal) string { return d.String() }

func dp(d *dec.Decimal) string {
	if d == nil {
		return ""
	}
	return d.String()
}

func sp(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ip(i *int) string {
	if i == nil {
		return ""
	}
	return strconv.Itoa(*i)
}

func i64(i int64) string { return strconv.FormatInt(i, 10) }

// ---- filters from params ----

func stockFilterFrom(p Params) (StockFilter, error) {
	var f StockFilter
	var err error
	if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
		return f, err
	}
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	f.Query, f.BelowReorder, f.ShowZero = p.str("q"), p.boolean("below_reorder"), p.boolean("show_zero")
	return f, nil
}

func valuationFilterFrom(p Params) (ValuationFilter, error) {
	var f ValuationFilter
	var err error
	if f.AsOf, err = p.date("as_of"); err != nil {
		return f, err
	}
	if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
		return f, err
	}
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	f.Query, f.ShowZero = p.str("q"), p.boolean("show_zero")
	return f, nil
}

func movementFilterFrom(p Params) (MovementFilter, error) {
	var f MovementFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
		return f, err
	}
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	f.Query = p.str("q")
	return f, nil
}

func expiryFilterFrom(p Params) (ExpiryFilter, error) {
	var f ExpiryFilter
	var err error
	if f.AsOf, err = p.date("as_of"); err != nil {
		return f, err
	}
	if f.Days, err = p.integer("days", 30, 0, 3650); err != nil {
		return f, err
	}
	if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
		return f, err
	}
	f.IncludeExpired = p.str("include_expired") == "" || p.boolean("include_expired")
	return f, nil
}

func slowFilterFrom(p Params) (SlowFilter, error) {
	var f SlowFilter
	var err error
	if f.AsOf, err = p.date("as_of"); err != nil {
		return f, err
	}
	if f.Days, err = p.integer("days", 90, 1, 3650); err != nil {
		return f, err
	}
	if f.CoverDays, err = p.integer("cover_days", 90, 1, 3650); err != nil {
		return f, err
	}
	if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
		return f, err
	}
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	return f, nil
}

func reorderFilterFrom(p Params) (ReorderFilter, error) {
	var f ReorderFilter
	var err error
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	if f.VendorID, err = p.uuid("vendor_id"); err != nil {
		return f, err
	}
	return f, nil
}

func salesFilterFrom(p Params) (SalesFilter, error) {
	var f SalesFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if f.BranchID, err = p.uuid("branch_id"); err != nil {
		return f, err
	}
	if f.ItemID, err = p.uuid("item_id"); err != nil {
		return f, err
	}
	if f.CustomerID, err = p.uuid("customer_id"); err != nil {
		return f, err
	}
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	return f, nil
}

func purchaseFilterFrom(p Params) (PurchaseFilter, error) {
	var f PurchaseFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if f.VendorID, err = p.uuid("vendor_id"); err != nil {
		return f, err
	}
	if f.ItemID, err = p.uuid("item_id"); err != nil {
		return f, err
	}
	if f.CategoryID, err = p.uuid("category_id"); err != nil {
		return f, err
	}
	return f, nil
}

func priceFilterFrom(p Params) (PriceFilter, error) {
	var f PriceFilter
	var err error
	if f.ItemID, err = p.uuid("item_id"); err != nil {
		return f, err
	}
	if f.VendorID, err = p.uuid("vendor_id"); err != nil {
		return f, err
	}
	if f.From, err = p.date("from"); err != nil {
		return f, err
	}
	if f.To, err = p.date("to"); err != nil {
		return f, err
	}
	return f, nil
}

func profitFilterFrom(p Params) (sales.ProfitFilter, error) {
	var f sales.ProfitFilter
	rg, err := p.rangeOf()
	if err != nil {
		return f, err
	}
	f.From, f.To = rg.From, rg.To
	if f.CustomerID, err = p.uuid("customer_id"); err != nil {
		return f, err
	}
	if f.ItemID, err = p.uuid("item_id"); err != nil {
		return f, err
	}
	return f, nil
}

// ---- registrations ----

func init() {
	register(listReport{ID: "stock.on_hand", Title: "Stock on hand", Permission: PermInventory,
		Header: []string{"Item code", "Item", "Warehouse", "Lot", "Expiry", "Unit", "Qty", "Qty (2nd unit)", "Reserved", "Qty (mixed units)", "Avg cost", "Value", "Reorder level", "Below reorder"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[StockRow], error) {
			f, err := stockFilterFrom(p)
			if err != nil {
				return Page[StockRow]{}, err
			}
			return s.StockOnHand(ctx, f, pg)
		},
		func(x StockRow) []string {
			return []string{x.Code, x.Name, x.WarehouseName, sp(x.LotNo), sp(x.ExpiryDate), x.BaseUomCode, ds(x.Qty), ds(x.Qty2), ds(x.Reserved),
				x.QtyDisplay, dp(x.AvgCost), dp(x.Value), dp(x.ReorderLevel), strconv.FormatBool(x.BelowReorder)}
		})

	register(listReport{ID: "stock.valuation", Title: "Stock valuation", Permission: PermInventory,
		Header: []string{"Item code", "Item", "Category", "Unit", "Qty", "Avg cost", "Value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ValuationRow], error) {
			f, err := valuationFilterFrom(p)
			if err != nil {
				return Page[ValuationRow]{}, err
			}
			return s.StockValuation(ctx, f, pg)
		},
		func(x ValuationRow) []string {
			return []string{x.Code, x.Name, sp(x.CategoryName), x.BaseUomCode, ds(x.Qty), dp(x.AvgCost), dp(x.Value)}
		})

	register(listReport{ID: "stock.movement", Title: "Stock movement summary", Permission: PermInventory,
		Header: []string{"Item code", "Item", "Unit", "Opening qty", "Purchased", "Produced", "Sold", "Consumed", "Transfers", "Adjusted",
			"In qty", "Out qty", "Closing qty", "Opening value", "In value", "Out value", "Closing value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[MovementRow], error) {
			f, err := movementFilterFrom(p)
			if err != nil {
				return Page[MovementRow]{}, err
			}
			return s.StockMovement(ctx, f, pg)
		},
		func(x MovementRow) []string {
			return []string{x.Code, x.Name, x.BaseUomCode, ds(x.OpeningQty), ds(x.PurchasedQty), ds(x.ProducedQty), ds(x.SoldQty), ds(x.ConsumedQty),
				ds(x.TransferQty), ds(x.AdjustedQty), ds(x.InQty), ds(x.OutQty), ds(x.ClosingQty), dp(x.OpeningValue), dp(x.InValue),
				dp(x.OutValue), dp(x.ClosingValue)}
		})

	register(listReport{ID: "stock.expiry", Title: "Expiry", Permission: PermInventory,
		Header: []string{"Expiry date", "Days left", "Status", "Lot", "Item code", "Item", "Warehouse", "Unit", "Qty", "Value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ExpiryRow], error) {
			f, err := expiryFilterFrom(p)
			if err != nil {
				return Page[ExpiryRow]{}, err
			}
			return s.Expiry(ctx, f, pg)
		},
		func(x ExpiryRow) []string {
			return []string{x.ExpiryDate, strconv.Itoa(x.DaysLeft), x.Status, x.LotNo, x.Code, x.Name, x.WarehouseName, x.BaseUomCode, ds(x.Qty), dp(x.Value)}
		})

	register(listReport{ID: "stock.slow", Title: "Slow and dead stock", Permission: PermInventory,
		Header: []string{"Item code", "Item", "Unit", "Qty", "Value", "Sold in window", "Last sale", "Days since sale", "Days of cover", "Class"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[SlowRow], error) {
			f, err := slowFilterFrom(p)
			if err != nil {
				return Page[SlowRow]{}, err
			}
			return s.SlowStock(ctx, f, pg)
		},
		func(x SlowRow) []string {
			return []string{x.Code, x.Name, x.BaseUomCode, ds(x.Qty), dp(x.Value), ds(x.SoldQty), sp(x.LastSaleDate), ip(x.DaysSinceSale),
				dp(x.DaysOfCover), x.Class}
		})

	register(listReport{ID: "stock.reorder", Title: "Reorder suggestions", Permission: PermInventory,
		Header: []string{"Item code", "Item", "Unit", "Available", "Reorder level", "Max qty", "Incoming", "Suggested qty", "Vendor", "Last price", "Est. value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ReorderRow], error) {
			f, err := reorderFilterFrom(p)
			if err != nil {
				return Page[ReorderRow]{}, err
			}
			return s.Reorder(ctx, f, pg)
		},
		func(x ReorderRow) []string {
			return []string{x.Code, x.Name, x.BaseUomCode, ds(x.Available), ds(x.ReorderLevel), dp(x.MaxQty), ds(x.Incoming), ds(x.SuggestedQty),
				sp(x.VendorName), dp(x.LastPrice), dp(x.EstValue)}
		})

	for _, dim := range SalesDimensions {
		register(listReport{ID: "sales.by_" + dim, Title: "Sales by " + strings.ReplaceAll(dim, "_", " "), Permission: PermSales,
			Header: []string{"Key", strings.ReplaceAll(dim, "_", " "), "Code", "Qty", "Invoices", "Revenue", "Cost", "Profit", "Margin %", "Share %"}},
			func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[SalesRow], error) {
				f, err := salesFilterFrom(p)
				if err != nil {
					return Page[SalesRow]{}, err
				}
				return s.SalesBy(ctx, dim, f, pg)
			},
			func(x SalesRow) []string {
				inv := ""
				if x.Invoices != nil {
					inv = i64(*x.Invoices)
				}
				return []string{x.Key, x.Label, sp(x.Code), dp(x.Qty), inv, ds(x.Revenue), dp(x.Cost), dp(x.Profit), dp(x.MarginPct), ds(x.SharePct)}
			})
	}

	register(listReport{ID: "purchases.by_vendor", Title: "Purchases by vendor", Permission: PermPurchase,
		Header: []string{"Vendor code", "Vendor", "Bills", "Purchased", "Returned", "Net", "Paid on bill", "Share %"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[VendorPurchaseRow], error) {
			f, err := purchaseFilterFrom(p)
			if err != nil {
				return Page[VendorPurchaseRow]{}, err
			}
			return s.PurchasesByVendor(ctx, f, pg)
		},
		func(x VendorPurchaseRow) []string {
			return []string{x.Code, x.Name, i64(x.Bills), ds(x.Purchased), ds(x.Returned), ds(x.Net), ds(x.PaidOnBill), ds(x.SharePct)}
		})

	register(listReport{ID: "purchases.by_item", Title: "Purchases by item", Permission: PermPurchase,
		Header: []string{"Item code", "Item", "Unit", "Bills", "Vendors", "Qty", "Amount", "Returned qty", "Returned", "Net qty", "Net", "Avg price", "Min price", "Max price", "Last price"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ItemPurchaseRow], error) {
			f, err := purchaseFilterFrom(p)
			if err != nil {
				return Page[ItemPurchaseRow]{}, err
			}
			return s.PurchasesByItem(ctx, f, pg)
		},
		func(x ItemPurchaseRow) []string {
			return []string{x.Code, x.Name, x.BaseUomCode, i64(x.Bills), i64(x.Vendors), ds(x.Qty), ds(x.Amount), ds(x.ReturnedQty), ds(x.Returned),
				ds(x.NetQty), ds(x.Net), ds(x.AvgPrice), ds(x.MinPrice), ds(x.MaxPrice), ds(x.LastPrice)}
		})

	register(listReport{ID: "purchases.price_history", Title: "Purchase price history", Permission: PermPurchase,
		Header: []string{"Date", "Bill", "Vendor", "Qty", "Unit", "Unit price", "Base unit price", "Previous base price", "Change %", "Line total"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PriceRow], error) {
			f, err := priceFilterFrom(p)
			if err != nil {
				return Page[PriceRow]{}, err
			}
			return s.PriceHistory(ctx, f, pg)
		},
		func(x PriceRow) []string {
			return []string{x.Date, x.DocNo, x.VendorName, ds(x.Qty), x.Uom, ds(x.UnitPrice), ds(x.BasePrice), dp(x.PrevBasePrice), dp(x.ChangePct), ds(x.LineTotal)}
		})

	// Profit reports are the sales module's (sales.ProfitBy*); they are listed here for export and
	// scheduling only. They return the whole period in one page.
	profit := func(id, title string, run func(s *sales.Service, ctx context.Context, f sales.ProfitFilter) ([]sales.ProfitRow, error), header []string, cells func(sales.ProfitRow) []string) {
		register(listReport{ID: id, Title: title, Permission: PermProfit, Header: header},
			func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[sales.ProfitRow], error) {
				f, err := profitFilterFrom(p)
				if err != nil {
					return Page[sales.ProfitRow]{}, err
				}
				if f.CompanyID, err = company(ctx, uuid.Nil); err != nil {
					return Page[sales.ProfitRow]{}, err
				}
				if !can(ctx, PermProfitView) {
					return Page[sales.ProfitRow]{}, apperr.Forbidden("forbidden", "You do not have permission %s.", PermProfitView)
				}
				if pg.Cursor != "" { // single page
					return Page[sales.ProfitRow]{Items: []sales.ProfitRow{}}, nil
				}
				rows, err := run(s.sales(), ctx, f)
				if rows == nil {
					rows = []sales.ProfitRow{}
				}
				return Page[sales.ProfitRow]{Items: rows}, err
			}, cells)
	}
	money := func(r sales.ProfitRow) []string {
		return []string{ds(r.Qty), ds(r.Revenue), ds(r.Cost), ds(r.Profit), ds(r.Returned)}
	}
	profit("profit.by_product", "Profit by product", (*sales.Service).ProfitByProduct,
		[]string{"Item", "Qty", "Revenue", "Cost", "Profit", "Returned"},
		func(r sales.ProfitRow) []string { return append([]string{r.ItemName}, money(r)...) })
	profit("profit.by_customer", "Profit by customer", (*sales.Service).ProfitByCustomer,
		[]string{"Customer", "Qty", "Revenue", "Cost", "Profit", "Returned"},
		func(r sales.ProfitRow) []string { return append([]string{r.CustomerName}, money(r)...) })
	profit("profit.by_invoice", "Profit by invoice", (*sales.Service).ProfitByInvoice,
		[]string{"Invoice", "Date", "Customer", "Qty", "Revenue", "Cost", "Profit", "Returned"},
		func(r sales.ProfitRow) []string {
			d := ""
			if r.DocDate != nil {
				d = r.DocDate.Format("2006-01-02")
			}
			return append([]string{r.DocNo, d, r.CustomerName}, money(r)...)
		})
}
