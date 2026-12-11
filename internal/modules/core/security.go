package core

import (
	"context"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

func init() {
	// Override tokens approve one permission; only catalog permissions can be approved.
	auth.SetOverrideActionValidator(IsPermission)
}

// MFAPolicy says who must use two-factor sign-in: everyone in the tenant, or the holders of the
// listed roles (built-in roles included, e.g. owner and accountant). It applies at the next sign-in:
// users without an authenticator are asked to set one up before they get a session.
type MFAPolicy struct {
	TenantWide bool        `json:"tenant_wide"`
	RoleIDs    []uuid.UUID `json:"role_ids"`
}

func mfaPolicyTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (MFAPolicy, error) {
	p := MFAPolicy{RoleIDs: []uuid.UUID{}}
	if err := tx.QueryRow(ctx, `SELECT require_mfa FROM platform.tenants WHERE id = $1`, tenantID).Scan(&p.TenantWide); err != nil {
		return p, err
	}
	rows, err := tx.Query(ctx, `SELECT id FROM core.roles WHERE require_mfa ORDER BY id`)
	if err != nil {
		return p, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return p, err
	}
	p.RoleIDs = append(p.RoleIDs, ids...)
	return p, nil
}

// GetMFAPolicy returns the tenant's two-factor policy.
func (s *Service) GetMFAPolicy(ctx context.Context) (MFAPolicy, error) {
	var out MFAPolicy
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		var err error
		out, err = mfaPolicyTx(ctx, tx, who.TenantID)
		return err
	})
	return out, err
}

// SetMFAPolicy replaces the tenant's two-factor policy.
func (s *Service) SetMFAPolicy(ctx context.Context, in MFAPolicy) (MFAPolicy, error) {
	seen := map[uuid.UUID]bool{}
	roleIDs := []uuid.UUID{}
	for _, id := range in.RoleIDs {
		if id != uuid.Nil && !seen[id] {
			seen[id] = true
			roleIDs = append(roleIDs, id)
		}
	}
	sort.Slice(roleIDs, func(i, j int) bool { return roleIDs[i].String() < roleIDs[j].String() })
	var out MFAPolicy
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := mfaPolicyTx(ctx, tx, who.TenantID)
		if err != nil {
			return err
		}
		var found int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.roles WHERE id = ANY($1)`, roleIDs).Scan(&found); err != nil {
			return err
		}
		if found != len(roleIDs) {
			e := apperr.Validation("invalid_input", "Some roles do not exist.")
			e.Fields = map[string]string{"role_ids": "unknown role"}
			return e
		}
		if _, err := tx.Exec(ctx, `UPDATE platform.tenants SET require_mfa = $2, updated_at = now() WHERE id = $1`, who.TenantID, in.TenantWide); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.roles SET require_mfa = (id = ANY($1)) WHERE require_mfa <> (id = ANY($1))`, roleIDs); err != nil {
			return err
		}
		out = MFAPolicy{TenantWide: in.TenantWide, RoleIDs: roleIDs}
		return audit.Write(ctx, tx, "core.mfa_policy", who.TenantID, audit.ActionUpdate, before, out)
	})
	return out, err
}

// ensureCanManage refuses to act on another user's credentials when that user holds a permission
// the caller does not (so a manager cannot take over the owner's account), and refuses to act on the
// caller's own account (which would skip the checks of the self-service endpoints).
func ensureCanManage(ctx context.Context, tx pgx.Tx, target uuid.UUID, allowSelf bool) error {
	who, _ := tenancy.From(ctx)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.users WHERE id = $1 AND deleted_at IS NULL)`, target).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return apperr.NotFound("The user")
	}
	if target == who.UserID {
		if allowSelf {
			return nil
		}
		return apperr.Conflict("self_reset", "Use your own security settings to change your own sign-in factors.")
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT rp.permission FROM core.user_roles ur JOIN core.role_permissions rp ON rp.role_id = ur.role_id
		WHERE ur.user_id = $1`, target)
	if err != nil {
		return err
	}
	perms, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, p := range perms {
		if !who.Can(p) {
			return apperr.Forbidden("privilege_escalation", "This user holds permissions you do not have; ask someone who has them.")
		}
	}
	return nil
}

// ResetMFA removes another user's authenticator and recovery codes (lost device). If two-factor
// sign-in is enforced for them, their next sign-in asks them to set up a new one.
func (s *Service) ResetMFA(ctx context.Context, userID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureCanManage(ctx, tx, userID, false); err != nil {
			return err
		}
		if err := auth.ClearMFA(ctx, tx, userID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.user", userID, audit.ActionUpdate, nil, map[string]any{"event": "mfa_reset"})
	})
}

// ResetPIN removes another user's supervisor PIN and its lock; they set a new one with their password.
func (s *Service) ResetPIN(ctx context.Context, userID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureCanManage(ctx, tx, userID, false); err != nil {
			return err
		}
		if err := auth.ClearPIN(ctx, tx, userID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.user", userID, audit.ActionUpdate, nil, map[string]any{"event": "pin_reset"})
	})
}
