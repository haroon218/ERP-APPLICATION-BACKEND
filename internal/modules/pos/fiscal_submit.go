package pos

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/pos/fiscal"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/config"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Fiscal integration (docs/10 §10, ADR-0021). A posted POS receipt is queued for the company's fiscal
// provider by the outbox consumer of sales.invoice.posted (pos.fiscal_submissions, one row per
// receipt, the receipt as issued in document). SubmitFiscalDue, run by the scheduled job, claims what
// is due with a lease, calls the provider outside any transaction and stores the answer: the fiscal
// number and QR payload, or the error and the time of the next attempt.

// PermFiscalManage sets up the fiscal provider and retries failed submissions.
const PermFiscalManage = "pos.fiscal.manage"

// Fiscal sources and events.
const (
	SrcFiscalSettings   = "pos.fiscal_settings"
	SrcFiscalSubmission = "pos.fiscal_submission"

	EventInvoicePosted       = "sales.invoice.posted"
	EventFiscalSettingsSaved = "pos.fiscal.settings_saved"
	EventReceiptFiscalized   = "pos.receipt.fiscalized"
	EventFiscalFailed        = "pos.fiscal_submission.failed"
	EventFiscalRetried       = "pos.fiscal_submission.retried"
)

// Submission states.
const (
	FiscalPending   = "pending"
	FiscalSubmitted = "submitted"
	FiscalFailed    = "failed"
)

const (
	// FiscalBatch is how many submissions one run sends per company.
	FiscalBatch = 50
	// fiscalLease is how long a claimed submission belongs to the worker sending it; it is longer
	// than fiscalTimeout, so a submission is never sent twice at once.
	fiscalLease   = 2 * time.Minute
	fiscalTimeout = 60 * time.Second
	// The wait after the n-th failed attempt is fiscalBackoff × 2^(n−1), at most fiscalMaxWait.
	fiscalBackoff = 30 * time.Second
	fiscalMaxWait = time.Hour
)

// fiscalKeys seals the providers' credentials. It is the keyring that seals TOTP secrets
// (ERP_MFA_KEYS, or a development key derived from the JWT secret).
var fiscalKeys = sync.OnceValues(func() (*auth.Keyring, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	return auth.KeyringFromEnv(c.JWTSecret)
})

// fiscalHTTP is the client the providers use; tests may replace it.
var fiscalHTTP = &http.Client{Timeout: fiscalTimeout}

func credentialsAAD(companyID uuid.UUID) []byte {
	return []byte(SrcFiscalSettings + ":" + companyID.String())
}

