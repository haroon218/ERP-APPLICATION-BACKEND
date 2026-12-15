// Package parties owns customers and vendors: one record in core.parties that can be a customer,
// a vendor or both, with its profiles, addresses and contacts, customer groups and payment terms.
package parties

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Service exposes party use cases that run in their own transaction.
type Service struct {
	Pool *pgxpool.Pool
}

// CustomerProfile is the customer side of a party.
type CustomerProfile struct {
	PriceListID     *uuid.UUID  `json:"price_list_id"`
	CustomerGroupID *uuid.UUID  `json:"customer_group_id"`
	PaymentTermID   *uuid.UUID  `json:"payment_term_id"`
	CreditLimit     dec.Decimal `json:"credit_limit"`
	CreditDays      int         `json:"credit_days"`
	CreditPolicy    string      `json:"credit_policy"` // warn (default), block, or hold (orders wait for a release, X2)
	SalespersonID   *uuid.UUID  `json:"salesperson_id"`
}

// VendorProfile is the vendor side of a party.
type VendorProfile struct {
	PaymentTermID *uuid.UUID `json:"payment_term_id"`
	CreditDays    int        `json:"credit_days"`
	LeadTimeDays  int        `json:"lead_time_days"`
}

// Address is a postal address of a party.
type Address struct {
	ID         uuid.UUID `json:"id"`
	Label      string    `json:"label"`
	Line1      string    `json:"line1"`
	Line2      *string   `json:"line2"`
	City       *string   `json:"city"`
	Region     *string   `json:"region"`
	Country    *string   `json:"country"` // ISO 3166-1 alpha-2
	PostalCode *string   `json:"postal_code"`
	IsDefault  bool      `json:"is_default"`
}

// Contact is a person at a party.
type Contact struct {
	ID    uuid.UUID `json:"id"`
	Name  string    `json:"name"`
	Role  *string   `json:"role"`
	Phone *string   `json:"phone"`
	Email *string   `json:"email"`
}

// Party is a customer, a vendor or both.
type Party struct {
	ID         uuid.UUID        `json:"id"`
	CompanyID  uuid.UUID        `json:"company_id"`
	Code       string           `json:"code"`
	Name       string           `json:"name"`
	Kind       string           `json:"kind"` // person or organisation
	IsCustomer bool             `json:"is_customer"`
	IsVendor   bool             `json:"is_vendor"`
	Phone      *string          `json:"phone"`
	Whatsapp   *string          `json:"whatsapp"`
	Email      *string          `json:"email"`
	TaxID      *string          `json:"tax_id"`
	Custom     json.RawMessage  `json:"custom"`
	Version    int              `json:"version"`
	UpdatedAt  time.Time        `json:"updated_at"`
	DeletedAt  *time.Time       `json:"deleted_at,omitempty"`
	Customer   *CustomerProfile `json:"customer,omitempty"`
	Vendor     *VendorProfile   `json:"vendor,omitempty"`
	Addresses  []Address        `json:"addresses,omitempty"`
	Contacts   []Contact        `json:"contacts,omitempty"`
}

// Input creates a party. Name is required; the code is generated when empty.
type Input struct {
	CompanyID  uuid.UUID        `json:"-"`
	Code       string           `json:"code"`
	Name       string           `json:"name"`
	Kind       string           `json:"kind"`
	IsCustomer bool             `json:"is_customer"`
	IsVendor   bool             `json:"is_vendor"`
	Phone      string           `json:"phone"`
	Whatsapp   string           `json:"whatsapp"`
	Email      string           `json:"email"`
	TaxID      string           `json:"tax_id"`
	Custom     map[string]any   `json:"custom"`
	Customer   *CustomerProfile `json:"customer"`
	Vendor     *VendorProfile   `json:"vendor"`
	Addresses  []Address        `json:"addresses"`
	Contacts   []Contact        `json:"contacts"`
}

