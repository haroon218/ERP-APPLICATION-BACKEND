package payroll

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Salaries. An employee's first salary, agreed on hiring, is set with SetSalary and applies at
// once. Every later change is a revision: ProposeSalary records it, and a different person
// approves it with DecideSalary (maker-checker). Nobody may set, propose or approve their own
// salary. Only approved salaries reach payroll.employee_salaries, which payroll runs read.

// Salary revision statuses.
const (
	RevisionPending  = "pending"
	RevisionApproved = "approved"
	RevisionRejected = "rejected"
)

// SalaryInput assigns a structure and amounts to an employee from a date.
type SalaryInput struct {
	CompanyID     uuid.UUID                  `json:"company_id"`
	EmployeeID    uuid.UUID                  `json:"employee_id"`
	StructureID   uuid.UUID                  `json:"structure_id"`
	EffectiveFrom time.Time                  `json:"effective_from"`
	Values        map[string]decimal.Decimal `json:"values"` // fixed amounts by component code, and variables such as OTHER_ANNUAL_INCOME
	Rate          decimal.Decimal            `json:"rate"`   // per day, hour or piece, for RATE
	// ArrearsPayDate, on a revision that starts in a period already posted, pays the difference
	// for those periods as an ARREARS input in the run covering this date. It is required when
	// such periods exist.
	ArrearsPayDate time.Time `json:"arrears_pay_date"`
	Reason         string    `json:"reason"`
}

// SalaryRevision is a proposed salary change and its decision.
type SalaryRevision struct {
	ID             uuid.UUID                  `json:"id"`
	CompanyID      uuid.UUID                  `json:"company_id"`
	EmployeeID     uuid.UUID                  `json:"employee_id"`
	EmployeeNo     string                     `json:"employee_no"`
	EmployeeName   string                     `json:"employee_name"`
	StructureID    uuid.UUID                  `json:"structure_id"`
	EffectiveFrom  time.Time                  `json:"effective_from"`
	Values         map[string]decimal.Decimal `json:"values"`
	Rate           decimal.Decimal            `json:"rate"`
	ArrearsPayDate *time.Time                 `json:"arrears_pay_date,omitempty"`
	Reason         string                     `json:"reason,omitempty"`
	Status         string                     `json:"status"`
	Arrears        *decimal.Decimal           `json:"arrears,omitempty"`
	ProposedBy     *uuid.UUID                 `json:"proposed_by,omitempty"`
	ProposedAt     time.Time                  `json:"proposed_at"`
	DecidedBy      *uuid.UUID                 `json:"decided_by,omitempty"`
	DecidedAt      *time.Time                 `json:"decided_at,omitempty"`
	Comment        string                     `json:"decision_comment,omitempty"`
	Version        int                        `json:"version"`
}

func (r SalaryRevision) input() SalaryInput {
	in := SalaryInput{CompanyID: r.CompanyID, EmployeeID: r.EmployeeID, StructureID: r.StructureID, EffectiveFrom: r.EffectiveFrom,
		Values: r.Values, Rate: r.Rate, Reason: r.Reason}
	if r.ArrearsPayDate != nil {
		in.ArrearsPayDate = *r.ArrearsPayDate
	}
	return in
}

