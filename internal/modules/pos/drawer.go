package pos

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// DrawerOpenInput opens the cash drawer without a sale ("no sale"). A cashier without
// pos.drawer.open sends a supervisor's override token approved for pos.drawer.open (no document,
// amount 0).
type DrawerOpenInput struct {
	ShiftID       uuid.UUID `json:"-"`
	Reason        string    `json:"reason"`
	OverrideToken string    `json:"override_token"`
}

// DrawerOpen is a recorded no-sale opening.
type DrawerOpen struct {
	ID         uuid.UUID  `json:"id"`
	ShiftID    uuid.UUID  `json:"shift_id"`
	TerminalID uuid.UUID  `json:"terminal_id"`
	Reason     string     `json:"reason"`
	OpenedBy   *uuid.UUID `json:"opened_by,omitempty"`
	ApprovedBy *uuid.UUID `json:"approved_by,omitempty"`
	OpenedAt   time.Time  `json:"opened_at"`
}

// OpenDrawer records a no-sale drawer opening on an open shift, with an audit row and an event (the
// print agent kicks the drawer on the event). It moves no money.
func (s *Service) OpenDrawer(ctx context.Context, in DrawerOpenInput) (DrawerOpen, error) {
	var out DrawerOpen
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" {
		return out, apperr.Validation("reason_required", "say why the drawer is opened")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := requireOpen(sh); err != nil {
			return err
		}
		var approval *auth.Override
		if !can(ctx, PermDrawerOpen) {
			o, err := useOverride(ctx, tx, map[string]string{PermDrawerOpen: in.OverrideToken}, PermDrawerOpen, uuid.Nil, dec.Zero,
				"override_required", "opening the drawer without a sale needs a supervisor's approval")
			if err != nil {
				return err
			}
			approval = &o
		}
		out = DrawerOpen{ID: ids.New(), ShiftID: sh.ID, TerminalID: sh.TerminalID, Reason: in.Reason, OpenedBy: nullUUID(id.UserID)}
		var overrideID *uuid.UUID
		if approval != nil {
			out.ApprovedBy, overrideID = &approval.SupervisorID, &approval.ID
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO pos.drawer_opens (id, tenant_id, company_id, shift_id, terminal_id, reason, opened_by, approved_by, override_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING opened_at`,
			out.ID, id.TenantID, id.CompanyID, sh.ID, sh.TerminalID, in.Reason, out.OpenedBy, out.ApprovedBy, overrideID).Scan(&out.OpenedAt); err != nil {
			return err
		}
		return record(ctx, tx, SrcDrawerOpen, out.ID, audit.ActionCreate, EventDrawerOpened, map[string]any{
			"drawer_open_id": out.ID, "shift_id": sh.ID, "terminal_id": sh.TerminalID, "reason": in.Reason, "approved_by": out.ApprovedBy,
		})
	})
	return out, err
}
