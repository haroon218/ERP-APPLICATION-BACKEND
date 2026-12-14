package core

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/plans"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// ---------- users ----------

// User is a staff login. The password hash is never returned.
type User struct {
	ID          uuid.UUID  `json:"id"`
	Email       string     `json:"email"`
	FullName    string     `json:"full_name"`
	Phone       *string    `json:"phone,omitempty"`
	Locale      string     `json:"locale"`
	IsActive    bool       `json:"is_active"`
	LastLoginAt *time.Time `json:"last_login_at,omitempty"`
	Version     int        `json:"version"`
	CreatedAt   time.Time  `json:"created_at"`
	// Roles are the user's role assignments, sent on the list (GET /users) so the admin screen
	// shows them without one request per user.
	Roles []RoleAssignment `json:"roles,omitempty"`
}

// UserInput creates or updates a user. Password is used on create only.
type UserInput struct {
	Email    string           `json:"email"`
	FullName string           `json:"full_name"`
	Phone    string           `json:"phone"`
	Locale   string           `json:"locale"`
	Password string           `json:"password"`
	IsActive *bool            `json:"is_active"`
	Roles    []RoleAssignment `json:"roles"`
	Version  int              `json:"version"`
}

// RoleAssignment gives a user a role, optionally limited to a company, branch or warehouse.
// A null scope column means "all".
type RoleAssignment struct {
	ID          uuid.UUID  `json:"id"`
	RoleID      uuid.UUID  `json:"role_id"`
	RoleCode    string     `json:"role_code,omitempty"`
	RoleName    string     `json:"role_name,omitempty"`
	CompanyID   *uuid.UUID `json:"company_id"`
	BranchID    *uuid.UUID `json:"branch_id"`
	WarehouseID *uuid.UUID `json:"warehouse_id"`
}

const userCols = `id, email::text, full_name, phone, locale, is_active, last_login_at, version, created_at`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.FullName, &u.Phone, &u.Locale, &u.IsActive, &u.LastLoginAt, &u.Version, &u.CreatedAt)
	return u, err
}

// ListUsers pages through users in creation order (keyset on id), each with its role assignments.
func (s *Service) ListUsers(ctx context.Context, q string, after uuid.UUID, limit int) ([]User, error) {
	out := []User{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+userCols+` FROM core.users
			WHERE deleted_at IS NULL AND NOT is_system AND id > $1
			  AND ($2 = '' OR full_name ILIKE '%' || $2 || '%' OR email::text ILIKE '%' || $2 || '%')
			ORDER BY id LIMIT $3`, after, strings.TrimSpace(q), limit)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (User, error) { return scanUser(row) })
		if err != nil || len(out) == 0 {
			return err
		}
		return attachRoles(ctx, tx, out)
	})
	return out, err
}

// attachRoles fills Roles of the given users with one query.
func attachRoles(ctx context.Context, tx pgx.Tx, users []User) error {
	at := make(map[uuid.UUID]int, len(users))
	userIDs := make([]uuid.UUID, len(users))
	for i, u := range users {
		at[u.ID] = i
		userIDs[i] = u.ID
	}
	rows, err := tx.Query(ctx, `
		SELECT ur.user_id, ur.id, ur.role_id, r.code, r.name, ur.company_id, ur.branch_id, ur.warehouse_id
		FROM core.user_roles ur JOIN core.roles r ON r.id = ur.role_id
		WHERE ur.user_id = ANY($1) ORDER BY r.name, ur.id`, userIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var userID uuid.UUID
		var ra RoleAssignment
		if err := rows.Scan(&userID, &ra.ID, &ra.RoleID, &ra.RoleCode, &ra.RoleName, &ra.CompanyID, &ra.BranchID, &ra.WarehouseID); err != nil {
			return err
		}
		i := at[userID]
		users[i].Roles = append(users[i].Roles, ra)
	}
	return rows.Err()
}

// GetUser returns one user.
func (s *Service) GetUser(ctx context.Context, id uuid.UUID) (User, error) {
	var out User
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM core.users WHERE id = $1 AND deleted_at IS NULL AND NOT is_system`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The user")
		}
		return err
	})
	return out, err
}

var localeRe = regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`)

