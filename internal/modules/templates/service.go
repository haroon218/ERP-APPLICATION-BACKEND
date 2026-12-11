package templates

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Permissions of this module. Printing a document needs that document's own print permission
// (PrintPermissions).
const (
	PermTemplateView   = "core.template.view"
	PermTemplateCreate = "core.template.create"
	PermTemplateEdit   = "core.template.edit"
	PermTemplateDelete = "core.template.delete"
	PermLabelPrint     = "inventory.item.print"
)

var printPerms = map[string][]string{
	DocPOSReceipt:     {"pos.sale.print"},
	DocSalesInvoice:   {"sales.invoice.print", "sales.quick_sale.print"},
	DocQuotation:      {"sales.quotation.print"},
	DocSalesOrder:     {"sales.order.print"},
	DocDeliveryNote:   {"sales.delivery.print"},
	DocCreditNote:     {"sales.return.print"},
	DocPurchaseOrder:  {"purchase.order.print"},
	DocGRN:            {"purchase.grn.print", "purchase.quick_purchase.print"},
	DocPurchaseReturn: {"purchase.return.print"},
	DocVendorBill:     {"purchase.bill.print", "purchase.quick_purchase.print"},
	DocPayment:        {"acct.receipt.print", "acct.payment.print"},
	DocStatement:      {"core.customer.print", "core.vendor.print", "core.party.print"},
	DocPayslip:        {"payroll.payslip.print"},
	DocLabel:          {PermLabelPrint},
	DocPickList:       {"wms.wave.print", "wms.task.print"},
	DocPackingSlip:    {"wms.package.print", "wms.package.view", "sales.delivery.print"},
	DocXReport:        {"pos.shift.print", "pos.shift.view"},
	DocZReport:        {"pos.shift.print", "pos.shift.view"},
	DocKOT:            {"pos.kot.print", "pos.sale.print"},
}

// PrintPermissions returns the permissions that allow printing a document type; holding any one
// of them is enough.
func PrintPermissions(docType string) []string { return append([]string(nil), printPerms[docType]...) }

// PrintTemplate is a stored template.
type PrintTemplate struct {
	ID        uuid.UUID  `json:"id"`
	CompanyID uuid.UUID  `json:"company_id"`
	BranchID  *uuid.UUID `json:"branch_id"`
	DocType   string     `json:"doc_type"`
	Name      string     `json:"name"`
	Paper     string     `json:"paper"`
	HTML      string     `json:"html"`
	CSS       string     `json:"css"`
	IsDefault bool       `json:"is_default"`
	Locale    string     `json:"locale"`
	RTL       bool       `json:"rtl"`
	Version   int        `json:"version"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	CreatedBy *uuid.UUID `json:"created_by"`
	UpdatedBy *uuid.UUID `json:"updated_by"`
}

const templateCols = `id, company_id, branch_id, doc_type, name, paper, html, css, is_default, locale, rtl, version, created_at, updated_at, created_by, updated_by`

func scanTemplate(row pgx.Row) (PrintTemplate, error) {
	var t PrintTemplate
	err := row.Scan(&t.ID, &t.CompanyID, &t.BranchID, &t.DocType, &t.Name, &t.Paper, &t.HTML, &t.CSS, &t.IsDefault,
		&t.Locale, &t.RTL, &t.Version, &t.CreatedAt, &t.UpdatedAt, &t.CreatedBy, &t.UpdatedBy)
	return t, err
}

func getTemplate(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (PrintTemplate, error) {
	t, err := scanTemplate(tx.QueryRow(ctx, `SELECT `+templateCols+` FROM core.print_templates WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`, id, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, apperr.NotFound("The print template")
	}
	return t, err
}

// summary is what the audit log keeps of a template (the content itself is in the version table).
func (t PrintTemplate) summary() map[string]any {
	return map[string]any{"doc_type": t.DocType, "name": t.Name, "paper": t.Paper, "branch_id": t.BranchID, "is_default": t.IsDefault,
		"locale": t.Locale, "rtl": t.RTL, "version": t.Version, "html_bytes": len(t.HTML), "css_bytes": len(t.CSS)}
}

// Service stores templates and renders documents.
type Service struct {
	Pool *pgxpool.Pool
}

func companyOf(ctx context.Context) (tenancy.Identity, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return id, tenancy.ErrNoIdentity
	}
	if id.CompanyID == uuid.Nil {
		return id, apperr.Validation("company_required", "Send the active company in the X-Company-Id header.")
	}
	return id, nil
}

// ---- validation ----

var (
	localeRe      = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})?$`)
	partialNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// asValidation turns template syntax and render errors into 422 responses that point at the line.
