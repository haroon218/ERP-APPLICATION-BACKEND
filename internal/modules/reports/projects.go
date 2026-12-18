package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// UtilisationRow is one worker: the hours on timesheets and how many of them are billed on to a customer (X12, ADR-0057).
type UtilisationRow struct {
	Worker        string      `json:"worker"`
	Hours         dec.Decimal `json:"hours"`
	BillableHours dec.Decimal `json:"billable_hours"`
	Pct           dec.Decimal `json:"utilisation_percent"`
	Cost          dec.Decimal `json:"cost"`
	BillableValue dec.Decimal `json:"billable_value"`
}

// utilisationSQL: $1 company, $2 from, $3 to.
const utilisationSQL = `
	SELECT l.worker, sum(l.qty), coalesce(sum(l.qty) FILTER (WHERE l.bill_rate > 0), 0), sum(l.amount), sum(l.qty * l.bill_rate)
	FROM projects.entry_lines l JOIN projects.entries e ON e.id = l.entry_id
	WHERE e.company_id = $1 AND e.kind = 'labor' AND e.doc_date BETWEEN $2 AND $3 AND l.worker IS NOT NULL
	GROUP BY l.worker ORDER BY l.worker LIMIT 1000`

// Project reports (X11, ADR-0056), read from the project entries: what each project has billed and
// cost (profit), and each cost type against its budget.

// PermProjects guards the project reports.
const PermProjects = "reports.projects.view"

// ProjectProfitRow is one project.
type ProjectProfitRow struct {
	Code        string      `json:"code"`
	Name        string      `json:"name"`
	Customer    string      `json:"customer"`
	Status      string      `json:"status"`
	Contract    dec.Decimal `json:"contract_value"`
	Billed      dec.Decimal `json:"billed"`
	Material    dec.Decimal `json:"material"`
	Labor       dec.Decimal `json:"labor"`
	Subcontract dec.Decimal `json:"subcontract"`
	Other       dec.Decimal `json:"other"`
	Cost        dec.Decimal `json:"cost"`
	Profit      dec.Decimal `json:"profit"`
	MarginPct   dec.Decimal `json:"margin_percent"`
	Unbilled    dec.Decimal `json:"unbilled"` // time and costs to bill on that no bill has taken yet
	budget      [4]dec.Decimal
}

// ProjectBudgetRow is one cost type of one project.
type ProjectBudgetRow struct {
	Code     string      `json:"code"`
	Name     string      `json:"name"`
	CostType string      `json:"cost_type"`
	Budget   dec.Decimal `json:"budget"`
	Actual   dec.Decimal `json:"actual"`
	Left     dec.Decimal `json:"left"`
	UsedPct  dec.Decimal `json:"used_percent"`
}

// projectsSQL: $1 company.
const projectsSQL = `
	SELECT p.code, p.name, coalesce(c.name, ''), p.status, p.contract_value,
	       coalesce(sum(e.amount) FILTER (WHERE e.kind IN ('bill', 'time_bill')), 0), coalesce(sum(e.amount) FILTER (WHERE e.kind = 'material'), 0),
	       coalesce(sum(e.amount) FILTER (WHERE e.kind = 'labor'), 0), coalesce(sum(e.amount) FILTER (WHERE e.kind = 'subcontract'), 0),
	       coalesce(sum(e.amount) FILTER (WHERE e.kind = 'expense'), 0),
	       coalesce(sum(e.billable_amount) FILTER (WHERE e.billed_by IS NULL), 0),
	       p.budget_material, p.budget_labor, p.budget_subcontract, p.budget_other
	FROM projects.projects p
	LEFT JOIN core.parties c ON c.id = p.customer_id
	LEFT JOIN projects.entries e ON e.project_id = p.id
	WHERE p.company_id = $1
	GROUP BY p.id, c.name ORDER BY p.code LIMIT 1000`

func projectRows(ctx context.Context, s *Service) ([]ProjectProfitRow, error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return nil, err
	}
	out := []ProjectProfitRow{}
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, projectsSQL, co)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ProjectProfitRow, error) {
			var x ProjectProfitRow
			err := r.Scan(&x.Code, &x.Name, &x.Customer, &x.Status, &x.Contract, &x.Billed, &x.Material, &x.Labor, &x.Subcontract, &x.Other, &x.Unbilled,
				&x.budget[0], &x.budget[1], &x.budget[2], &x.budget[3])
			x.Cost = x.Material.Add(x.Labor).Add(x.Subcontract).Add(x.Other)
			x.Profit = x.Billed.Sub(x.Cost)
			x.MarginPct = sharePct(x.Profit, x.Billed)
			return x, err
		})
		return err
	})
	return out, err
}