func (in *UserInput) normalise(create bool) error {
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.FullName = strings.TrimSpace(in.FullName)
	if in.Locale == "" {
		in.Locale = "en"
	}
	f := map[string]string{}
	if in.FullName == "" {
		f["full_name"] = "required"
	}
	if !localeRe.MatchString(in.Locale) {
		f["locale"] = "use a code such as en or ur-PK"
	}
	if create && !validEmail(in.Email) {
		f["email"] = "not a valid email address"
	}
	if err := invalid(f); err != nil {
		return err
	}
	if create {
		return auth.ValidatePassword(in.Password)
	}
	return nil
}

// CreateUser adds a user with optional role assignments.
func (s *Service) CreateUser(ctx context.Context, in UserInput) (User, error) {
	if err := in.normalise(true); err != nil {
		return User{}, err
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		return User{}, err
	}
	var out User
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := plans.Check(ctx, tx, plans.Users); err != nil {
			return err
		}
		var err error
		out, err = scanUser(tx.QueryRow(ctx, `
			INSERT INTO core.users (id, tenant_id, email, password_hash, full_name, phone, locale, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) RETURNING `+userCols,
			ids.New(), who.TenantID, in.Email, hash, in.FullName, nz(in.Phone), in.Locale, who.UserID))
		if err != nil {
			if isUnique(err) {
				e := apperr.Conflict("duplicate", "A user with the email %q already exists.", in.Email)
				e.Fields = map[string]string{"email": "already used"}
				return e
			}
			return err
		}
		for _, ra := range in.Roles {
			if _, err := assignRoleTx(ctx, tx, out.ID, ra); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, "core.user", out.ID, audit.ActionCreate, nil, out)
	})
	return out, err
}

// UpdateUser changes name, phone, locale and active flag. Deactivating a user ends their sessions.
func (s *Service) UpdateUser(ctx context.Context, id uuid.UUID, in UserInput) (User, error) {
	if err := in.normalise(false); err != nil {
		return User{}, err
	}
	var out User
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM core.users WHERE id = $1 AND deleted_at IS NULL AND NOT is_system FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The user")
		}
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return errVersion("The user")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		if !active && id == who.UserID {
			return apperr.Conflict("self_deactivate", "You cannot deactivate your own account.")
		}
		if !active && before.IsActive {
			if err := ensureAnotherOwner(ctx, tx, id); err != nil {
				return err
			}
			if err := auth.RevokeUserSessions(ctx, tx, id); err != nil {
				return err
			}
		}
		out, err = scanUser(tx.QueryRow(ctx, `
			UPDATE core.users SET full_name = $2, phone = $3, locale = $4, is_active = $5,
				updated_at = now(), updated_by = $6, version = version + 1
			WHERE id = $1 RETURNING `+userCols, id, in.FullName, nz(in.Phone), in.Locale, active, who.UserID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.user", id, audit.ActionUpdate, before, out)
	})
	if err == nil && s.Auth != nil {
		who, _ := tenancy.From(ctx)
		s.Auth.InvalidateUser(who.TenantID, id)
	}
	return out, err
}

// ResetPassword sets a new password and ends every session of the user.
func (s *Service) ResetPassword(ctx context.Context, id uuid.UUID, password string) error {
	if err := auth.ValidatePassword(password); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := ensureCanManage(ctx, tx, id, true); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE core.users SET password_hash = $2, updated_at = now(), updated_by = $3, version = version + 1
			WHERE id = $1 AND deleted_at IS NULL`, id, hash, who.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("The user")
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET login_failed_count = 0, login_locked_until = NULL WHERE user_id = $1`, id); err != nil {
			return err
		}
		if err := auth.RevokeUserSessions(ctx, tx, id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.user", id, audit.ActionUpdate, nil, map[string]any{"event": "password_reset"})
	})
}