// Patch changes a party. Nil fields are left alone. Version is the version the caller read.
type Patch struct {
	Version    int              `json:"version"`
	Name       *string          `json:"name"`
	Kind       *string          `json:"kind"`
	IsCustomer *bool            `json:"is_customer"`
	IsVendor   *bool            `json:"is_vendor"`
	Phone      *string          `json:"phone"`
	Whatsapp   *string          `json:"whatsapp"`
	Email      *string          `json:"email"`
	TaxID      *string          `json:"tax_id"`
	Custom     map[string]any   `json:"custom"`
	Customer   *CustomerProfile `json:"customer"`
	Vendor     *VendorProfile   `json:"vendor"`
}

func nullStr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// mapDBError turns unique and foreign-key violations into application errors.
func mapDBError(err error, what string) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return apperr.Conflict("duplicate", "%s already exists", what)
		case "23503":
			return apperr.Conflict("in_use", "%s refers to a record that does not exist or is still in use", what)
		case "23514":
			return apperr.Validation("check_failed", "%s breaks a data rule (%s)", what, pg.ConstraintName)
		}
	}
	return err
}

func validEmail(s string) bool {
	at := strings.LastIndex(s, "@")
	return at > 0 && at < len(s)-1 && !strings.ContainsAny(s, " \t") && strings.Contains(s[at:], ".")
}

func (p *CustomerProfile) validate() error {
	if p.CreditLimit.IsNegative() || p.CreditDays < 0 {
		return apperr.Validation("bad_credit", "credit limit and credit days cannot be negative")
	}
	if p.CreditPolicy == "" {
		p.CreditPolicy = "warn"
	}
	if p.CreditPolicy != "warn" && p.CreditPolicy != "block" && p.CreditPolicy != "hold" {
		return apperr.Validation("bad_credit_policy", "credit policy must be warn, block or hold")
	}
	return nil
}

// Create creates a party in its own transaction.
func (s *Service) Create(ctx context.Context, in Input) (Party, error) {
	var p Party
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		p, err = CreateTx(ctx, tx, in)
		return err
	})
	return p, err
}

// CreateTx creates a party inside the caller's transaction.
func CreateTx(ctx context.Context, tx pgx.Tx, in Input) (Party, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Party{}, tenancy.ErrNoIdentity
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return Party{}, apperr.Validation("name_required", "the name is required")
	}
	if !in.IsCustomer && !in.IsVendor {
		return Party{}, apperr.Validation("role_required", "a party must be a customer, a vendor or both")
	}
	if in.Kind == "" {
		in.Kind = "person"
	}
	if in.Kind != "person" && in.Kind != "organisation" {
		return Party{}, apperr.Validation("bad_kind", "kind must be person or organisation")
	}
	if e := strings.TrimSpace(in.Email); e != "" && !validEmail(e) {
		return Party{}, apperr.Validation("bad_email", "%s is not an email address", e)
	}
	if in.Custom == nil {
		in.Custom = map[string]any{}
	}
	if err := inventory.ValidateCustom(ctx, tx, "party", in.Custom); err != nil {
		return Party{}, err
	}
	custom, _ := json.Marshal(in.Custom)
	in.Code = strings.TrimSpace(in.Code)
	if in.Code == "" {
		prefix := "CUS"
		if !in.IsCustomer {
			prefix = "VEN"
		}
		var err error
		if in.Code, err = numbering.Next(ctx, tx, in.CompanyID, "core.party."+strings.ToLower(prefix), prefix); err != nil {
			return Party{}, err
		}
	}
	partyID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.parties (id, tenant_id, company_id, code, name, kind, is_customer, is_vendor, phone, whatsapp, email, tax_id, custom, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)`,
		partyID, id.TenantID, in.CompanyID, in.Code, in.Name, in.Kind, in.IsCustomer, in.IsVendor, nullStr(in.Phone), nullStr(in.Whatsapp),
		nullStr(in.Email), nullStr(in.TaxID), custom, nullUUID(id.UserID)); err != nil {
		return Party{}, mapDBError(err, "a party with code "+in.Code)
	}
	if in.IsCustomer {
		cp := CustomerProfile{}
		if in.Customer != nil {
			cp = *in.Customer
		}
		if !cp.CreditLimit.IsZero() {
			if err := auth.Check(ctx, PermSetCreditLimit); err != nil {
				return Party{}, err
			}
		}
		if err := saveCustomerProfile(ctx, tx, id.TenantID, partyID, cp); err != nil {
			return Party{}, err
		}
	}
	if in.IsVendor {
		vp := VendorProfile{}
		if in.Vendor != nil {
			vp = *in.Vendor
		}
		if err := saveVendorProfile(ctx, tx, id.TenantID, partyID, vp); err != nil {
			return Party{}, err
		}
	}
	for _, a := range in.Addresses {
		if _, err := addAddress(ctx, tx, id.TenantID, partyID, a); err != nil {
			return Party{}, err
		}
	}
	for _, c := range in.Contacts {
		if _, err := addContact(ctx, tx, id.TenantID, partyID, c); err != nil {
			return Party{}, err
		}
	}
	p, err := GetTx(ctx, tx, partyID)
	if err != nil {
		return p, err
	}
	return p, trail(ctx, tx, partyID, audit.ActionCreate, nil, p, EventPartyCreated)
}

func saveCustomerProfile(ctx context.Context, tx pgx.Tx, tenantID, partyID uuid.UUID, p CustomerProfile) error {
	if err := p.validate(); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.customer_profiles (party_id, tenant_id, price_list_id, customer_group_id, payment_term_id, credit_limit, credit_days, credit_policy, salesperson_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (party_id) DO UPDATE SET price_list_id = EXCLUDED.price_list_id, customer_group_id = EXCLUDED.customer_group_id,
			payment_term_id = EXCLUDED.payment_term_id, credit_limit = EXCLUDED.credit_limit, credit_days = EXCLUDED.credit_days,
			credit_policy = EXCLUDED.credit_policy, salesperson_id = EXCLUDED.salesperson_id`,
		partyID, tenantID, p.PriceListID, p.CustomerGroupID, p.PaymentTermID, dec.Money(p.CreditLimit), p.CreditDays, p.CreditPolicy, p.SalespersonID)
	return mapDBError(err, "the customer's price list, group or payment term")
}

