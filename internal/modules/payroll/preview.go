package payroll

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// The salary structure formula tester (docs/12 §11: "try with this employee"). A preview compiles
// a saved or draft structure, reports every formula problem with its position, and computes one
// payslip from sample values or from an employee's real variables for a period. Nothing is saved:
// the preview runs in a transaction that is always rolled back.

// PreviewInput is what a preview evaluates. Give StructureID for a saved structure, or Lines for a
// draft one. Components are draft components: they replace saved ones of the same code (or join
// the structure), so an edited formula can be tried before it is saved.
type PreviewInput struct {
	CompanyID   uuid.UUID            `json:"company_id"`
	StructureID uuid.UUID            `json:"structure_id"`
	Lines       []StructureLineInput `json:"lines"`
	Components  []ComponentInput     `json:"components"`
	// EmployeeID takes the employee's variables (attendance, salary, piece work, commission,
	// year to date, loans) for the period, as a run would. Without it only Vars are used.
	EmployeeID  uuid.UUID                  `json:"employee_id"`
	PeriodStart time.Time                  `json:"period_start"` // default today; the period is the pay group's calendar period
	PeriodEnd   time.Time                  `json:"period_end"`
	Values      map[string]decimal.Decimal `json:"values"` // fixed amounts (BASIC = 50000); default the employee's salary
	Vars        map[string]decimal.Decimal `json:"vars"`   // replace any variable (OT_HOURS = 10)
	Inputs      map[string]decimal.Decimal `json:"inputs"` // one-off amounts for input components (BONUS = 5000)
	Slabs       []SlabRow                  `json:"slabs"`  // tax slabs to try; default the company's
	NetRounding *decimal.Decimal           `json:"net_rounding"`
}

// FormulaIssue is one problem found in a structure.
type FormulaIssue struct {
	Component string   `json:"component,omitempty"`
	Code      string   `json:"code"` // bad_formula, unknown_variable, formula_cycle, eval_error, …
	Message   string   `json:"message"`
	Formula   string   `json:"formula,omitempty"`
	Position  int      `json:"position,omitempty"` // 1-based character position in the formula; 0 = none
	Path      []string `json:"path,omitempty"`     // a dependency cycle: A, B, A
}

// PreviewResult is the outcome of a preview.
type PreviewResult struct {
	Valid       bool                       `json:"valid"`
	Errors      []FormulaIssue             `json:"errors"`
	Order       []string                   `json:"order,omitempty"` // components in evaluation order
	PeriodStart *time.Time                 `json:"period_start,omitempty"`
	PeriodEnd   *time.Time                 `json:"period_end,omitempty"`
	Vars        map[string]decimal.Decimal `json:"vars"`
	Slip        *Slip                      `json:"slip,omitempty"`
}

var errPreviewRollback = errors.New("payroll preview: roll back")

// PreviewStructure evaluates a structure without saving anything.
func (s *Service) PreviewStructure(ctx context.Context, in PreviewInput) (PreviewResult, error) {
	out := PreviewResult{Errors: []FormulaIssue{}, Vars: map[string]decimal.Decimal{}}
	if in.EmployeeID != uuid.Nil {
		if err := auth.Check(ctx, PermSalaryView); err != nil { // an employee's salary is read
			return out, err
		}
	}
	err := s.tx(ctx, PermStructureCreate, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := hr.CheckCompany(ctx, in.CompanyID, "company"); err != nil {
			return err
		}
		comps, issues, err := previewComponents(ctx, tx, in)
		if err != nil {
			return err
		}
		out.Errors = append(out.Errors, issues...)
		var plan *Plan
		if len(out.Errors) == 0 {
			plan, out.Errors = compilePreview(comps)
		}

		vars, values := map[string]decimal.Decimal{}, map[string]decimal.Decimal{}
		inputs := map[string]decimal.Decimal{}
		slab := SlabFunc(in.Slabs)
		netRounding := decimal.Zero
		if in.EmployeeID != uuid.Nil {
			e, tc, rounding, from, to, err := previewEmployee(ctx, tx, in)
			if err != nil {
				return err
			}
			vars, values, inputs = e.vars, e.values, e.inputs
			if in.Slabs == nil {
				slab = tc.slab
			}
			netRounding = rounding
			out.PeriodStart, out.PeriodEnd = &from, &to
		}
		for k, v := range in.Values {
			if values == nil {
				values = map[string]decimal.Decimal{}
			}
			values[k] = v
		}
		for k, v := range in.Inputs {
			inputs[k] = v
		}
		for k, v := range in.Vars {
			vars[k] = v
		}
		if in.NetRounding != nil {
			netRounding = *in.NetRounding
		}
		for k, v := range vars {
			if !v.IsZero() {
				out.Vars[k] = v
			}
		}
		if plan == nil {
			return errPreviewRollback
		}
		for _, c := range plan.Components() {
			out.Order = append(out.Order, c.Code)
		}
		slip, err := plan.Compute(SlipInput{Vars: vars, Values: values, Inputs: inputs, Slab: slab, NetRounding: netRounding})
		if err != nil {
			out.Errors = append(out.Errors, evalIssue(err, comps))
			return errPreviewRollback
		}
		out.Slip = &slip
		return errPreviewRollback
	})
	if errors.Is(err, errPreviewRollback) {
		err = nil
	}
	out.Valid = err == nil && len(out.Errors) == 0
	return out, err
}

