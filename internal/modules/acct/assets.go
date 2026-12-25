package acct

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Fixed assets (module fixed_assets): things a company keeps and uses for years. An asset is saved as
// a draft or posted (Dr the asset account / Cr the money account, the vendor or opening balance
// equity), loses value in the monthly depreciation run (assets_run.go) and is sold or scrapped in the
// end. The register report (assets_register.go) agrees with the ledger accounts.

// Journal source types.
const (
	SourceAsset         = "acct.fixed_asset"
	SourceAssetDisposal = "acct.asset_disposal"
	SourceDepreciation  = "acct.depreciation_run"
)

// How an asset came into the books.
const (
	AcquiredPaid    = "paid"    // paid from a cash or bank account
	AcquiredCredit  = "credit"  // bought on credit: the vendor's payable
	AcquiredOpening = "opening" // owned before this company used the system
)

// AssetCategory groups assets that lose value the same way.
type AssetCategory struct {
	ID                   uuid.UUID   `json:"id"`
	Name                 string      `json:"name"`
	Method               string      `json:"method"`      // none, straight_line, reducing_balance
	LifeMonths           int         `json:"life_months"` // straight line
	YearlyRate           dec.Decimal `json:"yearly_rate"` // reducing balance, percent
	AssetAccountID       *uuid.UUID  `json:"asset_account_id"`
	AccumulatedAccountID *uuid.UUID  `json:"accumulated_account_id"`
	ExpenseAccountID     *uuid.UUID  `json:"expense_account_id"`
	IsActive             bool        `json:"is_active"`
	Assets               int         `json:"assets"` // assets in the register, drafts included
	Version              int         `json:"version"`
}

// AssetCategoryInput creates or changes a category. An empty account means the posting account of the
// company (fixed_assets, accum_depreciation, depreciation_expense). A change is for assets added later.
type AssetCategoryInput struct {
	CompanyID            uuid.UUID   `json:"-"`
	Name                 string      `json:"name"`
	Method               string      `json:"method"`
	LifeMonths           int         `json:"life_months"`
	YearlyRate           dec.Decimal `json:"yearly_rate"`
	AssetAccountID       uuid.UUID   `json:"asset_account_id"`
	AccumulatedAccountID uuid.UUID   `json:"accumulated_account_id"`
	ExpenseAccountID     uuid.UUID   `json:"expense_account_id"`
	IsActive             *bool       `json:"is_active"`
	Version              int         `json:"version"`
}

var starterAssetCategories = []AssetCategoryInput{
	{Name: "Land", Method: MethodNone},
	{Name: "Buildings", Method: MethodStraight, LifeMonths: 240},
	{Name: "Plant and machinery", Method: MethodReducing, YearlyRate: dec.I(15)},
	{Name: "Vehicles", Method: MethodReducing, YearlyRate: dec.I(20)},
	{Name: "Furniture and fixtures", Method: MethodStraight, LifeMonths: 120},
	{Name: "Computers", Method: MethodStraight, LifeMonths: 36},
}

// SeedAssetCategories is the module hook of fixed_assets: a company that has no categories gets the
// starter ones. Other modules are ignored, and a company with a category of its own is left alone.
func SeedAssetCategories(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, module string) error {
	if module != "fixed_assets" {
		return nil
	}
	if err := lockAssets(ctx, tx, companyID); err != nil {
		return err
	}
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.asset_categories WHERE company_id = $1)`, companyID).Scan(&has); err != nil || has {
		return err
	}
	for _, c := range starterAssetCategories {
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.asset_categories (id, tenant_id, company_id, name, method, life_months, yearly_rate) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), tenantID, companyID, c.Name, c.Method, c.LifeMonths, c.YearlyRate); err != nil {
			return err
		}
	}
	return nil
}

// lockAssets lets one change of the company's assets run at a time (a run, a disposal, an undo).
func lockAssets(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.assets:' || $1::text, 0))`, companyID)
	return err
}

const assetCategorySQL = `
	SELECT c.id, c.name, c.method, c.life_months, c.yearly_rate, c.asset_account_id, c.accumulated_account_id, c.expense_account_id, c.is_active,
	       (SELECT count(*) FROM acct.fixed_assets a WHERE a.category_id = c.id AND a.status <> 'cancelled'), c.version
	FROM acct.asset_categories c`

func scanAssetCategory(r pgx.Row) (AssetCategory, error) {
	var c AssetCategory
	err := r.Scan(&c.ID, &c.Name, &c.Method, &c.LifeMonths, &c.YearlyRate, &c.AssetAccountID, &c.AccumulatedAccountID, &c.ExpenseAccountID, &c.IsActive, &c.Assets, &c.Version)
	return c, err
}

// ListAssetCategories returns the categories by name. A company that had the module on before it had
// starter categories (or that has no module switches at all) gets them here, once.
func (s *Service) ListAssetCategories(ctx context.Context, companyID uuid.UUID) ([]AssetCategory, error) {
	out := []AssetCategory{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		read := func() error {
			rows, err := tx.Query(ctx, assetCategorySQL+` WHERE c.company_id = $1 ORDER BY lower(c.name)`, companyID)
			if err != nil {
				return err
			}
			out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (AssetCategory, error) { return scanAssetCategory(r) })
			return err
		}
		if err := read(); err != nil || len(out) > 0 {
			return err
		}
		id, _ := tenancy.From(ctx)
		if err := SeedAssetCategories(ctx, tx, id.TenantID, companyID, "fixed_assets"); err != nil {
			return err
		}
		return read()
	})
	return out, err
}