func saveVendorProfile(ctx context.Context, tx pgx.Tx, tenantID, partyID uuid.UUID, p VendorProfile) error {
	if p.CreditDays < 0 || p.LeadTimeDays < 0 {
		return apperr.Validation("bad_days", "credit days and lead time cannot be negative")
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.vendor_profiles (party_id, tenant_id, payment_term_id, credit_days, lead_time_days) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (party_id) DO UPDATE SET payment_term_id = EXCLUDED.payment_term_id, credit_days = EXCLUDED.credit_days, lead_time_days = EXCLUDED.lead_time_days`,
		partyID, tenantID, p.PaymentTermID, p.CreditDays, p.LeadTimeDays)
	return mapDBError(err, "the vendor's payment term")
}

const partyCols = `p.id, p.company_id, p.code, p.name, p.kind, p.is_customer, p.is_vendor, p.phone, p.whatsapp, p.email, p.tax_id, p.custom, p.version, p.updated_at, p.deleted_at`

func scanParty(row pgx.Row) (Party, error) {
	var p Party
	err := row.Scan(&p.ID, &p.CompanyID, &p.Code, &p.Name, &p.Kind, &p.IsCustomer, &p.IsVendor, &p.Phone, &p.Whatsapp, &p.Email, &p.TaxID, &p.Custom, &p.Version, &p.UpdatedAt, &p.DeletedAt)
	return p, err
}

// GetTx loads a party (also a soft-deleted one) with profiles, addresses and contacts.
func GetTx(ctx context.Context, tx pgx.Tx, partyID uuid.UUID) (Party, error) {
	p, err := scanParty(tx.QueryRow(ctx, `SELECT `+partyCols+` FROM core.parties p WHERE p.id = $1`, partyID))
	if err == pgx.ErrNoRows {
		return p, apperr.NotFound("party")
	}
	if err != nil {
		return p, err
	}
	if p.IsCustomer {
		var c CustomerProfile
		err := tx.QueryRow(ctx, `
			SELECT price_list_id, customer_group_id, payment_term_id, credit_limit, credit_days, credit_policy, salesperson_id
			FROM core.customer_profiles WHERE party_id = $1`, partyID).
			Scan(&c.PriceListID, &c.CustomerGroupID, &c.PaymentTermID, &c.CreditLimit, &c.CreditDays, &c.CreditPolicy, &c.SalespersonID)
		if err == nil {
			p.Customer = &c
		} else if err != pgx.ErrNoRows {
			return p, err
		}
	}
	if p.IsVendor {
		var v VendorProfile
		err := tx.QueryRow(ctx, `SELECT payment_term_id, credit_days, lead_time_days FROM core.vendor_profiles WHERE party_id = $1`, partyID).
			Scan(&v.PaymentTermID, &v.CreditDays, &v.LeadTimeDays)
		if err == nil {
			p.Vendor = &v
		} else if err != pgx.ErrNoRows {
			return p, err
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT id, label, line1, line2, city, region, country, postal_code, is_default FROM core.party_addresses
		WHERE party_id = $1 ORDER BY is_default DESC, created_at, id`, partyID)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var a Address
		if err := rows.Scan(&a.ID, &a.Label, &a.Line1, &a.Line2, &a.City, &a.Region, &a.Country, &a.PostalCode, &a.IsDefault); err != nil {
			rows.Close()
			return p, err
		}
		p.Addresses = append(p.Addresses, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return p, err
	}
	rows, err = tx.Query(ctx, `SELECT id, name, role, phone, email FROM core.party_contacts WHERE party_id = $1 ORDER BY created_at, id`, partyID)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.ID, &c.Name, &c.Role, &c.Phone, &c.Email); err != nil {
			return p, err
		}
		p.Contacts = append(p.Contacts, c)
	}
	return p, rows.Err()
}