func asValidation(err error, field string) error {
	var pe *ParseError
	if errors.As(err, &pe) {
		e := apperr.Validation("template_syntax", "Line %d, column %d: %s", pe.Line, pe.Col, pe.Msg)
		e.Fields = map[string]string{field: fmt.Sprintf("%d:%d %s", pe.Line, pe.Col, pe.Msg)}
		return e
	}
	var re *RenderError
	if errors.As(err, &re) {
		e := apperr.Validation("template_render", "Line %d, column %d in %s: %s", re.Line, re.Col, re.Name, re.Msg)
		e.Fields = map[string]string{field: fmt.Sprintf("%d:%d %s", re.Line, re.Col, re.Msg)}
		return e
	}
	return err
}

func checkFields(t *PrintTemplate) error {
	t.Name = strings.TrimSpace(t.Name)
	t.Locale = strings.TrimSpace(t.Locale)
	if t.Locale == "" {
		t.Locale = "en"
	}
	fields := map[string]string{}
	if !ValidDocType(t.DocType) {
		fields["doc_type"] = "unknown document type"
	}
	if !ValidPaper(t.Paper) {
		fields["paper"] = "must be thermal58, thermal80, a4, letter or label"
	}
	if t.Name == "" || len([]rune(t.Name)) > 120 {
		fields["name"] = "required, at most 120 characters"
	}
	if t.DocType == DocPartial {
		if !partialNameRe.MatchString(t.Name) {
			fields["name"] = "a partial's name is what {{> name}} uses: lower-case letters, digits, - and _"
		}
		if t.IsDefault {
			fields["is_default"] = "a partial cannot be a default template"
		}
	}
	if !localeRe.MatchString(t.Locale) {
		fields["locale"] = "a language code such as en, ur or ar-SA"
	}
	if len(t.HTML) > MaxTemplateBytes {
		fields["html"] = fmt.Sprintf("at most %d bytes", MaxTemplateBytes)
	} else if strings.TrimSpace(t.HTML) == "" {
		fields["html"] = "required"
	} else if bad := UnsafeHTML(t.HTML); bad != "" {
		fields["html"] = fmt.Sprintf("%q is not allowed in a print template", bad)
	}
	if len(t.CSS) > 256<<10 {
		fields["css"] = "at most 262144 bytes"
	} else if bad := UnsafeCSS(t.CSS); bad != "" {
		fields["css"] = fmt.Sprintf("%q is not allowed in a style sheet", bad)
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_template", "The template has %d problem(s).", len(fields))
		e.Fields = fields
		return e
	}
	return nil
}

// validate checks a template the way it will be used: it must parse and render the sample data of
// its document type with the company's partials (where this template, when it is a partial,
// replaces the stored one of the same name).
func validate(ctx context.Context, tx pgx.Tx, t PrintTemplate) error {
	if err := checkFields(&t); err != nil {
		return err
	}
	tpl, err := Parse(t.Name, t.HTML)
	if err != nil {
		return asValidation(err, "html")
	}
	stored := companyPartials(ctx, tx, t.CompanyID, t.BranchID, t.Paper)
	partials := stored
	docType := t.DocType
	if t.DocType == DocPartial {
		partials = func(name string) (*Template, bool) {
			if name == t.Name {
				return tpl, true
			}
			return stored(name)
		}
		docType = DocSalesInvoice
	}
	data, _ := SampleData(docType, t.Locale)
	src := Source{DocType: docType, Paper: t.Paper, Locale: t.Locale, RTL: t.RTL, Name: t.Name, CSS: t.CSS, BaseCSS: baseCSSFor(t.Paper), Partials: partials}
	if _, err := renderParsed(src, tpl, data); err != nil {
		return asValidation(err, "html")
	}
	return nil
}

