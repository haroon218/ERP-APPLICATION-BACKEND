package payroll

import (
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

// Component kinds and calculation methods.
const (
	KindEarning  = "earning"
	KindDeduct   = "deduction"
	KindEmployer = "employer_contribution"

	CalcFixed   = "fixed"
	CalcFormula = "formula"
	CalcInput   = "input"
)

// Aggregates maintained by the engine and usable in formulas.
const (
	AggGross           = "GROSS"            // sum of all earnings
	AggTaxableGross    = "TAXABLE_GROSS"    // taxable earnings minus pre-tax (taxable-flagged) deductions
	AggTotalDeductions = "TOTAL_DEDUCTIONS" // sum of all deductions
)

// BuiltinVars are the variables the engine supplies for every payslip (docs/12 §4.2).
var BuiltinVars = []string{
	"PERIOD_DAYS", "WORKING_DAYS", "PAID_DAYS", "PRESENT_DAYS", "LOP_DAYS", "LEAVE_DAYS", "HOLIDAYS",
	"WORKED_HOURS", "OT_HOURS", "OT_HOURS_HOLIDAY", "OT_PAY_HOURS", "LATE_MINUTES", "LATE_COUNT",
	"RATE", "PIECES", "PIECE_AMOUNT", "SALES_AMOUNT", "COMMISSION_AMOUNT",
	"YTD_TAXABLE", "YTD_TAX", "MONTHS_LEFT", "PERIODS_LEFT", "LOAN_DUE",
	"OTHER_ANNUAL_INCOME", "YEARS_OF_SERVICE", "LEAVE_ENCASH_DAYS", "LOAN_OUTSTANDING", "FINAL",
}

// Component is one earning, deduction or employer contribution of a salary structure.
type Component struct {
	ID          uuid.UUID        `json:"id"`
	Code        string           `json:"code"`
	Name        string           `json:"name"`
	Kind        string           `json:"kind"`
	Calc        string           `json:"calc"`
	Formula     string           `json:"formula,omitempty"`
	Taxable     bool             `json:"taxable"`
	AccountRole string           `json:"account_role"`
	Sort        int              `json:"sort_order"`
	Default     *decimal.Decimal `json:"default_value,omitempty"`
}

// CycleError is BuildPlan's formula_cycle error with the cycle as a list: A, B, A.
type CycleError struct {
	Path []string
	err  *apperr.Error
}

func (e *CycleError) Error() string { return e.err.Error() }
func (e *CycleError) Unwrap() error { return e.err }

// ComponentError is a component that could not be computed (Plan.Compute). Err is often a
// *FormulaError with the position in the formula.
type ComponentError struct {
	Code string
	Err  error
}

func (e *ComponentError) Error() string { return fmt.Sprintf("component %s: %v", e.Code, e.Err) }
func (e *ComponentError) Unwrap() error { return e.Err }

type step struct {
	agg  string     // aggregate name, or ""
	comp *Component // component, or nil
	f    *Formula
}

// Plan is a salary structure compiled for evaluation: parsed formulas in dependency order.
type Plan struct {
	steps []step
	comps []Component
}

// Components returns the plan's components in evaluation order.
func (p *Plan) Components() []Component {
	out := make([]Component, 0, len(p.comps))
	for _, s := range p.steps {
		if s.comp != nil {
			out = append(out, *s.comp)
		}
	}
	return out
}

// BuildPlan validates a set of components and orders them by dependency.
// It rejects bad syntax, unknown identifiers and cycles (the error names the cycle path).
// extraVars are additional variable names that will be supplied at compute time.
func BuildPlan(components []Component, extraVars ...string) (*Plan, error) {
	comps := append([]Component(nil), components...)
	sort.SliceStable(comps, func(a, b int) bool {
		if comps[a].Sort != comps[b].Sort {
			return comps[a].Sort < comps[b].Sort
		}
		return comps[a].Code < comps[b].Code
	})
	known := map[string]bool{AggGross: true, AggTaxableGross: true, AggTotalDeductions: true}
	for _, v := range BuiltinVars {
		known[v] = true
	}
	for _, v := range extraVars {
		known[v] = true
	}
	byCode := map[string]*Component{}
	for i := range comps {
		c := &comps[i]
		if c.Code == "" || c.Code != strings.ToUpper(c.Code) {
			return nil, apperr.Validation("bad_component_code", "component code %q must be upper case", c.Code)
		}
		if known[c.Code] && byCode[c.Code] == nil {
			return nil, apperr.Validation("reserved_component_code", "component code %s is reserved for a built-in variable", c.Code)
		}
		if byCode[c.Code] != nil {
			return nil, apperr.Validation("duplicate_component", "component %s appears twice", c.Code)
		}
		switch c.Kind {
		case KindEarning, KindDeduct, KindEmployer:
		default:
			return nil, apperr.Validation("bad_component_kind", "component %s has unknown kind %q", c.Code, c.Kind)
		}
		byCode[c.Code] = c
	}
	formulas := map[string]*Formula{}
	deps := map[string][]string{}
	for i := range comps {
		c := &comps[i]
		switch c.Calc {
		case CalcFixed, CalcInput:
		case CalcFormula:
			f, err := ParseFormula(c.Formula)
			if err != nil {
				return nil, apperr.Validation("bad_formula", "component %s: %v", c.Code, err)
			}
			formulas[c.Code] = f
			for _, v := range f.Vars() {
				switch {
				case byCode[v] != nil, v == AggGross, v == AggTaxableGross, v == AggTotalDeductions:
					deps[c.Code] = append(deps[c.Code], v)
				case known[v]:
				default:
					return nil, apperr.Validation("unknown_variable", "component %s uses unknown variable %s", c.Code, v)
				}
			}
		default:
			return nil, apperr.Validation("bad_component_calc", "component %s has unknown calculation %q", c.Code, c.Calc)
		}
	}
	for i := range comps {
		c := &comps[i]
		switch c.Kind {
		case KindEarning:
			deps[AggGross] = append(deps[AggGross], c.Code)
			if c.Taxable {
				deps[AggTaxableGross] = append(deps[AggTaxableGross], c.Code)
			}
		case KindDeduct:
			deps[AggTotalDeductions] = append(deps[AggTotalDeductions], c.Code)
			if c.Taxable {
				deps[AggTaxableGross] = append(deps[AggTaxableGross], c.Code)
			}
		}
	}

	// Depth-first topological sort; a back edge is a cycle and is reported with its path.
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var order []string
	var stack []string
	var visit func(n string) error
	visit = func(n string) error {
		switch color[n] {
		case black:
			return nil
		case grey:
			path := []string{n}
			for i := len(stack) - 1; i >= 0; i-- {
				path = append([]string{stack[i]}, path...)
				if stack[i] == n {
					break
				}
			}
			return &CycleError{Path: path, err: apperr.Validation("formula_cycle", "components depend on each other in a cycle: %s", strings.Join(path, " → "))}
		}
		color[n] = grey
		stack = append(stack, n)
		for _, d := range deps[n] {
			if err := visit(d); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		order = append(order, n)
		return nil
	}
	for i := range comps {
		if err := visit(comps[i].Code); err != nil {
			return nil, err
		}
	}
	for _, a := range []string{AggGross, AggTaxableGross, AggTotalDeductions} {
		if err := visit(a); err != nil {
			return nil, err
		}
	}
	p := &Plan{comps: comps}
	for _, n := range order {
		if c := byCode[n]; c != nil {
			p.steps = append(p.steps, step{comp: c, f: formulas[n]})
		} else {
			p.steps = append(p.steps, step{agg: n})
		}
	}
	return p, nil
}

// SlipLine is one computed line of a payslip.
type SlipLine struct {
	Component
	Amount decimal.Decimal   `json:"amount"`
	Inputs map[string]string `json:"inputs,omitempty"`
}

// Slip is a computed payslip.
type Slip struct {
	Lines                 []SlipLine      `json:"lines"`
	Gross                 decimal.Decimal `json:"gross"`
	Deductions            decimal.Decimal `json:"deductions"`
	EmployerContributions decimal.Decimal `json:"employer_contributions"`
	Net                   decimal.Decimal `json:"net"`
	TaxableGross          decimal.Decimal `json:"taxable_gross"`
	Tax                   decimal.Decimal `json:"tax"`
}

// SlipInput is everything needed to compute one payslip.
type SlipInput struct {
	Vars        map[string]decimal.Decimal // attendance, rate, year-to-date and other variables
	Values      map[string]decimal.Decimal // the employee's fixed amounts by component code (BASIC = 50000)
	Inputs      map[string]decimal.Decimal // one-off amounts for input components (BONUS = 10000)
	Slab        func(decimal.Decimal) (decimal.Decimal, error)
	NetRounding decimal.Decimal // 0 = none; 1, 5, 10 = round net pay to that unit
}

// TaxRole is the account role that marks a deduction as income tax (for year-to-date tracking).
const TaxRole = "payroll_tax_payable"

// Compute evaluates a plan for one employee. It is a pure function: the same input always gives
// the same payslip. Every component is rounded half-up to 2 decimals.
func (p *Plan) Compute(in SlipInput) (Slip, error) {
	vars := make(map[string]decimal.Decimal, len(in.Vars)+len(p.steps)+4)
	for _, v := range BuiltinVars {
		vars[v] = decimal.Zero
	}
	for k, v := range in.Values { // employee-specific variables that are not components
		vars[k] = v
	}
	for k, v := range in.Vars {
		vars[k] = v
	}
	var slip Slip
	sum := func(pred func(c *Component) (bool, bool)) decimal.Decimal {
		t := decimal.Zero
		for _, l := range slip.Lines {
			c := l.Component
			if use, negative := pred(&c); use {
				if negative {
					t = t.Sub(l.Amount)
				} else {
					t = t.Add(l.Amount)
				}
			}
		}
		return t
	}
	for _, s := range p.steps {
		if s.agg != "" {
			switch s.agg {
			case AggGross:
				vars[AggGross] = sum(func(c *Component) (bool, bool) { return c.Kind == KindEarning, false })
			case AggTaxableGross:
				vars[AggTaxableGross] = sum(func(c *Component) (bool, bool) {
					return c.Taxable && (c.Kind == KindEarning || c.Kind == KindDeduct), c.Kind == KindDeduct
				})
			case AggTotalDeductions:
				vars[AggTotalDeductions] = sum(func(c *Component) (bool, bool) { return c.Kind == KindDeduct, false })
			}
			continue
		}
		c := s.comp
		var amount decimal.Decimal
		var used map[string]string
		switch c.Calc {
		case CalcFixed:
			if v, ok := in.Values[c.Code]; ok {
				amount = v
			} else if c.Default != nil {
				amount = *c.Default
			}
		case CalcInput:
			amount = in.Inputs[c.Code]
		case CalcFormula:
			v, err := s.f.Eval(Env{Vars: vars, Slab: in.Slab})
			if err != nil {
				return Slip{}, &ComponentError{Code: c.Code, Err: err}
			}
			amount = v
			used = make(map[string]string, len(s.f.Vars()))
			for _, name := range s.f.Vars() {
				used[name] = vars[name].String()
			}
		}
		amount = amount.Round(2)
		vars[c.Code] = amount
		slip.Lines = append(slip.Lines, SlipLine{Component: *c, Amount: amount, Inputs: used})
	}
	for _, l := range slip.Lines {
		switch l.Kind {
		case KindEarning:
			slip.Gross = slip.Gross.Add(l.Amount)
			if l.Taxable {
				slip.TaxableGross = slip.TaxableGross.Add(l.Amount)
			}
		case KindDeduct:
			slip.Deductions = slip.Deductions.Add(l.Amount)
			if l.Taxable {
				slip.TaxableGross = slip.TaxableGross.Sub(l.Amount)
			}
			if l.AccountRole == TaxRole {
				slip.Tax = slip.Tax.Add(l.Amount)
			}
		case KindEmployer:
			slip.EmployerContributions = slip.EmployerContributions.Add(l.Amount)
		}
	}
	slip.Net = slip.Gross.Sub(slip.Deductions)
	if in.NetRounding.IsPositive() {
		rounded := slip.Net.DivRound(in.NetRounding, 0).Mul(in.NetRounding)
		if adj := rounded.Sub(slip.Net); !adj.IsZero() {
			slip.Lines = append(slip.Lines, SlipLine{
				Component: Component{Code: "ROUND_ADJ", Name: "Rounding adjustment", Kind: KindEarning, Calc: CalcFormula, AccountRole: "rounding", Sort: 1 << 20},
				Amount:    adj,
			})
			slip.Gross = slip.Gross.Add(adj)
			slip.Net = rounded
		}
	}
	if slip.Net.IsNegative() {
		return slip, fmt.Errorf("net pay is negative (%s): deductions are more than earnings", slip.Net)
	}
	sort.SliceStable(slip.Lines, func(a, b int) bool { return slip.Lines[a].Sort < slip.Lines[b].Sort })
	return slip, nil
}

// SlabRow is one income tax slab: tax = Fixed + (annual − From) × Rate for annual in (From, To].
type SlabRow struct {
	From  decimal.Decimal  `json:"from_amount"`
	To    *decimal.Decimal `json:"to_amount"`
	Fixed decimal.Decimal  `json:"fixed"`
	Rate  decimal.Decimal  `json:"rate"`
}

// SlabFunc returns the annual-tax function for a slab table. Income below the first slab pays nothing.
func SlabFunc(rows []SlabRow) func(decimal.Decimal) (decimal.Decimal, error) {
	sorted := append([]SlabRow(nil), rows...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].From.LessThan(sorted[b].From) })
	return func(annual decimal.Decimal) (decimal.Decimal, error) {
		if len(sorted) == 0 {
			return decimal.Zero, fmt.Errorf("no tax slabs are configured for this country and tax year")
		}
		tax := decimal.Zero
		for _, r := range sorted {
			if annual.GreaterThan(r.From) {
				tax = r.Fixed.Add(annual.Sub(r.From).Mul(r.Rate))
			}
		}
		return tax.Round(2), nil
	}
}
