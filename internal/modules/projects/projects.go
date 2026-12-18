// Package projects is the projects module (X11, ADR-0056): a project with a budget per cost type and
// a bill of quantities, and the entries that happen on it (materials issued to site, subcontractor
// bills with retention, timesheets, other costs, progress bills, retention releases). Every entry
// posts one journal in its own transaction; profit and budget against actual are sums of entries.
package projects

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Service runs the projects module.
type Service struct{ Pool *pgxpool.Pool }

var hundred = dec.I(100)

// Budget is the planned cost of a project per cost type.
type Budget struct {
	Material    dec.Decimal `json:"material"`
	Labor       dec.Decimal `json:"labor"`
	Subcontract dec.Decimal `json:"subcontract"`
	Other       dec.Decimal `json:"other"`
}

// BoqLine is one line of the bill of quantities: work the customer pays for by quantity.
type BoqLine struct {
	ID          uuid.UUID   `json:"id"`
	LineNo      int         `json:"line_no"`
	Description string      `json:"description"`
	Uom         string      `json:"uom"`
	Qty         dec.Decimal `json:"qty"`
	Rate        dec.Decimal `json:"rate"`
	BilledQty   dec.Decimal `json:"billed_qty"`
}

// ProjectInput creates or changes a project. Boq nil leaves the bill of quantities as it is.
type ProjectInput struct {
	CompanyID     uuid.UUID   `json:"-"`
	Code          string      `json:"code"`
	Name          string      `json:"name"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	WarehouseID   uuid.UUID   `json:"warehouse_id"`
	Status        string      `json:"status"`
	StartDate     *time.Time  `json:"start_date"`
	EndDate       *time.Time  `json:"end_date"`
	ContractValue dec.Decimal `json:"contract_value"`
	RetentionPct  dec.Decimal `json:"retention_pct"`
	Budget        Budget      `json:"budget"`
	Notes         string      `json:"notes"`
	Boq           []BoqLine   `json:"boq"`
}

// Totals is what a project has earned, cost and still holds, summed from its entries.
type Totals struct {
	Billed              dec.Decimal `json:"billed"`
	Material            dec.Decimal `json:"material"`
	Labor               dec.Decimal `json:"labor"`
	Subcontract         dec.Decimal `json:"subcontract"`
	Other               dec.Decimal `json:"other"`
	Cost                dec.Decimal `json:"cost"`
	Profit              dec.Decimal `json:"profit"`
	Hours               dec.Decimal `json:"hours"`
	Unbilled            dec.Decimal `json:"unbilled"`             // billable time and costs no bill has taken yet
	RetentionReceivable dec.Decimal `json:"retention_receivable"` // held by the customer
	RetentionPayable    dec.Decimal `json:"retention_payable"`    // held from subcontractors
}

// Project is a stored project with its totals.
type Project struct {
	ID            uuid.UUID   `json:"id"`
	Code          string      `json:"code"`
	Name          string      `json:"name"`
	CustomerID    *uuid.UUID  `json:"customer_id"`
	CustomerName  string      `json:"customer_name"`
	WarehouseID   *uuid.UUID  `json:"warehouse_id"`
	Status        string      `json:"status"`
	StartDate     *time.Time  `json:"start_date"`
	EndDate       *time.Time  `json:"end_date"`
	ContractValue dec.Decimal `json:"contract_value"`
	RetentionPct  dec.Decimal `json:"retention_pct"`
	Budget        Budget      `json:"budget"`
	Notes         string      `json:"notes"`
	Totals        Totals      `json:"totals"`
	// CustomerAdvance is money the customer has paid ahead (a retainer) that the next bill will use.
	CustomerAdvance dec.Decimal `json:"customer_advance"`
	Boq             []BoqLine   `json:"boq,omitempty"`
}

const projectSQL = `
	SELECT p.id, p.code, p.name, p.customer_id, coalesce(c.name, ''), p.warehouse_id, p.status, p.start_date, p.end_date,
	       p.contract_value, p.retention_pct, p.budget_material, p.budget_labor, p.budget_subcontract, p.budget_other, coalesce(p.notes, ''),
	       coalesce(t.billed, 0), coalesce(t.material, 0), coalesce(t.labor, 0), coalesce(t.subcontract, 0), coalesce(t.other, 0),
	       coalesce(t.hours, 0), coalesce(t.ret_in, 0), coalesce(t.ret_out, 0), coalesce(t.unbilled, 0),
	       coalesce((SELECT -sum(o.open_amount) FROM acct.open_items o
	                 WHERE o.company_id = p.company_id AND o.party_id = p.customer_id AND o.side = 'ar' AND o.open_amount < 0), 0)
	FROM projects.projects p
	LEFT JOIN core.parties c ON c.id = p.customer_id
	LEFT JOIN LATERAL (
	  SELECT sum(amount) FILTER (WHERE kind IN ('bill', 'time_bill')) AS billed,
	         sum(billable_amount) FILTER (WHERE billed_by IS NULL) AS unbilled,
	         sum(amount) FILTER (WHERE kind = 'material') AS material,
	         sum(amount) FILTER (WHERE kind = 'labor') AS labor,
	         sum(amount) FILTER (WHERE kind = 'subcontract') AS subcontract,
	         sum(amount) FILTER (WHERE kind = 'expense') AS other,
	         sum(hours) AS hours,
	         sum(retention) FILTER (WHERE kind IN ('bill', 'time_bill')) - coalesce(sum(amount) FILTER (WHERE kind = 'retention_bill'), 0) AS ret_in,
	         sum(retention) FILTER (WHERE kind = 'subcontract') - coalesce(sum(amount) FILTER (WHERE kind = 'retention_release'), 0) AS ret_out
	  FROM projects.entries e WHERE e.project_id = p.id) t ON true`

func scanProject(r pgx.Row) (Project, error) {
	var p Project
	t := &p.Totals
	err := r.Scan(&p.ID, &p.Code, &p.Name, &p.CustomerID, &p.CustomerName, &p.WarehouseID, &p.Status, &p.StartDate, &p.EndDate,
		&p.ContractValue, &p.RetentionPct, &p.Budget.Material, &p.Budget.Labor, &p.Budget.Subcontract, &p.Budget.Other, &p.Notes,
		&t.Billed, &t.Material, &t.Labor, &t.Subcontract, &t.Other, &t.Hours, &t.RetentionReceivable, &t.RetentionPayable, &t.Unbilled, &p.CustomerAdvance)
	t.Cost = t.Material.Add(t.Labor).Add(t.Subcontract).Add(t.Other)
	t.Profit = t.Billed.Sub(t.Cost)
	return p, err
}

// List returns the company's projects, newest first.
// ponytail: one page of 500; keyset pagination when a company runs more projects than that.
func (s *Service) List(ctx context.Context, companyID uuid.UUID, status string) ([]Project, error) {
	out := []Project{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, projectSQL+` WHERE p.company_id = $1 AND ($2 = '' OR p.status = $2) ORDER BY p.id DESC LIMIT 500`, companyID, status)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Project, error) { return scanProject(r) })
		return err
	})
	return out, err
}

// Get returns a project with its bill of quantities.
func (s *Service) Get(ctx context.Context, companyID, projectID uuid.UUID) (Project, error) {
	var out Project
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getTx(ctx, tx, companyID, projectID)
		return err
	})
	return out, err
}

func getTx(ctx context.Context, tx pgx.Tx, companyID, projectID uuid.UUID) (Project, error) {
	p, err := scanProject(tx.QueryRow(ctx, projectSQL+` WHERE p.id = $1 AND p.company_id = $2`, projectID, companyID))
	if err == pgx.ErrNoRows {
		return p, apperr.NotFound("project")
	}
	if err != nil {
		return p, err
	}
	rows, err := tx.Query(ctx, `SELECT id, line_no, description, uom, qty, rate, billed_qty FROM projects.boq_lines WHERE project_id = $1 ORDER BY line_no, id`, projectID)
	if err != nil {
		return p, err
	}
	p.Boq, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (BoqLine, error) {
		var l BoqLine
		err := r.Scan(&l.ID, &l.LineNo, &l.Description, &l.Uom, &l.Qty, &l.Rate, &l.BilledQty)
		return l, err
	})
	return p, err
}

func (in *ProjectInput) check(ctx context.Context, tx pgx.Tx) error {
	if in.Code == "" || in.Name == "" {
		return apperr.Validation("name_required", "a project needs a code and a name")
	}
	if in.Status == "" {
		in.Status = "open"
	}
	if in.Status != "open" && in.Status != "closed" {
		return apperr.Validation("bad_status", "a project is open or closed")
	}
	if in.RetentionPct.IsNegative() || in.RetentionPct.GreaterThan(hundred) {
		return apperr.Validation("bad_retention", "retention is a percentage from 0 to 100")
	}
	for _, v := range []dec.Decimal{in.ContractValue, in.Budget.Material, in.Budget.Labor, in.Budget.Subcontract, in.Budget.Other} {
		if v.IsNegative() {
			return apperr.Validation("bad_amount", "the contract value and the budget cannot be negative")
		}
	}
	if in.CustomerID != uuid.Nil {
		if _, err := partyName(ctx, tx, in.CompanyID, in.CustomerID, "customer"); err != nil {
			return err
		}
	}
	if in.WarehouseID != uuid.Nil {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.warehouses WHERE id = $1 AND company_id = $2)`, in.WarehouseID, in.CompanyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("warehouse")
		}
	}
	for _, l := range in.Boq {
		if l.Description == "" || !l.Qty.IsPositive() || l.Rate.IsNegative() {
			return apperr.Validation("bad_boq_line", "every line of the bill of quantities needs a description, a quantity and a rate")
		}
	}
	return nil
}