// Get loads a party.
func (s *Service) Get(ctx context.Context, partyID uuid.UUID) (Party, error) {
	var p Party
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		p, err = GetTx(ctx, tx, partyID)
		return err
	})
	return p, err
}

// Update applies a patch with optimistic locking: a stale version gives a 409 version_conflict.
// Switching the customer or vendor side on creates its profile; a side cannot be switched off
// while the party has ledger rows on that side.
func (s *Service) Update(ctx context.Context, partyID uuid.UUID, in Patch) (Party, error) {
	var out Party
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		cur, err := GetTx(ctx, tx, partyID)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			return apperr.Conflict("deleted", "%s is deleted; restore it first", cur.Name)
		}
		if in.Name != nil && strings.TrimSpace(*in.Name) == "" {
			return apperr.Validation("name_required", "the name is required")
		}
		if in.Kind != nil && *in.Kind != "person" && *in.Kind != "organisation" {
			return apperr.Validation("bad_kind", "kind must be person or organisation")
		}
		if in.Email != nil && strings.TrimSpace(*in.Email) != "" && !validEmail(strings.TrimSpace(*in.Email)) {
			return apperr.Validation("bad_email", "%s is not an email address", *in.Email)
		}
		isCustomer, isVendor := cur.IsCustomer, cur.IsVendor
		if in.IsCustomer != nil {
			isCustomer = *in.IsCustomer
		}
		if in.IsVendor != nil {
			isVendor = *in.IsVendor
		}
		if !isCustomer && !isVendor {
			return apperr.Validation("role_required", "a party must be a customer, a vendor or both")
		}
		for _, side := range []struct {
			was, is bool
			side    string
			word    string
		}{{cur.IsCustomer, isCustomer, "ar", "customer"}, {cur.IsVendor, isVendor, "ap", "vendor"}} {
			if side.was && !side.is {
				var n int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM acct.party_ledger WHERE party_id = $1 AND side = $2`, partyID, side.side).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return apperr.Conflict("has_ledger", "%s has %s transactions and must stay a %s", cur.Name, side.word, side.word)
				}
			}
		}
		var custom []byte
		if in.Custom != nil {
			if err := inventory.ValidateCustom(ctx, tx, "party", in.Custom); err != nil {
				return err
			}
			custom, _ = json.Marshal(in.Custom)
		}
		// Text fields: nil keeps the value, an empty string clears it.
		tag, err := tx.Exec(ctx, `
			UPDATE core.parties SET
				name = coalesce($3, name), kind = coalesce($4, kind), is_customer = $5, is_vendor = $6,
				phone = CASE WHEN $7::text IS NULL THEN phone ELSE nullif(btrim($7), '') END,
				whatsapp = CASE WHEN $8::text IS NULL THEN whatsapp ELSE nullif(btrim($8), '') END,
				email = CASE WHEN $9::text IS NULL THEN email ELSE nullif(btrim($9), '') END,
				tax_id = CASE WHEN $10::text IS NULL THEN tax_id ELSE nullif(btrim($10), '') END,
				custom = coalesce($11::jsonb, custom), version = version + 1, updated_at = now(), updated_by = $12
			WHERE id = $1 AND version = $2`,
			partyID, in.Version, trimPtr(in.Name), in.Kind, isCustomer, isVendor, in.Phone, in.Whatsapp, in.Email, in.TaxID, custom, nullUUID(id.UserID))
		if err != nil {
			return mapDBError(err, "party")
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("version_conflict", "%s was changed by someone else; reload and try again", cur.Name)
		}
		if isCustomer && (in.Customer != nil || !cur.IsCustomer || cur.Customer == nil) {
			cp := CustomerProfile{}
			if cur.Customer != nil {
				cp = *cur.Customer
			}
			if in.Customer != nil {
				if cur.Customer == nil || !cur.Customer.CreditLimit.Equal(in.Customer.CreditLimit) {
					if !(cur.Customer == nil && in.Customer.CreditLimit.IsZero()) {
						if err := auth.Check(ctx, PermSetCreditLimit); err != nil {
							return err
						}
					}
				}
				cp = *in.Customer
			}
			if err := saveCustomerProfile(ctx, tx, id.TenantID, partyID, cp); err != nil {
				return err
			}
		}
		if isVendor && (in.Vendor != nil || !cur.IsVendor || cur.Vendor == nil) {
			vp := VendorProfile{}
			if cur.Vendor != nil {
				vp = *cur.Vendor
			}
			if in.Vendor != nil {
				vp = *in.Vendor
			}
			if err := saveVendorProfile(ctx, tx, id.TenantID, partyID, vp); err != nil {
				return err
			}
		}
		if out, err = GetTx(ctx, tx, partyID); err != nil {
			return err
		}
		return trail(ctx, tx, partyID, audit.ActionUpdate, cur, out, EventPartyUpdated)
	})
	return out, err
}

func trimPtr(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}

// Delete soft-deletes a party. A party with ledger rows (invoices, bills, payments, loans) cannot
// be deleted: its history must stay readable.
func (s *Service) Delete(ctx context.Context, partyID uuid.UUID, version int) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var name string
		var curVersion int
		err := tx.QueryRow(ctx, `SELECT name, version FROM core.parties WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, partyID).Scan(&name, &curVersion)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("party")
		}
		if err != nil {
			return err
		}
		if curVersion != version {
			return apperr.Conflict("version_conflict", "%s was changed by someone else; reload and try again", name)
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM acct.party_ledger WHERE party_id = $1`, partyID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return apperr.Conflict("has_ledger", "%s has %d ledger entries and cannot be deleted", name, n)
		}
		if _, err = tx.Exec(ctx, `UPDATE core.parties SET deleted_at = now(), version = version + 1, updated_at = now(), updated_by = $2 WHERE id = $1`, partyID, nullUUID(id.UserID)); err != nil {
			return err
		}
		return trail(ctx, tx, partyID, audit.ActionDelete, nil, nil, EventPartyDeleted)
	})
}

// Restore brings a soft-deleted party back. It fails when its code is now used by another party.
func (s *Service) Restore(ctx context.Context, partyID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE core.parties SET deleted_at = NULL, version = version + 1, updated_at = now() WHERE id = $1 AND deleted_at IS NOT NULL`, partyID)
		if err != nil {
			return mapDBError(err, "a party with this code")
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("deleted party")
		}
		return trail(ctx, tx, partyID, audit.ActionUpdate, map[string]any{"deleted": true}, map[string]any{"deleted": false}, EventPartyUpdated)
	})
}