func getAssetCategory(ctx context.Context, tx pgx.Tx, companyID, categoryID uuid.UUID) (AssetCategory, error) {
	c, err := scanAssetCategory(tx.QueryRow(ctx, assetCategorySQL+` WHERE c.id = $1 AND c.company_id = $2`, categoryID, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, apperr.NotFound("The asset category")
	}
	return c, err
}

// checkMethod validates a depreciation method and clears the figure it does not use.
func checkMethod(method string, life *int, rate *dec.Decimal) error {
	switch method {
	case MethodNone:
		*life, *rate = 0, dec.Zero
	case MethodStraight:
		*rate = dec.Zero
		if *life < 1 || *life > 1200 {
			return fieldError("bad_life", "life_months", "Give the life in months, from 1 to 1200.")
		}
	case MethodReducing:
		*life = 0
		if *rate = rate.Round(4); !rate.IsPositive() || rate.GreaterThan(dec.I(100)) {
			return fieldError("bad_rate", "yearly_rate", "Give the yearly rate, above 0 and up to 100 percent.")
		}
	default:
		return fieldError("bad_method", "method", "The method is none, straight_line or reducing_balance.")
	}
	return nil
}

func fieldError(code, field, detail string) error {
	e := apperr.Validation(code, "%s", detail)
	e.Fields = map[string]string{field: detail}
	return e
}

// checkAssetAccount makes sure an account of a category can be posted to and has the right type.
func checkAssetAccount(ctx context.Context, tx pgx.Tx, companyID, accountID uuid.UUID, typ, field string) error {
	if accountID == uuid.Nil {
		return nil
	}
	a, err := getAccount(ctx, tx, companyID, accountID)
	if err != nil {
		return err
	}
	if a.Type != typ || a.IsGroup || !a.IsActive || a.IsControl || a.Subtype == "cash" || a.Subtype == "bank" || a.Subtype == "inventory" {
		return fieldError("bad_account", field, "Account "+a.Code+" cannot be used here; choose an active "+typ+" account.")
	}
	return nil
}

// SaveAssetCategory creates a category (categoryID uuid.Nil) or changes one. Assets already in the
// register keep the method and the accounts they have.
func (s *Service) SaveAssetCategory(ctx context.Context, categoryID uuid.UUID, in AssetCategoryInput) (AssetCategory, error) {
	var out AssetCategory
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return out, fieldError("name_required", "name", "Give the category a name.")
	}
	if err := checkMethod(in.Method, &in.LifeMonths, &in.YearlyRate); err != nil {
		return out, err
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		for _, a := range []struct {
			id         uuid.UUID
			typ, field string
		}{{in.AssetAccountID, "asset", "asset_account_id"}, {in.AccumulatedAccountID, "asset", "accumulated_account_id"}, {in.ExpenseAccountID, "expense", "expense_account_id"}} {
			if err := checkAssetAccount(ctx, tx, in.CompanyID, a.id, a.typ, a.field); err != nil {
				return err
			}
		}
		if in.AssetAccountID != uuid.Nil && in.AssetAccountID == in.AccumulatedAccountID {
			return fieldError("same_account", "accumulated_account_id", "Depreciation so far needs an account of its own.")
		}
		var before any
		action, active := audit.ActionCreate, in.IsActive == nil || *in.IsActive
		if categoryID == uuid.Nil {
			categoryID = ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO acct.asset_categories (id, tenant_id, company_id, name, method, life_months, yearly_rate, asset_account_id, accumulated_account_id, expense_account_id, is_active, created_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
				categoryID, id.TenantID, in.CompanyID, in.Name, in.Method, in.LifeMonths, in.YearlyRate, nullUUID(in.AssetAccountID), nullUUID(in.AccumulatedAccountID),
				nullUUID(in.ExpenseAccountID), active, nullUUID(id.UserID)); err != nil {
				return assetUnique(err, "A category with this name")
			}
		} else {
			old, err := getAssetCategory(ctx, tx, in.CompanyID, categoryID)
			if err != nil {
				return err
			}
			if in.IsActive == nil {
				active = old.IsActive
			}
			before, action = old, audit.ActionUpdate
			tag, err := tx.Exec(ctx, `
				UPDATE acct.asset_categories SET name = $2, method = $3, life_months = $4, yearly_rate = $5, asset_account_id = $6, accumulated_account_id = $7,
				       expense_account_id = $8, is_active = $9, updated_at = now(), version = version + 1
				WHERE id = $1 AND ($10 = 0 OR version = $10)`,
				categoryID, in.Name, in.Method, in.LifeMonths, in.YearlyRate, nullUUID(in.AssetAccountID), nullUUID(in.AccumulatedAccountID),
				nullUUID(in.ExpenseAccountID), active, in.Version)
			if err != nil {
				return assetUnique(err, "A category with this name")
			}
			if tag.RowsAffected() == 0 {
				return apperr.Conflict("version_conflict", "Someone else changed this category. Reload and try again.")
			}
		}
		var err error
		if out, err = getAssetCategory(ctx, tx, in.CompanyID, categoryID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.asset_category", categoryID, action, before, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAssetCategoryChange, "acct.asset_category", categoryID, map[string]any{"category_id": categoryID, "company_id": in.CompanyID, "name": out.Name})
	})
	return out, err
}

func assetUnique(err error, what string) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return apperr.Conflict("duplicate", "%s already exists.", what)
	}
	return err
}