// FiscalSettings is a company's fiscal provider. Credentials are never returned.
type FiscalSettings struct {
	Provider       string    `json:"provider"`
	Endpoint       string    `json:"endpoint,omitempty"`
	POSID          string    `json:"pos_id,omitempty"`
	SellerName     string    `json:"seller_name,omitempty"`
	SellerTaxID    string    `json:"seller_tax_id,omitempty"`
	IsActive       bool      `json:"is_active"`
	MaxAttempts    int       `json:"max_attempts"`
	HasCredentials bool      `json:"has_credentials"`
	ChainCounter   int64     `json:"chain_counter"` // receipts chained so far (zatca)
	Version        int       `json:"version"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// FiscalSettingsInput saves the settings.
type FiscalSettingsInput struct {
	Provider    string `json:"provider"` // mock, fbr, zatca
	Endpoint    string `json:"endpoint,omitempty"`
	POSID       string `json:"pos_id,omitempty"`
	SellerName  string `json:"seller_name,omitempty"`
	SellerTaxID string `json:"seller_tax_id,omitempty"`
	// Credentials: FBR the bearer token, ZATCA "binarySecurityToken:secret". Leave it out to keep
	// the stored ones; send "" to remove them.
	Credentials *string `json:"credentials,omitempty"`
	IsActive    bool    `json:"is_active"`
	MaxAttempts int     `json:"max_attempts,omitempty"` // 0 = 10
	// Version is the version read; 0 creates the settings.
	Version int `json:"version"`
}

// fiscalConfig is the stored settings row.
type fiscalConfig struct {
	FiscalSettings
	sealed    string
	chainHash string
}

func loadFiscalConfig(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, lock string) (*fiscalConfig, error) {
	var c fiscalConfig
	err := tx.QueryRow(ctx, `
		SELECT provider, coalesce(endpoint, ''), coalesce(pos_id, ''), coalesce(seller_name, ''), coalesce(seller_tax_id, ''),
			coalesce(credentials, ''), is_active, max_attempts, chain_counter, coalesce(chain_hash, ''), version, updated_at
		FROM pos.fiscal_settings WHERE company_id = $1 `+lock, companyID).Scan(
		&c.Provider, &c.Endpoint, &c.POSID, &c.SellerName, &c.SellerTaxID, &c.sealed, &c.IsActive, &c.MaxAttempts,
		&c.ChainCounter, &c.chainHash, &c.Version, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	c.HasCredentials = c.sealed != ""
	return &c, err
}

// GetFiscalSettings returns the company's fiscal settings.
func (s *Service) GetFiscalSettings(ctx context.Context) (FiscalSettings, error) {
	var out FiscalSettings
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		c, err := loadFiscalConfig(ctx, tx, id.CompanyID, "")
		if err != nil {
			return err
		}
		if c == nil {
			return apperr.NotFound("fiscal settings")
		}
		out = c.FiscalSettings
		return nil
	})
	return out, err
}

func validEndpoint(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// SaveFiscalSettings creates or updates the company's fiscal settings. A new provider or POS ID starts
// a new invoice chain.
func (s *Service) SaveFiscalSettings(ctx context.Context, in FiscalSettingsInput) (FiscalSettings, error) {
	var out FiscalSettings
	in.Provider = strings.TrimSpace(in.Provider)
	in.Endpoint, in.POSID = strings.TrimSpace(in.Endpoint), strings.TrimSpace(in.POSID)
	switch in.Provider {
	case fiscal.ProviderMock, fiscal.ProviderFBR, fiscal.ProviderZATCA:
	default:
		return out, apperr.Validation("bad_provider", "the fiscal provider must be mock, fbr or zatca")
	}
	if in.Endpoint != "" && !validEndpoint(in.Endpoint) {
		return out, apperr.Validation("bad_endpoint", "the endpoint must be an http or https URL")
	}
	if in.Provider == fiscal.ProviderZATCA && in.Endpoint == "" {
		return out, apperr.Validation("endpoint_required", "ZATCA needs the API endpoint (simulation or production)")
	}
	if in.Provider == fiscal.ProviderFBR {
		if _, err := strconv.ParseInt(in.POSID, 10, 64); err != nil {
			return out, apperr.Validation("bad_pos_id", "the FBR POS ID must be the number FBR registered for the POS")
		}
	}
	if in.MaxAttempts == 0 {
		in.MaxAttempts = 10
	}
	if in.MaxAttempts < 1 || in.MaxAttempts > 100 {
		return out, apperr.Validation("bad_max_attempts", "max attempts must be between 1 and 100")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		old, err := loadFiscalConfig(ctx, tx, id.CompanyID, "FOR UPDATE")
		if err != nil {
			return err
		}
		sealed := ""
		if old != nil {
			sealed = old.sealed
		}
		if in.Credentials != nil {
			sealed = ""
			if v := strings.TrimSpace(*in.Credentials); v != "" {
				keys, err := fiscalKeys()
				if err != nil {
					return err
				}
				if sealed, err = keys.Seal([]byte(v), credentialsAAD(id.CompanyID)); err != nil {
					return err
				}
			}
		}
		if in.IsActive && in.Provider != fiscal.ProviderMock && sealed == "" {
			return apperr.Validation("credentials_required", "the %s credentials are required", strings.ToUpper(in.Provider))
		}
		if old == nil {
			if in.Version != 0 {
				return apperr.NotFound("fiscal settings")
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO pos.fiscal_settings (company_id, tenant_id, provider, endpoint, pos_id, seller_name, seller_tax_id, credentials,
					is_active, max_attempts, created_by, updated_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)`,
				id.CompanyID, id.TenantID, in.Provider, nullStr(in.Endpoint), nullStr(in.POSID), nullStr(strings.TrimSpace(in.SellerName)),
				nullStr(strings.TrimSpace(in.SellerTaxID)), nullStr(sealed), in.IsActive, in.MaxAttempts, nullUUID(id.UserID))
		} else {
			if in.Version != old.Version {
				return apperr.Conflict("version_conflict", "the fiscal settings were changed by someone else; reload them")
			}
			newChain := old.Provider != in.Provider || old.POSID != in.POSID
			_, err = tx.Exec(ctx, `
				UPDATE pos.fiscal_settings SET provider = $2, endpoint = $3, pos_id = $4, seller_name = $5, seller_tax_id = $6,
					credentials = $7, is_active = $8, max_attempts = $9,
					chain_counter = CASE WHEN $10 THEN 0 ELSE chain_counter END,
					chain_hash = CASE WHEN $10 THEN NULL ELSE chain_hash END,
					updated_at = now(), updated_by = $11, version = version + 1
				WHERE company_id = $1`,
				id.CompanyID, in.Provider, nullStr(in.Endpoint), nullStr(in.POSID), nullStr(strings.TrimSpace(in.SellerName)),
				nullStr(strings.TrimSpace(in.SellerTaxID)), nullStr(sealed), in.IsActive, in.MaxAttempts, newChain, nullUUID(id.UserID))
		}
		if err != nil {
			return err
		}
		c, err := loadFiscalConfig(ctx, tx, id.CompanyID, "")
		if err != nil {
			return err
		}
		out = c.FiscalSettings
		return record(ctx, tx, SrcFiscalSettings, id.CompanyID, audit.ActionUpdate, EventFiscalSettingsSaved, map[string]any{
			"provider": out.Provider, "endpoint": out.Endpoint, "pos_id": out.POSID, "is_active": out.IsActive,
			"credentials_changed": in.Credentials != nil, "version": out.Version,
		})
	})
	return out, err
}

