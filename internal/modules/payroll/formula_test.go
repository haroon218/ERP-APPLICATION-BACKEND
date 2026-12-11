package payroll

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

func dd(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func eq(t testing.TB, what string, got decimal.Decimal, want string) {
	t.Helper()
	if !got.Equal(dd(want)) {
		t.Fatalf("%s = %s, want %s", what, got, want)
	}
}

func TestFormulaEvaluation(t *testing.T) {
	vars := map[string]decimal.Decimal{"BASIC": dd("50000"), "HRA": dd("22500"), "OT_HOURS": dd("10"), "PERIOD_DAYS": dd("31"), "PAID_DAYS": dd("30"), "ZERO": dd("0")}
	cases := []struct{ formula, want string }{
		// precedence and associativity
		{"1 + 2 * 3", "7"},
		{"(1 + 2) * 3", "9"},
		{"10 - 4 - 3", "3"},
		{"100 / 10 / 5", "2"},
		{"2 * 3 + 4 * 5", "26"},
		{"-BASIC + 60000", "10000"},
		{"- (2 + 3) * 2", "-10"},
		{"2 - -3", "5"},
		{"1 + 2 < 4", "1"}, // arithmetic binds tighter than comparison
		{"2 * 3 == 6", "1"},
		{"BASIC >= 50000", "1"},
		{"BASIC != 50000", "0"},
		{"BASIC <= 49999.99", "0"},
		// variables and decimals
		{"BASIC * 0.45", "22500"},
		{"BASIC*0.10", "5000"},
		{".5 * 4", "2"},
		// functions
		{"min(BASIC, HRA, 30000)", "22500"},
		{"max(BASIC, HRA)", "50000"},
		{"round(BASIC * 0.0833, 0)", "4165"},
		{"round(2.345, 2)", "2.35"}, // half up
		{"round(2.5)", "3"},
		{"round(-2.5)", "-3"},
		{"floor(6.95)", "6"},
		{"ceil(6.05)", "7"},
		{"abs(0 - 12.5)", "12.5"},
		{"if(BASIC > 40000, 1000, 500)", "1000"},
		{"if(BASIC < 40000, 1000, 500)", "500"},
		{"if(ZERO, 1 / ZERO, 7)", "7"}, // only the chosen branch is evaluated
		{"if(ZERO == 0, 7, 1 / ZERO)", "7"},
		{"round(prorate(BASIC), 2)", "48387.1"},
		{"round(OT_HOURS * (BASIC / 208) * 1.5, 2)", "3605.77"},
		{"round((BASIC + HRA + BASIC * 0.10) / PERIOD_DAYS * 1, 2)", "2500"},
		{"max(0, min(BASIC, 1000) - 2000)", "0"},
	}
	for _, c := range cases {
		f, err := ParseFormula(c.formula)
		if err != nil {
			t.Fatalf("%q: %v", c.formula, err)
		}
		got, err := f.Eval(Env{Vars: vars})
		if err != nil {
			t.Fatalf("%q: %v", c.formula, err)
		}
		if !got.Equal(dd(c.want)) {
			t.Errorf("%q = %s, want %s", c.formula, got, c.want)
		}
	}
}

func TestFormulaErrors(t *testing.T) {
	parse := []struct{ formula, msg string }{
		{"", "empty"},
		{"1 +", "ends unexpectedly"},
		{"(1 + 2", ""},
		{"1 2", ""},
		{"BASIC * * 2", ""},
		{"basic * 2", "upper case"},
		{"exec(1)", ""},
		{"min()", ""},
		{"round(1, 2, 3)", "arguments"},
		{"if(1, 2)", "arguments"},
		{"1.2.3", "bad number"},
		{"BASIC; DROP TABLE x", "unexpected character"},
		{"BASIC = 2", ""},
		{"\"text\"", "unexpected character"},
		{strings.Repeat("1+", 300) + "1", "long"},
		{strings.Repeat("(", 40) + "1" + strings.Repeat(")", 40), "deep"},
	}
	for _, c := range parse {
		_, err := ParseFormula(c.formula)
		if err == nil {
			t.Errorf("%q should not parse", c.formula)
			continue
		}
		if c.msg != "" && !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%q: error %q should mention %q", c.formula, err, c.msg)
		}
	}

	// Run-time errors are errors, never a silent zero.
	f, err := ParseFormula("BASIC / LOP_DAYS")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Eval(Env{Vars: map[string]decimal.Decimal{"BASIC": dd("100"), "LOP_DAYS": dd("0")}}); err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("division by zero: %v", err)
	}
	if _, err := f.Eval(Env{Vars: map[string]decimal.Decimal{"BASIC": dd("100")}}); err == nil || !strings.Contains(err.Error(), "unknown variable LOP_DAYS") {
		t.Fatalf("unknown variable: %v", err)
	}
	s, _ := ParseFormula("slab(BASIC)")
	if _, err := s.Eval(Env{Vars: map[string]decimal.Decimal{"BASIC": dd("100")}}); err == nil {
		t.Fatal("slab() without a slab table must fail")
	}
	vs, _ := ParseFormula("max(HRA, BASIC) + BASIC * RATE")
	if got := strings.Join(vs.Vars(), ","); got != "BASIC,HRA,RATE" {
		t.Fatalf("variables %s", got)
	}
}