// previewComponents resolves the components the preview evaluates: the saved structure's, or the
// draft lines', with draft components replacing saved ones. Lines naming no component are issues.
func previewComponents(ctx context.Context, tx pgx.Tx, in PreviewInput) ([]Component, []FormulaIssue, error) {
	drafts := map[string]Component{}
	var draftOrder []string
	for _, ci := range in.Components {
		c := Component{Code: strings.TrimSpace(ci.Code), Name: ci.Name, Kind: ci.Kind, Calc: ci.Calc, Formula: ci.Formula,
			Taxable: ci.Taxable, AccountRole: ci.AccountRole, Sort: ci.Sort}
		if c.Name == "" {
			c.Name = c.Code
		}
		if c.AccountRole == "" && c.Kind == KindEarning {
			c.AccountRole = acct.RoleSalaryExpense
		}
		if _, dup := drafts[c.Code]; !dup {
			draftOrder = append(draftOrder, c.Code)
		}
		drafts[c.Code] = c
	}
	var issues []FormulaIssue
	var comps []Component
	switch {
	case in.StructureID != uuid.Nil:
		var found bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll.structures WHERE id = $1 AND company_id = $2)`, in.StructureID, in.CompanyID).Scan(&found); err != nil {
			return nil, nil, err
		}
		if !found {
			return nil, nil, apperr.NotFound("salary structure")
		}
		saved, err := structureComponents(ctx, tx, in.StructureID)
		if err != nil {
			return nil, nil, err
		}
		seen := map[string]bool{}
		for _, c := range saved {
			if d, ok := drafts[c.Code]; ok {
				d.Sort, d.Default = c.Sort, c.Default
				c = d
			}
			seen[c.Code] = true
			comps = append(comps, c)
		}
		for i, code := range draftOrder {
			if !seen[code] {
				c := drafts[code]
				c.Sort = c.Sort*1000 + 900 + i
				comps = append(comps, c)
			}
		}
	case len(in.Lines) > 0:
		codes := make([]string, len(in.Lines))
		for i, l := range in.Lines {
			codes[i] = l.Component
		}
		saved := map[string]Component{}
		if err := eachRow(ctx, tx, `SELECT id, code, name, kind, calc, coalesce(formula, ''), taxable, account_role, sort_order FROM payroll.components WHERE company_id = $1 AND code = ANY($2) AND is_active`,
			func(rows pgx.Rows) error {
				var c Component
				if err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Calc, &c.Formula, &c.Taxable, &c.AccountRole, &c.Sort); err != nil {
					return err
				}
				saved[c.Code] = c
				return nil
			}, in.CompanyID, codes); err != nil {
			return nil, nil, err
		}
		for i, l := range in.Lines {
			c, ok := drafts[l.Component]
			if !ok {
				if c, ok = saved[l.Component]; !ok {
					issues = append(issues, FormulaIssue{Component: l.Component, Code: "unknown_component", Message: "component " + l.Component + " does not exist"})
					continue
				}
			}
			if l.FormulaOverride != "" {
				c.Calc, c.Formula = CalcFormula, l.FormulaOverride
			}
			c.Default = l.DefaultValue
			c.Sort = c.Sort*1000 + i
			comps = append(comps, c)
		}
	default:
		for i, code := range draftOrder {
			c := drafts[code]
			c.Sort = c.Sort*1000 + i
			comps = append(comps, c)
		}
	}
	if len(comps) == 0 && len(issues) == 0 {
		return nil, nil, apperr.Validation("structure_incomplete", "give a structure_id, lines or components to preview")
	}
	return comps, issues, nil
}

// structureComponents reads a saved structure's components (formula overrides applied).
func structureComponents(ctx context.Context, tx pgx.Tx, structureID uuid.UUID) ([]Component, error) {
	var comps []Component
	err := eachRow(ctx, tx, `
		SELECT c.id, c.code, c.name, c.kind, CASE WHEN l.formula_override IS NOT NULL THEN 'formula' ELSE c.calc END,
		       coalesce(l.formula_override, c.formula, ''), c.taxable, c.account_role, l.sort_order, l.default_value
		FROM payroll.structure_lines l JOIN payroll.components c ON c.id = l.component_id
		WHERE l.structure_id = $1 ORDER BY l.sort_order`,
		func(rows pgx.Rows) error {
			var c Component
			var def decimal.NullDecimal
			if err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Calc, &c.Formula, &c.Taxable, &c.AccountRole, &c.Sort, &def); err != nil {
				return err
			}
			if def.Valid {
				d := def.Decimal
				c.Default = &d
			}
			comps = append(comps, c)
			return nil
		}, structureID)
	return comps, err
}

// compilePreview checks every formula on its own first, so that all syntax errors and unknown
// variables are reported at once with their positions; only a structure free of those is
// compiled, which finds dependency cycles.
func compilePreview(comps []Component) (*Plan, []FormulaIssue) {
	issues := []FormulaIssue{}
	known := map[string]bool{AggGross: true, AggTaxableGross: true, AggTotalDeductions: true}
	for _, v := range BuiltinVars {
		known[v] = true
	}
	for _, c := range comps {
		known[c.Code] = true
	}
	formulas := map[string]*Formula{}
	for _, c := range comps {
		if c.Calc != CalcFormula {
			continue
		}
		f, err := ParseFormula(c.Formula)
		if err != nil {
			issue := FormulaIssue{Component: c.Code, Code: "bad_formula", Message: err.Error(), Formula: c.Formula}
			var fe *FormulaError
			if errors.As(err, &fe) {
				issue.Message = fe.Msg
				if fe.Pos >= 0 {
					issue.Position = fe.Pos + 1
				}
			}
			issues = append(issues, issue)
			continue
		}
		formulas[c.Code] = f
		for _, v := range f.Vars() {
			if !known[v] {
				issues = append(issues, FormulaIssue{Component: c.Code, Code: "unknown_variable", Message: "unknown variable " + v,
					Formula: c.Formula, Position: f.VarPos(v) + 1})
			}
		}
	}
	if len(issues) > 0 {
		return nil, issues
	}
	plan, err := BuildPlan(comps)
	if err == nil {
		return plan, issues
	}
	issue := FormulaIssue{Code: apperr.Code(err), Message: err.Error()}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		issue.Message = ae.Detail
	}
	var ce *CycleError
	if errors.As(err, &ce) && len(ce.Path) > 1 {
		// Point at the first component of the cycle, where its formula uses the next one.
		issue.Path = ce.Path
		issue.Component = ce.Path[0]
		if f := formulas[ce.Path[0]]; f != nil {
			issue.Formula = f.Source()
			if p := f.VarPos(ce.Path[1]); p >= 0 {
				issue.Position = p + 1
			}
		}
	}
	return nil, append(issues, issue)
}

// evalIssue describes an error of Plan.Compute.
func evalIssue(err error, comps []Component) FormulaIssue {
	issue := FormulaIssue{Code: "eval_error", Message: err.Error()}
	var ce *ComponentError
	if errors.As(err, &ce) {
		issue.Component = ce.Code
		issue.Message = ce.Err.Error()
		for _, c := range comps {
			if c.Code == ce.Code {
				issue.Formula = c.Formula
			}
		}
	}
	var fe *FormulaError
	if errors.As(err, &fe) {
		issue.Message = fe.Msg
		if fe.Pos >= 0 {
			issue.Position = fe.Pos + 1
		}
	}
	return issue
}

// previewEmployee loads one employee's variables for the period like computeTx does: it computes
// missing attendance days and counts unrecorded production piece work and pending inputs. The
// caller rolls the transaction back.
func previewEmployee(ctx context.Context, tx pgx.Tx, in PreviewInput) (*runEmp, taxContext, decimal.Decimal, time.Time, time.Time, error) {
	var tc taxContext
	var groupID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT pay_group_id FROM hr.employees WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`, in.EmployeeID, in.CompanyID).Scan(&groupID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, tc, decimal.Zero, time.Time{}, time.Time{}, apperr.NotFound("employee")
		}
		return nil, tc, decimal.Zero, time.Time{}, time.Time{}, err
	}
	frequency, country, taxStartMonth, rounding, cal, noAttendance := "monthly", "PK", 7, decimal.Zero, Calendar{}, false
	if groupID != nil {
		if err := tx.QueryRow(ctx, `SELECT frequency, country, tax_year_start_month, net_rounding, calendar, pay_without_attendance FROM payroll.pay_groups WHERE id = $1`, *groupID).
			Scan(&frequency, &country, &taxStartMonth, &rounding, &cal, &noAttendance); err != nil {
			return nil, tc, decimal.Zero, time.Time{}, time.Time{}, err
		}
	}
	start := in.PeriodStart
	if start.IsZero() {
		start = time.Now()
	}
	from, to := hr.DateOf(start), hr.DateOf(in.PeriodEnd)
	if in.PeriodEnd.IsZero() {
		p := cal.PeriodOf(frequency, from)
		from, to = p.Start, p.End
	}
	if to.Before(from) || to.Sub(from) > 92*24*time.Hour {
		return nil, tc, decimal.Zero, from, to, apperr.Validation("bad_period", "the period must be between 1 and 92 days")
	}
	emps, byID, err := loadRunEmployees(ctx, tx, `SELECT e.id, e.party_id, e.department_id, e.join_date, e.exit_date, e.pay_type FROM hr.employees e WHERE e.id = $1`,
		[]any{in.EmployeeID}, from, to)
	if err != nil {
		return nil, tc, decimal.Zero, from, to, err
	}
	e := emps[0]
	ids := []uuid.UUID{e.id}
	var have int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM hr.attendance_days WHERE employee_id = $1 AND work_date BETWEEN $2 AND $3`, e.id, from, to).Scan(&have); err != nil {
		return nil, tc, decimal.Zero, from, to, err
	}
	if have < e.covered && !noAttendance {
		if _, err := hr.ComputeRangeTx(ctx, tx, in.CompanyID, from, to, ids); err != nil {
			return nil, tc, decimal.Zero, from, to, err
		}
	}
	if err := loadVars(ctx, tx, varScope{companyID: in.CompanyID, from: from, to: to, taxStartMonth: taxStartMonth, ids: ids, byID: byID}); err != nil {
		return nil, tc, decimal.Zero, from, to, err
	}
	pieces, err := productionPieces(ctx, tx, in.CompanyID, ids, false, from, to)
	if err != nil {
		return nil, tc, decimal.Zero, from, to, err
	}
	for _, p := range pieces {
		e.vars["PIECES"] = e.vars["PIECES"].Add(p.Qty)
		e.vars["PIECE_AMOUNT"] = e.vars["PIECE_AMOUNT"].Add(p.Qty.Mul(p.Rate).Round(2))
	}
	if err := eachRow(ctx, tx, `SELECT code, amount FROM payroll.inputs WHERE employee_id = $1 AND NOT consumed AND run_id IS NULL AND effective_date <= $2`,
		func(rows pgx.Rows) error {
			var code string
			var amount decimal.Decimal
			if err := rows.Scan(&code, &amount); err != nil {
				return err
			}
			addInput(e, code, amount)
			return nil
		}, e.id, to); err != nil {
		return nil, tc, decimal.Zero, from, to, err
	}
	if tc, err = loadTaxContext(ctx, tx, in.CompanyID, country, taxStartMonth, frequency, to); err != nil {
		return nil, tc, decimal.Zero, from, to, err
	}
	finishVars(e, daysBetween(from, to), tc, to, noAttendance)
	return e, tc, rounding, from, to, nil
}
