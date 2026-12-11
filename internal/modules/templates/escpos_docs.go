package templates

import (
	"encoding/json"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

// ESC/POS layouts of the documents that are not trade documents: payment receipts, statements
// (khata slips), payslips and pick lists. They share the company block and footer of ReceiptESCPOS.

// hasESCPOS reports whether a document type can be printed as ESC/POS. Labels go to label
// printers through /labels/print.
func hasESCPOS(docType string) bool {
	switch docType {
	case DocPayment, DocStatement, DocPayslip, DocPickList, DocPackingSlip, DocXReport, DocZReport, DocKOT:
		return true
	}
	return isTradeDoc(docType)
}

// ESCPOSFor builds the ESC/POS job of a document from its loader's value (a contract value, a
// pointer to one, or a map in the same shape).
func ESCPOSFor(docType string, v any, opt ESCPOSOptions) ([]byte, error) {
	switch {
	case isTradeDoc(docType):
		d, err := asContract[Document](v)
		if err != nil {
			return nil, err
		}
		return ReceiptESCPOS(d, opt), nil
	case docType == DocPayment:
		p, err := asContract[Payment](v)
		if err != nil {
			return nil, err
		}
		return PaymentESCPOS(p, opt), nil
	case docType == DocStatement:
		s, err := asContract[Statement](v)
		if err != nil {
			return nil, err
		}
		return StatementESCPOS(s, opt), nil
	case docType == DocPayslip:
		p, err := asContract[Payslip](v)
		if err != nil {
			return nil, err
		}
		return PayslipESCPOS(p, opt), nil
	case docType == DocPickList:
		p, err := asContract[PickList](v)
		if err != nil {
			return nil, err
		}
		return PickListESCPOS(p, opt), nil
	case docType == DocPackingSlip:
		p, err := asContract[PackingSlip](v)
		if err != nil {
			return nil, err
		}
		return PackingSlipESCPOS(p, opt), nil
	case docType == DocXReport || docType == DocZReport:
		r, err := asContract[ShiftReport](v)
		if err != nil {
			return nil, err
		}
		return ShiftReportESCPOS(r, opt), nil
	case docType == DocKOT:
		k, err := asContract[KOT](v)
		if err != nil {
			return nil, err
		}
		return KOTESCPOS(k, opt), nil
	}
	return nil, apperr.Validation("bad_output", "ESC/POS printing is not available for %s; print it as html or pdf", docType)
}

// asContract reads a loader value as the contract T: T and *T are used as they are, anything else
// goes through JSON.
func asContract[T any](v any) (T, error) {
	switch x := v.(type) {
	case T:
		return x, nil
	case *T:
		if x != nil {
			return *x, nil
		}
	}
	var out T
	b, err := json.Marshal(decimalsAsNumbers(v))
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if err != nil {
		return out, apperr.Validation("bad_print_data", "The document data does not match its contract: %s", err.Error())
	}
	return out, nil
}

// decimalsAsNumbers writes the decimals of a normalized map (Normalize turns every int into a
// decimal) as JSON numbers, not strings, so they decode into int fields as well as decimal ones.
func decimalsAsNumbers(v any) any {
	switch x := v.(type) {
	case decimal.Decimal:
		return json.Number(x.String())
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = decimalsAsNumbers(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = decimalsAsNumbers(e)
		}
		return out
	}
	return v
}

// asDocument reads a loader value as the trade document contract.
func asDocument(v any) (Document, error) { return asContract[Document](v) }

// PaymentESCPOS prints a payment receipt (or voucher) on a receipt roll.
func PaymentESCPOS(p Payment, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(p.Locale, opt)
	e := j.e
	amountW := j.amountWidth()
	who := "Received from"
	if p.Direction == "out" {
		who = "Paid to"
	}
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, p.Header)
		e.Align(AlignCenter).Bold(true).Line(firstNonEmpty(p.Title, "Payment Receipt")).Bold(false).Align(AlignLeft)
		e.LeftRight(p.DocNo, j.date(p.Date))
		e.Line(who + ":")
		j.wrapped(p.Party.Name)
		if p.Party.Phone != "" {
			e.Line("Tel: " + p.Party.Phone)
		}
		e.Rule('-')
		e.LeftRight("Method", p.Method)
		if p.Reference != "" {
			e.LeftRight("Reference", p.Reference)
		}
		e.Bold(true).Size(false, true).LeftRight("AMOUNT", j.money(p.Amount)).Size(false, false).Bold(false)
		if p.AmountWords != "" {
			j.wrapped(p.AmountWords)
		}
		if len(p.Allocations) > 0 {
			e.Rule('-').Line("Applied to:")
			for _, a := range p.Allocations {
				e.Row(Column{Text: "  " + a.DocNo + " " + j.date(a.DocDate)}, Column{Text: j.money(a.Amount), Width: amountW, Align: AlignRight})
			}
		}
		if p.Unallocated.IsPositive() {
			e.LeftRight("Advance (unallocated)", j.money(p.Unallocated))
		}
		e.Rule('-')
		e.LeftRight("Balance before", j.money(p.BalanceBefore))
		e.Bold(true).LeftRight("Balance after", j.money(p.BalanceAfter)).Bold(false)
		if p.CollectedBy != "" {
			e.Line("Received by: " + p.CollectedBy)
		}
		if p.Notes != "" {
			j.wrapped(p.Notes)
		}
		e.Feed(2).Line("Signature: " + strings.Repeat("_", max(j.opt.Width-11, 4)))
		j.finish(p.DocNo, p.Company.Footer)
	}
	return e.Bytes()
}