func mapDBError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return apperr.Conflict("duplicate", "A template with this name already exists for this document type, paper and branch.")
		case "23503":
			return apperr.Validation("bad_reference", "The branch does not exist.")
		case "23514":
			return apperr.Validation("check_failed", "The template breaks a data rule (%s).", pg.ConstraintName)
		}
	}
	return err
}

// clearDefault removes the default flag from the other templates of the same scope, so the new
// default can take it.
func clearDefault(ctx context.Context, tx pgx.Tx, t PrintTemplate, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE core.print_templates
		SET is_default = false, version = version + 1, updated_at = now(), updated_by = $6
		WHERE company_id = $1 AND branch_id IS NOT DISTINCT FROM $2::uuid AND doc_type = $3 AND paper = $4
		  AND is_default AND deleted_at IS NULL AND id <> $5`,
		t.CompanyID, t.BranchID, t.DocType, t.Paper, t.ID, nullUUID(userID))
	return err
}

func saveVersion(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, t PrintTemplate, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO core.print_template_versions (id, tenant_id, company_id, template_id, version, name, html, css, locale, rtl, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		ids.New(), tenantID, t.CompanyID, t.ID, t.Version, t.Name, t.HTML, t.CSS, t.Locale, t.RTL, nullUUID(userID))
	return err
}

// ---- CRUD ----

// TemplateInput creates a template.
type TemplateInput struct {
	BranchID  *uuid.UUID `json:"branch_id"`
	DocType   string     `json:"doc_type"`
	Name      string     `json:"name"`
	Paper     string     `json:"paper"`
	HTML      string     `json:"html"`
	CSS       string     `json:"css"`
	IsDefault bool       `json:"is_default"`
	Locale    string     `json:"locale"`
	RTL       *bool      `json:"rtl"` // nil follows the locale
}

// Create stores a new template after it parses and renders the sample data.
func (s *Service) Create(ctx context.Context, in TemplateInput) (PrintTemplate, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return PrintTemplate{}, err
	}
	t := PrintTemplate{
		ID: ids.New(), CompanyID: who.CompanyID, BranchID: in.BranchID, DocType: in.DocType, Name: in.Name, Paper: in.Paper,
		HTML: in.HTML, CSS: in.CSS, IsDefault: in.IsDefault, Locale: in.Locale, Version: 1,
	}
	if t.Paper == "" && t.DocType != DocPartial {
		t.Paper = DefaultPaper(t.DocType)
	}
	if t.Paper == "" {
		t.Paper = PaperA4
	}
	if t.BranchID != nil && *t.BranchID == uuid.Nil {
		t.BranchID = nil
	}
	if err := checkFields(&t); err != nil {
		return PrintTemplate{}, err
	}
	t.RTL = IsRTL(t.Locale)
	if in.RTL != nil {
		t.RTL = *in.RTL
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkBranch(ctx, tx, t.CompanyID, t.BranchID); err != nil {
			return err
		}
		if err := validate(ctx, tx, t); err != nil {
			return err
		}
		if t.IsDefault {
			if err := clearDefault(ctx, tx, t, who.UserID); err != nil {
				return err
			}
		}
		row := tx.QueryRow(ctx, `
			INSERT INTO core.print_templates (id, tenant_id, company_id, branch_id, doc_type, name, paper, html, css, is_default, locale, rtl, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13)
			RETURNING `+templateCols,
			t.ID, who.TenantID, t.CompanyID, t.BranchID, t.DocType, t.Name, t.Paper, t.HTML, t.CSS, t.IsDefault, t.Locale, t.RTL, nullUUID(who.UserID))
		out, err := scanTemplate(row)
		if err != nil {
			return mapDBError(err)
		}
		t = out
		if err := saveVersion(ctx, tx, who.TenantID, t, who.UserID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.print_template", t.ID, audit.ActionCreate, nil, t.summary())
	})
	return t, err
}

func checkBranch(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, branchID *uuid.UUID) error {
	if branchID == nil {
		return nil
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.branches WHERE id = $1 AND company_id = $2)`, *branchID, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		e := apperr.Validation("bad_branch", "The branch does not belong to the active company.")
		e.Fields = map[string]string{"branch_id": "not a branch of this company"}
		return e
	}
	return nil
}