// SetSalary sets an employee's first salary and applies it at once. An employee who already has a
// salary gets a revision instead (ProposeSalary), approved by someone else. The returned arrears
// are always zero: a first salary has no earlier payslips to correct.
func (s *Service) SetSalary(ctx context.Context, in SalaryInput) (decimal.Decimal, error) {
	err := s.tx(ctx, PermSalaryCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if !in.ArrearsPayDate.IsZero() {
			return apperr.Validation("arrears_on_revision_only", "arrears are paid on a salary revision; propose a revision instead")
		}
		eff, plan, err := validateSalary(ctx, tx, &in)
		if err != nil {
			return err
		}
		if err := notOwnSalary(ctx, tx, in.EmployeeID); err != nil {
			return err
		}
		var has bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll.employee_salaries WHERE employee_id = $1)`, in.EmployeeID).Scan(&has); err != nil {
			return err
		}
		if has {
			return apperr.Conflict("revision_needs_approval", "this employee already has a salary; propose a revision for another person to approve")
		}
		_, err = applySalary(ctx, tx, in, plan, eff, uuid.Nil, id.UserID, uuid.Nil)
		return err
	})
	return decimal.Zero, err
}

// ProposeSalary records a salary revision for approval. Nothing reaches payroll until another
// person approves it.
func (s *Service) ProposeSalary(ctx context.Context, in SalaryInput) (SalaryRevision, error) {
	var out SalaryRevision
	err := s.tx(ctx, PermSalaryCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		eff, _, err := validateSalary(ctx, tx, &in)
		if err != nil {
			return err
		}
		if err := notOwnSalary(ctx, tx, in.EmployeeID); err != nil {
			return err
		}
		if len(in.Reason) > 500 {
			return apperr.Validation("reason_too_long", "the reason is limited to 500 characters")
		}
		if err := arrearsDateValid(ctx, tx, in, eff); err != nil {
			return err
		}
		raw, err := json.Marshal(in.Values)
		if err != nil {
			return err
		}
		newID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO payroll.salary_revisions (id, tenant_id, company_id, employee_id, structure_id, effective_from, "values", rate, arrears_pay_date, reason, proposed_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			newID, id.TenantID, in.CompanyID, in.EmployeeID, in.StructureID, eff, raw, in.Rate, nullDate(in.ArrearsPayDate), nullStr(in.Reason), nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = readRevision(ctx, tx, newID, ""); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "payroll.salary_revision", newID, audit.ActionCreate, nil, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, "payroll.salary.proposed", "payroll.salary_revision", newID,
			map[string]any{"employee_id": in.EmployeeID, "effective_from": eff.Format("2006-01-02")})
	})
	return out, err
}

// DecideSalary approves or rejects a pending revision. The person who proposed it cannot approve
// it, and nobody can approve a change to their own salary. Approval applies the salary and, with
// an arrears pay date, queues the arrears, all in the same transaction.
func (s *Service) DecideSalary(ctx context.Context, revisionID uuid.UUID, approve bool, comment string) (SalaryRevision, error) {
	var out SalaryRevision
	err := s.tx(ctx, PermSalaryApprove, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if len(comment) > 500 {
			return apperr.Validation("comment_too_long", "the comment is limited to 500 characters")
		}
		rev, err := readRevision(ctx, tx, revisionID, " FOR UPDATE OF v")
		if err != nil {
			return err
		}
		if rev.Status != RevisionPending {
			return apperr.Conflict("bad_status", "this salary revision is already %s", rev.Status)
		}
		status, action, event := RevisionRejected, audit.ActionCancel, "payroll.salary.rejected"
		var arrears *decimal.Decimal
		if approve {
			if id.UserID != uuid.Nil && rev.ProposedBy != nil && *rev.ProposedBy == id.UserID {
				return apperr.Forbidden("self_approval", "a salary revision cannot be approved by the person who proposed it")
			}
			if own, err := ownEmployee(ctx, tx, rev.EmployeeID); err != nil {
				return err
			} else if own {
				return apperr.Forbidden("self_approval", "nobody can approve a change to their own salary")
			}
			in := rev.input()
			eff, plan, err := validateSalary(ctx, tx, &in)
			if err != nil {
				return err
			}
			if err := arrearsDateValid(ctx, tx, in, eff); err != nil {
				return err
			}
			proposer := uuid.Nil
			if rev.ProposedBy != nil {
				proposer = *rev.ProposedBy
			}
			a, err := applySalary(ctx, tx, in, plan, eff, rev.ID, proposer, id.UserID)
			if err != nil {
				return err
			}
			arrears = &a
			status, action, event = RevisionApproved, audit.ActionApprove, ""
		}
		if _, err := tx.Exec(ctx, `
			UPDATE payroll.salary_revisions SET status = $2, arrears = $3, decided_by = $4, decided_at = now(), decision_comment = $5, version = version + 1
			WHERE id = $1`, rev.ID, status, arrears, nullUUID(id.UserID), nullStr(comment)); err != nil {
			return err
		}
		if out, err = readRevision(ctx, tx, rev.ID, ""); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "payroll.salary_revision", rev.ID, action, map[string]any{"status": rev.Status}, map[string]any{"status": status, "arrears": arrears, "comment": comment}); err != nil {
			return err
		}
		if event == "" { // approval already published payroll.salary.revised
			return nil
		}
		return events.Emit(ctx, tx, event, "payroll.salary_revision", rev.ID, map[string]any{"employee_id": rev.EmployeeID})
	})
	return out, err
}

// validateSalary checks the input against the company, the employee and the structure, and
// returns the effective date and the compiled structure.
func validateSalary(ctx context.Context, tx pgx.Tx, in *SalaryInput) (time.Time, *Plan, error) {
	if in.EffectiveFrom.IsZero() {
		return time.Time{}, nil, apperr.Validation("effective_from_required", "the effective date is required")
	}
	if in.Rate.IsNegative() {
		return time.Time{}, nil, apperr.Validation("bad_rate", "the rate cannot be negative")
	}
	if err := employeeOf(ctx, tx, in.CompanyID, in.EmployeeID); err != nil {
		return time.Time{}, nil, err
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll.structures WHERE id = $1 AND company_id = $2)`, in.StructureID, in.CompanyID).Scan(&ok); err != nil {
		return time.Time{}, nil, err
	}
	if !ok {
		return time.Time{}, nil, apperr.NotFound("salary structure")
	}
	plan, err := loadPlan(ctx, tx, in.StructureID)
	if err != nil {
		return time.Time{}, nil, err
	}
	if len(plan.comps) == 0 {
		return time.Time{}, nil, apperr.NotFound("salary structure")
	}
	known := map[string]bool{}
	for _, v := range BuiltinVars {
		known[v] = true
	}
	for _, c := range plan.comps {
		known[c.Code] = true
	}
	for code := range in.Values {
		if !known[code] {
			return time.Time{}, nil, apperr.Validation("unknown_component", "%s is not a component of the structure or a variable", code)
		}
	}
	if in.Values == nil {
		in.Values = map[string]decimal.Decimal{}
	}
	return hr.DateOf(in.EffectiveFrom), plan, nil
}

