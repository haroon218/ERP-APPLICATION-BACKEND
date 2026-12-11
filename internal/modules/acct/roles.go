package acct

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// RoleInput remaps an account role: the company default, or the override for one item category.
// Give the new account by id or by code.
type RoleInput struct {
	CompanyID   uuid.UUID  `json:"-"`
	Role        string     `json:"-"`
	AccountID   *uuid.UUID `json:"account_id,omitempty"`
	AccountCode string     `json:"account_code,omitempty"`
	CategoryID  *uuid.UUID `json:"category_id,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

// subledgerRoles are roles whose account balance must agree with a sub-ledger: AR, AP and loans
// with the party ledger, advances with the negative open items, inventory and WIP with the stock
// valuation. Their account cannot change once it carries postings: the old balance would stay
// behind on an account the sub-ledger no longer reconciles to.
var subledgerRoles = map[string]bool{
	RoleAR: true, RoleAP: true, RoleLoansReceivable: true, RoleCustomerAdvances: true,
	RoleVendorAdvances: true, RoleInventory: true, RoleWIP: true,
}

// controlRoles map to control accounts: only sub-ledger documents post to them.
var controlRoles = map[string]bool{RoleAR: true, RoleAP: true, RoleLoansReceivable: true}

// roleTypes is the account type each role of the default chart needs.
var roleTypes = func() map[string]string {
	m := map[string]string{}
	for _, a := range defaultChart {
		if a.role != "" {
			m[a.role] = a.typ
		}
	}
	return m
}()

// SetAccountRole points a role at another account. The account must be active, not a group, and of
// the role's type (asset for bank, expense for cogs …). A sub-ledger role is locked once its
// account has postings. The change is audited (entity acct.account_role) and emitted as an event;
// postings from the next transaction on use the new account.
func (s *Service) SetAccountRole(ctx context.Context, in RoleInput) (RoleMapping, error) {
	var out RoleMapping
	if in.AccountID == nil && in.AccountCode == "" {
		e := apperr.Validation("account_required", "Give the account (account_id or account_code).")
		e.Fields = map[string]string{"account_id": "required"}
		return out, e
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		// The current mapping: the exact row (role + category), and the company default for its type.
		var (
			rowID      uuid.UUID
			current    *uuid.UUID
			defaultAcc *uuid.UUID
			known      bool
		)
		rows, err := tx.Query(ctx, `SELECT id, category_id, account_id FROM acct.account_roles WHERE company_id = $1 AND role = $2 FOR UPDATE`,
			in.CompanyID, in.Role)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, acc uuid.UUID
			var cat *uuid.UUID
			if err := rows.Scan(&id, &cat, &acc); err != nil {
				rows.Close()
				return err
			}
			known = true
			if cat == nil {
				a := acc
				defaultAcc = &a
			}
			if (cat == nil && in.CategoryID == nil) || (cat != nil && in.CategoryID != nil && *cat == *in.CategoryID) {
				a := acc
				rowID, current = id, &a
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		wantType, inChart := roleTypes[in.Role]
		if !known && !inChart {
			return &apperr.Error{Status: http.StatusNotFound, Code: "role_not_found", Title: "Not found",
				Detail: "There is no account role " + in.Role + "."}
		}
		if in.CategoryID != nil {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.item_categories WHERE id = $1 AND company_id = $2)`,
				*in.CategoryID, in.CompanyID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				e := apperr.Validation("category_not_found", "The item category was not found.")
				e.Fields = map[string]string{"category_id": "not found"}
				return e
			}
		}

		var acc Account
		if in.AccountID != nil {
			acc, err = getAccount(ctx, tx, in.CompanyID, *in.AccountID)
		} else {
			acc, err = scanAccount(tx.QueryRow(ctx, `SELECT `+accountCols+` FROM acct.accounts a WHERE a.company_id = $1 AND a.code = $2`, in.CompanyID, in.AccountCode))
			if errors.Is(err, pgx.ErrNoRows) {
				err = apperr.NotFound("The account")
			}
		}
		if err != nil {
			return err
		}
		if acc.IsGroup || !acc.IsActive {
			e := apperr.Validation("account_not_postable", "Account %s is a group or inactive account; postings need an active ledger account.", acc.Code)
			e.Fields = map[string]string{"account_id": "not postable"}
			return e
		}
		if wantType == "" {
			// A role outside the default chart (added by a module or an industry template) keeps the
			// type of the account it maps to now.
			ref := current
			if ref == nil {
				ref = defaultAcc
			}
			if ref != nil {
				if err := tx.QueryRow(ctx, `SELECT type FROM acct.accounts WHERE id = $1`, *ref).Scan(&wantType); err != nil {
					return err
				}
			}
		}
		if wantType != "" && acc.Type != wantType {
			e := apperr.Validation("type_mismatch", "Role %s needs a %s account; %s is %s.", in.Role, wantType, acc.Code, acc.Type)
			e.Fields = map[string]string{"account_id": "must be a " + wantType + " account"}
			return e
		}

		before := RoleMapping{Role: in.Role, CategoryID: in.CategoryID}
		if current != nil {
			if *current == acc.ID {
				out = RoleMapping{Role: in.Role, CategoryID: in.CategoryID, AccountID: acc.ID, AccountCode: acc.Code, AccountName: acc.Name}
				return nil
			}
			old, err := getAccount(ctx, tx, in.CompanyID, *current)
			if err != nil {
				return err
			}
			before.AccountID, before.AccountCode, before.AccountName = old.ID, old.Code, old.Name
			if subledgerRoles[in.Role] {
				var posted bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.gl_period_balances WHERE company_id = $1 AND account_id = $2 AND (debit <> 0 OR credit <> 0))`,
					in.CompanyID, old.ID).Scan(&posted); err != nil {
					return err
				}
				if posted {
					return apperr.Conflict("role_locked", "Role %s keeps a sub-ledger on account %s, which has postings; it cannot move to another account.", in.Role, old.Code)
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE acct.account_roles SET account_id = $2 WHERE id = $1`, rowID, acc.ID); err != nil {
				return err
			}
		} else {
			rowID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO acct.account_roles (id, tenant_id, company_id, role, category_id, account_id) VALUES ($1, $2, $3, $4, $5, $6)`,
				rowID, who.TenantID, in.CompanyID, in.Role, in.CategoryID, acc.ID); err != nil {
				return err
			}
		}
		if controlRoles[in.Role] && !acc.IsControl {
			if _, err := tx.Exec(ctx, `UPDATE acct.accounts SET is_control = true, version = version + 1, updated_at = now() WHERE id = $1`, acc.ID); err != nil {
				return err
			}
		}
		out = RoleMapping{Role: in.Role, CategoryID: in.CategoryID, AccountID: acc.ID, AccountCode: acc.Code, AccountName: acc.Name}
		after := struct {
			RoleMapping
			Reason string `json:"reason,omitempty"`
		}{out, in.Reason}
		if err := audit.Write(ctx, tx, "acct.account_role", rowID, audit.ActionUpdate, before, after); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAccountRoleChanged, "acct.account_role", rowID, map[string]any{
			"role": in.Role, "category_id": in.CategoryID, "account_id": acc.ID, "previous_account_id": before.AccountID})
	})
	return out, err
}
