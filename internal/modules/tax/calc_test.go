package tax

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/shared/dec"
)

func eq(t *testing.T, what string, got dec.Decimal, want string) {
	t.Helper()
	if !got.Equal(dec.S(want)) {
		t.Errorf("%s = %s, want %s", what, got, want)
	}
}

var (
	gst = Component{CodeID: uuid.New(), Code: "GST", Rate: dec.I(17), Treatment: TreatmentStandard, Recoverable: true}
	ft  = Component{CodeID: uuid.New(), Code: "FT", Rate: dec.I(3), Treatment: TreatmentStandard, Recoverable: false}
)

func line(amount string, cs ...Component) LineInput {
	return LineInput{Amount: dec.S(amount), Components: cs}
}

func TestCalcExclusive(t *testing.T) {
	r := Calc([]LineInput{line("1000", gst)}, Mode{Decimals: 2})
	eq(t, "net", r.Net, "1000")
	eq(t, "tax", r.Tax, "170")
	eq(t, "gross", r.Gross, "1170")
	eq(t, "payable", r.Payable, "1170")
	eq(t, "recoverable", r.Recoverable, "170")
	if len(r.Taxes) != 1 || !r.Taxes[0].Base.Equal(dec.I(1000)) || !r.Taxes[0].Amount.Equal(dec.I(170)) {
		t.Errorf("code totals = %+v", r.Taxes)
	}
	// A line without tax passes through.
	r = Calc([]LineInput{line("99.99")}, Mode{Decimals: 2})
	eq(t, "no tax gross", r.Gross, "99.99")
	eq(t, "no tax", r.Tax, "0")
	// A credit note is the same with the sign turned.
	r = Calc([]LineInput{line("-1000", gst)}, Mode{Decimals: 2})
	eq(t, "credit tax", r.Tax, "-170")
}

func TestCalcInclusive(t *testing.T) {
	r := Calc([]LineInput{line("1170", gst)}, Mode{Inclusive: true, Decimals: 2})
	eq(t, "net", r.Net, "1000")
	eq(t, "tax", r.Tax, "170")
	eq(t, "gross", r.Gross, "1170")

	// 100 including 17 %: base = round(100 / 1.17, 2) = 85.47, tax = 14.53.
	r = Calc([]LineInput{line("100", gst)}, Mode{Inclusive: true, Decimals: 2})
	eq(t, "net", r.Net, "85.47")
	eq(t, "tax", r.Tax, "14.53")

	// Two taxes in one inclusive price: 1200 at 17 % + 3 % → 1000 + 170 + 30.
	r = Calc([]LineInput{line("1200", gst, ft)}, Mode{Inclusive: true, Decimals: 2})
	eq(t, "net", r.Net, "1000")
	eq(t, "gst", r.Lines[0].Taxes[0].Amount, "170")
	eq(t, "ft", r.Lines[0].Taxes[1].Amount, "30")
	eq(t, "recoverable", r.Recoverable, "170")
	eq(t, "non-recoverable", r.NonRecoverable, "30")

	// One inclusive line in an exclusive document.
	in := line("117", gst)
	in.Inclusive = true
	r = Calc([]LineInput{in, line("100", gst)}, Mode{Decimals: 2})
	eq(t, "mixed net", r.Net, "200")
	eq(t, "mixed tax", r.Tax, "34")
}

func TestCalcCompound(t *testing.T) {
	c := ft
	c.Compound = true
	// Further tax on the base plus GST: (1000 + 170) × 3 % = 35.10.
	r := Calc([]LineInput{line("1000", gst, c)}, Mode{Decimals: 2})
	eq(t, "gst", r.Lines[0].Taxes[0].Amount, "170")
	eq(t, "ft", r.Lines[0].Taxes[1].Amount, "35.1")
	eq(t, "ft base", r.Lines[0].Taxes[1].Base, "1170")
	eq(t, "gross", r.Gross, "1205.1")
	// Inclusive the other way round.
	r = Calc([]LineInput{line("1205.10", gst, c)}, Mode{Inclusive: true, Decimals: 2})
	eq(t, "inclusive net", r.Net, "1000")
	eq(t, "inclusive ft", r.Lines[0].Taxes[1].Amount, "35.1")
}

// Three lines of 33.33 at 17 %: each is 5.6661 exactly. Per line each rounds to 5.67 (17.01);
// per document the tax is 17.00 and the lines get 5.67, 5.67 and 5.66, adding up exactly.
func TestCalcRoundingThreeLines(t *testing.T) {
	lines := []LineInput{line("33.33", gst), line("33.33", gst), line("33.33", gst)}
	r := Calc(lines, Mode{Rounding: RoundLine, Decimals: 2})
	eq(t, "line rounding tax", r.Tax, "17.01")
	for i, l := range r.Lines {
		eq(t, "line tax", l.Tax, "5.67")
		_ = i
	}
	r = Calc(lines, Mode{Rounding: RoundDocument, Decimals: 2})
	eq(t, "document rounding tax", r.Tax, "17")
	sum := dec.Zero
	for _, l := range r.Lines {
		sum = sum.Add(l.Tax)
		if !l.Tax.Equal(dec.S("5.67")) && !l.Tax.Equal(dec.S("5.66")) {
			t.Errorf("line tax %s is not 5.67 or 5.66", l.Tax)
		}
		eq(t, "line gross = net + tax", l.Gross, l.Net.Add(l.Tax).String())
	}
	eq(t, "lines add up", sum, "17")
	eq(t, "code total", r.Taxes[0].Amount, "17")
	eq(t, "gross", r.Gross, "116.99")

	// Inclusive, document rounding: the gross of every line is kept.
	r = Calc([]LineInput{line("10", gst), line("10", gst), line("10", gst)}, Mode{Inclusive: true, Rounding: RoundDocument, Decimals: 2})
	eq(t, "inclusive gross", r.Gross, "30")
	eq(t, "inclusive tax", r.Tax, "4.36") // 30 − 30/1.17 = 4.3590 → 4.36
	sum = dec.Zero
	for _, l := range r.Lines {
		sum = sum.Add(l.Tax)
		eq(t, "inclusive line gross", l.Gross, "10")
	}
	eq(t, "inclusive lines add up", sum, "4.36")
}