func c(code, kind, calc, formula string, taxable bool, role string, sort int) Component {
	return Component{Code: code, Name: code, Kind: kind, Calc: calc, Formula: formula, Taxable: taxable, AccountRole: role, Sort: sort}
}

func TestPlanDependencyOrderAndCycles(t *testing.T) {
	// Declared in the "wrong" order: NET_BASE needs HRA, which needs BASIC.
	plan, err := BuildPlan([]Component{
		c("NET_BASE", KindEarning, CalcFormula, "HRA * 2", false, "salary_expense", 1),
		c("HRA", KindEarning, CalcFormula, "BASIC * 0.45", false, "salary_expense", 2),
		c("BASIC", KindEarning, CalcFixed, "", false, "salary_expense", 3),
		c("PCT", KindDeduct, CalcFormula, "GROSS * 0.01", false, "payroll_tax_payable", 4),
	})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, x := range plan.Components() {
		order = append(order, x.Code)
	}
	if got := strings.Join(order, ","); got != "BASIC,HRA,NET_BASE,PCT" {
		t.Fatalf("evaluation order %s", got)
	}
	slip, err := plan.Compute(SlipInput{Values: map[string]decimal.Decimal{"BASIC": dd("1000")}})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "gross", slip.Gross, "2350")    // 1000 + 450 + 900
	eq(t, "tax", slip.Deductions, "23.5") // 1 % of gross
	eq(t, "net", slip.Net, "2326.5")

	fails := func(code string, comps ...Component) string {
		t.Helper()
		_, err := BuildPlan(comps)
		if err == nil {
			t.Fatalf("expected %s", code)
		}
		if got := apperr.Code(err); got != code {
			t.Fatalf("expected %s, got %s (%v)", code, got, err)
		}
		return err.Error()
	}
	msg := fails("formula_cycle",
		c("A", KindEarning, CalcFormula, "B + 1", false, "salary_expense", 1),
		c("B", KindEarning, CalcFormula, "C + 1", false, "salary_expense", 2),
		c("C", KindEarning, CalcFormula, "A + 1", false, "salary_expense", 3))
	if !strings.Contains(msg, "A → B → C → A") {
		t.Fatalf("the cycle path should be named, got %q", msg)
	}
	fails("formula_cycle", c("A", KindEarning, CalcFormula, "A * 2", false, "salary_expense", 1))
	// A deduction that depends on total deductions depends on itself.
	fails("formula_cycle", c("D", KindDeduct, CalcFormula, "TOTAL_DEDUCTIONS * 0.1", false, "payroll_tax_payable", 1))
	// An earning computed from gross is a cycle too.
	fails("formula_cycle", c("E", KindEarning, CalcFormula, "GROSS * 0.1", false, "salary_expense", 1))
	fails("unknown_variable", c("A", KindEarning, CalcFormula, "MISSING + 1", false, "salary_expense", 1))
	fails("bad_formula", c("A", KindEarning, CalcFormula, "1 +", false, "salary_expense", 1))
	fails("duplicate_component", c("A", KindEarning, CalcFixed, "", false, "salary_expense", 1), c("A", KindEarning, CalcFixed, "", false, "salary_expense", 2))
	fails("reserved_component_code", c("GROSS", KindEarning, CalcFixed, "", false, "salary_expense", 1))
	fails("bad_component_kind", c("A", "gift", CalcFixed, "", false, "salary_expense", 1))
	fails("bad_component_calc", c("A", KindEarning, "magic", "", false, "salary_expense", 1))

	// A formula that fails at run time fails the payslip with the component named.
	div, err := BuildPlan([]Component{c("BASIC", KindEarning, CalcFixed, "", false, "salary_expense", 1), c("X", KindEarning, CalcFormula, "BASIC / LOP_DAYS", false, "salary_expense", 2)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := div.Compute(SlipInput{Values: map[string]decimal.Decimal{"BASIC": dd("1000")}}); err == nil || !strings.Contains(err.Error(), "component X") || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("division by zero in a payslip: %v", err)
	}
	// Deductions above earnings are refused.
	neg, _ := BuildPlan([]Component{c("BASIC", KindEarning, CalcFixed, "", false, "salary_expense", 1), c("FINE", KindDeduct, CalcInput, "", false, "salary_expense", 2)})
	if _, err := neg.Compute(SlipInput{Values: map[string]decimal.Decimal{"BASIC": dd("1000")}, Inputs: map[string]decimal.Decimal{"FINE": dd("1500")}}); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("negative net: %v", err)
	}
}

