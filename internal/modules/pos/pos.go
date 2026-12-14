// Package pos is the point of sale (docs/10-pos.md): terminals, shifts with opening float and blind
// close, X and Z reports, fast item lookup, selling with split tenders and change, held carts,
// returns and voids at the counter, cash movements and offline sync.
//
// A POS receipt is a sales.invoices row of kind "pos" with shift_id set (ADR-0006). Selling goes
// through sales.Service.CreateSaleTx, so stock, cost, profit and the journal follow exactly the same
// rules as every other sale. Each command runs in one database transaction.
package pos

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/plans"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Permissions (docs/10 §15, docs/15).
const (
	PermSaleCreate       = "pos.sale.create"
	PermSaleVoid         = "pos.sale.void"
	PermReturnCreate     = "pos.return.create"
	PermDiscountOverride = "pos.discount.override"
	PermShiftOpen        = "pos.shift.open"
	PermShiftClose       = "pos.shift.close"
	PermShiftView        = "pos.shift.view"
	PermApproveVariance  = "pos.shift.approve_variance"
	PermCashMove         = "pos.cash.move"
	PermRegisterManage   = "pos.register.manage"
	// PermDrawerOpen opens the drawer without a sale (docs/10 lists it as pos.drawer.no_sale; the catalog
	// calls it pos.drawer.open).
	PermDrawerOpen = "pos.drawer.open"
	// PermConflictResolve works the offline-sync review queue: the supervisors who approve overrides.
	PermConflictResolve = auth.PermOverrideGrant
)

// Source types written on journals, audit rows and events.
const (
	SrcTerminal     = "pos.terminal"
	SrcShift        = "pos.shift"
	SrcCashMovement = "pos.cash_movement"
	SrcHeldCart     = "pos.held_cart"
	SrcSyncBatch    = "pos.sync_batch"
	SrcReceipt      = "pos.receipt"
	SrcSyncConflict = "pos.sync_conflict"
	SrcDrawerOpen   = "pos.drawer_open"
)

// Events emitted to the outbox.
const (
	EventTerminalSaved  = "pos.terminal.saved"
	EventShiftOpened    = "pos.shift.opened"
	EventShiftClosed    = "pos.shift.closed"
	EventCashMoved      = "pos.cash.moved"
	EventCartHeld       = "pos.cart.held"
	EventCartResumed    = "pos.cart.resumed"
	EventCartDiscarded  = "pos.cart.discarded"
	EventReceiptVoided  = "pos.receipt.voided"
	EventReturnTaken    = "pos.return.taken"
	EventSyncReceived   = "pos.sync.received"
	EventReceiptRecords = "pos.receipt.recorded"
	EventSyncConflict   = "pos.sync.conflict"
	EventConflictClosed = "pos.sync.conflict_resolved"
	EventDrawerOpened   = "pos.drawer.opened"
)

// Service exposes the POS use cases.
type Service struct {
	Pool *pgxpool.Pool
	// Sales posts receipts, returns and voids.
	Sales *sales.Service
}

// New returns a POS service whose sales service resolves virtual combos with the manufacturing
// module's recipes.
func New(pool *pgxpool.Pool) *Service {
	return &Service{Pool: pool, Sales: &sales.Service{Pool: pool, Combos: sales.MfgCombos}}
}

// record writes one audit row and one outbox event inside the caller's transaction.
func record(ctx context.Context, tx pgx.Tx, entity string, id uuid.UUID, action, event string, payload map[string]any) error {
	if err := audit.Write(ctx, tx, entity, id, action, nil, payload); err != nil {
		return err
	}
	return events.Emit(ctx, tx, event, entity, id, payload)
}

func who(ctx context.Context) (tenancy.Identity, error) {
	id, ok := tenancy.From(ctx)
	if !ok || id.TenantID == uuid.Nil {
		return id, tenancy.ErrNoIdentity
	}
	if id.CompanyID == uuid.Nil {
		return id, apperr.Validation("company_required", "Send the active company in the X-Company-Id header.")
	}
	return id, nil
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

func deref(p *uuid.UUID) uuid.UUID {
	if p == nil {
		return uuid.Nil
	}
	return *p
}

func parseDate(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t, nil
		}
	}
	return time.Time{}, apperr.Validation("bad_date", "date %q must be YYYY-MM-DD", s)
}