// AssetInput adds an asset or changes one. After the acquisition is posted only the descriptive fields
// (name, serial, tag, place, custodian, project, notes) can change.
type AssetInput struct {
	CompanyID   uuid.UUID `json:"-"`
	Name        string    `json:"name"`
	CategoryID  uuid.UUID `json:"category_id"`
	SerialNo    string    `json:"serial_no"`
	Tag         string    `json:"tag"`
	BranchID    uuid.UUID `json:"branch_id"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Custodian   string    `json:"custodian"`
	ProjectID   uuid.UUID `json:"project_id"`
	Notes       string    `json:"notes"`

	PurchaseDate  Date        `json:"purchase_date"`
	InServiceDate Date        `json:"in_service_date"` // empty = the purchase date; depreciation starts here
	Cost          dec.Decimal `json:"cost"`
	Salvage       dec.Decimal `json:"salvage"`
	// Method, LifeMonths and YearlyRate default to those of the category.
	Method     string      `json:"method"`
	LifeMonths int         `json:"life_months"`
	YearlyRate dec.Decimal `json:"yearly_rate"`

	Acquisition       string      `json:"acquisition"` // paid, credit, opening
	PaidFromAccountID uuid.UUID   `json:"paid_from_account_id"`
	VendorID          uuid.UUID   `json:"vendor_id"`
	DueDate           Date        `json:"due_date"`     // credit: empty = the purchase date
	OpeningDate       Date        `json:"opening_date"` // opening: the balances are as they stood at the start of this day
	OpeningAccum      dec.Decimal `json:"opening_accumulated"`

	// Draft saves the asset without posting anything (create only).
	Draft   bool `json:"draft"`
	Version int  `json:"version"`
}

// Asset is one row of the asset register.
type Asset struct {
	ID           uuid.UUID `json:"id"`
	Code         string    `json:"code"`
	Name         string    `json:"name"`
	CategoryID   uuid.UUID `json:"category_id"`
	CategoryName string    `json:"category_name"`
	// Status: draft (nothing posted), active, disposed, cancelled (the acquisition was taken back).
	Status        string      `json:"status"`
	SerialNo      string      `json:"serial_no"`
	Tag           string      `json:"tag"`
	BranchID      *uuid.UUID  `json:"branch_id"`
	BranchName    string      `json:"branch_name"`
	WarehouseID   *uuid.UUID  `json:"warehouse_id"`
	WarehouseName string      `json:"warehouse_name"`
	Custodian     string      `json:"custodian"`
	ProjectID     *uuid.UUID  `json:"project_id"`
	ProjectName   string      `json:"project_name"`
	Notes         string      `json:"notes"`
	PurchaseDate  Date        `json:"purchase_date"`
	InServiceDate Date        `json:"in_service_date"`
	Cost          dec.Decimal `json:"cost"`
	Salvage       dec.Decimal `json:"salvage"`
	Method        string      `json:"method"`
	LifeMonths    int         `json:"life_months"`
	YearlyRate    dec.Decimal `json:"yearly_rate"`
	Accumulated   dec.Decimal `json:"accumulated"` // depreciation so far, the opening part included
	BookValue     dec.Decimal `json:"book_value"`  // cost less depreciation; zero once disposed of
	// DepreciatedTo is the last month charged (its first day), empty before the first one.
	DepreciatedTo Date `json:"depreciated_to"`

	Acquisition  string      `json:"acquisition"`
	PaidFromID   *uuid.UUID  `json:"paid_from_account_id"`
	PaidFrom     string      `json:"paid_from"`
	VendorID     *uuid.UUID  `json:"vendor_id"`
	VendorName   string      `json:"vendor_name"`
	DueDate      Date        `json:"due_date"`
	OpeningDate  Date        `json:"opening_date"`
	OpeningAccum dec.Decimal `json:"opening_accumulated"`
	PostedOn     Date        `json:"posted_on"`
	JournalID    *uuid.UUID  `json:"journal_id"`

	DisposalKind      string      `json:"disposal_kind"` // sale or scrap
	DisposedOn        Date        `json:"disposed_on"`
	Proceeds          dec.Decimal `json:"proceeds"`
	Gain              dec.Decimal `json:"gain"` // proceeds less book value; negative is a loss
	DisposalNote      string      `json:"disposal_note"`
	DisposalJournalID *uuid.UUID  `json:"disposal_journal_id"`

	CancelReason      string     `json:"cancel_reason"`
	ReversalJournalID *uuid.UUID `json:"reversal_journal_id"`
	Version           int        `json:"version"`

	// History is what happened to the asset, oldest first (only on a single asset).
	History []AssetEvent `json:"history,omitempty"`

	assetAcc, accumAcc, expenseAcc uuid.UUID
}

// AssetEvent is one line of an asset's history with the journal it posted.
type AssetEvent struct {
	Kind      string      `json:"kind"` // acquired, depreciation, disposed, cancelled
	Date      Date        `json:"date"`
	Month     Date        `json:"month"`  // depreciation: the month charged
	Amount    dec.Decimal `json:"amount"` // cost, depreciation, or the money received
	BookValue dec.Decimal `json:"book_value"`
	JournalID *uuid.UUID  `json:"journal_id"`
	JournalNo string      `json:"journal_no"`
	RunID     *uuid.UUID  `json:"run_id"`
	RunNo     string      `json:"run_no"`
}

const assetSQL = `
	SELECT a.id, a.code, a.name, a.category_id, c.name, a.status, coalesce(a.serial_no, ''), coalesce(a.tag, ''), a.branch_id, coalesce(b.name, ''),
	       a.warehouse_id, coalesce(w.name, ''), coalesce(a.custodian, ''), a.project_id, coalesce(p.name, ''), coalesce(a.notes, ''),
	       a.purchase_date, a.in_service_date, a.cost, a.salvage, a.method, a.life_months, a.yearly_rate, a.opening_accumulated + coalesce(e.amount, 0), e.month,
	       a.acquisition, a.paid_from_account_id, coalesce(m.name, ''), a.vendor_id, coalesce(v.name, ''), a.due_date, a.opening_date, a.opening_accumulated,
	       a.posted_on, a.journal_id, coalesce(a.disposal_kind, ''), a.disposed_on, a.proceeds, a.gain, coalesce(a.disposal_note, ''), a.disposal_journal_id,
	       coalesce(a.cancel_reason, ''), a.reversal_journal_id, a.version,
	       coalesce(a.asset_account_id, '00000000-0000-0000-0000-000000000000'), coalesce(a.accumulated_account_id, '00000000-0000-0000-0000-000000000000'),
	       coalesce(a.expense_account_id, '00000000-0000-0000-0000-000000000000')
	FROM acct.fixed_assets a
	JOIN acct.asset_categories c ON c.id = a.category_id
	LEFT JOIN core.branches b ON b.id = a.branch_id
	LEFT JOIN core.warehouses w ON w.id = a.warehouse_id
	LEFT JOIN projects.projects p ON p.id = a.project_id
	LEFT JOIN acct.accounts m ON m.id = a.paid_from_account_id
	LEFT JOIN core.parties v ON v.id = a.vendor_id
	LEFT JOIN LATERAL (SELECT sum(amount) AS amount, max(month) AS month FROM acct.depreciation_entries e WHERE e.asset_id = a.id AND NOT e.undone) e ON true`

func scanAsset(r pgx.Row) (Asset, error) {
	var a Asset
	var purchase, service time.Time
	var to, due, opening, posted, disposed *time.Time
	err := r.Scan(&a.ID, &a.Code, &a.Name, &a.CategoryID, &a.CategoryName, &a.Status, &a.SerialNo, &a.Tag, &a.BranchID, &a.BranchName,
		&a.WarehouseID, &a.WarehouseName, &a.Custodian, &a.ProjectID, &a.ProjectName, &a.Notes,
		&purchase, &service, &a.Cost, &a.Salvage, &a.Method, &a.LifeMonths, &a.YearlyRate, &a.Accumulated, &to,
		&a.Acquisition, &a.PaidFromID, &a.PaidFrom, &a.VendorID, &a.VendorName, &due, &opening, &a.OpeningAccum,
		&posted, &a.JournalID, &a.DisposalKind, &disposed, &a.Proceeds, &a.Gain, &a.DisposalNote, &a.DisposalJournalID,
		&a.CancelReason, &a.ReversalJournalID, &a.Version, &a.assetAcc, &a.accumAcc, &a.expenseAcc)
	a.PurchaseDate, a.InServiceDate = DateOf(purchase), DateOf(service)
	a.DepreciatedTo, a.DueDate, a.OpeningDate, a.PostedOn, a.DisposedOn = datePtr(to), datePtr(due), datePtr(opening), datePtr(posted), datePtr(disposed)
	if a.Status != "disposed" && a.Status != "cancelled" {
		a.BookValue = a.Cost.Sub(a.Accumulated)
	}
	return a, err
}

func datePtr(t *time.Time) Date {
	if t == nil {
		return Date{}
	}
	return DateOf(*t)
}

func nullDate(d Date) *time.Time {
	if d.IsZero() {
		return nil
	}
	return &d.Time
}

// AssetFilter lists assets, newest first. After is the id of the last asset of the previous page.
type AssetFilter struct {
	CompanyID  uuid.UUID
	Status     string
	CategoryID uuid.UUID
	Q          string // part of the number, name, serial, tag or custodian
	After      uuid.UUID
	Limit      int
}

// ListAssets returns a page of assets (keyset on the id, a UUIDv7: newest first) and the cursor of the
// next page, uuid.Nil on the last one.
func (s *Service) ListAssets(ctx context.Context, f AssetFilter) ([]Asset, uuid.UUID, error) {
	out, next := []Asset{}, uuid.Nil
	switch f.Status {
	case "", "draft", "active", "disposed", "cancelled":
	default:
		return out, next, apperr.Validation("invalid_query", "status must be draft, active, disposed or cancelled")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, assetSQL+`
			WHERE a.company_id = $1 AND ($2 = '' OR a.status = $2) AND ($3::uuid IS NULL OR a.category_id = $3) AND ($4::uuid IS NULL OR a.id < $4)
			  AND ($5 = '' OR concat_ws(' ', a.code, a.name, a.serial_no, a.tag, a.custodian) ILIKE '%' || $5 || '%')
			ORDER BY a.id DESC LIMIT $6`, f.CompanyID, f.Status, nullUUID(f.CategoryID), nullUUID(f.After), strings.TrimSpace(f.Q), f.Limit+1)
		if err != nil {
			return err
		}
		if out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Asset, error) { return scanAsset(r) }); err != nil {
			return err
		}
		if len(out) > f.Limit {
			out = out[:f.Limit]
			next = out[f.Limit-1].ID
		}
		return nil
	})
	return out, next, err
}

// GetAsset returns an asset with its history.
func (s *Service) GetAsset(ctx context.Context, companyID, assetID uuid.UUID) (Asset, error) {
	var out Asset
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = assetDetail(ctx, tx, companyID, assetID)
		return err
	})
	return out, err
}

func getAsset(ctx context.Context, tx pgx.Tx, companyID, assetID uuid.UUID) (Asset, error) {
	a, err := scanAsset(tx.QueryRow(ctx, assetSQL+` WHERE a.id = $1 AND a.company_id = $2`, assetID, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, apperr.NotFound("The asset")
	}
	return a, err
}

func assetDetail(ctx context.Context, tx pgx.Tx, companyID, assetID uuid.UUID) (Asset, error) {
	a, err := getAsset(ctx, tx, companyID, assetID)
	if err != nil || a.JournalID == nil {
		return a, err
	}
	rows, err := tx.Query(ctx, `
		SELECT e.month, e.posted_on, e.amount, e.journal_id, j.doc_no, e.run_id, coalesce(r.doc_no, '')
		FROM acct.depreciation_entries e
		JOIN acct.journals j ON j.id = e.journal_id
		LEFT JOIN acct.depreciation_runs r ON r.id = e.run_id
		WHERE e.asset_id = $1 AND NOT e.undone ORDER BY e.month`, assetID)
	if err != nil {
		return a, err
	}
	charges, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AssetEvent, error) {
		e := AssetEvent{Kind: "depreciation"}
		var month, on time.Time
		err := r.Scan(&month, &on, &e.Amount, &e.JournalID, &e.JournalNo, &e.RunID, &e.RunNo)
		e.Month, e.Date = DateOf(month), DateOf(on)
		return e, err
	})
	if err != nil {
		return a, err
	}
	journalNo := func(id *uuid.UUID) (no string, err error) {
		if id != nil {
			err = tx.QueryRow(ctx, `SELECT doc_no FROM acct.journals WHERE id = $1`, *id).Scan(&no)
		}
		return no, err
	}
	book := a.Cost.Sub(a.OpeningAccum)
	first := AssetEvent{Kind: "acquired", Date: a.PostedOn, Amount: a.Cost, BookValue: book, JournalID: a.JournalID}
	if first.JournalNo, err = journalNo(a.JournalID); err != nil {
		return a, err
	}
	a.History = []AssetEvent{first}
	for _, e := range charges {
		book = book.Sub(e.Amount)
		e.BookValue = book
		a.History = append(a.History, e)
	}
	last := AssetEvent{Kind: "disposed", Date: a.DisposedOn, Amount: a.Proceeds, JournalID: a.DisposalJournalID}
	switch a.Status {
	case "cancelled":
		last = AssetEvent{Kind: "cancelled", Date: a.PostedOn, Amount: a.Cost, JournalID: a.ReversalJournalID}
	case "disposed":
	default:
		return a, nil
	}
	if last.JournalNo, err = journalNo(last.JournalID); err != nil {
		return a, err
	}
	a.History = append(a.History, last)
	return a, nil
}

// ownRef makes sure a reference belongs to the company: a foreign key alone would accept another
// tenant's row, because constraint checks do not go through row-level security.
func ownRef(ctx context.Context, tx pgx.Tx, table string, companyID, id uuid.UUID, what string) error {
	if id == uuid.Nil {
		return nil
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1 AND company_id = $2)`, id, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return apperr.NotFound(what)
	}
	return nil
}