// ensureAnotherOwner refuses a change that would leave the tenant without an active tenant-wide owner.
func ensureAnotherOwner(ctx context.Context, tx pgx.Tx, exceptUser uuid.UUID) error {
	var isOwner bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM core.user_roles ur JOIN core.role_permissions rp ON rp.role_id = ur.role_id
		               WHERE ur.user_id = $1 AND ur.company_id IS NULL AND rp.permission = '*')`, exceptUser).Scan(&isOwner); err != nil {
		return err
	}
	if !isOwner {
		return nil
	}
	var others int
	if err := tx.QueryRow(ctx, `
		SELECT count(DISTINCT u.id) FROM core.users u
		JOIN core.user_roles ur ON ur.user_id = u.id AND ur.company_id IS NULL
		JOIN core.role_permissions rp ON rp.role_id = ur.role_id AND rp.permission = '*'
		WHERE u.id <> $1 AND u.is_active AND u.deleted_at IS NULL`, exceptUser).Scan(&others); err != nil {
		return err
	}
	if others == 0 {
		return apperr.Conflict("last_owner", "This is the only active owner. Make another user an owner first.")
	}
	return nil
}

// ---------- role assignments ----------

// ListUserRoles returns a user's role assignments.
func (s *Service) ListUserRoles(ctx context.Context, userID uuid.UUID) ([]RoleAssignment, error) {
	out := []RoleAssignment{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.users WHERE id = $1 AND deleted_at IS NULL AND NOT is_system)`, userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return apperr.NotFound("The user")
		}
		rows, err := tx.Query(ctx, `
			SELECT ur.id, ur.role_id, r.code, r.name, ur.company_id, ur.branch_id, ur.warehouse_id
			FROM core.user_roles ur JOIN core.roles r ON r.id = ur.role_id
			WHERE ur.user_id = $1 ORDER BY ur.id`, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ra RoleAssignment
			if err := rows.Scan(&ra.ID, &ra.RoleID, &ra.RoleCode, &ra.RoleName, &ra.CompanyID, &ra.BranchID, &ra.WarehouseID); err != nil {
				return err
			}
			out = append(out, ra)
		}
		return rows.Err()
	})
	return out, err
}

// canGrant stops privilege escalation: a caller can only hand out permissions they hold themselves.
// Holding means through their roles: a module switched off in the active company does not stop the
// owner from giving a role that carries its permissions (roles are tenant-wide).
func canGrant(who tenancy.Identity, perms []string) error {
	for _, p := range perms {
		if !who.CanGrant(p) {
			return apperr.Forbidden("privilege_escalation", "You cannot grant the permission %q because you do not have it yourself.", p)
		}
	}
	return nil
}

func rolePermissionsTx(ctx context.Context, tx pgx.Tx, roleID uuid.UUID) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT permission FROM core.role_permissions WHERE role_id = $1 ORDER BY permission`, roleID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func assignRoleTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID, ra RoleAssignment) (RoleAssignment, error) {
	who, _ := tenancy.From(ctx)
	if err := tx.QueryRow(ctx, `SELECT code, name FROM core.roles WHERE id = $1`, ra.RoleID).Scan(&ra.RoleCode, &ra.RoleName); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			e := apperr.Validation("invalid_input", "The role does not exist.")
			e.Fields = map[string]string{"role_id": "unknown role"}
			return ra, e
		}
		return ra, err
	}
	perms, err := rolePermissionsTx(ctx, tx, ra.RoleID)
	if err != nil {
		return ra, err
	}
	if err := canGrant(who, perms); err != nil {
		return ra, err
	}
	// The scope must be consistent: a warehouse belongs to its branch, a branch to its company.
	var ok bool
	if err := tx.QueryRow(ctx, `
		SELECT ($1::uuid IS NULL OR EXISTS (SELECT 1 FROM core.companies WHERE id = $1 AND deleted_at IS NULL))
		   AND ($2::uuid IS NULL OR EXISTS (SELECT 1 FROM core.branches WHERE id = $2 AND company_id = $1 AND deleted_at IS NULL))
		   AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM core.warehouses WHERE id = $3 AND company_id = $1
		                                     AND ($2::uuid IS NULL OR branch_id = $2) AND deleted_at IS NULL))`,
		ra.CompanyID, ra.BranchID, ra.WarehouseID).Scan(&ok); err != nil {
		return ra, err
	}
	if !ok {
		return ra, apperr.Validation("invalid_scope", "The company, branch and warehouse of the assignment do not belong together.")
	}
	ra.ID = ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.user_roles (id, tenant_id, user_id, role_id, company_id, branch_id, warehouse_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, ra.ID, who.TenantID, userID, ra.RoleID, ra.CompanyID, ra.BranchID, ra.WarehouseID); err != nil {
		return ra, err
	}
	if err := audit.Write(ctx, tx, "core.user_role", ra.ID, audit.ActionCreate, nil, map[string]any{"user_id": userID, "assignment": ra}); err != nil {
		return ra, err
	}
	return ra, events.Emit(ctx, tx, "core.user_role.updated", "core.user", userID, nil)
}

// AssignRole adds a role assignment to a user.
func (s *Service) AssignRole(ctx context.Context, userID uuid.UUID, ra RoleAssignment) (RoleAssignment, error) {
	var out RoleAssignment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.users WHERE id = $1 AND deleted_at IS NULL AND NOT is_system)`, userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return apperr.NotFound("The user")
		}
		var err error
		out, err = assignRoleTx(ctx, tx, userID, ra)
		return err
	})
	if err == nil && s.Auth != nil {
		who, _ := tenancy.From(ctx)
		s.Auth.InvalidateUser(who.TenantID, userID)
	}
	return out, err
}