// Filter narrows the party list.
type Filter struct {
	CompanyID  uuid.UUID
	Query      string // matches name, phone, WhatsApp, email (anywhere) or code (prefix)
	IsCustomer *bool
	IsVendor   *bool
	GroupID    uuid.UUID
	Deleted    bool
	Limit      int
	Cursor     string
}

// Page is a keyset-paginated list.
type Page = inventory.Page[Party]

type cursor struct {
	Name string    `json:"n"`
	ID   uuid.UUID `json:"i"`
}

// List returns parties ordered by name with keyset pagination. Profiles are not loaded.
func (s *Service) List(ctx context.Context, f Filter) (Page, error) {
	var page Page
	var cur cursor
	if f.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(f.Cursor)
		if err == nil {
			err = json.Unmarshal(b, &cur)
		}
		if err != nil {
			return page, apperr.Validation("invalid_cursor", "the cursor is not valid")
		}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	q := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.TrimSpace(f.Query))
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+partyCols+` FROM core.parties p
			WHERE p.company_id = $1 AND (p.deleted_at IS NOT NULL) = $2
			  AND ($3 = '' OR p.name ILIKE '%' || $3 || '%' OR p.phone ILIKE '%' || $3 || '%' OR p.whatsapp ILIKE '%' || $3 || '%'
			       OR p.email ILIKE '%' || $3 || '%' OR p.code ILIKE $3 || '%')
			  AND ($4::boolean IS NULL OR p.is_customer = $4)
			  AND ($5::boolean IS NULL OR p.is_vendor = $5)
			  AND ($6::uuid IS NULL OR EXISTS (SELECT 1 FROM core.customer_profiles cp WHERE cp.party_id = p.id AND cp.customer_group_id = $6))
			  AND ($7 = '' OR (p.name, p.id) > ($7, $8))
			ORDER BY p.name, p.id LIMIT $9`,
			f.CompanyID, f.Deleted, q, f.IsCustomer, f.IsVendor, nullUUID(f.GroupID), cur.Name, cur.ID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanParty(rows)
			if err != nil {
				return err
			}
			page.Items = append(page.Items, p)
		}
		return rows.Err()
	})
	if err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		b, _ := json.Marshal(cursor{last.Name, last.ID})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return page, nil
}