// StatementESCPOS prints a party's statement (khata) on a receipt roll: opening balance, one line
// per entry with the running balance, closing balance and aging.
func StatementESCPOS(s Statement, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(s.Locale, opt)
	e := j.e
	amountW := j.amountWidth()
	signed := func(d, c decimal.Decimal) string {
		if c.IsPositive() {
			return "-" + j.money(c)
		}
		return j.money(d)
	}
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, s.Header)
		e.Align(AlignCenter).Bold(true).Line(firstNonEmpty(s.Title, "Statement of Account")).Bold(false).Align(AlignLeft)
		j.wrapped(s.Party.Name)
		if s.Party.Phone != "" {
			e.Line("Tel: " + s.Party.Phone)
		}
		e.Line(j.date(s.Period.From) + " - " + j.date(s.Period.To))
		e.Rule('-')
		e.LeftRight("Opening balance", j.money(s.OpeningBalance))
		for _, r := range s.Rows {
			e.Line(j.date(r.Date) + " " + r.DocNo)
			e.Row(Column{Text: "  " + signed(r.Debit, r.Credit)}, Column{Text: j.money(r.Balance), Width: amountW, Align: AlignRight})
		}
		e.Rule('-')
		e.LeftRight("Total debit", j.money(s.TotalDebit))
		e.LeftRight("Total credit", j.money(s.TotalCredit))
		e.Bold(true).Size(false, true).LeftRight("BALANCE", j.money(s.ClosingBalance)).Size(false, false).Bold(false)
		a := s.Aging
		if !a.D1_30.Add(a.D31_60).Add(a.D61_90).Add(a.D90Plus).IsZero() {
			e.Rule('-').Line("Overdue:")
			e.LeftRight("  Not due", j.money(a.NotDue))
			e.LeftRight("  1-30 days", j.money(a.D1_30))
			e.LeftRight("  31-60 days", j.money(a.D31_60))
			e.LeftRight("  61-90 days", j.money(a.D61_90))
			e.LeftRight("  Over 90 days", j.money(a.D90Plus))
		}
		if s.Notes != "" {
			j.wrapped(s.Notes)
		}
		j.finish("", s.Company.Footer)
	}
	return e.Bytes()
}

// PayslipESCPOS prints a payslip on a receipt roll (for workers paid in cash at the gate).
func PayslipESCPOS(p Payslip, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(p.Locale, opt)
	e := j.e
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, p.Header)
		e.Align(AlignCenter).Bold(true).Line(firstNonEmpty(p.Title, "Payslip")).Bold(false).Align(AlignLeft)
		e.LeftRight(p.DocNo, j.date(p.Period.From)+" - "+j.date(p.Period.To))
		e.Line(p.Employee.No + " " + p.Employee.Name)
		if dd := strings.Trim(p.Employee.Department+" / "+p.Employee.Designation, " /"); dd != "" {
			j.wrapped(dd)
		}
		if !p.Attendance.Present.IsZero() || !p.Attendance.Absent.IsZero() {
			e.Line("Present " + j.qty(p.Attendance.Present) + "  Absent " + j.qty(p.Attendance.Absent) + "  Leave " + j.qty(p.Attendance.Leave))
		}
		e.Rule('-').Bold(true).Line("Earnings").Bold(false)
		for _, x := range p.Earnings {
			e.LeftRight("  "+x.Name, j.money(x.Amount))
		}
		e.LeftRight("Gross pay", j.money(p.Gross))
		if len(p.Deductions) > 0 {
			e.Bold(true).Line("Deductions").Bold(false)
			for _, x := range p.Deductions {
				e.LeftRight("  "+x.Name, j.money(x.Amount))
			}
			e.LeftRight("Total deductions", j.money(p.TotalDeductions))
		}
		e.Rule('-')
		e.Bold(true).Size(false, true).LeftRight("NET PAY", j.money(p.Net)).Size(false, false).Bold(false)
		if p.NetWords != "" {
			j.wrapped(p.NetWords)
		}
		e.Feed(2).Line("Signature: " + strings.Repeat("_", max(j.opt.Width-11, 4)))
		j.finish("", p.Company.Footer)
	}
	return e.Bytes()
}

// PickListESCPOS prints a wave's pick list in walking order, one stop per line with a tick box.
func PickListESCPOS(p PickList, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(p.Locale, opt)
	e := j.e
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, p.Header)
		e.Align(AlignCenter).Bold(true).Line(firstNonEmpty(p.Title, "Pick List")).Bold(false).Align(AlignLeft)
		e.LeftRight(p.WaveNo, j.date(p.Date))
		if p.Warehouse != "" {
			e.Line("Warehouse: " + p.Warehouse)
		}
		if p.Picker != "" {
			e.Line("Picker: " + p.Picker)
		}
		if p.Orders != "" {
			j.wrapped("Orders: " + p.Orders)
		}
		e.Rule('-')
		total := decimal.Zero
		for _, l := range p.Lines {
			box := "[ ]"
			if l.Picked {
				box = "[x]"
			}
			e.Bold(true).Line(box + " " + l.Bin).Bold(false)
			j.wrapped("    " + l.Code + " " + l.Item)
			q := "    " + j.qty(l.Qty) + " " + l.UOM
			if l.LotNo != "" {
				q += "  lot " + l.LotNo
			}
			if l.Order != "" {
				q += "  " + l.Order
			}
			e.Line(q)
			total = total.Add(l.Qty)
		}
		e.Rule('-')
		e.Bold(true).LeftRight("Stops "+j.qty(decimal.NewFromInt(int64(len(p.Lines)))), "Qty "+j.qty(total)).Bold(false)
		if p.Notes != "" {
			j.wrapped(p.Notes)
		}
		j.finish(p.WaveNo, "")
	}
	return e.Bytes()
}