// ownEmployee reports whether the employee record is the caller's own.
func ownEmployee(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID) (bool, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return false, tenancy.ErrNoIdentity
	}
	if id.UserID == uuid.Nil {
		return false, nil
	}
	var own bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.employees WHERE id = $1 AND user_id = $2)`, employeeID, id.UserID).Scan(&own)
	return own, err
}

func notOwnSalary(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID) error {
	own, err := ownEmployee(ctx, tx, employeeID)
	if err != nil {
		return err
	}
	if own {
		return apperr.Forbidden("own_salary", "nobody can set or change their own salary")
	}
	return nil
}

// arrearsDateValid requires an arrears pay date when regular payroll is already posted on or after
// the effective date, and refuses one inside a period that is already approved.
func arrearsDateValid(ctx context.Context, tx pgx.Tx, in SalaryInput, eff time.Time) error {
	if !in.ArrearsPayDate.IsZero() {
		return checkOpen(ctx, tx, in.CompanyID, in.EmployeeID, in.ArrearsPayDate)
	}
	var posted bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		               WHERE p.employee_id = $1 AND r.kind = 'regular' AND r.status IN ('posted','paid') AND p.period_end >= $2)`,
		in.EmployeeID, eff).Scan(&posted); err != nil {
		return err
	}
	if posted {
		return apperr.Validation("arrears_pay_date_required", "payroll from %s is already posted; give an arrears pay date so the difference is paid", eff.Format("2006-01-02"))
	}
	return nil
}

