package acct

import (
	"strings"
	"testing"
	"time"

	"github.com/erp/erp/internal/shared/apperr"
)

// TestParseStatementCSV covers the statement CSV reader: header aliases, debit/credit or signed
// amount columns, a Dr/Cr column, amount formats, date-format detection, skipped balance rows,
// per-line errors and duplicate-safe fingerprints. It needs no database.
func TestParseStatementCSV(t *testing.T) {
	// Debit/credit columns, DD/MM/YYYY detected, an opening-balance row without amount skipped.
	p, err := parseStatementCSV("\ufeffTxn Date,Narration,Chq No.,Withdrawal,Deposit,Balance\r\n"+
		",Opening Balance,,,,\"10,000.00\"\r\n"+
		"03/04/2026,IBFT FROM ALI,,,\"1,500.00\",\"11,500.00\"\r\n"+
		"13/04/2026,CHQ PAID,700001,600.00,,\"10,900.00\"\r\n"+
		"\r\n"+
		"13/04/2026,CHQ PAID,700001,600.00,,\"10,900.00\"\r\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Format != "DD/MM/YYYY" || p.Skipped != 1 || len(p.Lines) != 3 {
		t.Fatalf("parsed: format %s, skipped %d, %d lines", p.Format, p.Skipped, len(p.Lines))
	}
	l := p.Lines[0]
	if !l.Date.Equal(time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC)) || l.Amount.String() != "1500" || l.Description != "IBFT FROM ALI" ||
		l.Balance == nil || l.Balance.String() != "11500" {
		t.Fatalf("line 1: %+v", l)
	}
	if p.Lines[1].Amount.String() != "-600" || p.Lines[1].Reference != "700001" {
		t.Fatalf("line 2: %+v", p.Lines[1])
	}
	// Two identical rows: two lines with different fingerprints, stable across parses.
	if p.Lines[1].Fingerprint == p.Lines[2].Fingerprint {
		t.Fatal("identical rows share a fingerprint")
	}
	q, _ := parseStatementCSV("Txn Date,Narration,Chq No.,Withdrawal,Deposit,Balance\n"+
		"13/04/2026,CHQ PAID,700001,600.00,,\"10,900.00\"\n", "")
	if q.Lines[0].Fingerprint != p.Lines[1].Fingerprint {
		t.Fatal("the same row parsed twice has a different fingerprint")
	}

	// Signed amount with a Dr/Cr column, semicolons, MM/DD/YYYY detected from a day above 12.
	p, err = parseStatementCSV("Date;Description;Amount;Dr/Cr\n04/13/2026;Fee;25.00;DR\n04/14/2026;Profit;7.5;CR\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Format != "MM/DD/YYYY" || p.Lines[0].Amount.String() != "-25" || p.Lines[1].Amount.String() != "7.5" {
		t.Fatalf("dr/cr file: %s %+v", p.Format, p.Lines)
	}
	// An explicit format wins over detection.
	p, err = parseStatementCSV("Date,Amount\n03/04/2026,10\n", "mm/dd/yyyy")
	if err != nil || !p.Lines[0].Date.Equal(time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("explicit format: %v %+v", err, p.Lines)
	}
	p, err = parseStatementCSV("Value Date,Particulars,Amount\n5-Jan-2027,Salary,\"(1,234.50)\"\n6-JAN-2027,Refund,99 CR\n", "")
	if err != nil || p.Format != "DD-MON-YYYY" || p.Lines[0].Amount.String() != "-1234.5" || p.Lines[1].Amount.String() != "99" {
		t.Fatalf("DD-MON-YYYY: %v %s %+v", err, p.Format, p.Lines)
	}

	// Amount formats.
	for in, want := range map[string]string{
		"1,234.50": "1234.5", "(1,234.50)": "-1234.5", "-12": "-12", "Rs. 1,000": "1000", "PKR 5,000.25 DR": "-5000.25",
		"250 CR": "250", "1 000,00": "100000",
	} {
		got, err := parseStatementAmount(in)
		if err != nil || got.String() != want {
			t.Fatalf("amount %q: %v %v, want %s", in, got, err, want)
		}
	}
	if _, err := parseStatementAmount("12#4"); err == nil {
		t.Fatal("12#4 read as an amount")
	}

	// Errors: every bad line is named; a file without the needed columns; an empty file; bad format.
	_, err = parseStatementCSV("Date,Amount\n2027-01-05,abc\n2027-01-06,10\n2027-13-40,5\n", "YYYY-MM-DD")
	var e *apperr.Error
	if err == nil || !asAppErr(err, &e) || e.Code != "invalid_csv" || e.Fields["line 1"] == "" || e.Fields["line 3"] == "" || e.Fields["line 2"] != "" {
		t.Fatalf("bad lines: %v", err)
	}
	if _, err := parseStatementCSV("When,What\n2027-01-05,x\n", ""); apperr.Code(err) != "invalid_csv" {
		t.Fatalf("missing columns: %v", err)
	}
	if _, err := parseStatementCSV("  ", ""); apperr.Code(err) != "invalid_csv" {
		t.Fatalf("empty file: %v", err)
	}
	if _, err := parseStatementCSV("Date,Amount\n2027-01-05,1\n", "YYYYMMDD"); apperr.Code(err) != "invalid_date_format" {
		t.Fatalf("unknown format: %v", err)
	}
	if _, err := parseStatementCSV("Date,Amount\n2027/31/31,1\n", ""); apperr.Code(err) != "invalid_csv" {
		t.Fatalf("undetectable dates: %v", err)
	}
	big := "Date,Amount\n" + strings.Repeat("2027-01-05,1\n", MaxStatementLines+1)
	if _, err := parseStatementCSV(big, ""); apperr.Code(err) != "invalid_csv" {
		t.Fatalf("too many lines: %v", err)
	}
	if normalizeHeader(" Chq. No ") != "chq no" || normalizeHeader("Dr/Cr") != "dr cr" {
		t.Fatal("header normalisation")
	}
}

func asAppErr(err error, target **apperr.Error) bool {
	e, ok := err.(*apperr.Error)
	if ok {
		*target = e
	}
	return ok
}