// Subscribe registers the POS module's event consumers. Both the API and the worker process call it
// (internal/wiring), as either may deliver an event.
func Subscribe(bus events.Bus, pool *pgxpool.Pool) { New(pool).Subscribe(bus) }

// Subscribe registers the consumers of this service.
func (s *Service) Subscribe(bus events.Bus) {
	bus.Subscribe(EventInvoicePosted, s.OnInvoicePosted)
}

// OnInvoicePosted queues a posted POS receipt for the company's fiscal provider. It runs in a
// savepoint of the outbox dispatcher's transaction, so a failure leaves nothing behind and the event
// is delivered again; a receipt already queued is not queued twice.
func (s *Service) OnInvoicePosted(ctx context.Context, e events.Event) error {
	var p struct {
		InvoiceID uuid.UUID `json:"invoice_id"`
		CompanyID uuid.UUID `json:"company_id"`
		Kind      string    `json:"kind"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return err
	}
	if p.Kind != "pos" || p.InvoiceID == uuid.Nil || p.CompanyID == uuid.Nil {
		return nil
	}
	ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: e.TenantID})
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, outer pgx.Tx) error {
		tx, err := outer.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: e.TenantID, CompanyID: p.CompanyID})
		eventID := e.ID
		if _, err := queueFiscal(ctx, tx, p.CompanyID, p.InvoiceID, &eventID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
}

// queueFiscal queues one receipt when the company reports to a fiscal provider. The settings row is
// locked, so receipts take their places in the invoice chain one at a time.
func queueFiscal(ctx context.Context, tx pgx.Tx, companyID, invoiceID uuid.UUID, eventID *uuid.UUID) (bool, error) {
	cfg, err := loadFiscalConfig(ctx, tx, companyID, "FOR UPDATE")
	if err != nil || cfg == nil || !cfg.IsActive {
		return false, err
	}
	var queued bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pos.fiscal_submissions WHERE invoice_id = $1)`, invoiceID).Scan(&queued); err != nil || queued {
		return false, err
	}
	inv, docDate, ok, err := loadFiscalInvoice(ctx, tx, cfg, invoiceID)
	if err != nil || !ok {
		return false, err
	}
	var counter *int64
	var prevHash, hash *string
	if cfg.Provider == fiscal.ProviderZATCA {
		n := cfg.ChainCounter + 1
		prev := cfg.chainHash
		if prev == "" {
			prev = fiscal.ZATCAFirstPIH
		}
		inv.Counter, inv.PrevHash = n, prev
		h := fiscal.ZATCAHash(fiscal.Config{Provider: cfg.Provider}, inv)
		counter, prevHash, hash = &n, &prev, &h
		if _, err := tx.Exec(ctx, `UPDATE pos.fiscal_settings SET chain_counter = $2, chain_hash = $3 WHERE company_id = $1`, companyID, n, h); err != nil {
			return false, err
		}
	}
	doc, err := json.Marshal(inv)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO pos.fiscal_submissions (id, tenant_id, company_id, invoice_id, doc_no, doc_date, provider, event_id, document,
			counter, prev_hash, invoice_hash)
		SELECT $1, tenant_id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11 FROM pos.fiscal_settings WHERE company_id = $2
		ON CONFLICT (tenant_id, invoice_id) DO NOTHING`,
		ids.New(), companyID, invoiceID, inv.DocNo, docDate, cfg.Provider, eventID, doc, counter, prevHash, hash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// loadFiscalInvoice reads a posted POS receipt as the fiscal providers need it. ok is false when the
// invoice does not exist or is not a POS receipt.
func loadFiscalInvoice(ctx context.Context, tx pgx.Tx, cfg *fiscalConfig, invoiceID uuid.UUID) (fiscal.Invoice, time.Time, bool, error) {
	inv := fiscal.Invoice{ID: invoiceID, POSID: cfg.POSID}
	var docDate time.Time
	var kind, sellerName, sellerTax string
	var credit dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT v.doc_no, v.doc_date, coalesce(v.offline_at, v.posted_at), v.kind, v.discount_total, v.tax_total, v.total, v.credit_amount, c.base_currency,
			coalesce(nullif(c.legal_name, ''), c.name), coalesce(c.tax_id, ''),
			coalesce(p.name, ''), coalesce(p.tax_id, ''), coalesce(p.phone, '')
		FROM sales.invoices v
		JOIN core.companies c ON c.id = v.company_id
		LEFT JOIN core.parties p ON p.id = v.customer_id
		WHERE v.id = $1`, invoiceID).Scan(&inv.DocNo, &docDate, &inv.IssuedAt, &kind, &inv.Discount, &inv.Tax, &inv.Total, &credit,
		&inv.Currency, &sellerName, &sellerTax, &inv.BuyerName, &inv.BuyerTaxID, &inv.BuyerPhone)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && kind != "pos") {
		return inv, docDate, false, nil
	}
	if err != nil {
		return inv, docDate, false, err
	}
	inv.SellerName, inv.SellerTaxID = cfg.SellerName, cfg.SellerTaxID
	if inv.SellerName == "" {
		inv.SellerName = sellerName
	}
	if inv.SellerTaxID == "" {
		inv.SellerTaxID = sellerTax
	}

	rows, err := tx.Query(ctx, `
		SELECT i.code, i.name, coalesce(i.hs_code, ''), l.qty, l.discount, l.tax_amount, l.line_total
		FROM sales.invoice_lines l JOIN inventory.items i ON i.id = l.item_id
		WHERE l.invoice_id = $1 AND l.doc_date = $2 ORDER BY l.line_no`, invoiceID, docDate)
	if err != nil {
		return inv, docDate, false, err
	}
	inv.Net = dec.Zero
	for rows.Next() {
		var l fiscal.Line
		if err := rows.Scan(&l.Code, &l.Name, &l.HSCode, &l.Qty, &l.Discount, &l.Tax, &l.Net); err != nil {
			rows.Close()
			return inv, docDate, false, err
		}
		if !l.Qty.IsZero() {
			l.UnitPrice = dec.Div(l.Net.Add(l.Discount), l.Qty).Round(4)
		}
		if !l.Net.IsZero() {
			l.TaxRate = dec.Div(l.Tax.Mul(dec.I(100)), l.Net).Round(2)
		}
		inv.Net = inv.Net.Add(l.Net)
		inv.Lines = append(inv.Lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return inv, docDate, false, err
	}

	var methods []string
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(array_agg(DISTINCT method ORDER BY method), '{}') FROM sales.invoice_payments WHERE invoice_id = $1`,
		invoiceID).Scan(&methods); err != nil {
		return inv, docDate, false, err
	}
	switch {
	case len(methods) == 0:
		inv.PaymentMode = "credit"
	case len(methods) == 1 && !credit.IsPositive():
		inv.PaymentMode = methods[0]
	default:
		inv.PaymentMode = "mixed"
	}
	return inv, docDate, true, nil
}

// FiscalSubmission is one receipt's submission to the fiscal provider.
type FiscalSubmission struct {
	ID            uuid.UUID  `json:"id"`
	InvoiceID     uuid.UUID  `json:"invoice_id"`
	DocNo         string     `json:"doc_no"`
	DocDate       time.Time  `json:"doc_date"`
	Provider      string     `json:"provider"`
	Status        string     `json:"status"` // pending, submitted, failed
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"` // pending only
	FiscalNo      string     `json:"fiscal_no,omitempty"`
	QR            string     `json:"qr,omitempty"`
	InvoiceHash   string     `json:"invoice_hash,omitempty"`
	Counter       *int64     `json:"counter,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	SubmittedAt   *time.Time `json:"submitted_at,omitempty"`
}

const fiscalCols = `id, invoice_id, doc_no, doc_date, provider, status, attempts, next_attempt_at, coalesce(fiscal_no, ''),
	coalesce(qr_payload, ''), coalesce(invoice_hash, ''), counter, coalesce(last_error, ''), created_at, submitted_at`

func scanFiscal(row pgx.Row) (FiscalSubmission, error) {
	var f FiscalSubmission
	var next time.Time
	err := row.Scan(&f.ID, &f.InvoiceID, &f.DocNo, &f.DocDate, &f.Provider, &f.Status, &f.Attempts, &next, &f.FiscalNo,
		&f.QR, &f.InvoiceHash, &f.Counter, &f.LastError, &f.CreatedAt, &f.SubmittedAt)
	if f.Status == FiscalPending {
		f.NextAttemptAt = &next
	}
	return f, err
}

// ReceiptFiscal returns the fiscal submission of a receipt.
func (s *Service) ReceiptFiscal(ctx context.Context, invoiceID uuid.UUID) (FiscalSubmission, error) {
	var out FiscalSubmission
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = scanFiscal(tx.QueryRow(ctx, `SELECT `+fiscalCols+` FROM pos.fiscal_submissions WHERE invoice_id = $1 AND company_id = $2`,
			invoiceID, id.CompanyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("fiscal submission")
		}
		return err
	})
	return out, err
}

// FiscalCursor is the keyset position of the submissions list (newest first).
type FiscalCursor struct {
	ID uuid.UUID `json:"id"`
}

// FiscalFilter selects submissions.
type FiscalFilter struct {
	Status string // pending, submitted, failed; empty = all
	Limit  int
	After  *FiscalCursor
}

// ListFiscal lists the company's submissions, newest first.
func (s *Service) ListFiscal(ctx context.Context, f FiscalFilter) ([]FiscalSubmission, *FiscalCursor, error) {
	switch f.Status {
	case "", FiscalPending, FiscalSubmitted, FiscalFailed:
	default:
		return nil, nil, apperr.Validation("bad_status", "status must be pending, submitted or failed")
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	var out []FiscalSubmission
	var next *FiscalCursor
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var after *uuid.UUID
		if f.After != nil {
			after = &f.After.ID
		}
		rows, err := tx.Query(ctx, `SELECT `+fiscalCols+` FROM pos.fiscal_submissions
			WHERE company_id = $1 AND ($2 = '' OR status = $2) AND ($3::uuid IS NULL OR id < $3)
			ORDER BY id DESC LIMIT $4`, id.CompanyID, f.Status, after, f.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			x, err := scanFiscal(rows)
			if err != nil {
				return err
			}
			out = append(out, x)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) > f.Limit {
			out = out[:f.Limit]
			next = &FiscalCursor{ID: out[len(out)-1].ID}
		}
		return nil
	})
	return out, next, err
}

// RetryFiscal sends a pending or failed submission again at once (a failed one starts its attempts
// over) and returns it as it stands afterwards.
func (s *Service) RetryFiscal(ctx context.Context, submissionID uuid.UUID) (FiscalSubmission, error) {
	now := time.Now()
	var companyID uuid.UUID
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		companyID = id.CompanyID
		var status string
		var lease *time.Time
		err = tx.QueryRow(ctx, `SELECT status, lease_until FROM pos.fiscal_submissions WHERE id = $1 AND company_id = $2 FOR UPDATE`,
			submissionID, id.CompanyID).Scan(&status, &lease)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("fiscal submission")
		}
		if err != nil {
			return err
		}
		if status == FiscalSubmitted {
			return apperr.Conflict("already_submitted", "the receipt was accepted by the fiscal service already")
		}
		if status == FiscalPending && lease != nil && lease.After(now) {
			return apperr.Conflict("submission_in_progress", "the receipt is being sent right now; try again in a minute")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE pos.fiscal_submissions SET status = 'pending', attempts = CASE WHEN status = 'failed' THEN 0 ELSE attempts END,
				next_attempt_at = $2, lease_until = NULL, updated_at = now()
			WHERE id = $1`, submissionID, now); err != nil {
			return err
		}
		return record(ctx, tx, SrcFiscalSubmission, submissionID, audit.ActionUpdate, EventFiscalRetried, map[string]any{"previous_status": status})
	})
	if err != nil {
		return FiscalSubmission{}, err
	}
	if _, err := s.submitDue(ctx, companyID, now, submissionID); err != nil {
		return FiscalSubmission{}, err
	}
	var out FiscalSubmission
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		out, err = scanFiscal(tx.QueryRow(ctx, `SELECT `+fiscalCols+` FROM pos.fiscal_submissions WHERE id = $1`, submissionID))
		return err
	})
	return out, err
}

