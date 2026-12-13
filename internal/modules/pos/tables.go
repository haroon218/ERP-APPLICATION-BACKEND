package pos

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Restaurant tables (ADR-0035). A table's open order is a held cart with its table_id: at most one per
// table, resumed at any register of the company and billed as a normal POS sale.

// PermTableManage sets up the dining tables (Settings → Tables); the restaurant module owns it.
const PermTableManage = "pos.table.manage"

const (
	SrcTable        = "pos.table"
	EventTableSaved = "pos.table.saved"
)

// TableInput creates or changes a table.
type TableInput struct {
	Code     string `json:"code"`
	Area     string `json:"area"`
	Seats    int    `json:"seats"`
	IsActive *bool  `json:"is_active"`
}

// Table is a dining table with its open order, if any.
type Table struct {
	ID       uuid.UUID `json:"id"`
	Code     string    `json:"code"`
	Area     string    `json:"area"`
	Seats    int       `json:"seats"`
	IsActive bool      `json:"is_active"`
	// HeldCartID is the table's open order; nil when the table is free.
	HeldCartID *uuid.UUID `json:"held_cart_id"`
	OpenSince  *time.Time `json:"open_since"`
}

const tableCols = `t.id, t.code, t.area, t.seats, t.is_active, h.id, h.created_at`

func scanTable(row pgx.Row) (Table, error) {
	var t Table
	err := row.Scan(&t.ID, &t.Code, &t.Area, &t.Seats, &t.IsActive, &t.HeldCartID, &t.OpenSince)
	return t, err
}

const tableFrom = ` FROM pos.tables t LEFT JOIN pos.held_carts h ON h.table_id = t.id AND h.status = 'held'`

// ListTables returns the company's tables by area and code; all=false leaves out inactive ones.
func (s *Service) ListTables(ctx context.Context, all bool) ([]Table, error) {
	out := []Table{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+tableCols+tableFrom+` WHERE t.company_id = $1 AND ($2 OR t.is_active) ORDER BY t.area, t.code LIMIT 500`, id.CompanyID, all)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanTable(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// SaveTable creates a table (tableID nil) or changes one.
func (s *Service) SaveTable(ctx context.Context, tableID uuid.UUID, in TableInput) (Table, error) {
	var out Table
	in.Code, in.Area = strings.TrimSpace(in.Code), strings.TrimSpace(in.Area)
	if in.Code == "" {
		return out, apperr.Validation("code_required", "Give the table a number or name.")
	}
	if in.Seats == 0 {
		in.Seats = 4
	}
	if in.Seats < 0 {
		return out, apperr.Validation("bad_seats", "Seats cannot be negative.")
	}
	active := in.IsActive == nil || *in.IsActive
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		action := audit.ActionUpdate
		if tableID == uuid.Nil {
			tableID, action = ids.New(), audit.ActionCreate
			_, err = tx.Exec(ctx, `INSERT INTO pos.tables (id, tenant_id, company_id, code, area, seats, is_active, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				tableID, id.TenantID, id.CompanyID, in.Code, in.Area, in.Seats, active, nullUUID(id.UserID))
		} else {
			var tag pgconn.CommandTag
			tag, err = tx.Exec(ctx, `UPDATE pos.tables SET code = $3, area = $4, seats = $5, is_active = $6 WHERE id = $1 AND company_id = $2`,
				tableID, id.CompanyID, in.Code, in.Area, in.Seats, active)
			if err == nil && tag.RowsAffected() == 0 {
				return apperr.NotFound("table")
			}
		}
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return apperr.Conflict("table_code_taken", "Another table is already called %s.", in.Code)
		}
		if err != nil {
			return err
		}
		if out, err = scanTable(tx.QueryRow(ctx, `SELECT `+tableCols+tableFrom+` WHERE t.id = $1`, tableID)); err != nil {
			return err
		}
		return record(ctx, tx, SrcTable, tableID, action, EventTableSaved, map[string]any{"table_id": tableID, "code": in.Code})
	})
	return out, err
}

// checkTableFree is called when a cart is held to a table: the table must be the company's, in use,
// and without another open order (the unique index catches a race).
func checkTableFree(ctx context.Context, tx pgx.Tx, companyID, tableID uuid.UUID) error {
	var code string
	var active, busy bool
	err := tx.QueryRow(ctx, `SELECT t.code, t.is_active, EXISTS (SELECT 1 FROM pos.held_carts h WHERE h.table_id = t.id AND h.status = 'held')
		FROM pos.tables t WHERE t.id = $1 AND t.company_id = $2`, tableID, companyID).Scan(&code, &active, &busy)
	if err == pgx.ErrNoRows {
		return apperr.NotFound("table")
	}
	if err != nil {
		return err
	}
	if !active {
		return apperr.Conflict("table_inactive", "Table %s is not in use.", code)
	}
	if busy {
		return apperr.Conflict("table_busy", "Table %s already has an open order: open it from Tables and add to it.", code)
	}
	return nil
}
