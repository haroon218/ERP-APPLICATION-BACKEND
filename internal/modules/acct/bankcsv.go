package acct

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Statement CSV limits (docs/11-accounting.md §7.3).
const (
	MaxStatementLines = 10000
	maxCSVErrors      = 20
)

// stmtLine is one parsed statement line. Amount > 0 is money into the bank.
type stmtLine struct {
	LineNo      int // data line number in the file, from 1 (the header is line 0)
	Date        time.Time
	Description string
	Reference   string
	Amount      dec.Decimal
	Balance     *dec.Decimal
	Fingerprint string
}

// parsedStatement is a parsed CSV file.
type parsedStatement struct {
	Lines   []stmtLine
	Skipped int // rows without an amount (opening balance rows, blank rows)
	Format  string
}

// Column aliases, compared after normalizeHeader. The first column matching a role wins.
var csvAliases = map[string][]string{
	"date":        {"date", "txn date", "transaction date", "tran date", "posting date", "booking date", "value date", "entry date"},
	"description": {"description", "narration", "particulars", "details", "transaction details", "memo", "remarks", "transaction description"},
	"reference":   {"reference", "ref", "ref no", "reference no", "reference number", "cheque no", "chq no", "cheque number", "check no", "check number", "instrument no", "instrument number"},
	"amount":      {"amount", "transaction amount", "txn amount"},
	"debit":       {"debit", "debits", "withdrawal", "withdrawals", "dr", "paid out", "money out", "debit amount", "withdrawal amount"},
	"credit":      {"credit", "credits", "deposit", "deposits", "cr", "paid in", "money in", "credit amount", "deposit amount"},
	"drcr":        {"dr cr", "cr dr", "type", "transaction type", "txn type", "debit credit"},
	"balance":     {"balance", "running balance", "closing balance", "available balance", "ledger balance"},
}

// statementDateFormats maps the accepted date_format names to Go layouts. The layouts take one- or
// two-digit days and months. With no date_format the first format that reads every row is used, in
// this order (so 03/04/2026 is 3 April, as banks in Pakistan and the UK print it).
var statementDateFormats = []struct{ name, layout string }{
	{"YYYY-MM-DD", "2006-1-2"},
	{"DD/MM/YYYY", "2/1/2006"},
	{"MM/DD/YYYY", "1/2/2006"},
	{"DD-MM-YYYY", "2-1-2006"},
	{"DD-MON-YYYY", "2-Jan-2006"},
	{"DD MON YYYY", "2 Jan 2006"},
	{"DD.MM.YYYY", "2.1.2006"},
	{"YYYY/MM/DD", "2006/1/2"},
}