// SubmitFiscalDue sends the company's submissions that are due at now and returns how many the
// provider accepted. ctx carries the tenant (the job runner's identity). It opens its own
// transactions: the provider is called outside any.
func SubmitFiscalDue(ctx context.Context, pool *pgxpool.Pool, companyID uuid.UUID, now time.Time) (int, error) {
	return New(pool).submitDue(ctx, companyID, now, uuid.Nil)
}

type claimedFiscal struct {
	id, invoiceID uuid.UUID
	docNo         string
	provider      string
	document      []byte
	attempts      int
	counter       *int64
}

// submitDue claims what is due (only that submission when only is set), sends it and stores the
// answers.
func (s *Service) submitDue(ctx context.Context, companyID uuid.UUID, now time.Time, only uuid.UUID) (int, error) {
	if companyID == uuid.Nil {
		return 0, apperr.Validation("company_required", "a company is required")
	}
	var cfg *fiscalConfig
	var creds string
	var claimed []claimedFiscal
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if cfg, err = loadFiscalConfig(ctx, tx, companyID, ""); err != nil || cfg == nil || !cfg.IsActive {
			return err
		}
		if cfg.sealed != "" {
			keys, err := fiscalKeys()
			if err != nil {
				return err
			}
			plain, _, err := keys.Open(cfg.sealed, credentialsAAD(companyID))
			if err != nil {
				return err
			}
			creds = string(plain)
		}
		var onlyID *uuid.UUID
		if only != uuid.Nil {
			onlyID = &only
		}
		rows, err := tx.Query(ctx, `
			UPDATE pos.fiscal_submissions s SET lease_until = $3, attempts = s.attempts + 1, updated_at = now()
			WHERE s.id IN (
				SELECT id FROM pos.fiscal_submissions
				WHERE company_id = $1 AND status = 'pending' AND next_attempt_at <= $2 AND (lease_until IS NULL OR lease_until < $2)
					AND ($4::uuid IS NULL OR id = $4)
				ORDER BY next_attempt_at, id LIMIT $5
				FOR UPDATE SKIP LOCKED)
			RETURNING s.id, s.invoice_id, s.doc_no, s.provider, s.document, s.attempts, s.counter`, companyID, now, now.Add(fiscalLease), onlyID, FiscalBatch)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c claimedFiscal
			if err := rows.Scan(&c.id, &c.invoiceID, &c.docNo, &c.provider, &c.document, &c.attempts, &c.counter); err != nil {
				return err
			}
			claimed = append(claimed, c)
		}
		return rows.Err()
	})
	if err != nil || len(claimed) == 0 {
		return 0, err
	}
	// The chain goes out in order.
	sort.Slice(claimed, func(i, j int) bool {
		a, b := claimed[i], claimed[j]
		if a.counter != nil && b.counter != nil && *a.counter != *b.counter {
			return *a.counter < *b.counter
		}
		return a.id.String() < b.id.String()
	})
	provider, perr := fiscal.New(fiscal.Config{Provider: cfg.Provider, Endpoint: cfg.Endpoint, POSID: cfg.POSID,
		SellerName: cfg.SellerName, SellerTaxID: cfg.SellerTaxID, Credentials: creds, HTTP: fiscalHTTP})
	accepted := 0
	for _, c := range claimed {
		var res fiscal.Result
		var serr error
		var inv fiscal.Invoice
		switch {
		case perr != nil:
			serr = &fiscal.Error{Msg: perr.Error()}
		case c.provider != cfg.Provider:
			serr = &fiscal.Error{Msg: "the receipt was queued for " + c.provider + " but the company now reports to " + cfg.Provider}
		default:
			if err := json.Unmarshal(c.document, &inv); err != nil {
				serr = &fiscal.Error{Msg: "unreadable document: " + err.Error()}
				break
			}
			sctx, cancel := context.WithTimeout(ctx, fiscalTimeout)
			res, serr = provider.Submit(sctx, inv)
			cancel()
		}
		ok, err := s.storeFiscal(ctx, c, cfg, res, serr, now)
		if err != nil {
			return accepted, err
		}
		if ok {
			accepted++
		}
	}
	return accepted, nil
}