func (in *AssetInput) checkText(ctx context.Context, tx pgx.Tx) error {
	for _, s := range []*string{&in.Name, &in.SerialNo, &in.Tag, &in.Custodian, &in.Notes} {
		*s = strings.TrimSpace(*s)
	}
	if in.Name == "" {
		return fieldError("name_required", "name", "Give the asset a name.")
	}
	if err := ownRef(ctx, tx, "core.branches", in.CompanyID, in.BranchID, "The branch"); err != nil {
		return err
	}
	if err := ownRef(ctx, tx, "core.warehouses", in.CompanyID, in.WarehouseID, "The warehouse"); err != nil {
		return err
	}
	return ownRef(ctx, tx, "projects.projects", in.CompanyID, in.ProjectID, "The project")
}

// checkMoney validates the financial fields and fills the defaults from the category.
func (in *AssetInput) checkMoney(ctx context.Context, tx pgx.Tx) error {
	if in.CategoryID == uuid.Nil {
		return fieldError("category_required", "category_id", "Choose the category.")
	}
	cat, err := getAssetCategory(ctx, tx, in.CompanyID, in.CategoryID)
	if err != nil {
		return err
	}
	if in.Method == "" {
		in.Method = cat.Method
	}
	if in.Method == cat.Method {
		if in.LifeMonths == 0 {
			in.LifeMonths = cat.LifeMonths
		}
		if in.YearlyRate.IsZero() {
			in.YearlyRate = cat.YearlyRate
		}
	}
	if err := checkMethod(in.Method, &in.LifeMonths, &in.YearlyRate); err != nil {
		return err
	}
	in.Cost, in.Salvage, in.OpeningAccum = in.Cost.Round(2), in.Salvage.Round(2), in.OpeningAccum.Round(2)
	if in.PurchaseDate.IsZero() {
		return fieldError("date_required", "purchase_date", "Give the purchase date.")
	}
	if in.InServiceDate.IsZero() {
		in.InServiceDate = in.PurchaseDate
	}
	if in.InServiceDate.Before(in.PurchaseDate.Time) {
		return fieldError("bad_date", "in_service_date", "An asset cannot be in use before it is bought.")
	}
	if !in.Cost.IsPositive() {
		return fieldError("cost_required", "cost", "Give what the asset cost.")
	}
	if in.Salvage.IsNegative() || in.Salvage.GreaterThan(in.Cost) {
		return fieldError("bad_salvage", "salvage", "The value at the end of its life is between zero and the cost.")
	}
	paidFrom, vendor, due, opening, accum := in.PaidFromAccountID, in.VendorID, in.DueDate, in.OpeningDate, in.OpeningAccum
	in.PaidFromAccountID, in.VendorID, in.DueDate, in.OpeningDate, in.OpeningAccum = uuid.Nil, uuid.Nil, Date{}, Date{}, dec.Zero
	switch in.Acquisition {
	case AcquiredPaid:
		if paidFrom == uuid.Nil {
			return fieldError("account_required", "paid_from_account_id", "Choose the cash or bank account it was paid from.")
		}
		in.PaidFromAccountID = paidFrom
		return checkMoneyAccount(ctx, tx, in.CompanyID, paidFrom)
	case AcquiredCredit:
		if vendor == uuid.Nil {
			return fieldError("vendor_required", "vendor_id", "Choose the vendor.")
		}
		in.VendorID, in.DueDate = vendor, due
		if in.DueDate.IsZero() {
			in.DueDate = in.PurchaseDate
		}
		if in.DueDate.Before(in.PurchaseDate.Time) {
			return fieldError("bad_date", "due_date", "The due date cannot be before the purchase.")
		}
		return ownRef(ctx, tx, "core.parties", in.CompanyID, vendor, "The vendor")
	case AcquiredOpening:
		if opening.IsZero() {
			return fieldError("date_required", "opening_date", "Give the date of the opening balance.")
		}
		if opening.Before(in.PurchaseDate.Time) {
			return fieldError("bad_date", "opening_date", "The opening balance cannot be dated before the purchase.")
		}
		if accum.IsNegative() || accum.GreaterThan(in.Cost.Sub(in.Salvage)) {
			return fieldError("bad_opening", "opening_accumulated", "Depreciation so far is between zero and the cost less the value at the end of its life.")
		}
		if in.Method == MethodNone && accum.IsPositive() {
			return fieldError("bad_opening", "opening_accumulated", "This asset does not depreciate.")
		}
		in.OpeningDate, in.OpeningAccum = opening, accum
		return nil
	}
	return fieldError("bad_acquisition", "acquisition", "An asset is paid, bought on credit or an opening balance.")
}