// saraComponents is the worked example of docs/12 §11.
func saraComponents() []Component {
	eobi, eobiER := dd("370"), dd("1850")
	out := []Component{
		c("BASIC", KindEarning, CalcFixed, "", true, "salary_expense", 10),
		c("HRA", KindEarning, CalcFormula, "BASIC * 0.45", true, "salary_expense", 20),
		c("MEDICAL", KindEarning, CalcFormula, "BASIC * 0.10", true, "salary_expense", 30),
		c("OT", KindEarning, CalcFormula, "OT_HOURS * (BASIC / 208) * 1.5", true, "salary_expense", 40),
		c("LOP", KindDeduct, CalcFormula, "round((BASIC + HRA + MEDICAL) / PERIOD_DAYS * LOP_DAYS, 2)", true, "salary_expense", 50),
		c("PF", KindDeduct, CalcFormula, "round(BASIC * 0.0833, 0)", false, "provident_fund_payable", 60),
		c("EOBI", KindDeduct, CalcFixed, "", false, "social_security_payable", 70),
		c("TAX", KindDeduct, CalcFormula, "round((slab(YTD_TAXABLE + TAXABLE_GROSS * (MONTHS_LEFT + 1) + OTHER_ANNUAL_INCOME) - YTD_TAX) / (MONTHS_LEFT + 1), 0)", false, "payroll_tax_payable", 80),
		c("LOAN", KindDeduct, CalcFormula, "LOAN_DUE", false, "staff_advances", 90),
		c("PF_ER", KindEmployer, CalcFormula, "PF", false, "provident_fund_payable", 100),
		c("EOBI_ER", KindEmployer, CalcFixed, "", false, "social_security_payable", 110),
	}
	out[6].Default, out[10].Default = &eobi, &eobiER
	return out
}

var pkSlabs = func() []SlabRow {
	a, b, cc := dd("600000"), dd("1200000"), dd("2200000")
	return []SlabRow{
		{From: dd("0"), To: &a},
		{From: dd("600000"), To: &b, Rate: dd("0.05")},
		{From: dd("1200000"), To: &cc, Fixed: dd("30000"), Rate: dd("0.15")},
		{From: dd("2200000"), Fixed: dd("180000"), Rate: dd("0.25")},
	}
}()

