package reports

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"testing"
)

// ---- XLSX: unzip and parse what the export wrote ----

type xlsxCell struct {
	Ref    string `xml:"r,attr"`
	Type   string `xml:"t,attr"`
	Style  string `xml:"s,attr"`
	Value  string `xml:"v"`
	Inline string `xml:"is>t"`
}

type xlsxRow struct {
	N     int        `xml:"r,attr"`
	Cells []xlsxCell `xml:"c"`
}

type xlsxSheetXML struct {
	XMLName xml.Name `xml:"worksheet"`
	Pane    struct {
		YSplit string `xml:"ySplit,attr"`
		State  string `xml:"state,attr"`
	} `xml:"sheetViews>sheetView>pane"`
	Rows []xlsxRow `xml:"sheetData>row"`
}

type xlsxWorkbookXML struct {
	Sheets []struct {
		Name string `xml:"name,attr"`
	} `xml:"sheets>sheet"`
}

// text is what the cell shows: the inline string or the number.
func (c xlsxCell) text() string {
	if c.Type == "inlineStr" {
		return c.Inline
	}
	return c.Value
}

// col is the column letters of the cell reference.
func (c xlsxCell) col() string { return strings.TrimRight(c.Ref, "0123456789") }

// readXLSX unzips a workbook and parses its workbook part and its one sheet.
func readXLSX(t *testing.T, body []byte) (map[string]bool, xlsxWorkbookXML, xlsxSheetXML) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	parts := map[string]bool{}
	var wb xlsxWorkbookXML
	var sh xlsxSheetXML
	for _, zf := range zr.File {
		parts[zf.Name] = true
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		// Every part must be well-formed XML.
		xd := xml.NewDecoder(bytes.NewReader(data))
		for {
			if _, err := xd.Token(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s is not well-formed: %v", zf.Name, err)
			}
		}
		switch zf.Name {
		case "xl/workbook.xml":
			if err := xml.Unmarshal(data, &wb); err != nil {
				t.Fatal(err)
			}
		case "xl/worksheets/sheet1.xml":
			if err := xml.Unmarshal(data, &sh); err != nil {
				t.Fatal(err)
			}
		}
	}
	return parts, wb, sh
}

// cellsByCol maps column letters to cells of one row.
func cellsByCol(r xlsxRow) map[string]xlsxCell {
	out := map[string]xlsxCell{}
	for _, c := range r.Cells {
		out[c.col()] = c
	}
	return out
}