// AddAsset adds an asset to the register and posts what it cost, unless it is saved as a draft.
func (s *Service) AddAsset(ctx context.Context, in AssetInput) (Asset, error) {
	var out Asset
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := lockAssets(ctx, tx, in.CompanyID); err != nil {
			return err
		}
		if err := in.checkText(ctx, tx); err != nil {
			return err
		}
		if err := in.checkMoney(ctx, tx); err != nil {
			return err
		}
		code, err := numbering.Next(ctx, tx, in.CompanyID, SourceAsset, "FA")
		if err != nil {
			return err
		}
		assetID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.fixed_assets (id, tenant_id, company_id, code, name, category_id, serial_no, tag, branch_id, warehouse_id, custodian, project_id, notes,
				purchase_date, in_service_date, cost, salvage, method, life_months, yearly_rate, acquisition, paid_from_account_id, vendor_id, due_date, opening_date,
				opening_accumulated, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27)`,
			assetID, id.TenantID, in.CompanyID, code, in.Name, in.CategoryID, nullStr(in.SerialNo), nullStr(in.Tag), nullUUID(in.BranchID), nullUUID(in.WarehouseID),
			nullStr(in.Custodian), nullUUID(in.ProjectID), nullStr(in.Notes), in.PurchaseDate.Time, in.InServiceDate.Time, in.Cost, in.Salvage, in.Method, in.LifeMonths,
			in.YearlyRate, in.Acquisition, nullUUID(in.PaidFromAccountID), nullUUID(in.VendorID), nullDate(in.DueDate), nullDate(in.OpeningDate), in.OpeningAccum,
			nullUUID(id.UserID)); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SourceAsset, assetID, audit.ActionCreate, nil, map[string]any{"code": code, "name": in.Name, "cost": in.Cost}); err != nil {
			return err
		}
		if !in.Draft {
			if err := postAsset(ctx, tx, in.CompanyID, assetID); err != nil {
				return err
			}
		}
		out, err = assetDetail(ctx, tx, in.CompanyID, assetID)
		return err
	})
	return out, err
}

// PostAsset posts the acquisition of a draft.
func (s *Service) PostAsset(ctx context.Context, companyID, assetID uuid.UUID) (Asset, error) {
	var out Asset
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAssets(ctx, tx, companyID); err != nil {
			return err
		}
		if err := postAsset(ctx, tx, companyID, assetID); err != nil {
			return err
		}
		var err error
		out, err = assetDetail(ctx, tx, companyID, assetID)
		return err
	})
	return out, err
}

func postAsset(ctx context.Context, tx pgx.Tx, companyID, assetID uuid.UUID) error {
	a, err := getAsset(ctx, tx, companyID, assetID)
	if err != nil {
		return err
	}
	if a.Status != "draft" {
		return apperr.Conflict("not_draft", "Asset %s is already posted.", a.Code)
	}
	cat, err := getAssetCategory(ctx, tx, companyID, a.CategoryID)
	if err != nil {
		return err
	}
	acc := func(own *uuid.UUID, role string) (uuid.UUID, error) {
		if own != nil {
			return *own, nil
		}
		return AccountForRole(ctx, tx, companyID, role)
	}
	assetAcc, err := acc(cat.AssetAccountID, RoleFixedAssets)
	if err != nil {
		return err
	}
	accumAcc, err := acc(cat.AccumulatedAccountID, RoleAccumDepreciation)
	if err != nil {
		return err
	}
	expenseAcc, err := acc(cat.ExpenseAccountID, RoleDepreciationExpense)
	if err != nil {
		return err
	}
	memo := a.Code + " " + a.Name
	j := Journal{CompanyID: companyID, Date: a.PurchaseDate.Time, SourceType: SourceAsset, SourceID: assetID, Memo: memo,
		Lines: []Line{{AccountID: assetAcc, Debit: a.Cost, Memo: a.Name}}}
	switch a.Acquisition {
	case AcquiredPaid:
		if err := checkMoneyAccount(ctx, tx, companyID, derefUUID(a.PaidFromID)); err != nil {
			return err
		}
		j.Lines = append(j.Lines, Line{AccountID: *a.PaidFromID, Credit: a.Cost})
	case AcquiredCredit:
		j.Lines = append(j.Lines, Cr(RoleAP, a.Cost).WithParty(*a.VendorID))
	case AcquiredOpening:
		j.Date, j.Kind = a.OpeningDate.Time, "opening"
		j.Lines = append(j.Lines, Line{AccountID: accumAcc, Credit: a.OpeningAccum}, Cr(RoleOpeningEquity, a.Cost.Sub(a.OpeningAccum)))
	}
	journalID, err := Post(ctx, tx, j)
	if err != nil {
		return err
	}
	if a.Acquisition == AcquiredCredit {
		if err := AddPartyEntry(ctx, tx, PartyEntry{CompanyID: companyID, PartyID: *a.VendorID, Side: SideAP, Date: j.Date, DueDate: &a.DueDate.Time,
			SourceType: SourceAsset, SourceID: assetID, DocNo: a.Code, Description: a.Name, Credit: a.Cost, JournalID: journalID}); err != nil {
			return err
		}
		if _, err := AddOpenItem(ctx, tx, OpenItem{CompanyID: companyID, PartyID: *a.VendorID, Side: SideAP, SourceType: SourceAsset, SourceID: assetID,
			DocNo: a.Code, Date: j.Date, DueDate: a.DueDate.Time, Amount: a.Cost}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE acct.fixed_assets SET status = 'active', posted_on = $2, journal_id = $3, asset_account_id = $4, accumulated_account_id = $5, expense_account_id = $6,
		       updated_at = now(), version = version + 1
		WHERE id = $1`, assetID, j.Date, journalID, assetAcc, accumAcc, expenseAcc); err != nil {
		return err
	}
	if err := audit.Write(ctx, tx, SourceAsset, assetID, audit.ActionPost, map[string]any{"status": "draft"},
		map[string]any{"status": "active", "code": a.Code, "acquisition": a.Acquisition, "cost": a.Cost, "journal_id": journalID}); err != nil {
		return err
	}
	return events.Emit(ctx, tx, EventAssetAdded, SourceAsset, assetID, map[string]any{
		"asset_id": assetID, "company_id": companyID, "code": a.Code, "name": a.Name, "cost": a.Cost, "journal_id": journalID})
}