// ---- addresses and contacts ----

func addAddress(ctx context.Context, tx pgx.Tx, tenantID, partyID uuid.UUID, a Address) (Address, error) {
	a.Line1 = strings.TrimSpace(a.Line1)
	if a.Line1 == "" {
		return a, apperr.Validation("address_required", "the first address line is required")
	}
	if a.Label == "" {
		a.Label = "Main"
	}
	if a.Country != nil {
		c := strings.ToUpper(strings.TrimSpace(*a.Country))
		if c == "" {
			a.Country = nil
		} else if len(c) != 2 {
			return a, apperr.Validation("bad_country", "country must be a two-letter code such as PK")
		} else {
			a.Country = &c
		}
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.party_addresses WHERE party_id = $1`, partyID).Scan(&n); err != nil {
		return a, err
	}
	if n == 0 {
		a.IsDefault = true
	}
	if a.IsDefault {
		if _, err := tx.Exec(ctx, `UPDATE core.party_addresses SET is_default = false WHERE party_id = $1 AND is_default`, partyID); err != nil {
			return a, err
		}
	}
	a.ID = ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO core.party_addresses (id, tenant_id, party_id, label, line1, line2, city, region, country, postal_code, is_default)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		a.ID, tenantID, partyID, a.Label, a.Line1, a.Line2, a.City, a.Region, a.Country, a.PostalCode, a.IsDefault)
	return a, mapDBError(err, "address")
}

func addContact(ctx context.Context, tx pgx.Tx, tenantID, partyID uuid.UUID, c Contact) (Contact, error) {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		return c, apperr.Validation("name_required", "the contact's name is required")
	}
	if c.Email != nil && *c.Email != "" && !validEmail(*c.Email) {
		return c, apperr.Validation("bad_email", "%s is not an email address", *c.Email)
	}
	c.ID = ids.New()
	_, err := tx.Exec(ctx, `INSERT INTO core.party_contacts (id, tenant_id, party_id, name, role, phone, email) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		c.ID, tenantID, partyID, c.Name, c.Role, c.Phone, c.Email)
	return c, mapDBError(err, "contact")
}