func TestCalcZeroRatedAndExempt(t *testing.T) {
	zero := Component{CodeID: uuid.New(), Code: "ZR", Rate: dec.Zero, Treatment: TreatmentZeroRated, Recoverable: true}
	ex := Component{CodeID: uuid.New(), Code: "EX", Rate: dec.I(17), Treatment: TreatmentExempt}
	r := Calc([]LineInput{line("500", zero), line("300", ex)}, Mode{Decimals: 2})
	eq(t, "tax", r.Tax, "0")
	eq(t, "gross", r.Gross, "800")
	if len(r.Taxes) != 2 || r.Taxes[0].Treatment != TreatmentZeroRated || !r.Taxes[0].Base.Equal(dec.I(500)) {
		t.Errorf("zero-rated base not kept for the register: %+v", r.Taxes)
	}
	// An exempt party: the group is kept, recorded as exempt, no tax.
	l := line("1000", gst)
	l.Exempt = true
	r = Calc([]LineInput{l}, Mode{Decimals: 2})
	eq(t, "exempt tax", r.Tax, "0")
	if r.Lines[0].Taxes[0].Treatment != TreatmentExempt {
		t.Errorf("treatment = %s, want exempt", r.Lines[0].Taxes[0].Treatment)
	}
	l.Inclusive = true
	r = Calc([]LineInput{l}, Mode{Decimals: 2})
	eq(t, "exempt inclusive net", r.Net, "1000")
}

func TestCalcWithholding(t *testing.T) {
	wht := &Withholding{CodeID: uuid.New(), Code: "WHT", Rate: dec.S("4.5"), Base: BaseGross}
	r := Calc([]LineInput{line("1000", gst)}, Mode{Decimals: 2, Withholding: wht})
	eq(t, "withholding on gross", r.Withholding, "52.65")
	eq(t, "payable", r.Payable, "1117.35")

	net := *wht
	net.Base = BaseNet
	r = Calc([]LineInput{line("1000", gst)}, Mode{Decimals: 2, Withholding: &net})
	eq(t, "withholding on net", r.Withholding, "45")

	// Document rounding spreads one rounded total over the lines.
	lines := []LineInput{line("33.33"), line("33.33"), line("33.33")}
	r = Calc(lines, Mode{Decimals: 2, Rounding: RoundDocument, Withholding: wht})
	eq(t, "withholding", r.Withholding, "4.5") // 99.99 × 4.5 % = 4.49955
	sum := dec.Zero
	for _, l := range r.Lines {
		sum = sum.Add(l.Withholding)
	}
	eq(t, "withholding lines add up", sum, "4.5")
	entries := r.Entries(DirectionInput, []uuid.UUID{uuid.New(), uuid.New(), uuid.New()})
	if len(entries) != 3 || entries[0].Kind != KindWithholding {
		t.Errorf("withholding entries = %+v", entries)
	}
}

func TestShareAndReversal(t *testing.T) {
	// Thirds of 100 taken back one at a time add up to exactly 100.
	total := dec.Zero
	for done := int64(0); done < 3; done++ {
		total = total.Add(Share(dec.I(100), dec.I(done), dec.I(1), dec.I(3)))
	}
	eq(t, "shares", total, "100")

	lineID, retLine := uuid.New(), uuid.New()
	r := Calc([]LineInput{line("1000", gst, ft)}, Mode{Decimals: 2})
	entries := r.Entries(DirectionInput, []uuid.UUID{lineID})
	back := Reversal(entries, dec.I(0), dec.I(3), dec.I(10), map[uuid.UUID]uuid.UUID{lineID: retLine})
	taxAmt, rec, nonrec, wh := Sum(back)
	eq(t, "reversed tax", taxAmt, "-60")
	eq(t, "reversed recoverable", rec, "-51")
	eq(t, "reversed non-recoverable", nonrec, "-9")
	eq(t, "reversed withholding", wh, "0")
	if back[0].SourceLineID != retLine {
		t.Error("reversal did not move to the return line")
	}
	// Posting: recoverable input tax only, on the credit side for a reversal.
	pl := PostingLines(back)
	if len(pl) != 1 || pl[0].Role != RoleInputTax || !pl[0].Debit.Equal(dec.I(-51)) {
		t.Errorf("posting lines = %+v", pl)
	}
	out := PostingLines(Calc([]LineInput{line("1000", gst)}, Mode{Decimals: 2}).Entries(DirectionOutput, nil))
	if len(out) != 1 || out[0].Role != RoleOutputTax || !out[0].Credit.Equal(dec.I(170)) {
		t.Errorf("output posting = %+v", out)
	}
}