// partyName returns the name of a party of this company (the foreign key alone would not stop
// another tenant's party: constraint checks do not go through row-level security).
func partyName(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, what string) (string, error) {
	var name string
	err := tx.QueryRow(ctx, `SELECT name FROM core.parties WHERE id = $1 AND company_id = $2`, partyID, companyID).Scan(&name)
	if err == pgx.ErrNoRows {
		return "", apperr.NotFound(what)
	}
	return name, err
}

// Create adds a project.
func (s *Service) Create(ctx context.Context, in ProjectInput) (Project, error) {
	var out Project
	pid := ids.New()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := in.check(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO projects.projects (id, tenant_id, company_id, code, name, customer_id, warehouse_id, status, start_date, end_date,
				contract_value, retention_pct, budget_material, budget_labor, budget_subcontract, budget_other, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)`,
			pid, id.TenantID, in.CompanyID, in.Code, in.Name, nullUUID(in.CustomerID), nullUUID(in.WarehouseID), in.Status, in.StartDate, in.EndDate,
			dec.Money(in.ContractValue), in.RetentionPct, dec.Money(in.Budget.Material), dec.Money(in.Budget.Labor), dec.Money(in.Budget.Subcontract),
			dec.Money(in.Budget.Other), nullStr(in.Notes), nullUUID(id.UserID))
		if err != nil {
			return mapUnique(err, "project "+in.Code)
		}
		if err := saveBoq(ctx, tx, pid, in.Boq); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "projects.project", pid, audit.ActionCreate, nil, in); err != nil {
			return err
		}
		out, err = getTx(ctx, tx, in.CompanyID, pid)
		return err
	})
	return out, err
}

// Update changes a project: its details, budget and status, and the bill of quantities when given.
func (s *Service) Update(ctx context.Context, projectID uuid.UUID, in ProjectInput) (Project, error) {
	var out Project
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := in.check(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE projects.projects SET code = $3, name = $4, customer_id = $5, warehouse_id = $6, status = $7, start_date = $8, end_date = $9,
				contract_value = $10, retention_pct = $11, budget_material = $12, budget_labor = $13, budget_subcontract = $14, budget_other = $15,
				notes = $16, updated_at = now(), version = version + 1
			WHERE id = $1 AND company_id = $2`,
			projectID, in.CompanyID, in.Code, in.Name, nullUUID(in.CustomerID), nullUUID(in.WarehouseID), in.Status, in.StartDate, in.EndDate,
			dec.Money(in.ContractValue), in.RetentionPct, dec.Money(in.Budget.Material), dec.Money(in.Budget.Labor), dec.Money(in.Budget.Subcontract),
			dec.Money(in.Budget.Other), nullStr(in.Notes))
		if err != nil {
			return mapUnique(err, "project "+in.Code)
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("project")
		}
		if in.Boq != nil {
			if err := saveBoq(ctx, tx, projectID, in.Boq); err != nil {
				return err
			}
		}
		if err := audit.Write(ctx, tx, "projects.project", projectID, audit.ActionUpdate, nil, in); err != nil {
			return err
		}
		out, err = getTx(ctx, tx, in.CompanyID, projectID)
		return err
	})
	return out, err
}