// changesMoney names the first financial field in the input that differs from the posted asset. A
// field left out (zero) is not a change.
func (in AssetInput) changesMoney(a Asset) string {
	diffID := func(v uuid.UUID, old uuid.UUID) bool { return v != uuid.Nil && v != old }
	diffDate := func(v, old Date) bool { return !v.IsZero() && !v.Equal(old.Time) }
	diffDec := func(v, old dec.Decimal) bool { return !v.IsZero() && !v.Equal(old) }
	diffStr := func(v, old string) bool { return v != "" && v != old }
	switch {
	case diffID(in.CategoryID, a.CategoryID):
		return "category_id"
	case diffDate(in.PurchaseDate, a.PurchaseDate):
		return "purchase_date"
	case diffDate(in.InServiceDate, a.InServiceDate):
		return "in_service_date"
	case diffDec(in.Cost, a.Cost):
		return "cost"
	case diffDec(in.Salvage, a.Salvage):
		return "salvage"
	case diffStr(in.Method, a.Method):
		return "method"
	case in.LifeMonths != 0 && in.LifeMonths != a.LifeMonths:
		return "life_months"
	case diffDec(in.YearlyRate, a.YearlyRate):
		return "yearly_rate"
	case diffStr(in.Acquisition, a.Acquisition):
		return "acquisition"
	case diffID(in.PaidFromAccountID, derefUUID(a.PaidFromID)):
		return "paid_from_account_id"
	case diffID(in.VendorID, derefUUID(a.VendorID)):
		return "vendor_id"
	case diffDate(in.DueDate, a.DueDate):
		return "due_date"
	case diffDate(in.OpeningDate, a.OpeningDate):
		return "opening_date"
	case diffDec(in.OpeningAccum, a.OpeningAccum):
		return "opening_accumulated"
	}
	return ""
}