func today() time.Time {
	n := time.Now().UTC()
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

// ---------------------------------------------------------------------------------------------
// Terminals

// TerminalInput creates or updates a terminal (register).
type TerminalInput struct {
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	BranchID    uuid.UUID `json:"branch_id"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	// Printer holds the printer settings: paper (thermal58, thermal80, a4), template_id, copies,
	// open_drawer, agent_url.
	Printer            json.RawMessage `json:"printer"`
	MaxLineDiscountPct *dec.Decimal    `json:"max_line_discount_pct"`
	VarianceThreshold  dec.Decimal     `json:"variance_threshold"`
	// ServiceChargePct is added to the bill of a table order (restaurant); 0 adds none.
	ServiceChargePct dec.Decimal `json:"service_charge_pct"`
	IsActive         *bool       `json:"is_active"`
	Version          int         `json:"version"`
}

// Terminal is a register.
type Terminal struct {
	ID                 uuid.UUID       `json:"id"`
	CompanyID          uuid.UUID       `json:"company_id"`
	BranchID           *uuid.UUID      `json:"branch_id"`
	WarehouseID        uuid.UUID       `json:"warehouse_id"`
	Code               string          `json:"code"`
	Name               string          `json:"name"`
	Printer            json.RawMessage `json:"printer"`
	MaxLineDiscountPct *dec.Decimal    `json:"max_line_discount_pct"`
	VarianceThreshold  dec.Decimal     `json:"variance_threshold"`
	ServiceChargePct   dec.Decimal     `json:"service_charge_pct"`
	IsActive           bool            `json:"is_active"`
	OpenShiftID        *uuid.UUID      `json:"open_shift_id"`
	Version            int             `json:"version"`
}

const terminalCols = `t.id, t.company_id, t.branch_id, t.warehouse_id, t.code, t.name, t.printer, t.max_line_discount_pct,
	t.variance_threshold, t.service_charge_pct, t.is_active, (SELECT s.id FROM pos.shifts s WHERE s.terminal_id = t.id AND s.status = 'open'), t.version`

func scanTerminal(row pgx.Row) (Terminal, error) {
	var t Terminal
	var printer []byte
	err := row.Scan(&t.ID, &t.CompanyID, &t.BranchID, &t.WarehouseID, &t.Code, &t.Name, &printer, &t.MaxLineDiscountPct,
		&t.VarianceThreshold, &t.ServiceChargePct, &t.IsActive, &t.OpenShiftID, &t.Version)
	t.Printer = printer
	return t, err
}

func getTerminalTx(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (Terminal, error) {
	t, err := scanTerminal(tx.QueryRow(ctx, `SELECT `+terminalCols+` FROM pos.terminals t WHERE t.id = $1 AND t.company_id = $2`, id, companyID))
	if err == pgx.ErrNoRows {
		return t, apperr.NotFound("terminal")
	}
	return t, err
}

func (in *TerminalInput) validate() error {
	fields := map[string]string{}
	if in.Code == "" {
		fields["code"] = "required"
	}
	if in.Name == "" {
		fields["name"] = "required"
	}
	if in.WarehouseID == uuid.Nil {
		fields["warehouse_id"] = "required"
	}
	if in.MaxLineDiscountPct != nil && (in.MaxLineDiscountPct.IsNegative() || in.MaxLineDiscountPct.GreaterThan(dec.I(100))) {
		fields["max_line_discount_pct"] = "must be between 0 and 100"
	}
	if in.VarianceThreshold.IsNegative() {
		fields["variance_threshold"] = "cannot be negative"
	}
	if in.ServiceChargePct.IsNegative() || in.ServiceChargePct.GreaterThan(dec.I(100)) {
		fields["service_charge_pct"] = "must be between 0 and 100"
	}
	if len(in.Printer) == 0 || string(in.Printer) == "null" {
		in.Printer = json.RawMessage(`{}`)
	} else {
		var obj map[string]any
		if err := json.Unmarshal(in.Printer, &obj); err != nil {
			fields["printer"] = "must be a JSON object"
		}
	}
	if len(fields) > 0 {
		e := apperr.Validation("validation_failed", "Some fields are not valid.")
		e.Fields = fields
		return e
	}
	return nil
}

// codeTaken turns a duplicate terminal code into a 409.
func codeTaken(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return apperr.Conflict("terminal_code_taken", "Another register already uses this code.")
	}
	return err
}

// warehouseBranch checks that a warehouse belongs to the company and returns its branch.
func warehouseBranch(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) (*uuid.UUID, error) {
	var branch *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT branch_id FROM core.warehouses WHERE id = $1 AND company_id = $2`, warehouseID, companyID).Scan(&branch)
	if err == pgx.ErrNoRows {
		return nil, apperr.Validation("warehouse_not_found", "the warehouse does not exist")
	}
	return branch, err
}

