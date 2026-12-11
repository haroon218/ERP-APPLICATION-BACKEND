package sales

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/shared/dec"
)

// Output tax on sales documents (ADR-0011, migration 0026).
//
// A line's amounts keep their meaning with tax: line_total is the line without tax, and profit,
// the below-cost check, the salesperson's commission and the daily summary are worked out on it.
// The tax of a line is tax_amount; the document's tax is tax_total, and total is what the customer
// pays (lines + tax + rounding).
//
// When prices include tax the unit price stays as entered (the shelf price the customer saw) and
// prices_include_tax says how to read it; line_total is the net that Calc takes out of it.
//
// A line takes tax_group_id: nil resolves it (line → item → category → customer → company
// default), a pointer to the zero uuid means no tax. A document where nothing resolves to a group
// has no tax, no register entries and posts exactly as it did before tax existed.
//
// Withholding is not applied on sales: a customer that withholds tax pays it through the receipt.

// taxLine is one document line to tax.
type taxLine struct {
	itemID     uuid.UUID
	categoryID uuid.UUID
	groupID    *uuid.UUID
	// amount is the line after its discount: without tax, or with it when prices include tax.
	amount dec.Decimal
}

// docTax is the output tax of one document.
type docTax struct {
	inclusive bool
	calc      tax.Result
	groups    []uuid.UUID // per line: the group charged (uuid.Nil: no tax)
}

// calcSalesTax resolves the tax group of every line as of date and calculates the document.
// docInclusive is the document's own "prices include tax" (nil: the company setting).
func calcSalesTax(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, date time.Time, docInclusive *bool, lines []taxLine) (docTax, error) {
	var out docTax
	rz, err := tax.NewResolver(ctx, tx, companyID, tax.Sales, date)
	if err != nil {
		return out, err
	}
	out.inclusive = rz.Inclusive(docInclusive)
	inputs := make([]tax.LineInput, len(lines))
	out.groups = make([]uuid.UUID, len(lines))
	for i, l := range lines {
		rv, err := rz.Line(ctx, tax.LineRef{ItemID: l.itemID, CategoryID: l.categoryID, PartyID: partyID, GroupID: l.groupID})
		if err != nil {
			return out, err
		}
		inputs[i], out.groups[i] = rv.Input(l.amount, out.inclusive), rv.GroupID
	}
	out.calc = tax.Calc(inputs, rz.Mode(out.inclusive, nil))
	return out, nil
}

// taxed reports whether some line is under a tax group (even one that charges nothing: an exempt
// customer or a zero-rated code still goes to the register).
func (d docTax) taxed() bool {
	for _, g := range d.groups {
		if g != uuid.Nil {
			return true
		}
	}
	return false
}

// line returns the net amount and tax of line i.
func (d docTax) line(i int) (net, taxAmt dec.Decimal) {
	lr := d.calc.Lines[i]
	return lr.Net, lr.Tax
}

// entries returns the register entries of the document (none when no line has a group).
func (d docTax) entries(lineIDs []uuid.UUID) []tax.Entry {
	if !d.taxed() {
		return nil
	}
	return d.calc.Entries(tax.DirectionOutput, lineIDs)
}

// groupPtr turns a stored group (uuid.Nil: none) into a line's tax_group_id: a pointer to the zero
// uuid when the line had no tax, so it is not resolved again.
func groupPtr(g uuid.UUID) *uuid.UUID {
	return &g
}

// entriesByLine groups register entries by the document line they belong to.
func entriesByLine(entries []tax.Entry) map[uuid.UUID][]tax.Entry {
	out := map[uuid.UUID][]tax.Entry{}
	for _, e := range entries {
		out[e.SourceLineID] = append(out[e.SourceLineID], e)
	}
	return out
}

// entriesTax is the tax of register entries (withholding is not tax).
func entriesTax(entries []tax.Entry) dec.Decimal {
	t, _, _, _ := tax.Sum(entries)
	return t
}

// TaxTotal is the tax of one code on a document (for the invoice and the receipt).
type TaxTotal struct {
	CodeID uuid.UUID   `json:"tax_code_id"`
	Code   string      `json:"code"`
	Rate   dec.Decimal `json:"rate"` // percent
	Base   dec.Decimal `json:"base"`
	Amount dec.Decimal `json:"amount"`
}

// codeTotals adds up register entries per code and rate, in the order the codes first appear.
func codeTotals(entries []tax.Entry) []TaxTotal {
	type key struct {
		code uuid.UUID
		rate string
	}
	var out []TaxTotal
	at := map[key]int{}
	for _, e := range entries {
		if e.Kind != tax.KindTax {
			continue
		}
		k := key{e.CodeID, e.Rate.String()}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, TaxTotal{CodeID: e.CodeID, Code: e.Code, Rate: e.Rate})
		}
		out[i].Base, out[i].Amount = out[i].Base.Add(e.Base), out[i].Amount.Add(e.Amount)
	}
	return out
}