func normalizeHeader(s string) string {
	s = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "\ufeff")))
	var b strings.Builder
	space := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			space = false
		} else if !space && b.Len() > 0 {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func csvError(fields map[string]string, format string, args ...any) error {
	e := apperr.Validation("invalid_csv", format, args...)
	if len(fields) > 0 {
		e.Fields = fields
	}
	return e
}

// parseStatementCSV reads a bank statement export. It needs a header row with a date column and
// either an amount column (positive = money in, or with a Dr/Cr column) or debit and credit columns
// (debit = money out). Description, reference and balance are optional. Amounts may carry thousands
// separators, a currency, parentheses for negatives and a CR/DR suffix.
func parseStatementCSV(data string, dateFormat string) (parsedStatement, error) {
	var out parsedStatement
	data = strings.TrimPrefix(data, "\ufeff")
	if strings.TrimSpace(data) == "" {
		return out, csvError(nil, "The statement file is empty.")
	}
	r := csv.NewReader(strings.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.TrimLeadingSpace = true
	r.Comma = detectDelimiter(data)
	header, err := r.Read()
	if err != nil {
		return out, csvError(nil, "The header row cannot be read: %v", err)
	}
	cols := map[string]int{}
	for i, h := range header {
		n := normalizeHeader(h)
		for role, names := range csvAliases {
			if _, taken := cols[role]; taken {
				continue
			}
			for _, a := range names {
				if n == a {
					cols[role] = i
					break
				}
			}
		}
	}
	_, hasAmount := cols["amount"]
	_, hasDebit := cols["debit"]
	_, hasCredit := cols["credit"]
	if _, ok := cols["date"]; !ok || (!hasAmount && !(hasDebit || hasCredit)) {
		return out, csvError(map[string]string{"csv": "header needs date, and amount or debit/credit"},
			"The header row needs a date column and an amount column (or debit and credit columns); found: %s.", strings.Join(header, ", "))
	}

	type raw struct {
		lineNo                      int
		date, desc, ref, bal        string
		amount, debit, credit, drcr string
	}
	var rows []raw
	cell := func(rec []string, role string) string {
		if i, ok := cols[role]; ok && i < len(rec) {
			return strings.TrimSpace(rec[i])
		}
		return ""
	}
	for lineNo := 1; ; lineNo++ {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, csvError(map[string]string{fmt.Sprintf("line %d", lineNo): err.Error()}, "Line %d cannot be read.", lineNo)
		}
		blank := true
		for _, c := range rec {
			blank = blank && strings.TrimSpace(c) == ""
		}
		if blank {
			continue
		}
		rows = append(rows, raw{lineNo: lineNo, date: cell(rec, "date"), desc: cell(rec, "description"), ref: cell(rec, "reference"),
			bal: cell(rec, "balance"), amount: cell(rec, "amount"), debit: cell(rec, "debit"), credit: cell(rec, "credit"), drcr: cell(rec, "drcr")})
		if len(rows) > MaxStatementLines {
			return out, csvError(map[string]string{"csv": fmt.Sprintf("at most %d lines", MaxStatementLines)},
				"The statement has more than %d lines; import it in parts.", MaxStatementLines)
		}
	}

	// Rows without an amount (opening/closing balance rows) are skipped before the date format is
	// chosen, so a "Balance b/f" row with a text date does not decide it.
	var dates []string
	for _, x := range rows {
		if x.amount != "" || x.debit != "" || x.credit != "" {
			dates = append(dates, x.date)
		}
	}
	layout, name, err := chooseDateLayout(dates, dateFormat)
	if err != nil {
		return out, err
	}
	out.Format = name

	errs := map[string]string{}
	fail := func(lineNo int, format string, args ...any) {
		if len(errs) < maxCSVErrors {
			errs[fmt.Sprintf("line %d", lineNo)] = fmt.Sprintf(format, args...)
		}
	}
	seen := map[string]int{}
	for _, x := range rows {
		var amt dec.Decimal
		switch {
		case x.amount != "":
			v, err := parseStatementAmount(x.amount)
			if err != nil {
				fail(x.lineNo, "amount %q is not a number", x.amount)
				continue
			}
			if d := strings.ToLower(normalizeHeader(x.drcr)); d == "dr" || d == "d" || d == "debit" || d == "withdrawal" {
				v = v.Abs().Neg()
			} else if d == "cr" || d == "c" || d == "credit" || d == "deposit" {
				v = v.Abs()
			}
			amt = v
		case x.debit != "" || x.credit != "":
			dr, cr := dec.Zero, dec.Zero
			var err error
			if x.debit != "" {
				if dr, err = parseStatementAmount(x.debit); err != nil {
					fail(x.lineNo, "debit %q is not a number", x.debit)
					continue
				}
			}
			if x.credit != "" {
				if cr, err = parseStatementAmount(x.credit); err != nil {
					fail(x.lineNo, "credit %q is not a number", x.credit)
					continue
				}
			}
			amt = cr.Abs().Sub(dr.Abs())
		}
		amt = dec.Money(amt)
		if amt.IsZero() {
			out.Skipped++
			continue
		}
		d, err := time.Parse(layout, x.date)
		if err != nil {
			fail(x.lineNo, "date %q does not match %s", x.date, name)
			continue
		}
		line := stmtLine{LineNo: x.lineNo, Date: d, Description: x.desc, Reference: x.ref, Amount: amt}
		if x.bal != "" {
			b, err := parseStatementAmount(x.bal)
			if err != nil {
				fail(x.lineNo, "balance %q is not a number", x.bal)
				continue
			}
			b = dec.Money(b)
			line.Balance = &b
		}
		base := strings.Join([]string{d.Format(dateLayout), amt.StringFixed(4), strings.ToLower(x.desc), strings.ToLower(x.ref), x.bal}, "|")
		seen[base]++
		sum := sha256.Sum256([]byte(base + "|" + strconv.Itoa(seen[base])))
		line.Fingerprint = hex.EncodeToString(sum[:])
		out.Lines = append(out.Lines, line)
	}
	if len(errs) > 0 {
		return parsedStatement{}, csvError(errs, "%d line(s) of the statement cannot be read.", len(errs))
	}
	if len(out.Lines) == 0 {
		return out, csvError(map[string]string{"csv": "no lines with an amount"}, "The statement has no lines with an amount.")
	}
	sort.SliceStable(out.Lines, func(a, b int) bool { return out.Lines[a].Date.Before(out.Lines[b].Date) })
	return out, nil
}

func detectDelimiter(data string) rune {
	first := data
	if i := strings.IndexAny(data, "\r\n"); i >= 0 {
		first = data[:i]
	}
	best, n := ',', strings.Count(first, ",")
	for _, d := range []rune{';', '\t', '|'} {
		if c := strings.Count(first, string(d)); c > n {
			best, n = d, c
		}
	}
	return best
}

func chooseDateLayout(dates []string, name string) (layout, chosen string, err error) {
	if name != "" {
		for _, f := range statementDateFormats {
			if strings.EqualFold(f.name, name) {
				return f.layout, f.name, nil
			}
		}
		names := make([]string, len(statementDateFormats))
		for i, f := range statementDateFormats {
			names[i] = f.name
		}
		return "", "", apperr.Validation("invalid_date_format", "date_format must be one of %s.", strings.Join(names, ", "))
	}
	for _, f := range statementDateFormats {
		ok := len(dates) > 0
		for _, d := range dates {
			if _, err := time.Parse(f.layout, d); err != nil {
				ok = false
				break
			}
		}
		if ok {
			return f.layout, f.name, nil
		}
	}
	return "", "", csvError(map[string]string{"date_format": "not recognised"},
		"The dates of the statement are in no known format; send date_format (for example DD/MM/YYYY).")
}

// parseStatementAmount reads "1,234.50", "(1,234.50)", "-1234.5", "1,234.50 CR", "Rs. 1,234.50 DR".
func parseStatementAmount(s string) (dec.Decimal, error) {
	s = strings.TrimSpace(s)
	neg := false
	up := strings.ToUpper(s)
	switch {
	case strings.HasSuffix(up, "DR"):
		neg, s = true, s[:len(s)-2]
	case strings.HasSuffix(up, "CR"):
		s = s[:len(s)-2]
	}
	s = strings.TrimSpace(s)
	// A currency written before the number ("Rs. 1,000", "PKR 500"): drop it with its dot.
	if t := strings.TrimLeftFunc(s, unicode.IsLetter); t != s {
		s = strings.TrimLeft(t, ". ")
	}
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg, s = !neg, s[1:len(s)-1]
	}
	var b bytes.Buffer
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r == '.', r == '-', r == '+':
			b.WriteRune(r)
		case r == ',' || r == ' ' || r == '\u00a0' || r == '\'':
			// thousands separators
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '$' || r == '£' || r == '€' || r == '₨':
			// currency marks (Rs., PKR, $)
		default:
			return dec.Zero, fmt.Errorf("bad character %q", r)
		}
	}
	if b.Len() == 0 {
		return dec.Zero, errors.New("no digits")
	}
	v, err := decimal.NewFromString(b.String())
	if err != nil {
		return dec.Zero, err
	}
	if neg {
		v = v.Neg()
	}
	return v, nil
}