// Get returns one template of the active company.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (PrintTemplate, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return PrintTemplate{}, err
	}
	var t PrintTemplate
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		t, err = getTemplate(ctx, tx, who.CompanyID, id)
		return err
	})
	return t, err
}

// TemplateSummary is a list row (without the content).
type TemplateSummary struct {
	ID        uuid.UUID  `json:"id"`
	BranchID  *uuid.UUID `json:"branch_id"`
	DocType   string     `json:"doc_type"`
	Name      string     `json:"name"`
	Paper     string     `json:"paper"`
	IsDefault bool       `json:"is_default"`
	Locale    string     `json:"locale"`
	RTL       bool       `json:"rtl"`
	Version   int        `json:"version"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// ListFilter narrows List. After is the last id of the previous page.
type ListFilter struct {
	DocType  string
	Paper    string
	BranchID uuid.UUID
	After    uuid.UUID
	Limit    int
}

// List returns the active company's templates in id order (keyset pagination). The second result
// is the cursor of the next page, Nil on the last page.
func (s *Service) List(ctx context.Context, f ListFilter) ([]TemplateSummary, uuid.UUID, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return nil, uuid.Nil, err
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 100
	}
	out := []TemplateSummary{}
	next := uuid.Nil
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, branch_id, doc_type, name, paper, is_default, locale, rtl, version, updated_at
			FROM core.print_templates
			WHERE company_id = $1 AND deleted_at IS NULL
			  AND ($2 = '' OR doc_type = $2) AND ($3 = '' OR paper = $3)
			  AND ($4::uuid IS NULL OR branch_id = $4) AND ($5::uuid IS NULL OR id > $5)
			ORDER BY id
			LIMIT $6`, who.CompanyID, f.DocType, f.Paper, nullUUID(f.BranchID), nullUUID(f.After), f.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r TemplateSummary
			if err := rows.Scan(&r.ID, &r.BranchID, &r.DocType, &r.Name, &r.Paper, &r.IsDefault, &r.Locale, &r.RTL, &r.Version, &r.UpdatedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if len(out) > f.Limit {
		out = out[:f.Limit]
		next = out[len(out)-1].ID
	}
	return out, next, err
}

// TemplatePatch changes a template. Version must be the version that was read (optimistic lock).
type TemplatePatch struct {
	Version   int     `json:"version"`
	Name      *string `json:"name"`
	Paper     *string `json:"paper"`
	HTML      *string `json:"html"`
	CSS       *string `json:"css"`
	IsDefault *bool   `json:"is_default"`
	Locale    *string `json:"locale"`
	RTL       *bool   `json:"rtl"`
}

// Update saves a change. The new content must parse and render the sample data; every save adds a
// row to the template's version history.
func (s *Service) Update(ctx context.Context, id uuid.UUID, p TemplatePatch) (PrintTemplate, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return PrintTemplate{}, err
	}
	var out PrintTemplate
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		before, err := scanTemplate(tx.QueryRow(ctx, `SELECT `+templateCols+` FROM core.print_templates WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, id, who.CompanyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The print template")
		}
		if err != nil {
			return err
		}
		if p.Version != before.Version {
			return apperr.Conflict("version_conflict", "The template was changed by someone else (version %d, you sent %d). Reload it and try again.", before.Version, p.Version)
		}
		t := before
		if p.Name != nil {
			t.Name = *p.Name
		}
		if p.Paper != nil {
			t.Paper = *p.Paper
		}
		if p.HTML != nil {
			t.HTML = *p.HTML
		}
		if p.CSS != nil {
			t.CSS = *p.CSS
		}
		if p.IsDefault != nil {
			t.IsDefault = *p.IsDefault
		}
		if p.Locale != nil {
			t.Locale = *p.Locale
			if p.RTL == nil {
				t.RTL = IsRTL(strings.TrimSpace(t.Locale))
			}
		}
		if p.RTL != nil {
			t.RTL = *p.RTL
		}
		if err := checkFields(&t); err != nil {
			return err
		}
		if t.DocType == DocPartial && t.Name != before.Name {
			if err := partialInUse(ctx, tx, before); err != nil {
				return err
			}
		}
		if err := validate(ctx, tx, t); err != nil {
			return err
		}
		if t.IsDefault {
			if err := clearDefault(ctx, tx, t, who.UserID); err != nil {
				return err
			}
		}
		row := tx.QueryRow(ctx, `
			UPDATE core.print_templates
			SET name = $3, paper = $4, html = $5, css = $6, is_default = $7, locale = $8, rtl = $9,
			    version = version + 1, updated_at = now(), updated_by = $10
			WHERE id = $1 AND version = $2 AND deleted_at IS NULL
			RETURNING `+templateCols,
			id, p.Version, t.Name, t.Paper, t.HTML, t.CSS, t.IsDefault, t.Locale, t.RTL, nullUUID(who.UserID))
		out, err = scanTemplate(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Conflict("version_conflict", "The template was changed by someone else. Reload it and try again.")
		}
		if err != nil {
			return mapDBError(err)
		}
		if err := saveVersion(ctx, tx, who.TenantID, out, who.UserID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.print_template", id, audit.ActionUpdate, before.summary(), out.summary())
	})
	return out, err
}

// partialInUse refuses to remove or rename a partial that another template includes.
func partialInUse(ctx context.Context, tx pgx.Tx, p PrintTemplate) error {
	if p.DocType != DocPartial {
		return nil
	}
	if _, builtin := builtinPartialFiles[p.Name]; builtin {
		return nil // the built-in partial of the same name takes over
	}
	var users []string
	rows, err := tx.Query(ctx, `
		SELECT name FROM core.print_templates
		WHERE company_id = $1 AND deleted_at IS NULL AND id <> $2 AND html ~ $3
		ORDER BY name LIMIT 5`, p.CompanyID, p.ID, `\{\{>\s*["']?`+regexp.QuoteMeta(p.Name)+`["']?\s*\}\}`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return err
		}
		users = append(users, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(users) > 0 {
		return apperr.Conflict("in_use", "The partial %q is used by: %s.", p.Name, strings.Join(users, ", "))
	}
	return nil
}

// Delete removes a template (soft delete). Version must be the version that was read.
func (s *Service) Delete(ctx context.Context, id uuid.UUID, version int) error {
	who, err := companyOf(ctx)
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		t, err := getTemplate(ctx, tx, who.CompanyID, id)
		if err != nil {
			return err
		}
		if t.Version != version {
			return apperr.Conflict("version_conflict", "The template was changed by someone else (version %d, you sent %d). Reload it and try again.", t.Version, version)
		}
		if err := partialInUse(ctx, tx, t); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE core.print_templates
			SET deleted_at = now(), is_default = false, version = version + 1, updated_at = now(), updated_by = $3
			WHERE id = $1 AND version = $2 AND deleted_at IS NULL`, id, version, nullUUID(who.UserID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("version_conflict", "The template was changed by someone else. Reload it and try again.")
		}
		return audit.Write(ctx, tx, "core.print_template", id, audit.ActionDelete, t.summary(), nil)
	})
}

// TemplateVersion is one saved state of a template.
type TemplateVersion struct {
	Version   int        `json:"version"`
	Name      string     `json:"name"`
	HTML      string     `json:"html"`
	CSS       string     `json:"css"`
	Locale    string     `json:"locale"`
	RTL       bool       `json:"rtl"`
	CreatedAt time.Time  `json:"created_at"`
	CreatedBy *uuid.UUID `json:"created_by"`
}

// Versions returns a template's saved versions, newest first (at most 100).
func (s *Service) Versions(ctx context.Context, id uuid.UUID) ([]TemplateVersion, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return nil, err
	}
	out := []TemplateVersion{}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := getTemplate(ctx, tx, who.CompanyID, id); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT version, name, html, css, locale, rtl, created_at, created_by
			FROM core.print_template_versions
			WHERE template_id = $1 AND company_id = $2
			ORDER BY version DESC LIMIT 100`, id, who.CompanyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v TemplateVersion
			if err := rows.Scan(&v.Version, &v.Name, &v.HTML, &v.CSS, &v.Locale, &v.RTL, &v.CreatedAt, &v.CreatedBy); err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

// Restore saves an earlier version's content as a new version. version is the current version
// (optimistic lock); from is the version to bring back.
func (s *Service) Restore(ctx context.Context, id uuid.UUID, version, from int) (PrintTemplate, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return PrintTemplate{}, err
	}
	var v TemplateVersion
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT name, html, css, locale, rtl FROM core.print_template_versions
			WHERE template_id = $1 AND company_id = $2 AND version = $3`, id, who.CompanyID, from).
			Scan(&v.Name, &v.HTML, &v.CSS, &v.Locale, &v.RTL)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("That version of the template")
		}
		return err
	})
	if err != nil {
		return PrintTemplate{}, err
	}
	return s.Update(ctx, id, TemplatePatch{Version: version, Name: &v.Name, HTML: &v.HTML, CSS: &v.CSS, Locale: &v.Locale, RTL: &v.RTL})
}

// ---- preview and printing ----

// PreviewInput renders a template that may not be saved yet. With TemplateID the stored template
// is used and HTML/CSS (when given) replace its content. Without it DocType and HTML are required.
// Data comes from SourceID through the document type's loader, else from the sample data.
type PreviewInput struct {
	TemplateID uuid.UUID  `json:"template_id"`
	DocType    string     `json:"doc_type"`
	Paper      string     `json:"paper"`
	BranchID   *uuid.UUID `json:"branch_id"`
	Name       string     `json:"name"`
	HTML       *string    `json:"html"`
	CSS        *string    `json:"css"`
	Locale     string     `json:"locale"`
	RTL        *bool      `json:"rtl"`
	SourceID   uuid.UUID  `json:"source_id"`
	// Params are passed to the loader with SourceID (a statement's from, to and side).
	Params map[string]string `json:"params"`
}

// Preview renders a template against sample data (or a real document) without saving anything.
func (s *Service) Preview(ctx context.Context, in PreviewInput) (string, error) {
	who, err := companyOf(ctx)
	if err != nil {
		return "", err
	}
	ctx = WithParams(ctx, in.Params)
	var out string
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		t := PrintTemplate{CompanyID: who.CompanyID, BranchID: in.BranchID, DocType: in.DocType, Paper: in.Paper, Name: in.Name, Locale: in.Locale}
		if in.TemplateID != uuid.Nil {
			st, err := getTemplate(ctx, tx, who.CompanyID, in.TemplateID)
			if err != nil {
				return err
			}
			t = st
			if in.Locale != "" {
				t.Locale = in.Locale
			}
		} else if in.RTL == nil {
			t.RTL = IsRTL(in.Locale)
		}
		if in.HTML != nil {
			t.HTML = *in.HTML
		}
		if in.CSS != nil {
			t.CSS = *in.CSS
		}
		if in.RTL != nil {
			t.RTL = *in.RTL
		}
		if t.Paper == "" {
			t.Paper = DefaultPaper(t.DocType)
		}
		if t.Name == "" {
			t.Name = "preview"
		}
		if err := checkFields(&t); err != nil {
			return err
		}
		tpl, err := Parse(t.Name, t.HTML)
		if err != nil {
			return asValidation(err, "html")
		}
		docType := t.DocType
		stored := companyPartials(ctx, tx, t.CompanyID, t.BranchID, t.Paper)
		partials := stored
		if docType == DocPartial {
			docType = DocSalesInvoice
			partials = func(name string) (*Template, bool) {
				if name == t.Name {
					return tpl, true
				}
				return stored(name)
			}
		}
		var data any
		if in.SourceID != uuid.Nil {
			if err := checkPrint(ctx, docType); err != nil { // real data needs the right to print it
				return err
			}
			load, ok := LoaderFor(docType)
			if !ok {
				return apperr.Validation("no_loader", "Previewing a real %s is not available yet; the sample data is used without source_id.", docType)
			}
			if data, err = load(ctx, tx, in.SourceID); err != nil {
				return err
			}
		} else {
			data, _ = SampleData(docType, t.Locale)
		}
		out, err = renderParsed(Source{DocType: docType, Paper: t.Paper, Locale: t.Locale, RTL: t.RTL, Name: t.Name, CSS: t.CSS,
			BaseCSS: baseCSSFor(t.Paper), Partials: partials}, tpl, data)
		return asValidation(err, "html")
	})
	return out, err
}

// Loader reads the print data of one document. Modules register one per document type with
// RegisterLoader, so POST /print can print by id. The result is a data contract (Document,
// Payment, …) or a map in the same shape. A document the caller cannot see (another tenant's or
// another company's) is apperr.NotFound. Request parameters beyond the id (a statement's period)
// are in Params(ctx).
type Loader func(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error)

type paramsKey struct{}

// WithParams attaches print parameters (such as a statement's "from", "to" and "side") for the
// loader to read with Params.
func WithParams(ctx context.Context, p map[string]string) context.Context {
	if len(p) == 0 {
		return ctx
	}
	return context.WithValue(ctx, paramsKey{}, p)
}

// Params returns the print parameters of the request; empty when there are none.
func Params(ctx context.Context) map[string]string {
	p, _ := ctx.Value(paramsKey{}).(map[string]string)
	if p == nil {
		return map[string]string{}
	}
	return p
}

var loaders sync.Map // doc type → Loader

// RegisterLoader makes documents of docType printable by id. Call it once at start-up.
func RegisterLoader(docType string, fn Loader) { loaders.Store(docType, fn) }

// LoaderFor returns the loader of a document type.
func LoaderFor(docType string) (Loader, bool) {
	v, ok := loaders.Load(docType)
	if !ok {
		return nil, false
	}
	return v.(Loader), true
}

// CompanyHeader reads the company and branch identity every contract starts with. Address, phone,
// e-mail, website, logo_url, print_footer and print_terms come from the company's settings.
func CompanyHeader(ctx context.Context, tx pgx.Tx, companyID, branchID uuid.UUID) (Header, error) {
	var h Header
	var color, legal, tax *string
	who, _ := tenancy.From(ctx)
	err := tx.QueryRow(ctx, `
		SELECT name, legal_name, tax_id, base_currency, brand_color,
		       coalesce(settings->>'address', ''), coalesce(settings->>'phone', ''), coalesce(settings->>'email', ''),
		       coalesce(settings->>'website', ''), coalesce(settings->>'logo_url', ''),
		       coalesce(settings->>'print_footer', ''), coalesce(settings->>'print_terms', ''), coalesce(settings->>'locale', ''),
		       coalesce((SELECT full_name FROM core.users WHERE id = $2), '')
		FROM core.companies WHERE id = $1`, companyID, who.UserID).
		Scan(&h.Company.Name, &legal, &tax, &h.Company.Currency, &color, &h.Company.Address, &h.Company.Phone, &h.Company.Email,
			&h.Company.Website, &h.Company.LogoURL, &h.Company.Footer, &h.Company.Terms, &h.Locale, &h.PrintedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, apperr.NotFound("The company")
	}
	if err != nil {
		return h, err
	}
	h.Company.Currency = strings.TrimSpace(h.Company.Currency)
	if legal != nil {
		h.Company.LegalName = *legal
	}
	if tax != nil {
		h.Company.TaxID = *tax
	}
	if color != nil {
		h.Company.Color = *color
	}
	if branchID != uuid.Nil {
		h.Branch.ID = branchID.String()
		err := tx.QueryRow(ctx, `
			SELECT name, coalesce(address->>'text', concat_ws(', ', nullif(address->>'line1', ''), nullif(address->>'line2', ''), nullif(address->>'city', ''))), coalesce(phone, '')
			FROM core.branches WHERE id = $1 AND company_id = $2`, branchID, companyID).Scan(&h.Branch.Name, &h.Branch.Address, &h.Branch.Phone)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return h, err
		}
	}
	h.PrintedAt = time.Now().UTC()
	return h, nil
}