// RemoveRole deletes a role assignment.
func (s *Service) RemoveRole(ctx context.Context, userID, assignmentID uuid.UUID) error {
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var roleID uuid.UUID
		var companyID *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT role_id, company_id FROM core.user_roles WHERE id = $1 AND user_id = $2 FOR UPDATE`,
			assignmentID, userID).Scan(&roleID, &companyID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The role assignment")
		}
		if err != nil {
			return err
		}
		if companyID == nil {
			perms, err := rolePermissionsTx(ctx, tx, roleID)
			if err != nil {
				return err
			}
			for _, p := range perms {
				if p == PermAll {
					var ownerRows int
					if err := tx.QueryRow(ctx, `
						SELECT count(*) FROM core.user_roles ur JOIN core.role_permissions rp ON rp.role_id = ur.role_id AND rp.permission = '*'
						WHERE ur.user_id = $1 AND ur.company_id IS NULL AND ur.id <> $2`, userID, assignmentID).Scan(&ownerRows); err != nil {
						return err
					}
					if ownerRows == 0 {
						if err := ensureAnotherOwner(ctx, tx, userID); err != nil {
							return err
						}
					}
				}
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM core.user_roles WHERE id = $1`, assignmentID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "core.user_role", assignmentID, audit.ActionDelete, map[string]any{"user_id": userID, "role_id": roleID}, nil); err != nil {
			return err
		}
		return events.Emit(ctx, tx, "core.user_role.updated", "core.user", userID, nil)
	})
	if err == nil && s.Auth != nil {
		who, _ := tenancy.From(ctx)
		s.Auth.InvalidateUser(who.TenantID, userID)
	}
	return err
}

// ---------- roles ----------