func TestXLSXExport(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	h := (&Service{Pool: f.Pool}).Routes()

	rec := call(t, h, f.Ctx, "/stock?format=xlsx")
	if rec.Code != http.StatusOK {
		t.Fatalf("xlsx status %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != XLSXContentType {
		t.Errorf("content type %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="stock-on_hand-`) || !strings.HasSuffix(cd, `.xlsx"`) {
		t.Errorf("content disposition %q", cd)
	}
	parts, wb, sh := readXLSX(t, rec.Body.Bytes())
	for _, p := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "xl/styles.xml", "xl/worksheets/sheet1.xml"} {
		if !parts[p] {
			t.Errorf("part %s missing", p)
		}
	}
	if len(wb.Sheets) != 1 || wb.Sheets[0].Name != "Stock on hand" {
		t.Errorf("sheets %+v", wb.Sheets)
	}
	if sh.Pane.YSplit != "1" || sh.Pane.State != "frozen" {
		t.Errorf("header row not frozen: %+v", sh.Pane)
	}

	// Header row: bold inline strings A1, B1 ….
	if len(sh.Rows) != 3 {
		t.Fatalf("rows %d (header + 2 stock lines)", len(sh.Rows))
	}
	hdr := sh.Rows[0]
	if hdr.N != 1 || len(hdr.Cells) != 14 {
		t.Fatalf("header row %+v", hdr)
	}
	for i, c := range hdr.Cells {
		if c.Style != "1" || c.Type != "inlineStr" || c.Ref != colName(i)+"1" {
			t.Errorf("header cell %d %+v", i, c)
		}
	}
	if hdr.Cells[0].text() != "Item code" || hdr.Cells[11].text() != "Value" {
		t.Errorf("header %q … %q", hdr.Cells[0].text(), hdr.Cells[11].text())
	}

	// Data: numbers are numeric cells, text is inline; the shampoo line has 70 at 17,500.
	found := false
	for _, r := range sh.Rows[1:] {
		c := cellsByCol(r)
		if c["B"].text() != "Shampoo 200ml" {
			continue
		}
		found = true
		if c["B"].Type != "inlineStr" || c["B"].Style != "" {
			t.Errorf("name cell %+v", c["B"])
		}
		if c["G"].Type != "" || c["G"].Value != "70" {
			t.Errorf("qty cell %+v", c["G"])
		}
		if c["L"].Type != "" || c["L"].Value != "17500" {
			t.Errorf("value cell %+v", c["L"])
		}
		if _, ok := c["D"]; ok { // no lot: the empty cell is left out
			t.Errorf("empty lot cell written: %+v", c["D"])
		}
	}
	if !found {
		t.Errorf("shampoo row missing")
	}
	if n := countRows(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'report' AND action = 'export'`); n != 1 {
		t.Errorf("export audit rows %d", n)
	}

	// A catalog report by id, and an empty one still has its header row.
	rec = call(t, h, f.Ctx, "/run/mfg.assembly_cost?from=2027-01-01&to=2027-01-31&format=xlsx")
	if rec.Code != http.StatusOK {
		t.Fatalf("assembly xlsx %d: %s", rec.Code, rec.Body.String())
	}
	_, wb, sh = readXLSX(t, rec.Body.Bytes())
	if len(sh.Rows) != 2 || wb.Sheets[0].Name != "Assembly cost" {
		t.Errorf("assembly sheet %q, %d rows", wb.Sheets[0].Name, len(sh.Rows))
	}
	rec = call(t, h, f.Ctx, "/run/inventory.adjustments?from=2027-01-01&to=2027-01-31&format=xlsx")
	if rec.Code != http.StatusOK {
		t.Fatalf("empty xlsx %d: %s", rec.Code, rec.Body.String())
	}
	_, _, sh = readXLSX(t, rec.Body.Bytes())
	if len(sh.Rows) != 1 || sh.Rows[0].Cells[0].text() != "Date" {
		t.Errorf("empty report sheet %+v", sh.Rows)
	}

	// The same permissions as CSV: no reports.export, no file.
	if rec := call(t, h, as(f, PermInventory), "/stock?format=xlsx"); rec.Code != http.StatusForbidden {
		t.Errorf("xlsx without reports.export: %d", rec.Code)
	}
	if rec := call(t, h, f.Ctx, "/stock?format=pdf"); rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown format: %d", rec.Code)
	}
}

func TestXLSXCellRules(t *testing.T) {
	for i, want := range map[int]string{0: "A", 25: "Z", 26: "AA", 51: "AZ", 52: "BA", 701: "ZZ", 702: "AAA"} {
		if got := colName(i); got != want {
			t.Errorf("colName(%d) = %s, want %s", i, got, want)
		}
	}
	for v, num := range map[string]bool{"0": true, "70": true, "-2": true, "17500.5": true, "0.0001": true, "0012": false, "1e5": false,
		"12,000": false, "": false, "-": false, "1.": false, "1234567890123456": false, "2027-01-02": false} {
		if xlsxNumber.MatchString(v) != num {
			t.Errorf("number %q: %v", v, !num)
		}
	}
	if got := sheetName("Sales / by: item [Jan]?"); got != "Sales   by  item  Jan  " {
		t.Errorf("sheet name %q", got)
	}
	if got := sheetName(strings.Repeat("x", 40)); len(got) != 31 {
		t.Errorf("long sheet name %d", len(got))
	}
	if got := sheetName("///"); got != "Report" {
		t.Errorf("blank sheet name %q", got)
	}
	if got := xmlEscape("a<b & \"c\"\x01"); got != "a&lt;b &amp; &#34;c&#34;�" {
		t.Errorf("escape %q", got)
	}

	// A sink written by hand: header, a page of rows, close.
	var buf bytes.Buffer
	x := &xlsxSink{w: &buf}
	if err := x.start("T", []string{"Name", "Qty"}); err != nil {
		t.Fatal(err)
	}
	if err := x.rows([][]string{{"Café <1>", "3"}, {"0012", ""}}); err != nil {
		t.Fatal(err)
	}
	if err := x.close(); err != nil {
		t.Fatal(err)
	}
	_, _, sh := readXLSX(t, buf.Bytes())
	if len(sh.Rows) != 3 {
		t.Fatalf("rows %d", len(sh.Rows))
	}
	r2, r3 := cellsByCol(sh.Rows[1]), cellsByCol(sh.Rows[2])
	if r2["A"].text() != "Café <1>" || r2["B"].Value != "3" || r2["B"].Type != "" {
		t.Errorf("row 2 %+v", r2)
	}
	if r3["A"].Type != "inlineStr" || r3["A"].text() != "0012" || len(r3) != 1 {
		t.Errorf("row 3 %+v", r3)
	}
}


// ---- /run/{id}: any catalog report as CSV ----

// runCSV fetches a catalog report as CSV and returns its records (BOM checked and dropped).
func runCSV(t *testing.T, h http.Handler, ctx context.Context, path string) [][]string {
	t.Helper()
	rec := call(t, h, ctx, path)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	if !bytes.HasPrefix(body, []byte("\xEF\xBB\xBF")) {
		t.Fatalf("%s: no BOM", path)
	}
	recs, err := csv.NewReader(bytes.NewReader(body[3:])).ReadAll()
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if len(recs) == 0 {
		t.Fatalf("%s: no header row", path)
	}
	return recs
}

// cell is the value of the named column in a CSV record.
func cell(t *testing.T, recs [][]string, row int, col string) string {
	t.Helper()
	for i, h := range recs[0] {
		if h == col {
			if row >= len(recs) || i >= len(recs[row]) {
				t.Fatalf("no row %d / column %q in %v", row, col, recs)
			}
			return recs[row][i]
		}
	}
	t.Fatalf("no column %q in %v", col, recs[0])
	return ""
}

// rowWith is the index of the first record whose column col is v, or -1.
func rowWith(recs [][]string, col, v string) int {
	idx := -1
	for i, h := range recs[0] {
		if h == col {
			idx = i
		}
	}
	for r := 1; r < len(recs) && idx >= 0; r++ {
		if idx < len(recs[r]) && recs[r][idx] == v {
			return r
		}
	}
	return -1
}

func TestRunCSV(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	h := (&Service{Pool: f.Pool}).Routes()
	const month = "from=2027-01-01&to=2027-01-31"

	// ---- round 2: inventory ----
	recs := runCSV(t, h, f.Ctx, "/run/inventory.stock_ledger?item_id="+m.shampoo.ID.String()+"&"+month+"&format=csv")
	if len(recs) != 3 || recs[0][0] != "Date" {
		t.Fatalf("ledger csv %v", recs)
	}
	if cell(t, recs, 1, "Move") != "purchase" || cell(t, recs, 2, "Move") != "sale" || cell(t, recs, 2, "Qty") != "-30" ||
		cell(t, recs, 2, "Balance qty") != "70" || cell(t, recs, 2, "Balance value") != "17500" || cell(t, recs, 1, "Party") != "Vendor X" {
		t.Errorf("ledger rows %v", recs[1:])
	}
	recs = runCSV(t, h, f.Ctx, "/run/inventory.stock_aging?as_of=2027-01-31&buckets=10,20&format=csv")
	if len(recs[0]) != 12 || recs[0][10] != "21+ days qty" {
		t.Errorf("aging header %v", recs[0])
	}
	if r := rowWith(recs, "Item", "Shampoo 200ml"); r < 0 || cell(t, recs, r, "21+ days qty") != "70" || cell(t, recs, r, "Oldest receipt") != "2027-01-02" {
		t.Errorf("aging rows %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/inventory.abc?"+month+"&format=csv")
	if len(recs) != 4 || cell(t, recs, 1, "Item") != "Bridal Gift Set" || cell(t, recs, 1, "Class") != "A" || cell(t, recs, 3, "Class") != "C" {
		t.Errorf("abc csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/inventory.turnover?"+month+"&format=csv")
	if r := rowWith(recs, "Item", "Shampoo 200ml"); r < 0 || cell(t, recs, r, "COGS") != "7500" {
		t.Errorf("turnover csv %v", recs)
	}
	for _, id := range []string{"inventory.adjustments", "inventory.transfers", "inventory.weight_variance"} {
		if recs := runCSV(t, h, f.Ctx, "/run/"+id+"?"+month+"&format=csv"); len(recs) != 1 {
			t.Errorf("%s: %d rows in an empty month", id, len(recs)-1)
		}
	}

	// ---- round 3: manufacturing ----
	recs = runCSV(t, h, f.Ctx, "/run/mfg.assembly_cost?"+month+"&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Item") != "Bridal Gift Set" || cell(t, recs, 1, "Qty") != "10" ||
		cell(t, recs, 1, "Component cost") != "22000" || cell(t, recs, 1, "Packing") != "600" || cell(t, recs, 1, "Labor") != "400" ||
		cell(t, recs, 1, "Total") != "23000" || cell(t, recs, 1, "Per unit") != "2300" || cell(t, recs, 1, "Per kg") != "" {
		t.Errorf("assembly cost csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/mfg.yield?"+month+"&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Input qty") != "50" || cell(t, recs, 1, "Good qty") != "10" || cell(t, recs, 1, "Waste qty") != "0" {
		t.Errorf("yield csv %v", recs)
	}
	for _, id := range []string{"mfg.wo_status", "mfg.consumption_vs_bom", "mfg.scrap", "mfg.cost_vs_standard", "mfg.wip"} {
		if recs := runCSV(t, h, f.Ctx, "/run/"+id+"?"+month+"&format=csv"); len(recs) != 1 {
			t.Errorf("%s: %d rows without work orders", id, len(recs)-1)
		}
	}

	// ---- round 3: profit ----
	recs = runCSV(t, h, f.Ctx, "/run/profit.by_bundle?"+month+"&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Revenue") != "17500" || cell(t, recs, 1, "Cost") != "11500" || cell(t, recs, 1, "Profit") != "6000" ||
		cell(t, recs, 1, "Type") != "kit" || cell(t, recs, 1, "Estimated") != "true" {
		t.Errorf("by bundle csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/profit.loss?"+month+"&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Source") != "sale" || cell(t, recs, 1, "Item") != "Old Lamp" || cell(t, recs, 1, "Amount") != "100" {
		t.Errorf("loss csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/profit.cost_reconciliation?"+month+"&format=csv")
	if r := rowWith(recs, "Line", "closing"); r < 0 || cell(t, recs, r, "Amount") != "29000" {
		t.Errorf("reconciliation csv %v", recs)
	}
	if r := rowWith(recs, "Line", "difference"); r < 0 || cell(t, recs, r, "Amount") != "0" {
		t.Errorf("reconciliation difference %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/profit.trend?"+month+"&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Month") != "2027-01" || cell(t, recs, 1, "Net profit") != "5500" {
		t.Errorf("trend csv %v", recs)
	}

	// ---- round 3: credit ----
	recs = runCSV(t, h, f.Ctx, "/run/credit.outstanding?as_of=2027-01-31&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Customer") != "Ali" || cell(t, recs, 1, "Balance") != "2500" || cell(t, recs, 1, "Credit limit") != "50000" {
		t.Errorf("outstanding csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/credit.vendor_payables?as_of=2027-01-31&format=csv")
	if len(recs) != 2 || cell(t, recs, 1, "Vendor") != "Vendor B" || cell(t, recs, 1, "Open") != "4000" {
		t.Errorf("payables csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/credit.collections?"+month+"&format=csv")
	if r := rowWith(recs, "Amount", "5000"); r < 0 || cell(t, recs, r, "Customer") != "Ali" || cell(t, recs, r, "Method") != "cash" {
		t.Errorf("collections csv %v", recs)
	}
	for _, id := range []string{"credit.installments", "credit.limit_breaches", "credit.due_overdue", "credit.loans", "credit.on_approval"} {
		runCSV(t, h, f.Ctx, "/run/"+id+"?as_of=2027-01-31&format=csv")
	}

	// ---- round 3: financial statements ----
	recs = runCSV(t, h, f.Ctx, "/run/acct.trial_balance?as_of=2027-01-31&format=csv")
	dr, cr := d("0"), d("0")
	for _, r := range recs[1:] {
		dr, cr = dr.Add(d(r[7])), cr.Add(d(r[8]))
	}
	if len(recs) < 5 || !dr.Equal(cr) || dr.IsZero() {
		t.Errorf("trial balance csv: debit %s credit %s, %d rows", dr, cr, len(recs)-1)
	}
	recs = runCSV(t, h, f.Ctx, "/run/acct.profit_and_loss?"+month+"&format=csv")
	if r := rowWith(recs, "Account", "Net profit"); r < 0 || cell(t, recs, r, "Amount") != "5500" || cell(t, recs, r, "Kind") != "summary" {
		t.Errorf("p&l csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/acct.balance_sheet?as_of=2027-01-31&format=csv")
	if r := rowWith(recs, "Account", "Difference"); r < 0 || cell(t, recs, r, "Amount") != "0" {
		t.Errorf("balance sheet csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/acct.ar_aging?as_of=2027-01-31&format=csv")
	if r := rowWith(recs, "Party", "Ali"); r < 0 || cell(t, recs, r, "Total") != "2500" {
		t.Errorf("ar aging csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/acct.ap_aging?as_of=2027-01-31&format=csv")
	if r := rowWith(recs, "Party", "Vendor B"); r < 0 || cell(t, recs, r, "Total") != "4000" {
		t.Errorf("ap aging csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/acct.cash_book?"+month+"&format=csv")
	if len(recs) < 2 {
		t.Errorf("cash book csv %v", recs)
	}
	if rec := call(t, h, f.Ctx, "/run/acct.general_ledger?"+month+"&format=csv"); rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("general ledger without an account: %d", rec.Code)
	}

	// ---- permissions and errors ----
	if rec := call(t, h, f.Ctx, "/run/no.such_report?format=csv"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown report: %d", rec.Code)
	}
	if rec := call(t, h, as(f, PermHR, PermExport), "/run/payroll.register?"+month+"&format=csv"); rec.Code != http.StatusForbidden {
		t.Errorf("payroll register without payroll.salary.view: %d", rec.Code)
	}
	if rec := call(t, h, as(f, PermHR, PermExport, PermSalaryView), "/run/payroll.register?"+month+"&format=csv"); rec.Code != http.StatusOK {
		t.Errorf("payroll register with payroll.salary.view: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, h, as(f, PermProfit, PermExport), "/run/profit.by_bundle?"+month+"&format=csv"); rec.Code != http.StatusForbidden {
		t.Errorf("profit by bundle without sales.profit.view: %d", rec.Code)
	}
	if rec := call(t, h, as(f, PermProfit, PermExport, PermProfitView), "/run/profit.loss?"+month+"&format=csv"); rec.Code != http.StatusForbidden {
		t.Errorf("losses without inventory.cost.view: %d", rec.Code)
	}
	if rec := call(t, h, as(f, PermMfg), "/run/mfg.assembly_cost?"+month+"&format=csv"); rec.Code != http.StatusForbidden {
		t.Errorf("csv without reports.export: %d", rec.Code)
	}
	if rec := call(t, h, as(f, PermCredit), "/run/acct.trial_balance?as_of=2027-01-31"); rec.Code != http.StatusForbidden {
		t.Errorf("trial balance without reports.acct.view: %d", rec.Code)
	}
}