func init() {
	wrap(listReport{ID: "projects.profit", Title: "Project profit", Permission: PermProjects,
		Header: []string{"Code", "Project", "Customer", "Status", "Contract", "Billed", "Materials", "Labour", "Subcontractors", "Other", "Cost", "Profit", "Margin %", "Not billed yet"}},
		func(ctx context.Context, s *Service, p Params) ([]ProjectProfitRow, any, error) {
			out, err := projectRows(ctx, s)
			var billed, cost dec.Decimal
			for _, x := range out {
				billed, cost = billed.Add(x.Billed), cost.Add(x.Cost)
			}
			return out, map[string]any{"billed": billed, "cost": cost, "profit": billed.Sub(cost), "margin_percent": sharePct(billed.Sub(cost), billed)}, err
		},
		func(x ProjectProfitRow) []string {
			return []string{x.Code, x.Name, x.Customer, x.Status, ds(x.Contract), ds(x.Billed), ds(x.Material), ds(x.Labor), ds(x.Subcontract),
				ds(x.Other), ds(x.Cost), ds(x.Profit), ds(x.MarginPct), ds(x.Unbilled)}
		})

	wrap(listReport{ID: "projects.budget", Title: "Project budget against actual", Permission: PermProjects,
		Header: []string{"Code", "Project", "Cost", "Budget", "Actual", "Left", "Used %"}},
		func(ctx context.Context, s *Service, p Params) ([]ProjectBudgetRow, any, error) {
			ps, err := projectRows(ctx, s)
			out := []ProjectBudgetRow{}
			var budget, actual dec.Decimal
			for _, x := range ps {
				for i, a := range []dec.Decimal{x.Material, x.Labor, x.Subcontract, x.Other} {
					b := x.budget[i]
					out = append(out, ProjectBudgetRow{Code: x.Code, Name: x.Name, CostType: []string{"Materials", "Labour", "Subcontractors", "Other"}[i],
						Budget: b, Actual: a, Left: b.Sub(a), UsedPct: sharePct(a, b)})
					budget, actual = budget.Add(b), actual.Add(a)
				}
			}
			return out, map[string]any{"budget": budget, "actual": actual, "left": budget.Sub(actual), "used_percent": sharePct(actual, budget)}, err
		},
		func(x ProjectBudgetRow) []string {
			return []string{x.Code, x.Name, x.CostType, ds(x.Budget), ds(x.Actual), ds(x.Left), ds(x.UsedPct)}
		})
}

func init() {
	wrap(listReport{ID: "projects.utilisation", Title: "Utilisation", Permission: PermProjects,
		Header: []string{"Worker", "Hours", "Billable hours", "Utilisation %", "Cost", "Billable value"}},
		func(ctx context.Context, s *Service, p Params) ([]UtilisationRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			out := []UtilisationRow{}
			var t UtilisationRow
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, utilisationSQL, co, rg.From, rg.To)
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (UtilisationRow, error) {
					var x UtilisationRow
					err := r.Scan(&x.Worker, &x.Hours, &x.BillableHours, &x.Cost, &x.BillableValue)
					x.Pct, x.Cost, x.BillableValue = sharePct(x.BillableHours, x.Hours), dec.Money(x.Cost), dec.Money(x.BillableValue)
					t.Hours, t.BillableHours = t.Hours.Add(x.Hours), t.BillableHours.Add(x.BillableHours)
					t.Cost, t.BillableValue = t.Cost.Add(x.Cost), t.BillableValue.Add(x.BillableValue)
					return x, err
				})
				return err
			})
			return out, map[string]any{"hours": t.Hours, "billable_hours": t.BillableHours, "utilisation_percent": sharePct(t.BillableHours, t.Hours),
				"cost": t.Cost, "billable_value": t.BillableValue}, err
		},
		func(x UtilisationRow) []string {
			return []string{x.Worker, ds(x.Hours), ds(x.BillableHours), ds(x.Pct), ds(x.Cost), ds(x.BillableValue)}
		})
}
