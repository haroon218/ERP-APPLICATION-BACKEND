package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/ids"
)

// TemplateRole is a job role an industry template seeds (S1, ADR-0044): a waiter and kitchen staff in a
// restaurant, a pharmacist in a pharmacy, production and quality control in a factory.
type TemplateRole struct {
	Code        string   `json:"code"`
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"` // catalog patterns
	Except      []string `json:"except"`
}

// Expand returns the catalog permissions the role holds.
func (r TemplateRole) Expand() []string { return expand(r.Permissions, r.Except...) }

func init() { RegisterAdditiveTemplateSection("roles", applyRoleTemplate) }

// applyRoleTemplate adds the template's roles the account does not have yet. A role that exists keeps its
// permissions (the owner or the super admin may have changed them); roles belong to the account, so a second
// company with the same template adds nothing.
func applyRoleTemplate(ctx context.Context, tx pgx.Tx, tenantID, _ uuid.UUID, section json.RawMessage) error {
	var roles []TemplateRole
	if err := json.Unmarshal(section, &roles); err != nil {
		return fmt.Errorf("roles: %w", err)
	}
	_, err := addRoles(ctx, tx, tenantID, roles)
	return err
}

// addRoles adds the roles the account does not have yet and returns the names of those it added.
func addRoles(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, roles []TemplateRole) ([]string, error) {
	var added []string
	for _, r := range roles {
		r.Code, r.Name = strings.TrimSpace(r.Code), strings.TrimSpace(r.Name)
		perms := r.Expand()
		if r.Code == "" || r.Name == "" || len(perms) == 0 {
			return nil, fmt.Errorf("role %q: needs a code, a name and permissions that are in the catalog", r.Code)
		}
		var roleID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO core.roles (id, tenant_id, code, name, is_system) VALUES ($1, $2, $3, $4, true)
			ON CONFLICT (tenant_id, code) DO NOTHING RETURNING id`, ids.New(), tenantID, r.Code, r.Name).Scan(&roleID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("role %s: %w", r.Code, err)
		}
		if err := insertRolePermissions(ctx, tx, tenantID, roleID, perms); err != nil {
			return nil, fmt.Errorf("role %s: %w", r.Code, err)
		}
		added = append(added, r.Name)
	}
	return added, nil
}