// applySalary writes an approved salary and queues its arrears. A run that is approved, or
// computed without error, for a period on or after the effective date would keep the old pay, so
// it must be posted (arrears then cover it) or unlocked first.
func applySalary(ctx context.Context, tx pgx.Tx, in SalaryInput, plan *Plan, eff time.Time, revisionID, createdBy, approvedBy uuid.UUID) (decimal.Decimal, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return decimal.Zero, tenancy.ErrNoIdentity
	}
	var doc string
	err := tx.QueryRow(ctx, `
		SELECT r.doc_no FROM payroll.runs r JOIN payroll.payslips p ON p.run_id = r.id
		WHERE p.employee_id = $1 AND p.period_end >= $2 AND (r.status = 'approved' OR (r.status = 'computed' AND p.error IS NULL)) LIMIT 1`,
		in.EmployeeID, eff).Scan(&doc)
	if err == nil {
		return decimal.Zero, apperr.Conflict("run_in_progress", "run %s pays this employee for a period from %s; post it or unlock it before changing the salary", doc, eff.Format("2006-01-02"))
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return decimal.Zero, err
	}
	raw, err := json.Marshal(in.Values)
	if err != nil {
		return decimal.Zero, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payroll.employee_salaries (id, tenant_id, company_id, employee_id, structure_id, effective_from, "values", rate, created_by, revision_id, approved_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (tenant_id, employee_id, effective_from) DO UPDATE SET structure_id = EXCLUDED.structure_id, "values" = EXCLUDED."values", rate = EXCLUDED.rate,
			created_by = EXCLUDED.created_by, revision_id = EXCLUDED.revision_id, approved_by = EXCLUDED.approved_by`,
		ids.New(), id.TenantID, in.CompanyID, in.EmployeeID, in.StructureID, eff, raw, in.Rate, nullUUID(createdBy), nullUUID(revisionID), nullUUID(approvedBy)); err != nil {
		return decimal.Zero, err
	}
	arrears := decimal.Zero
	if !in.ArrearsPayDate.IsZero() {
		if arrears, err = revisionArrears(ctx, tx, plan, in, eff); err != nil {
			return decimal.Zero, err
		}
		if !arrears.IsZero() {
			if err := AddInputTx(ctx, tx, InputEntry{CompanyID: in.CompanyID, EmployeeID: in.EmployeeID, Code: "ARREARS", Amount: arrears,
				Date: in.ArrearsPayDate, Note: "Salary revision from " + eff.Format("2006-01-02")}); err != nil {
				return decimal.Zero, err
			}
		}
	}
	after := map[string]any{"employee_id": in.EmployeeID, "structure_id": in.StructureID, "effective_from": eff, "values": in.Values, "rate": in.Rate, "arrears": arrears}
	if revisionID != uuid.Nil {
		after["revision_id"] = revisionID
	}
	if err := audit.Write(ctx, tx, "payroll.employee_salary", in.EmployeeID, audit.ActionUpdate, nil, after); err != nil {
		return decimal.Zero, err
	}
	payload := map[string]any{"employee_id": in.EmployeeID, "effective_from": eff.Format("2006-01-02")}
	if revisionID != uuid.Nil {
		payload["revision_id"] = revisionID
	}
	return arrears, events.Emit(ctx, tx, "payroll.salary.revised", "payroll.employee_salary", in.EmployeeID, payload)
}

// revisionArrears recomputes each posted payslip from the revision date onwards with the new
// amounts, using the variables stored on the payslip (days, hours, overtime), and returns the
// change in salary-driven pay: earnings that are not one-off inputs, less deductions charged to
// salary expense (loss of pay). Statutory deductions on the arrears are taken when they are paid.
func revisionArrears(ctx context.Context, tx pgx.Tx, plan *Plan, in SalaryInput, eff time.Time) (decimal.Decimal, error) {
	total := decimal.Zero
	rows, err := tx.Query(ctx, `
		SELECT p.vars, p.period_start, p.period_end,
		       (SELECT coalesce(jsonb_object_agg(l.code, l.amount), '{}') FROM payroll.payslip_lines l WHERE l.payslip_id = p.id)
		FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		WHERE p.employee_id = $1 AND r.status IN ('posted','paid') AND r.kind = 'regular' AND p.period_end >= $2
		ORDER BY p.period_start LIMIT 36`, in.EmployeeID, eff)
	if err != nil {
		return total, err
	}
	defer rows.Close()
	for rows.Next() {
		var rawVars, rawLines []byte
		var from, to time.Time
		if err := rows.Scan(&rawVars, &from, &to, &rawLines); err != nil {
			return total, err
		}
		vars, old := map[string]decimal.Decimal{}, map[string]decimal.Decimal{}
		if err := json.Unmarshal(rawVars, &vars); err != nil {
			return total, err
		}
		if err := json.Unmarshal(rawLines, &old); err != nil {
			return total, err
		}
		vars["RATE"] = in.Rate
		slip, err := plan.Compute(SlipInput{Vars: vars, Values: in.Values, Slab: func(decimal.Decimal) (decimal.Decimal, error) { return decimal.Zero, nil }})
		if err != nil {
			return total, apperr.Validation("arrears_failed", "arrears for %s could not be computed: %v", from.Format("2006-01"), err)
		}
		diff := decimal.Zero
		for _, l := range slip.Lines {
			switch {
			case l.Calc == CalcInput:
			case l.Kind == KindEarning:
				diff = diff.Add(l.Amount.Sub(old[l.Code]))
			case l.Kind == KindDeduct && l.AccountRole == acct.RoleSalaryExpense:
				diff = diff.Sub(l.Amount.Sub(old[l.Code]))
			}
		}
		if from.Before(eff) { // the revision starts inside this period: only the later part counts
			days := decimal.NewFromInt(int64(to.Sub(from).Hours()/24) + 1)
			diff = diff.Mul(decimal.NewFromInt(int64(to.Sub(eff).Hours()/24)+1)).DivRound(days, 2)
		}
		total = total.Add(diff)
	}
	return total.Round(2), rows.Err()
}

// ---------- reading ----------

const revisionSelect = `
	SELECT v.id, v.company_id, v.employee_id, e.employee_no, p.name, v.structure_id, v.effective_from, v."values", v.rate, v.arrears_pay_date,
	       coalesce(v.reason, ''), v.status, v.arrears, v.proposed_by, v.proposed_at, v.decided_by, v.decided_at, coalesce(v.decision_comment, ''), v.version
	FROM payroll.salary_revisions v JOIN hr.employees e ON e.id = v.employee_id JOIN core.parties p ON p.id = e.party_id`

func scanRevision(row pgx.Row) (SalaryRevision, error) {
	var r SalaryRevision
	var raw []byte
	err := row.Scan(&r.ID, &r.CompanyID, &r.EmployeeID, &r.EmployeeNo, &r.EmployeeName, &r.StructureID, &r.EffectiveFrom, &raw, &r.Rate, &r.ArrearsPayDate,
		&r.Reason, &r.Status, &r.Arrears, &r.ProposedBy, &r.ProposedAt, &r.DecidedBy, &r.DecidedAt, &r.Comment, &r.Version)
	if err != nil {
		return r, err
	}
	r.Values = map[string]decimal.Decimal{}
	return r, json.Unmarshal(raw, &r.Values)
}

// readRevision loads a revision of the caller's company; lock is "" or " FOR UPDATE OF v".
func readRevision(ctx context.Context, tx pgx.Tx, revisionID uuid.UUID, lock string) (SalaryRevision, error) {
	r, err := scanRevision(tx.QueryRow(ctx, revisionSelect+` WHERE v.id = $1`+lock, revisionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, apperr.NotFound("salary revision")
	}
	if err != nil {
		return r, err
	}
	if err := hr.CheckCompany(ctx, r.CompanyID, "salary revision"); err != nil {
		return SalaryRevision{}, err
	}
	return r, nil
}

// RevisionQuery filters salary revisions; the list is newest first and BeforeID is the last id of
// the previous page.
type RevisionQuery struct {
	CompanyID  uuid.UUID
	Status     string
	EmployeeID uuid.UUID
	BeforeID   uuid.UUID
	Limit      int
}

// ListSalaryRevisions lists revisions for payroll staff (payroll.salary.view) and approvers
// (payroll.salary.approve).
func (s *Service) ListSalaryRevisions(ctx context.Context, q RevisionQuery) ([]SalaryRevision, error) {
	switch q.Status {
	case "", RevisionPending, RevisionApproved, RevisionRejected:
	default:
		return nil, apperr.Validation("bad_status", "unknown revision status %q", q.Status)
	}
	out := []SalaryRevision{}
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if !id.Can(PermSalaryView) && !id.Can(PermSalaryApprove) {
			return auth.Check(ctx, PermSalaryView)
		}
		if err := hr.CheckCompany(ctx, q.CompanyID, "company"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, revisionSelect+`
			WHERE v.company_id = $1 AND ($2 = '' OR v.status = $2) AND ($3::uuid IS NULL OR v.employee_id = $3) AND ($4::uuid IS NULL OR v.id < $4)
			ORDER BY v.id DESC LIMIT $5`, q.CompanyID, q.Status, nullUUID(q.EmployeeID), nullUUID(q.BeforeID), clamp(q.Limit, 50, 200))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SalaryRevision, error) { return scanRevision(row) })
		return err
	})
	return out, err
}

// SalaryRecord is one approved salary of an employee.
type SalaryRecord struct {
	ID            uuid.UUID                  `json:"id"`
	EffectiveFrom time.Time                  `json:"effective_from"`
	StructureID   uuid.UUID                  `json:"structure_id"`
	StructureCode string                     `json:"structure_code"`
	Values        map[string]decimal.Decimal `json:"values"`
	Rate          decimal.Decimal            `json:"rate"`
	RevisionID    *uuid.UUID                 `json:"revision_id,omitempty"`
	CreatedBy     *uuid.UUID                 `json:"created_by,omitempty"`
	ApprovedBy    *uuid.UUID                 `json:"approved_by,omitempty"`
	CreatedAt     time.Time                  `json:"created_at"`
}

// SalaryHistory lists an employee's salaries, latest effective date first; before is the
// effective date of the last row of the previous page. Payroll staff need payroll.salary.view;
// an employee may read their own.
func (s *Service) SalaryHistory(ctx context.Context, companyID, employeeID uuid.UUID, before time.Time, limit int) ([]SalaryRecord, error) {
	out := []SalaryRecord{}
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := employeeOf(ctx, tx, companyID, employeeID); err != nil {
			if aerr := auth.Check(ctx, PermSalaryView); aerr != nil {
				return aerr
			}
			return err
		}
		if err := hr.SelfOrTx(ctx, tx, employeeID, PermSalaryView); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.effective_from, s.structure_id, t.code, s."values", s.rate, s.revision_id, s.created_by, s.approved_by, s.created_at
			FROM payroll.employee_salaries s JOIN payroll.structures t ON t.id = s.structure_id
			WHERE s.employee_id = $1 AND ($2::date IS NULL OR s.effective_from < $2)
			ORDER BY s.effective_from DESC LIMIT $3`, employeeID, nullDate(before), clamp(limit, 50, 200))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SalaryRecord, error) {
			var x SalaryRecord
			var raw []byte
			if err := row.Scan(&x.ID, &x.EffectiveFrom, &x.StructureID, &x.StructureCode, &raw, &x.Rate, &x.RevisionID, &x.CreatedBy, &x.ApprovedBy, &x.CreatedAt); err != nil {
				return x, err
			}
			x.Values = map[string]decimal.Decimal{}
			return x, json.Unmarshal(raw, &x.Values)
		})
		return err
	})
	return out, err
}

func nullDate(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	d := hr.DateOf(t)
	return &d
}

func clamp(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}
