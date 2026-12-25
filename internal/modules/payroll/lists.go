package payroll

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Keyset-paginated lists of the payroll set-up and of loans. Each reads the caller's company and
// takes the position of the last row of the previous page, never an offset.

func (s *Service) listTx(ctx context.Context, companyID uuid.UUID, perm string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return s.tx(ctx, perm, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := hr.CheckCompany(ctx, companyID, "company"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// ComponentInfo is a stored pay component.
type ComponentInfo struct {
	ID          uuid.UUID `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	Calc        string    `json:"calc"`
	Formula     string    `json:"formula,omitempty"`
	Taxable     bool      `json:"taxable"`
	AccountRole string    `json:"account_role"`
	Sort        int       `json:"sort_order"`
	IsActive    bool      `json:"is_active"`
	Version     int       `json:"version"`
}

// ListComponents lists components by code; after is the last code of the previous page.
func (s *Service) ListComponents(ctx context.Context, companyID uuid.UUID, after string, limit int) ([]ComponentInfo, error) {
	out := []ComponentInfo{}
	err := s.listTx(ctx, companyID, PermComponentView, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, code, name, kind, calc, coalesce(formula, ''), taxable, account_role, sort_order, is_active, version
			FROM payroll.components WHERE company_id = $1 AND code > $2 ORDER BY code LIMIT $3`, companyID, after, clamp(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ComponentInfo, error) {
			var c ComponentInfo
			err := row.Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Calc, &c.Formula, &c.Taxable, &c.AccountRole, &c.Sort, &c.IsActive, &c.Version)
			return c, err
		})
		return err
	})
	return out, err
}

// StructureLineInfo is a component in a structure.
type StructureLineInfo struct {
	ComponentID     uuid.UUID        `json:"component_id"`
	Code            string           `json:"code"`
	Name            string           `json:"name"`
	Kind            string           `json:"kind"`
	DefaultValue    *decimal.Decimal `json:"default_value,omitempty"`
	FormulaOverride string           `json:"formula_override,omitempty"`
	Sort            int              `json:"sort_order"`
}

// StructureInfo is a stored salary structure with its components.
type StructureInfo struct {
	ID      uuid.UUID           `json:"id"`
	Code    string              `json:"code"`
	Name    string              `json:"name"`
	Version int                 `json:"version"`
	Lines   []StructureLineInfo `json:"lines"`
}

// ListStructures lists structures by code, each with its lines (one query for the page's lines).
func (s *Service) ListStructures(ctx context.Context, companyID uuid.UUID, after string, limit int) ([]StructureInfo, error) {
	out := []StructureInfo{}
	err := s.listTx(ctx, companyID, PermStructureView, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, code, name, version FROM payroll.structures WHERE company_id = $1 AND code > $2 ORDER BY code LIMIT $3`,
			companyID, after, clamp(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (StructureInfo, error) {
			x := StructureInfo{Lines: []StructureLineInfo{}}
			err := row.Scan(&x.ID, &x.Code, &x.Name, &x.Version)
			return x, err
		})
		if err != nil || len(out) == 0 {
			return err
		}
		idx := make(map[uuid.UUID]int, len(out))
		structIDs := make([]uuid.UUID, len(out))
		for i, x := range out {
			idx[x.ID], structIDs[i] = i, x.ID
		}
		rows, err = tx.Query(ctx, `
			SELECT l.structure_id, c.id, c.code, c.name, c.kind, l.default_value, coalesce(l.formula_override, ''), l.sort_order
			FROM payroll.structure_lines l JOIN payroll.components c ON c.id = l.component_id
			WHERE l.structure_id = ANY($1) ORDER BY l.structure_id, l.sort_order, c.code`, structIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sid uuid.UUID
			var l StructureLineInfo
			var def decimal.NullDecimal
			if err := rows.Scan(&sid, &l.ComponentID, &l.Code, &l.Name, &l.Kind, &def, &l.FormulaOverride, &l.Sort); err != nil {
				return err
			}
			if def.Valid {
				v := def.Decimal
				l.DefaultValue = &v
			}
			out[idx[sid]].Lines = append(out[idx[sid]].Lines, l)
		}
		return rows.Err()
	})
	return out, err
}

// PayGroup is a stored pay group.
type PayGroup struct {
	ID                   uuid.UUID       `json:"id"`
	Code                 string          `json:"code"`
	Name                 string          `json:"name"`
	Frequency            string          `json:"frequency"`
	Country              string          `json:"country"`
	TaxYearStartMonth    int             `json:"tax_year_start_month"`
	NetRounding          decimal.Decimal `json:"net_rounding"`
	Calendar             Calendar        `json:"calendar"`
	PayWithoutAttendance bool            `json:"pay_without_attendance"`
	IsActive             bool            `json:"is_active"`
	Version              int             `json:"version"`
}

// ListPayGroups lists pay groups by code.
func (s *Service) ListPayGroups(ctx context.Context, companyID uuid.UUID, after string, limit int) ([]PayGroup, error) {
	out := []PayGroup{}
	err := s.listTx(ctx, companyID, PermStructureView, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, code, name, frequency, country, tax_year_start_month, net_rounding, calendar, pay_without_attendance, is_active, version
			FROM payroll.pay_groups WHERE company_id = $1 AND code > $2 ORDER BY code LIMIT $3`, companyID, after, clamp(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (PayGroup, error) {
			var g PayGroup
			err := row.Scan(&g.ID, &g.Code, &g.Name, &g.Frequency, &g.Country, &g.TaxYearStartMonth, &g.NetRounding, &g.Calendar, &g.PayWithoutAttendance, &g.IsActive, &g.Version)
			return g, err
		})
		return err
	})
	return out, err
}