// UpdateAsset changes an asset: everything while it is a draft, the descriptive fields after that.
func (s *Service) UpdateAsset(ctx context.Context, assetID uuid.UUID, in AssetInput) (Asset, error) {
	var out Asset
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAssets(ctx, tx, in.CompanyID); err != nil {
			return err
		}
		old, err := getAsset(ctx, tx, in.CompanyID, assetID)
		if err != nil {
			return err
		}
		if in.Version != 0 && in.Version != old.Version {
			return apperr.Conflict("version_conflict", "Someone else changed this asset. Reload and try again.")
		}
		if err := in.checkText(ctx, tx); err != nil {
			return err
		}
		if old.Status == "draft" {
			if err := in.checkMoney(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE acct.fixed_assets SET category_id = $2, purchase_date = $3, in_service_date = $4, cost = $5, salvage = $6, method = $7, life_months = $8, yearly_rate = $9,
				       acquisition = $10, paid_from_account_id = $11, vendor_id = $12, due_date = $13, opening_date = $14, opening_accumulated = $15
				WHERE id = $1`, assetID, in.CategoryID, in.PurchaseDate.Time, in.InServiceDate.Time, in.Cost, in.Salvage, in.Method, in.LifeMonths, in.YearlyRate,
				in.Acquisition, nullUUID(in.PaidFromAccountID), nullUUID(in.VendorID), nullDate(in.DueDate), nullDate(in.OpeningDate), in.OpeningAccum); err != nil {
				return err
			}
		} else if f := in.changesMoney(old); f != "" {
			e := apperr.Conflict("asset_posted", "Asset %s is posted: its cost, dates and depreciation cannot change. Cancel it and add it again.", old.Code)
			e.Fields = map[string]string{f: "posted"}
			return e
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.fixed_assets SET name = $2, serial_no = $3, tag = $4, branch_id = $5, warehouse_id = $6, custodian = $7, project_id = $8, notes = $9,
			       updated_at = now(), version = version + 1
			WHERE id = $1`, assetID, in.Name, nullStr(in.SerialNo), nullStr(in.Tag), nullUUID(in.BranchID), nullUUID(in.WarehouseID), nullStr(in.Custodian),
			nullUUID(in.ProjectID), nullStr(in.Notes)); err != nil {
			return err
		}
		if out, err = assetDetail(ctx, tx, in.CompanyID, assetID); err != nil {
			return err
		}
		after := out
		after.History = nil
		return audit.Write(ctx, tx, SourceAsset, assetID, audit.ActionUpdate, old, after)
	})
	return out, err
}