// Role is a named set of permissions.
type Role struct {
	ID          uuid.UUID `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	IsSystem    bool      `json:"is_system"`
	Permissions []string  `json:"permissions"`
	// RequireMFA is set by PUT /security/mfa-policy; holders must use two-factor sign-in.
	RequireMFA bool `json:"require_mfa"`
	Version    int  `json:"version"`
}

// RoleInput creates or updates a role.
type RoleInput struct {
	Code        string   `json:"code"`
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	Version     int      `json:"version"`
}

func (in *RoleInput) normalise() error {
	in.Code = strings.ToLower(strings.TrimSpace(in.Code))
	in.Name = strings.TrimSpace(in.Name)
	f := map[string]string{}
	if !codeRe.MatchString(in.Code) {
		f["code"] = "1–20 letters, digits, hyphen or underscore"
	}
	if in.Name == "" {
		f["name"] = "required"
	}
	seen := map[string]bool{}
	var clean []string
	for _, p := range in.Permissions {
		if !IsPermission(p) {
			f["permissions"] = "unknown permission: " + p
			break
		}
		if auth.PlatformOnly(p) {
			f["permissions"] = "only the platform operator can do this: " + p
			break
		}
		if !seen[p] {
			seen[p] = true
			clean = append(clean, p)
		}
	}
	sort.Strings(clean)
	in.Permissions = clean
	return invalid(f)
}

// ListRoles returns every role with its permissions.
func (s *Service) ListRoles(ctx context.Context) ([]Role, error) {
	out := []Role{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.code, r.name, r.is_system, r.require_mfa, r.version,
			       coalesce(array_agg(rp.permission ORDER BY rp.permission) FILTER (WHERE rp.permission IS NOT NULL), '{}')
			FROM core.roles r LEFT JOIN core.role_permissions rp ON rp.role_id = r.id
			GROUP BY r.id ORDER BY r.is_system DESC, r.name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Role
			if err := rows.Scan(&r.ID, &r.Code, &r.Name, &r.IsSystem, &r.RequireMFA, &r.Version, &r.Permissions); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// CreateRole adds a tenant-defined role.
func (s *Service) CreateRole(ctx context.Context, in RoleInput) (Role, error) {
	if err := in.normalise(); err != nil {
		return Role{}, err
	}
	out := Role{ID: ids.New(), Code: in.Code, Name: in.Name, Permissions: in.Permissions, Version: 1}
	if out.Permissions == nil {
		out.Permissions = []string{}
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := canGrant(who, in.Permissions); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, $3, $4)`,
			out.ID, who.TenantID, in.Code, in.Name); err != nil {
			if isUnique(err) {
				e := apperr.Conflict("duplicate", "A role with code %q already exists.", in.Code)
				e.Fields = map[string]string{"code": "already used"}
				return e
			}
			return err
		}
		if err := insertRolePermissions(ctx, tx, who.TenantID, out.ID, in.Permissions); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.role", out.ID, audit.ActionCreate, nil, out)
	})
	return out, err
}

// UpdateRole renames a role and replaces its permissions. Built-in roles change only through the
// platform super admin (ADR-0032), who decides what each role may see; the owner role never changes.
func (s *Service) UpdateRole(ctx context.Context, id uuid.UUID, in RoleInput) (Role, error) {
	if err := in.normalise(); err != nil {
		return Role{}, err
	}
	var out Role
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		var before Role
		err := tx.QueryRow(ctx, `SELECT id, code, name, is_system, version FROM core.roles WHERE id = $1 FOR UPDATE`, id).
			Scan(&before.ID, &before.Code, &before.Name, &before.IsSystem, &before.Version)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The role")
		}
		if err != nil {
			return err
		}
		if before.IsSystem && (!who.Operator || before.Code == "owner") {
			return apperr.Conflict("system_role", "Built-in roles cannot be changed. Create a copy and edit the copy.")
		}
		if before.Version != in.Version {
			return errVersion("The role")
		}
		if before.Permissions, err = rolePermissionsTx(ctx, tx, id); err != nil {
			return err
		}
		if err := canGrant(who, in.Permissions); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.roles SET name = $2, updated_at = now(), version = version + 1 WHERE id = $1`, id, in.Name); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM core.role_permissions WHERE role_id = $1`, id); err != nil {
			return err
		}
		if err := insertRolePermissions(ctx, tx, who.TenantID, id, in.Permissions); err != nil {
			return err
		}
		out = Role{ID: id, Code: before.Code, Name: in.Name, IsSystem: before.IsSystem, Permissions: in.Permissions, Version: before.Version + 1}
		if out.Permissions == nil {
			out.Permissions = []string{}
		}
		if err := audit.Write(ctx, tx, "core.role", id, audit.ActionUpdate, before, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, "core.role.updated", "core.role", id, nil)
	})
	if err == nil && s.Auth != nil {
		who, _ := tenancy.From(ctx)
		s.Auth.InvalidateTenant(who.TenantID)
	}
	return out, err
}