func (s *Service) withParty(ctx context.Context, partyID uuid.UUID, fn func(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.parties WHERE id = $1 AND deleted_at IS NULL`, partyID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return apperr.NotFound("party")
		}
		return fn(ctx, tx, id.TenantID)
	})
}

// AddAddress adds an address. The first address of a party is its default.
func (s *Service) AddAddress(ctx context.Context, partyID uuid.UUID, a Address) (Address, error) {
	err := s.withParty(ctx, partyID, func(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
		var err error
		a, err = addAddress(ctx, tx, tenantID, partyID, a)
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.party", partyID, audit.ActionUpdate, nil, map[string]any{"address_added": a})
	})
	return a, err
}

// RemoveAddress deletes an address. When it was the default, the oldest remaining one becomes the default.
func (s *Service) RemoveAddress(ctx context.Context, partyID, addressID uuid.UUID) error {
	return s.withParty(ctx, partyID, func(ctx context.Context, tx pgx.Tx, _ uuid.UUID) error {
		var wasDefault bool
		err := tx.QueryRow(ctx, `DELETE FROM core.party_addresses WHERE id = $1 AND party_id = $2 RETURNING is_default`, addressID, partyID).Scan(&wasDefault)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("address")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "core.party", partyID, audit.ActionUpdate, map[string]any{"address_id": addressID}, map[string]any{"address_removed": addressID}); err != nil || !wasDefault {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE core.party_addresses SET is_default = true
			WHERE id = (SELECT id FROM core.party_addresses WHERE party_id = $1 ORDER BY created_at, id LIMIT 1)`, partyID)
		return err
	})
}

// AddContact adds a contact person.
func (s *Service) AddContact(ctx context.Context, partyID uuid.UUID, c Contact) (Contact, error) {
	err := s.withParty(ctx, partyID, func(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
		var err error
		c, err = addContact(ctx, tx, tenantID, partyID, c)
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.party", partyID, audit.ActionUpdate, nil, map[string]any{"contact_added": c})
	})
	return c, err
}

// RemoveContact deletes a contact person.
func (s *Service) RemoveContact(ctx context.Context, partyID, contactID uuid.UUID) error {
	return s.withParty(ctx, partyID, func(ctx context.Context, tx pgx.Tx, _ uuid.UUID) error {
		tag, err := tx.Exec(ctx, `DELETE FROM core.party_contacts WHERE id = $1 AND party_id = $2`, contactID, partyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("contact")
		}
		return audit.Write(ctx, tx, "core.party", partyID, audit.ActionUpdate, nil, map[string]any{"contact_removed": contactID})
	})
}

// ---- customer groups and payment terms ----

// CustomerGroup groups customers, optionally with a price list of its own.
type CustomerGroup struct {
	ID          uuid.UUID  `json:"id"`
	CompanyID   uuid.UUID  `json:"company_id"`
	Code        string     `json:"code"`
	Name        string     `json:"name"`
	PriceListID *uuid.UUID `json:"price_list_id"`
}