// CancelAsset takes back an asset that was added by mistake: a draft just becomes cancelled, a posted
// acquisition is reversed on its own date. Once it was depreciated or disposed of, or the vendor was
// paid, that has to be undone first.
func (s *Service) CancelAsset(ctx context.Context, companyID, assetID uuid.UUID, reason string) (Asset, error) {
	var out Asset
	if reason = strings.TrimSpace(reason); reason == "" {
		return out, fieldError("reason_required", "reason", "Say why the asset is cancelled.")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAssets(ctx, tx, companyID); err != nil {
			return err
		}
		a, err := getAsset(ctx, tx, companyID, assetID)
		if err != nil {
			return err
		}
		if a.Status != "draft" && a.Status != "active" {
			return apperr.Conflict("asset_"+a.Status, "Asset %s is already %s.", a.Code, a.Status)
		}
		if !a.DepreciatedTo.IsZero() {
			return apperr.Conflict("asset_depreciated", "Depreciation is posted for asset %s; undo those runs first, or dispose of it.", a.Code)
		}
		revID := uuid.Nil
		if a.JournalID != nil {
			if a.Acquisition == AcquiredCredit {
				tag, err := tx.Exec(ctx, `UPDATE acct.open_items SET open_amount = 0, updated_at = now() WHERE company_id = $1 AND source_type = $2 AND source_id = $3 AND open_amount = amount`,
					companyID, SourceAsset, assetID)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 0 {
					return apperr.Conflict("vendor_paid", "%s was paid something for asset %s; take that payment off it first.", a.VendorName, a.Code)
				}
			}
			if revID, err = reverseSource(ctx, tx, companyID, *a.JournalID, SourceAsset, assetID, "Cancelled "+a.Code+": "+reason); err != nil {
				return err
			}
			if a.Acquisition == AcquiredCredit {
				if err := AddPartyEntry(ctx, tx, PartyEntry{CompanyID: companyID, PartyID: *a.VendorID, Side: SideAP, Date: a.PostedOn.Time, DueDate: &a.DueDate.Time,
					SourceType: SourceAsset, SourceID: assetID, DocNo: a.Code, Description: "Cancelled: " + a.Name, Debit: a.Cost, JournalID: revID}); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.fixed_assets SET status = 'cancelled', cancel_reason = $2, cancelled_at = now(), reversal_journal_id = $3, updated_at = now(), version = version + 1
			WHERE id = $1`, assetID, reason, nullUUID(revID)); err != nil {
			return err
		}
		if out, err = assetDetail(ctx, tx, companyID, assetID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SourceAsset, assetID, audit.ActionCancel, map[string]any{"status": a.Status},
			map[string]any{"status": "cancelled", "reason": reason, "reversal_journal_id": nullUUID(revID)}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAssetCancelled, SourceAsset, assetID, map[string]any{"asset_id": assetID, "company_id": companyID, "code": a.Code, "reversal_journal_id": nullUUID(revID)})
	})
	return out, err
}

// reverseSource posts the counter journal of a journal this module posted, on the same date: the same
// lines with debit and credit swapped.
func reverseSource(ctx context.Context, tx pgx.Tx, companyID, journalID uuid.UUID, sourceType string, sourceID uuid.UUID, memo string) (uuid.UUID, error) {
	orig, err := getJournal(ctx, tx, companyID, journalID)
	if err != nil {
		return uuid.Nil, err
	}
	if orig.ReversedBy != nil {
		return uuid.Nil, apperr.Conflict("already_reversed", "Journal %s is already reversed.", orig.DocNo)
	}
	var onStatement bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.bank_statement_lines WHERE matched_journal_id = $1)`, journalID).Scan(&onStatement); err != nil {
		return uuid.Nil, err
	}
	if onStatement {
		return uuid.Nil, apperr.Conflict("matched_to_statement", "Journal %s is matched to a bank statement line; unmatch the line first.", orig.DocNo)
	}
	lines := make([]Line, 0, len(orig.Lines))
	for _, l := range orig.Lines {
		lines = append(lines, Line{AccountID: l.AccountID, Debit: l.Credit, Credit: l.Debit, PartyID: derefUUID(l.PartyID), Memo: derefStr(l.Memo)})
	}
	return Post(ctx, tx, Journal{CompanyID: companyID, Date: orig.Date.Time, Kind: "reversal", SourceType: sourceType, SourceID: sourceID, Memo: memo, Reverses: journalID, Lines: lines})
}