// DeleteRole removes a tenant-defined role that nobody holds.
func (s *Service) DeleteRole(ctx context.Context, id uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var isSystem bool
		var users int
		err := tx.QueryRow(ctx, `SELECT r.is_system, (SELECT count(*) FROM core.user_roles ur WHERE ur.role_id = r.id)
			FROM core.roles r WHERE r.id = $1 FOR UPDATE`, id).Scan(&isSystem, &users)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The role")
		}
		if err != nil {
			return err
		}
		if isSystem {
			return apperr.Conflict("system_role", "Built-in roles cannot be deleted.")
		}
		if users > 0 {
			return apperr.Conflict("in_use", "The role is assigned to %d user(s). Remove those assignments first.", users)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM core.roles WHERE id = $1`, id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.role", id, audit.ActionDelete, nil, nil)
	})
}

// ---------- fiscal periods ----------

// FiscalPeriod is one month of a fiscal year.
type FiscalPeriod struct {
	ID           uuid.UUID `json:"id"`
	FiscalYearID uuid.UUID `json:"fiscal_year_id"`
	FiscalYear   string    `json:"fiscal_year"`
	PeriodNo     int       `json:"period_no"`
	StartDate    string    `json:"start_date"`
	EndDate      string    `json:"end_date"`
	Status       string    `json:"status"`
}

// ListFiscalPeriods lists the periods of the active company, oldest first.
func (s *Service) ListFiscalPeriods(ctx context.Context) ([]FiscalPeriod, error) {
	out := []FiscalPeriod{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `
			SELECT p.id, p.fiscal_year_id, y.name, p.period_no, p.start_date::text, p.end_date::text, p.status
			FROM core.fiscal_periods p JOIN core.fiscal_years y ON y.id = p.fiscal_year_id
			WHERE p.company_id = $1 ORDER BY p.start_date`, who.CompanyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p FiscalPeriod
			if err := rows.Scan(&p.ID, &p.FiscalYearID, &p.FiscalYear, &p.PeriodNo, &p.StartDate, &p.EndDate, &p.Status); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// SetPeriodStatus closes (soft_closed or closed) or reopens (open) a period of the active company.
// A period can only be hard-closed when every earlier period is closed, and only reopened when no
// later period is closed, so the closed range is always contiguous.
func (s *Service) SetPeriodStatus(ctx context.Context, id uuid.UUID, status string) (FiscalPeriod, error) {
	if status != "open" && status != "soft_closed" && status != "closed" {
		return FiscalPeriod{}, apperr.Validation("invalid_input", "Status must be open, soft_closed or closed.")
	}
	var out FiscalPeriod
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		var before string
		var start time.Time
		err := tx.QueryRow(ctx, `SELECT status, start_date FROM core.fiscal_periods WHERE id = $1 AND company_id = $2 FOR UPDATE`,
			id, who.CompanyID).Scan(&before, &start)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The fiscal period")
		}
		if err != nil {
			return err
		}
		var blocked bool
		switch status {
		case "closed":
			err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.fiscal_periods WHERE company_id = $1 AND start_date < $2 AND status <> 'closed')`,
				who.CompanyID, start).Scan(&blocked)
			if err == nil && blocked {
				return apperr.Conflict("earlier_period_open", "Close the earlier periods first.")
			}
		default:
			if before == "closed" {
				err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.fiscal_periods WHERE company_id = $1 AND start_date > $2 AND status = 'closed')`,
					who.CompanyID, start).Scan(&blocked)
				if err == nil && blocked {
					return apperr.Conflict("later_period_closed", "Reopen the later periods first.")
				}
			}
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			UPDATE core.fiscal_periods p SET status = $2 FROM core.fiscal_years y
			WHERE p.id = $1 AND y.id = p.fiscal_year_id
			RETURNING p.id, p.fiscal_year_id, y.name, p.period_no, p.start_date::text, p.end_date::text, p.status`, id, status).
			Scan(&out.ID, &out.FiscalYearID, &out.FiscalYear, &out.PeriodNo, &out.StartDate, &out.EndDate, &out.Status); err != nil {
			return err
		}
		action := audit.ActionUpdate
		if status == "closed" {
			action = audit.ActionPost
		}
		if err := audit.Write(ctx, tx, "core.fiscal_period", id, action, map[string]any{"status": before}, map[string]any{"status": status}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, "core.fiscal_period.status_changed", "core.fiscal_period", id, map[string]any{"from": before, "to": status})
	})
	return out, err
}