// fiscalWait is the backoff after the n-th failed attempt.
func fiscalWait(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 8 {
		return fiscalMaxWait
	}
	return min(fiscalBackoff<<(n-1), fiscalMaxWait)
}

func jsonArg(raw json.RawMessage) any {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	return string(raw)
}

// storeFiscal records the answer to one attempt.
func (s *Service) storeFiscal(ctx context.Context, c claimedFiscal, cfg *fiscalConfig, res fiscal.Result, serr error, now time.Time) (bool, error) {
	accepted := false
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if serr == nil {
			tag, err := tx.Exec(ctx, `
				UPDATE pos.fiscal_submissions SET status = 'submitted', fiscal_no = $2, qr_payload = $3,
					invoice_hash = coalesce(nullif($4, ''), invoice_hash), request = $5::jsonb, response = $6::jsonb,
					submitted_at = now(), lease_until = NULL, last_error = NULL, updated_at = now()
				WHERE id = $1 AND status = 'pending'`, c.id, res.FiscalNo, res.QR, res.Hash, jsonArg(res.Request), jsonArg(res.Response))
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			accepted = true
			return events.Emit(ctx, tx, EventReceiptFiscalized, SrcFiscalSubmission, c.id, map[string]any{
				"invoice_id": c.invoiceID, "doc_no": c.docNo, "provider": cfg.Provider, "fiscal_no": res.FiscalNo,
			})
		}
		msg := serr.Error()
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		var req, resp json.RawMessage
		var fe *fiscal.Error
		if errors.As(serr, &fe) {
			req, resp = fe.Request, fe.Response
		}
		retry := fiscal.Retryable(serr) && c.attempts < cfg.MaxAttempts
		status := FiscalFailed
		if retry {
			status = FiscalPending
		}
		tag, err := tx.Exec(ctx, `
			UPDATE pos.fiscal_submissions SET status = $2, last_error = $3, next_attempt_at = $4,
				request = coalesce($5::jsonb, request), response = coalesce($6::jsonb, response), lease_until = NULL, updated_at = now()
			WHERE id = $1 AND status = 'pending'`, c.id, status, msg, now.Add(fiscalWait(c.attempts)), jsonArg(req), jsonArg(resp))
		if err != nil || tag.RowsAffected() == 0 || retry {
			return err
		}
		return events.Emit(ctx, tx, EventFiscalFailed, SrcFiscalSubmission, c.id, map[string]any{
			"invoice_id": c.invoiceID, "doc_no": c.docNo, "provider": c.provider, "attempts": c.attempts, "error": msg,
		})
	})
	return accepted, err
}
