package acct

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/ids"
)

// chartTemplate is the "chart_of_accounts" section of an industry template (docs/03 §5.1). It runs
// after SeedCompany, so it adjusts the default chart:
//
//	{"accounts": [{"code": "5101", "name": "Beverage Cost", "type": "expense", "subtype": "cogs",
//	               "parent": "5000", "group": false, "control": false, "role": ""}],
//	 "roles": {"cogs": "5100"}}
//
// An account whose code already exists is renamed (type omitted is allowed for a rename). "role" on
// an account and the "roles" map both point an account role at an account.
type chartTemplate struct {
	Accounts []chartTemplateAccount `json:"accounts"`
	Roles    map[string]string      `json:"roles"`
}

type chartTemplateAccount struct {
	Code    string `json:"code"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Parent  string `json:"parent"`
	Group   bool   `json:"group"`
	Control bool   `json:"control"`
	Role    string `json:"role"`
}

var chartAccountTypes = map[string]bool{"asset": true, "liability": true, "equity": true, "income": true, "expense": true}

type chartAccountRef struct {
	id    uuid.UUID
	typ   string
	group bool
}

func chartAccountByCode(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, code string) (chartAccountRef, bool, error) {
	var a chartAccountRef
	err := tx.QueryRow(ctx, `SELECT id, type, is_group FROM acct.accounts WHERE company_id = $1 AND code = $2`,
		companyID, code).Scan(&a.id, &a.typ, &a.group)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

// ApplyChartTemplate applies the "chart_of_accounts" section of an industry template. It is
// idempotent and is registered with core.RegisterTemplateSection at start-up.
func ApplyChartTemplate(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, section json.RawMessage) error {
	var t chartTemplate
	d := json.NewDecoder(bytes.NewReader(section))
	d.DisallowUnknownFields()
	if err := d.Decode(&t); err != nil {
		return fmt.Errorf("chart_of_accounts: %w", err)
	}

	roles := map[string]string{}
	for _, a := range t.Accounts {
		code, name := strings.TrimSpace(a.Code), strings.TrimSpace(a.Name)
		if code == "" || name == "" {
			return fmt.Errorf("chart_of_accounts: every account needs a code and a name")
		}
		if a.Type == "" {
			// Rename of an account the default chart already has.
			tag, err := tx.Exec(ctx, `UPDATE acct.accounts SET name = $3, updated_at = now() WHERE company_id = $1 AND code = $2`,
				companyID, code, name)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return fmt.Errorf("chart_of_accounts: account %s has no type and is not in the default chart", code)
			}
		} else {
			if !chartAccountTypes[a.Type] {
				return fmt.Errorf("chart_of_accounts: account %s: unknown type %q", code, a.Type)
			}
			subtype := a.Subtype
			if subtype == "" {
				subtype = "other"
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype, is_group, is_control)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = EXCLUDED.name, updated_at = now()`,
				ids.New(), tenantID, companyID, code, name, a.Type, subtype, a.Group, a.Control); err != nil {
				return err
			}
		}
		if a.Role != "" {
			roles[a.Role] = code
		}
	}

	// Parents after all accounts exist, so a template can list children before their group.
	for _, a := range t.Accounts {
		if a.Parent == "" {
			continue
		}
		code := strings.TrimSpace(a.Code)
		child, _, err := chartAccountByCode(ctx, tx, companyID, code)
		if err != nil {
			return err
		}
		parent, ok, err := chartAccountByCode(ctx, tx, companyID, a.Parent)
		if err != nil {
			return err
		}
		if !ok || !parent.group || parent.typ != child.typ || parent.id == child.id {
			return fmt.Errorf("chart_of_accounts: account %s: parent %s must be a group account of the same type", code, a.Parent)
		}
		if _, err := tx.Exec(ctx, `UPDATE acct.accounts SET parent_id = $2, updated_at = now() WHERE id = $1`, child.id, parent.id); err != nil {
			return err
		}
	}

	for role, code := range t.Roles {
		roles[role] = code
	}
	for role, code := range roles {
		acc, ok, err := chartAccountByCode(ctx, tx, companyID, code)
		if err != nil {
			return err
		}
		if !ok || acc.group {
			return fmt.Errorf("chart_of_accounts: role %s: account %s must exist and must not be a group account", role, code)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE acct.account_roles SET account_id = $3
			WHERE company_id = $1 AND role = $2 AND category_id IS NULL`, companyID, role, acc.id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id) VALUES ($1, $2, $3, $4, $5)`,
				ids.New(), tenantID, companyID, role, acc.id); err != nil {
				return err
			}
		}
	}
	return nil
}
