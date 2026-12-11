// Package tax is the tax engine (docs/11-accounting.md §8).
//
//   - Tax codes (GST 17 %, a 3 % further tax, 4.5 % withholding) with rates that change on dates,
//     a treatment (standard, zero-rated, exempt), compound and recoverable flags and account overrides.
//   - Tax groups: the codes charged together on a line, in order.
//   - Company settings: rounding per line or per document, decimals, prices including tax, defaults.
//   - Resolution of a line's group: the line itself → item → item category (and its parents) →
//     party → company default. An exempt party is charged no tax; the line is recorded as exempt.
//   - Calc: the pure calculation of a document, exact to the last unit (ADR-0005: totals are the truth).
//   - The tax register (acct.tax_entries) and the journal lines that book it (PostingLines).
//
// The tables are in the acct schema (migration 0022); amounts are decimal, never float.
package tax

import (
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/dec"
)

// Treatments of a tax code.
const (
	TreatmentStandard  = "standard"   // charged at its rate
	TreatmentZeroRated = "zero_rated" // taxable at 0 % (reported as zero-rated supplies)
	TreatmentExempt    = "exempt"     // outside tax (reported as exempt supplies)
)

// Kinds of tax code.
const (
	KindTax         = "tax"         // output tax on sales, input tax on purchases
	KindWithholding = "withholding" // deducted from a payment and owed to the tax authority
)

// Rounding modes (company setting).
const (
	RoundLine     = "line"     // every line's tax is rounded; the document tax is their sum
	RoundDocument = "document" // the document tax per code is rounded once and spread over the lines
)

// Bases of a withholding code.
const (
	BaseGross = "gross" // amount including tax (default)
	BaseNet   = "net"   // amount excluding tax
)

// Directions of the tax register.
const (
	DirectionOutput = "output" // sales: tax we owe
	DirectionInput  = "input"  // purchases: tax we can claim back
)

// Component is one tax code of a group as it applies on a date.
type Component struct {
	CodeID      uuid.UUID   `json:"tax_code_id"`
	Code        string      `json:"code"`
	Name        string      `json:"name"`
	Rate        dec.Decimal `json:"rate"` // percent
	Treatment   string      `json:"treatment"`
	Compound    bool        `json:"compound"`    // on the base plus the components before it
	Recoverable bool        `json:"recoverable"` // input tax that can be claimed back
	// Account overrides (uuid.Nil uses the role).
	SalesAccountID    uuid.UUID `json:"sales_account_id"`
	PurchaseAccountID uuid.UUID `json:"purchase_account_id"`
}

// charged reports whether the component adds tax (standard treatment, positive rate).
func (c Component) charged() bool { return c.Treatment == TreatmentStandard && c.Rate.IsPositive() }

