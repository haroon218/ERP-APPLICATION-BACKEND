package reports

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/xml"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/erp/erp/internal/shared/apperr"
)

// XLSX export (?format=xlsx): an Office Open XML workbook with one sheet, written with archive/zip
// and encoding/xml only. Rows are streamed into the sheet page by page, like CSV. Text cells are
// inline strings (no shared-string table, so nothing has to be held in memory); a cell that reads as
// a plain decimal number is written as a number so sums and filters work in the spreadsheet. Text
// with a leading zero ("0012") stays text. The header row is bold and frozen.

// XLSXContentType is the media type of the workbook.
const XLSXContentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"

// xlsxMaxRows is the sheet's row limit (header included).
const xlsxMaxRows = 1048576

// WriteXLSX writes a whole catalog report as an XLSX workbook, with the same permissions and audit
// as WriteCSV. It returns the number of data rows written.
func (s *Service) WriteXLSX(ctx context.Context, w io.Writer, flush func(), id string, p Params) (int, error) {
	return s.export(ctx, &xlsxSink{w: w}, flush, id, "xlsx", p)
}

type xlsxSink struct {
	w     io.Writer
	zw    *zip.Writer
	sheet *bufio.Writer
	row   int
	cols  int
}

var xlsxNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,14})(\.[0-9]{1,10})?$`)

const xlsxContentTypes = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
	`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
	`<Default Extension="xml" ContentType="application/xml"/>` +
	`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
	`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>` +
	`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>` +
	`</Types>`

const xlsxRootRels = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
	`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
	`</Relationships>`

const xlsxWorkbookRels = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
	`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
	`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` +
	`</Relationships>`

// Style 0 is the default; style 1 is bold (the header row).
const xlsxStyles = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
	`<fonts count="2"><font><sz val="11"/><name val="Calibri"/></font><font><b/><sz val="11"/><name val="Calibri"/></font></fonts>` +
	`<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
	`<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders>` +
	`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
	`<cellXfs count="2"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` +
	`<xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/></cellXfs>` +
	`<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles>` +
	`</styleSheet>`

func (x *xlsxSink) part(name, body string) error {
	f, err := x.zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, body)
	return err
}

func (x *xlsxSink) start(title string, header []string) error {
	x.zw = zip.NewWriter(x.w)
	workbook := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
		`<sheets><sheet name="` + xmlEscape(sheetName(title)) + `" sheetId="1" r:id="rId1"/></sheets></workbook>`
	for _, p := range [][2]string{
		{"[Content_Types].xml", xlsxContentTypes},
		{"_rels/.rels", xlsxRootRels},
		{"xl/workbook.xml", workbook},
		{"xl/_rels/workbook.xml.rels", xlsxWorkbookRels},
		{"xl/styles.xml", xlsxStyles},
	} {
		if err := x.part(p[0], p[1]); err != nil {
			return err
		}
	}
	f, err := x.zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		return err
	}
	x.sheet = bufio.NewWriterSize(f, 64<<10)
	x.cols = len(header)
	x.sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	x.sheet.WriteString(`<sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>`)
	x.sheet.WriteString(`<sheetData>`)
	return x.writeRow(header, true)
}

func (x *xlsxSink) rows(recs [][]string) error {
	for _, r := range recs {
		if err := x.writeRow(r, false); err != nil {
			return err
		}
	}
	if err := x.sheet.Flush(); err != nil {
		return err
	}
	return x.zw.Flush()
}

func (x *xlsxSink) writeRow(cells []string, header bool) error {
	if x.row >= xlsxMaxRows {
		return apperr.Validation("too_many_rows", "The report has more rows than a spreadsheet can hold; narrow the filter or export CSV.")
	}
	x.row++
	n := strconv.Itoa(x.row)
	b := x.sheet
	b.WriteString(`<row r="` + n + `">`)
	for i, v := range cells {
		ref := colName(i) + n
		switch {
		case header:
			b.WriteString(`<c r="` + ref + `" s="1" t="inlineStr"><is><t xml:space="preserve">` + xmlEscape(v) + `</t></is></c>`)
		case v == "":
			// an empty cell is left out
		case xlsxNumber.MatchString(v):
			b.WriteString(`<c r="` + ref + `"><v>` + v + `</v></c>`)
		default:
			b.WriteString(`<c r="` + ref + `" t="inlineStr"><is><t xml:space="preserve">` + xmlEscape(v) + `</t></is></c>`)
		}
	}
	_, err := b.WriteString(`</row>`)
	return err
}

func (x *xlsxSink) close() error {
	x.sheet.WriteString(`</sheetData></worksheet>`)
	if err := x.sheet.Flush(); err != nil {
		return err
	}
	return x.zw.Close()
}

// colName is the spreadsheet column of a zero-based index: A … Z, AA ….
func colName(i int) string {
	s := ""
	for i++; i > 0; i = (i - 1) / 26 {
		s = string(rune('A'+(i-1)%26)) + s
	}
	return s
}

// sheetName fits a title to the sheet-name rules: at most 31 characters, none of []:*?/\.
func sheetName(title string) string {
	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`[]:*?/\`, r) {
			return ' '
		}
		return r
	}, title)
	if r := []rune(name); len(r) > 31 {
		name = string(r[:31])
	}
	if strings.TrimSpace(name) == "" {
		return "Report"
	}
	return name
}

// xmlEscape escapes text for XML; characters XML cannot hold become U+FFFD.
func xmlEscape(s string) string {
	var sb strings.Builder
	_ = xml.EscapeText(&sb, []byte(s))
	return sb.String()
}