// SaveCustomerGroup creates a customer group, or updates the one with the same code.
func (s *Service) SaveCustomerGroup(ctx context.Context, g CustomerGroup) (CustomerGroup, error) {
	g.Code, g.Name = strings.ToUpper(strings.TrimSpace(g.Code)), strings.TrimSpace(g.Name)
	if g.Code == "" {
		return g, apperr.Validation("code_required", "the group code is required")
	}
	if g.Name == "" {
		g.Name = g.Code
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := mapDBError(tx.QueryRow(ctx, `
			INSERT INTO core.customer_groups (id, tenant_id, company_id, code, name, price_list_id) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = EXCLUDED.name, price_list_id = EXCLUDED.price_list_id
			RETURNING id`, ids.New(), id.TenantID, g.CompanyID, g.Code, g.Name, g.PriceListID).Scan(&g.ID), "the group's price list"); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.customer_group", g.ID, audit.ActionUpdate, nil, g)
	})
	return g, err
}

// ListCustomerGroups lists the customer groups of a company.
func (s *Service) ListCustomerGroups(ctx context.Context, companyID uuid.UUID) ([]CustomerGroup, error) {
	var out []CustomerGroup
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, company_id, code, name, price_list_id FROM core.customer_groups WHERE company_id = $1 ORDER BY code`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var g CustomerGroup
			if err := rows.Scan(&g.ID, &g.CompanyID, &g.Code, &g.Name, &g.PriceListID); err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteCustomerGroup removes a group no customer belongs to.
func (s *Service) DeleteCustomerGroup(ctx context.Context, groupID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.customer_profiles WHERE customer_group_id = $1`, groupID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return apperr.Conflict("in_use", "%d customers belong to this group", n)
		}
		tag, err := tx.Exec(ctx, `DELETE FROM core.customer_groups WHERE id = $1`, groupID)
		if err != nil {
			return mapDBError(err, "customer group")
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("customer group")
		}
		return audit.Write(ctx, tx, "core.customer_group", groupID, audit.ActionDelete, nil, nil)
	})
}

// PaymentTerm says when an invoice or bill falls due.
type PaymentTerm struct {
	ID        uuid.UUID `json:"id"`
	CompanyID uuid.UUID `json:"company_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	DueDays   int       `json:"due_days"`
}

// SavePaymentTerm creates a payment term, or updates the one with the same code.
func (s *Service) SavePaymentTerm(ctx context.Context, t PaymentTerm) (PaymentTerm, error) {
	t.Code, t.Name = strings.ToUpper(strings.TrimSpace(t.Code)), strings.TrimSpace(t.Name)
	if t.Code == "" {
		return t, apperr.Validation("code_required", "the payment term code is required")
	}
	if t.DueDays < 0 {
		return t, apperr.Validation("bad_days", "due days cannot be negative")
	}
	if t.Name == "" {
		t.Name = t.Code
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.payment_terms (id, tenant_id, company_id, code, name, due_days) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = EXCLUDED.name, due_days = EXCLUDED.due_days
			RETURNING id`, ids.New(), id.TenantID, t.CompanyID, t.Code, t.Name, t.DueDays).Scan(&t.ID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.payment_term", t.ID, audit.ActionUpdate, nil, t)
	})
	return t, err
}

// ListPaymentTerms lists the payment terms of a company.
func (s *Service) ListPaymentTerms(ctx context.Context, companyID uuid.UUID) ([]PaymentTerm, error) {
	var out []PaymentTerm
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, company_id, code, name, due_days FROM core.payment_terms WHERE company_id = $1 ORDER BY due_days, code`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t PaymentTerm
			if err := rows.Scan(&t.ID, &t.CompanyID, &t.Code, &t.Name, &t.DueDays); err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// Events published by this module.
const (
	EventPartyCreated = "core.party.created"
	EventPartyUpdated = "core.party.updated"
	EventPartyDeleted = "core.party.deleted"
)

// Permissions checked inside use cases (the HTTP layer checks the route's own permission).
const (
	PermSetCreditLimit = "core.customer.set_credit_limit"
)

// trail writes the audit row and the outbox event of a party change in the business transaction.
func trail(ctx context.Context, tx pgx.Tx, partyID uuid.UUID, action string, before, after any, event string) error {
	if err := audit.Write(ctx, tx, "core.party", partyID, action, before, after); err != nil {
		return err
	}
	return events.Emit(ctx, tx, event, "core.party", partyID, map[string]any{"party_id": partyID})
}