// Withholding is the withholding tax that applies to a document.
type Withholding struct {
	CodeID    uuid.UUID   `json:"tax_code_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Rate      dec.Decimal `json:"rate"` // percent
	Base      string      `json:"base"` // gross (default) or net
	AccountID uuid.UUID   `json:"account_id"`
}

// LineInput is one line to calculate.
type LineInput struct {
	// Amount of the line after discounts: excluding tax, or including it when the line (or the
	// whole document, Mode.Inclusive) is priced with tax.
	Amount     dec.Decimal
	Inclusive  bool
	Components []Component // none: the line has no tax
	// Exempt records the components with no tax (the party is exempt).
	Exempt bool
}

// Mode is how a document is calculated.
type Mode struct {
	Inclusive bool   // every amount includes tax
	Rounding  string // line (default) or document
	Decimals  int32  // tax is rounded to this many decimals (0–4)
	// Withholding, when set, is computed on every line and spread like tax.
	Withholding *Withholding
}

// LineTax is the tax of one component on one line.
type LineTax struct {
	Component
	Base   dec.Decimal `json:"base"` // what the component was computed on
	Amount dec.Decimal `json:"amount"`
}

// LineResult is a calculated line. Net + Tax = Gross; Recoverable + NonRecoverable = Tax.
type LineResult struct {
	Net            dec.Decimal `json:"net"`
	Tax            dec.Decimal `json:"tax"`
	Gross          dec.Decimal `json:"gross"`
	Recoverable    dec.Decimal `json:"recoverable"`
	NonRecoverable dec.Decimal `json:"non_recoverable"`
	Withholding    dec.Decimal `json:"withholding"`
	Taxes          []LineTax   `json:"taxes"`
}

// CodeTotal is the tax of one code over the document.
type CodeTotal struct {
	Component
	Base   dec.Decimal `json:"base"`
	Amount dec.Decimal `json:"amount"`
}

// Result is a calculated document. Every total is the exact sum of its lines.
type Result struct {
	Lines          []LineResult `json:"lines"`
	Net            dec.Decimal  `json:"net"`
	Tax            dec.Decimal  `json:"tax"`
	Gross          dec.Decimal  `json:"gross"`
	Recoverable    dec.Decimal  `json:"recoverable"`
	NonRecoverable dec.Decimal  `json:"non_recoverable"`
	Withholding    dec.Decimal  `json:"withholding"`
	Payable        dec.Decimal  `json:"payable"` // Gross − Withholding
	Taxes          []CodeTotal  `json:"taxes"`
	// WithholdingCode is the withholding that was applied (nil when none).
	WithholdingCode *Withholding `json:"withholding_code,omitempty"`
}

var hundred = decimal.NewFromInt(100)

// Calc calculates the tax of a document. It does no I/O.
//
// Exclusive line: tax = round(base × rate). Inclusive line: base = round(gross / (1 + total rate)),
// tax = gross − base, split over the components in proportion. A compound component is computed on
// the base plus the components before it. With document rounding each code's tax is rounded once
// for the whole document and spread over the lines with the largest-remainder method, so the line
// taxes always add up to the document tax. Withholding follows the same rounding.
func Calc(lines []LineInput, m Mode) Result {
	scale := m.Decimals
	if scale < 0 {
		scale = 0
	}
	if scale > 4 {
		scale = 4
	}
	n := len(lines)
	res := Result{Lines: make([]LineResult, n)}
	type work struct {
		amount    dec.Decimal // as entered, money-rounded
		inclusive bool
		comps     []Component
		exact     []dec.Decimal // unrounded tax per component
	}
	ws := make([]work, n)
	for i, l := range lines {
		w := work{amount: dec.Money(l.Amount), inclusive: m.Inclusive || l.Inclusive, comps: l.Components}
		w.exact = make([]dec.Decimal, len(w.comps))
		if len(w.comps) > 0 {
			factors, total := factors(w.comps, l.Exempt)
			base := w.amount
			if w.inclusive {
				base = w.amount.DivRound(total.Add(decimal.NewFromInt(1)), 16)
			}
			for k := range w.comps {
				w.exact[k] = base.Mul(factors[k])
			}
		}
		if l.Exempt {
			cs := make([]Component, len(w.comps))
			for k, c := range w.comps {
				c.Treatment = TreatmentExempt
				cs[k] = c
			}
			w.comps = cs
		}
		ws[i] = w
	}

	// Tax per line and component.
	amounts := make([][]dec.Decimal, n)
	for i := range ws {
		amounts[i] = make([]dec.Decimal, len(ws[i].comps))
	}
	if m.Rounding == RoundDocument {
		// Each code once for the document, spread by the exact amounts.
		type slot struct{ i, k int }
		var order []uuid.UUID
		slots := map[uuid.UUID][]slot{}
		for i, w := range ws {
			for k, c := range w.comps {
				if _, ok := slots[c.CodeID]; !ok {
					order = append(order, c.CodeID)
				}
				slots[c.CodeID] = append(slots[c.CodeID], slot{i, k})
			}
		}
		for _, code := range order {
			ss := slots[code]
			weights := make([]dec.Decimal, len(ss))
			total := dec.Zero
			for j, s := range ss {
				weights[j] = ws[s.i].exact[s.k]
				total = total.Add(weights[j])
			}
			shares := allocate(total.Round(scale), weights, scale)
			for j, s := range ss {
				amounts[s.i][s.k] = shares[j]
			}
		}
	} else {
		for i, w := range ws {
			if len(w.comps) == 0 {
				continue
			}
			if w.inclusive {
				_, total := factors(w.comps, lines[i].Exempt)
				net := w.amount.DivRound(total.Add(decimal.NewFromInt(1)), 16).Round(scale)
				if total.IsZero() {
					net = w.amount
				}
				amounts[i] = allocate(w.amount.Sub(net), w.exact, scale)
				continue
			}
			// Exclusive: in order, a compound component on the base plus the rounded taxes before it.
			prev := dec.Zero
			for k, c := range w.comps {
				base := w.amount
				if c.Compound {
					base = base.Add(prev)
				}
				t := dec.Zero
				if c.charged() {
					t = base.Mul(c.Rate).Div(hundred).Round(scale)
				}
				amounts[i][k] = t
				prev = prev.Add(t)
			}
		}
	}

	// Lines and totals.
	byCode := map[uuid.UUID]int{}
	for i, w := range ws {
		lr := LineResult{Taxes: make([]LineTax, len(w.comps))}
		for k := range w.comps {
			lr.Tax = lr.Tax.Add(amounts[i][k])
		}
		if w.inclusive {
			lr.Gross, lr.Net = w.amount, w.amount.Sub(lr.Tax)
		} else {
			lr.Net, lr.Gross = w.amount, w.amount.Add(lr.Tax)
		}
		prev := dec.Zero
		for k, c := range w.comps {
			base := lr.Net
			if c.Compound {
				base = base.Add(prev)
			}
			lt := LineTax{Component: c, Base: base, Amount: amounts[i][k]}
			lr.Taxes[k] = lt
			prev = prev.Add(lt.Amount)
			if c.Recoverable {
				lr.Recoverable = lr.Recoverable.Add(lt.Amount)
			} else {
				lr.NonRecoverable = lr.NonRecoverable.Add(lt.Amount)
			}
			j, ok := byCode[c.CodeID]
			if !ok {
				j = len(res.Taxes)
				byCode[c.CodeID] = j
				res.Taxes = append(res.Taxes, CodeTotal{Component: c})
			}
			res.Taxes[j].Base = res.Taxes[j].Base.Add(lt.Base)
			res.Taxes[j].Amount = res.Taxes[j].Amount.Add(lt.Amount)
		}
		res.Lines[i] = lr
	}

	// Withholding on each line's gross (or net), rounded like the tax.
	if wh := m.Withholding; wh != nil && wh.Rate.IsPositive() && n > 0 {
		res.WithholdingCode = wh
		bases := make([]dec.Decimal, n)
		exact := make([]dec.Decimal, n)
		total := dec.Zero
		for i, lr := range res.Lines {
			bases[i] = lr.Gross
			if wh.Base == BaseNet {
				bases[i] = lr.Net
			}
			exact[i] = bases[i].Mul(wh.Rate).Div(hundred)
			total = total.Add(exact[i])
		}
		if m.Rounding == RoundDocument {
			shares := allocate(total.Round(scale), exact, scale)
			for i := range res.Lines {
				res.Lines[i].Withholding = shares[i]
			}
		} else {
			for i := range res.Lines {
				res.Lines[i].Withholding = exact[i].Round(scale)
			}
		}
	}

	for _, lr := range res.Lines {
		res.Net = res.Net.Add(lr.Net)
		res.Tax = res.Tax.Add(lr.Tax)
		res.Gross = res.Gross.Add(lr.Gross)
		res.Recoverable = res.Recoverable.Add(lr.Recoverable)
		res.NonRecoverable = res.NonRecoverable.Add(lr.NonRecoverable)
		res.Withholding = res.Withholding.Add(lr.Withholding)
	}
	res.Payable = res.Gross.Sub(res.Withholding)
	return res
}

// factors returns the tax per unit of base of each component and their sum.
func factors(comps []Component, exempt bool) ([]dec.Decimal, dec.Decimal) {
	out := make([]dec.Decimal, len(comps))
	sum := dec.Zero
	for k, c := range comps {
		if exempt || !c.charged() {
			continue
		}
		r := c.Rate.Div(hundred)
		if c.Compound {
			r = r.Mul(sum.Add(decimal.NewFromInt(1)))
		}
		out[k] = r
		sum = sum.Add(r)
	}
	return out, sum
}

// allocate splits total over weights with the largest-remainder method (dec.Allocate) in units of
// 10^-scale, so a total rounded to two decimals is split into shares of two decimals. A total with
// more decimals than scale is split in units of 0.0001.
func allocate(total dec.Decimal, weights []dec.Decimal, scale int32) []dec.Decimal {
	if len(weights) == 0 {
		return nil
	}
	if scale < 4 && total.Equal(total.Round(scale)) {
		shift := 4 - scale
		out := dec.Allocate(total.Shift(-shift), weights)
		for i := range out {
			out[i] = out[i].Shift(shift)
		}
		return out
	}
	return dec.Allocate(dec.Money(total), weights)
}

// Share is the part of amount that belongs to part units after done units of whole were already
// taken, cumulative so the units that complete the whole take the exact remainder:
// Money(amount × (done+part)/whole) − Money(amount × done/whole).
func Share(amount, done, part, whole dec.Decimal) dec.Decimal {
	if whole.IsZero() {
		return dec.Zero
	}
	return dec.Money(amount.Mul(done.Add(part)).Div(whole)).Sub(dec.Money(amount.Mul(done).Div(whole)))
}