// saveBoq makes the stored bill of quantities equal to lines: a line with an id is changed (never
// below what is already billed), one without is added, and a stored line that is left out is removed
// unless it has been billed.
func saveBoq(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, lines []BoqLine) error {
	id, _ := tenancy.From(ctx)
	keep := make([]uuid.UUID, 0, len(lines))
	for i, l := range lines {
		if l.ID == uuid.Nil {
			l.ID = ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO projects.boq_lines (id, tenant_id, project_id, line_no, description, uom, qty, rate) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				l.ID, id.TenantID, projectID, i+1, l.Description, l.Uom, dec.Qty(l.Qty), dec.Money(l.Rate)); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `
				UPDATE projects.boq_lines SET line_no = $3, description = $4, uom = $5, qty = $6, rate = $7
				WHERE id = $1 AND project_id = $2 AND billed_qty <= $6`,
				l.ID, projectID, i+1, l.Description, l.Uom, dec.Qty(l.Qty), dec.Money(l.Rate))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return apperr.Conflict("boq_below_billed", "%s: the quantity cannot go below what is already billed", l.Description)
			}
		}
		keep = append(keep, l.ID)
	}
	var billed string
	err := tx.QueryRow(ctx, `SELECT description FROM projects.boq_lines WHERE project_id = $1 AND NOT (id = ANY($2)) AND billed_qty > 0 LIMIT 1`, projectID, keep).Scan(&billed)
	if err == nil {
		return apperr.Conflict("boq_line_billed", "%s has been billed and cannot be removed", billed)
	}
	if err != pgx.ErrNoRows {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM projects.boq_lines WHERE project_id = $1 AND NOT (id = ANY($2))`, projectID, keep)
	return err
}

func mapUnique(err error, what string) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return apperr.Conflict("duplicate", "%s already exists", what)
	}
	return err
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