// CreateTerminal adds a register.
func (s *Service) CreateTerminal(ctx context.Context, in TerminalInput) (Terminal, error) {
	var out Terminal
	if err := in.validate(); err != nil {
		return out, err
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		branch, err := warehouseBranch(ctx, tx, id.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		if in.BranchID != uuid.Nil {
			branch = &in.BranchID
		}
		active := true
		if in.IsActive != nil {
			active = *in.IsActive
		}
		if active {
			if err := plans.Check(ctx, tx, plans.Registers); err != nil { // the account's plan (S2, ADR-0045)
				return err
			}
		}
		termID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.terminals (id, tenant_id, company_id, branch_id, warehouse_id, code, name, printer, max_line_discount_pct, variance_threshold, is_active, created_by, service_charge_pct)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			termID, id.TenantID, id.CompanyID, branch, in.WarehouseID, in.Code, in.Name, []byte(in.Printer), in.MaxLineDiscountPct,
			dec.Money(in.VarianceThreshold), active, nullUUID(id.UserID), in.ServiceChargePct); err != nil {
			return codeTaken(err)
		}
		if out, err = getTerminalTx(ctx, tx, id.CompanyID, termID); err != nil {
			return err
		}
		return record(ctx, tx, SrcTerminal, termID, audit.ActionCreate, EventTerminalSaved, map[string]any{"terminal_id": termID, "code": in.Code})
	})
	return out, err
}

// UpdateTerminal changes a register. Version must match the stored version.
func (s *Service) UpdateTerminal(ctx context.Context, terminalID uuid.UUID, in TerminalInput) (Terminal, error) {
	var out Terminal
	if err := in.validate(); err != nil {
		return out, err
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		before, err := getTerminalTx(ctx, tx, id.CompanyID, terminalID)
		if err != nil {
			return err
		}
		branch, err := warehouseBranch(ctx, tx, id.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		if in.BranchID != uuid.Nil {
			branch = &in.BranchID
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		tag, err := tx.Exec(ctx, `
			UPDATE pos.terminals SET code = $3, name = $4, branch_id = $5, warehouse_id = $6, printer = $7, max_line_discount_pct = $8,
				variance_threshold = $9, is_active = $10, service_charge_pct = $12, updated_at = now(), version = version + 1
			WHERE id = $1 AND company_id = $2 AND version = $11`,
			terminalID, id.CompanyID, in.Code, in.Name, branch, in.WarehouseID, []byte(in.Printer), in.MaxLineDiscountPct,
			dec.Money(in.VarianceThreshold), active, in.Version, in.ServiceChargePct)
		if err != nil {
			return codeTaken(err)
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("version_conflict", "The terminal was changed by someone else. Reload and try again.")
		}
		if out, err = getTerminalTx(ctx, tx, id.CompanyID, terminalID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SrcTerminal, terminalID, audit.ActionUpdate, before, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventTerminalSaved, SrcTerminal, terminalID, map[string]any{"terminal_id": terminalID, "code": in.Code})
	})
	return out, err
}

// GetTerminal returns one register.
func (s *Service) GetTerminal(ctx context.Context, terminalID uuid.UUID) (Terminal, error) {
	var out Terminal
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = getTerminalTx(ctx, tx, id.CompanyID, terminalID)
		return err
	})
	return out, err
}

// ListTerminals returns the company's registers ordered by code (a company has a handful).
func (s *Service) ListTerminals(ctx context.Context) ([]Terminal, error) {
	out := []Terminal{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+terminalCols+` FROM pos.terminals t WHERE t.company_id = $1 ORDER BY t.code LIMIT 500`, id.CompanyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanTerminal(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}