// LoanRow is a loan with what a list shows.
type LoanRow struct {
	Loan
	EmployeeNo        string          `json:"employee_no"`
	EmployeeName      string          `json:"employee_name"`
	DisbursedOn       time.Time       `json:"disbursed_on"`
	InstallmentAmount decimal.Decimal `json:"installment_amount"`
	StartPeriod       time.Time       `json:"start_period"`
}

// LoanQuery filters loans; the list is newest first and BeforeID is the last id of the previous page.
type LoanQuery struct {
	CompanyID  uuid.UUID
	Status     string // active, settled, cancelled; empty = all
	EmployeeID uuid.UUID
	BeforeID   uuid.UUID
	Limit      int
}

// ListLoans lists loans (payroll.loan.view). Without the permission the caller must filter on
// their own employee record.
func (s *Service) ListLoans(ctx context.Context, q LoanQuery) ([]LoanRow, error) {
	switch q.Status {
	case "", "active", "settled", "cancelled":
	default:
		return nil, apperr.Validation("bad_status", "unknown loan status %q", q.Status)
	}
	out := []LoanRow{}
	err := s.listTx(ctx, q.CompanyID, "", func(ctx context.Context, tx pgx.Tx) error {
		if auth.Check(ctx, PermLoanView) != nil {
			if q.EmployeeID == uuid.Nil {
				return auth.Check(ctx, PermLoanView)
			}
			if err := hr.SelfOrTx(ctx, tx, q.EmployeeID, PermLoanView); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.doc_no, l.employee_id, l.kind, l.principal, l.outstanding, l.status,
			       (SELECT count(*) FROM payroll.loan_installments i WHERE i.loan_id = l.id AND i.status <> 'skipped')::int,
			       e.employee_no, p.name, l.disbursed_on, l.installment_amount, l.start_period
			FROM payroll.loans l JOIN hr.employees e ON e.id = l.employee_id JOIN core.parties p ON p.id = e.party_id
			WHERE l.company_id = $1 AND ($2 = '' OR l.status = $2) AND ($3::uuid IS NULL OR l.employee_id = $3) AND ($4::uuid IS NULL OR l.id < $4)
			ORDER BY l.id DESC LIMIT $5`, q.CompanyID, q.Status, nullUUID(q.EmployeeID), nullUUID(q.BeforeID), clamp(q.Limit, 50, 200))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (LoanRow, error) {
			var x LoanRow
			err := row.Scan(&x.ID, &x.DocNo, &x.EmployeeID, &x.Kind, &x.Principal, &x.Outstanding, &x.Status, &x.Installments,
				&x.EmployeeNo, &x.EmployeeName, &x.DisbursedOn, &x.InstallmentAmount, &x.StartPeriod)
			return x, err
		})
		return err
	})
	return out, err
}