func TestWorkedExamplePayslip(t *testing.T) {
	plan, err := BuildPlan(saraComponents())
	if err != nil {
		t.Fatal(err)
	}
	slip, err := plan.Compute(SlipInput{
		Vars:   map[string]decimal.Decimal{"PERIOD_DAYS": dd("31"), "LOP_DAYS": dd("1"), "OT_HOURS": dd("10"), "MONTHS_LEFT": dd("6"), "LOAN_DUE": dd("5000")},
		Values: map[string]decimal.Decimal{"BASIC": dd("50000"), "OTHER_ANNUAL_INCOME": dd("335219.61")},
		Slab:   SlabFunc(pkSlabs),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"BASIC": "50000", "HRA": "22500", "MEDICAL": "5000", "OT": "3605.77", "LOP": "2500", "PF": "4165", "EOBI": "370",
		"TAX": "2039", "LOAN": "5000", "PF_ER": "4165", "EOBI_ER": "1850"}
	if len(slip.Lines) != len(want) {
		t.Fatalf("%d lines, want %d", len(slip.Lines), len(want))
	}
	for _, l := range slip.Lines {
		eq(t, l.Code, l.Amount, want[l.Code])
	}
	eq(t, "gross", slip.Gross, "81105.77")
	eq(t, "deductions", slip.Deductions, "14074")
	eq(t, "employer contributions", slip.EmployerContributions, "6015")
	eq(t, "net", slip.Net, "67031.77")
	eq(t, "taxable gross", slip.TaxableGross, "78605.77")
	eq(t, "tax", slip.Tax, "2039")
	// The same input always gives the same payslip.
	again, _ := plan.Compute(SlipInput{
		Vars:   map[string]decimal.Decimal{"PERIOD_DAYS": dd("31"), "LOP_DAYS": dd("1"), "OT_HOURS": dd("10"), "MONTHS_LEFT": dd("6"), "LOAN_DUE": dd("5000")},
		Values: map[string]decimal.Decimal{"BASIC": dd("50000"), "OTHER_ANNUAL_INCOME": dd("335219.61")},
		Slab:   SlabFunc(pkSlabs),
	})
	eq(t, "net again", again.Net, "67031.77")
	// The TAX line records what went into it.
	for _, l := range slip.Lines {
		if l.Code == "TAX" && (l.Inputs["TAXABLE_GROSS"] != "78605.77" || l.Inputs["MONTHS_LEFT"] != "6") {
			t.Fatalf("TAX inputs %v", l.Inputs)
		}
	}
}

func TestTaxSlabs(t *testing.T) {
	slab := SlabFunc(pkSlabs)
	for annual, want := range map[string]string{
		"0": "0", "600000": "0", "600001": "0.05", "885460": "14273", "1200000": "30000",
		"1800000": "120000", "2200000": "180000", "3000000": "380000",
	} {
		got, err := slab(dd(annual))
		if err != nil {
			t.Fatal(err)
		}
		eq(t, "tax on "+annual, got, want)
	}
	if _, err := SlabFunc(nil)(dd("100")); err == nil {
		t.Fatal("no slabs configured must be an error, not zero tax")
	}

	// Annualised projection: this month's tax = (tax on projected annual income − tax already paid) ÷ months left including this one.
	plan, err := BuildPlan([]Component{
		c("BASIC", KindEarning, CalcFixed, "", true, "salary_expense", 1),
		c("TAX", KindDeduct, CalcFormula, "round((slab(YTD_TAXABLE + TAXABLE_GROSS * (MONTHS_LEFT + 1)) - YTD_TAX) / (MONTHS_LEFT + 1), 0)", false, "payroll_tax_payable", 2),
	})
	if err != nil {
		t.Fatal(err)
	}
	tax := func(basic, ytdTaxable, ytdTax, monthsLeft string) decimal.Decimal {
		t.Helper()
		s, err := plan.Compute(SlipInput{Slab: slab, Values: map[string]decimal.Decimal{"BASIC": dd(basic)},
			Vars: map[string]decimal.Decimal{"YTD_TAXABLE": dd(ytdTaxable), "YTD_TAX": dd(ytdTax), "MONTHS_LEFT": dd(monthsLeft)}})
		if err != nil {
			t.Fatal(err)
		}
		return s.Tax
	}
	eq(t, "first month at 150,000", tax("150000", "0", "0", "11"), "10000")         // 1.8M a year → 120,000
	eq(t, "below the threshold", tax("50000", "0", "0", "11"), "0")                 // 600,000 a year
	eq(t, "after a mid-year raise", tax("200000", "900000", "60000", "5"), "17500") // 2.1M → 165,000; (165,000 − 60,000) ÷ 6
	eq(t, "last month trues up", tax("150000", "1650000", "110000", "0"), "10000")
	// Net pay rounding adds a rounding line and keeps net = gross − deductions.
	s, err := plan.Compute(SlipInput{Slab: slab, Values: map[string]decimal.Decimal{"BASIC": dd("50003.40")}, Vars: map[string]decimal.Decimal{"MONTHS_LEFT": dd("11")}, NetRounding: dd("5")})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "rounded net", s.Net, "50005")
	eq(t, "net = gross − deductions", s.Gross.Sub(s.Deductions), "50005")
}
