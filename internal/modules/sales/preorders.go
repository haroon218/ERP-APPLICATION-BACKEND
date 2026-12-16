package sales

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Pre-orders (bakery, X4, ADR-0053): a custom cake or a large order taken for a customer, with a pickup time and
// a deposit paid now. The deposit is an advance on the customer's account (Dr Cash / Cr Customer Advances); at
// pickup the order is sold to the customer as a quick sale, which uses the advance first, and the rest is paid.
// Pre-orders reserve no stock: the bake plan adds them to the day they are picked up.

// SrcPreorder is the numbering and payment source of a pre-order.
const SrcPreorder = "sales.preorder"

// PreorderLineInput is one item of a pre-order. UnitPrice defaults to the item's sale price.
type PreorderLineInput struct {
	ItemID    uuid.UUID    `json:"item_id"`
	Qty       dec.Decimal  `json:"qty"`
	UnitPrice *dec.Decimal `json:"unit_price"`
	Note      string       `json:"note"`
}

// PreorderInput takes a pre-order. PickupAt is local time "YYYY-MM-DDTHH:MM" (the company's time zone).
type PreorderInput struct {
	CompanyID     uuid.UUID           `json:"-"`
	CustomerID    uuid.UUID           `json:"customer_id"`
	WarehouseID   uuid.UUID           `json:"warehouse_id"`
	PickupAt      string              `json:"pickup_at"`
	Message       string              `json:"message"` // written on the cake
	Notes         string              `json:"notes"`
	Lines         []PreorderLineInput `json:"lines"`
	Deposit       dec.Decimal         `json:"deposit"`
	DepositMethod string              `json:"deposit_method"` // cash (default), bank, card, wallet
	DepositRef    string              `json:"deposit_reference"`
	Date          string              `json:"date"` // the day the deposit is taken, default today
}

// PreorderCollectInput hands a pre-order over: the sale's date and the payment of what is left.
type PreorderCollectInput struct {
	Date     string   `json:"date"`
	Payments []Tender `json:"payments"`
}

// PreorderCancelInput cancels a pre-order. The deposit stays on the customer's account as an advance.
type PreorderCancelInput struct {
	Reason string `json:"reason"`
}

// PreorderLine is a stored line.
type PreorderLine struct {
	ItemID    uuid.UUID   `json:"item_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Qty       dec.Decimal `json:"qty"`
	UnitPrice dec.Decimal `json:"unit_price"`
	LineTotal dec.Decimal `json:"line_total"`
	Note      string      `json:"note"`
}

// Preorder is a pre-order with its lines.
type Preorder struct {
	ID            uuid.UUID      `json:"id"`
	DocNo         string         `json:"doc_no"`
	CustomerID    uuid.UUID      `json:"customer_id"`
	CustomerName  string         `json:"customer_name"`
	CustomerPhone string         `json:"customer_phone"`
	WarehouseID   uuid.UUID      `json:"warehouse_id"`
	PickupAt      string         `json:"pickup_at"` // local "YYYY-MM-DDTHH:MM"
	Message       string         `json:"message"`
	Notes         string         `json:"notes"`
	Total         dec.Decimal    `json:"total"`
	Deposit       dec.Decimal    `json:"deposit"`
	DepositNo     string         `json:"deposit_no"`
	Balance       dec.Decimal    `json:"balance"`
	Status        string         `json:"status"`
	InvoiceID     *uuid.UUID     `json:"invoice_id"`
	InvoiceNo     string         `json:"invoice_no"`
	CancelReason  string         `json:"cancel_reason"`
	CreatedAt     time.Time      `json:"created_at"`
	Lines         []PreorderLine `json:"lines"`
}

const preorderCols = `
	p.id, p.doc_no, p.customer_id, cu.name, coalesce(cu.phone, ''), p.warehouse_id,
	to_char(p.pickup_at AT TIME ZONE c.timezone, 'YYYY-MM-DD"T"HH24:MI'), coalesce(p.message, ''), coalesce(p.notes, ''),
	p.total, p.deposit, coalesce(pay.doc_no, ''), p.status, p.invoice_id, coalesce(v.doc_no, ''), coalesce(p.cancel_reason, ''), p.created_at
	FROM sales.preorders p
	JOIN core.companies c ON c.id = p.company_id
	JOIN core.parties cu ON cu.id = p.customer_id
	LEFT JOIN acct.payments pay ON pay.id = p.deposit_payment_id
	LEFT JOIN sales.invoices v ON v.id = p.invoice_id`

func scanPreorder(r pgx.Row) (Preorder, error) {
	var p Preorder
	err := r.Scan(&p.ID, &p.DocNo, &p.CustomerID, &p.CustomerName, &p.CustomerPhone, &p.WarehouseID, &p.PickupAt, &p.Message, &p.Notes,
		&p.Total, &p.Deposit, &p.DepositNo, &p.Status, &p.InvoiceID, &p.InvoiceNo, &p.CancelReason, &p.CreatedAt)
	p.Balance = dec.Money(p.Total.Sub(p.Deposit))
	p.Lines = []PreorderLine{}
	return p, err
}

func getPreorderTx(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (Preorder, error) {
	p, err := scanPreorder(tx.QueryRow(ctx, `SELECT `+preorderCols+` WHERE p.id = $1 AND p.company_id = $2`, id, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, apperr.NotFound("pre-order")
	}
	if err != nil {
		return p, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.item_id, i.code, i.name, l.qty, l.unit_price, l.line_total, coalesce(l.note, '')
		FROM sales.preorder_lines l JOIN inventory.items i ON i.id = l.item_id WHERE l.preorder_id = $1 ORDER BY l.line_no`, id)
	if err != nil {
		return p, err
	}
	p.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (PreorderLine, error) {
		var l PreorderLine
		err := r.Scan(&l.ItemID, &l.Code, &l.Name, &l.Qty, &l.UnitPrice, &l.LineTotal, &l.Note)
		return l, err
	})
	return p, err
}

// CreatePreorder takes a pre-order and its deposit in one transaction.
func (s *Service) CreatePreorder(ctx context.Context, in PreorderInput) (Preorder, error) {
	var out Preorder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, ok := tenancy.From(ctx)
		if !ok {
			return tenancy.ErrNoIdentity
		}
		pickup, err := time.Parse("2006-01-02T15:04", strings.TrimSpace(in.PickupAt))
		if err != nil {
			return apperr.Validation("bad_pickup", "pickup time must be YYYY-MM-DDTHH:MM")
		}
		var isCustomer bool
		err = tx.QueryRow(ctx, `SELECT is_customer FROM core.parties WHERE id = $1 AND company_id = $2`, in.CustomerID, in.CompanyID).Scan(&isCustomer)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !isCustomer) {
			return apperr.Validation("customer_required", "choose the customer the order is for")
		}
		if err != nil {
			return err
		}
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "add what the customer ordered")
		}
		var branchID uuid.UUID
		if in.WarehouseID == uuid.Nil {
			err = tx.QueryRow(ctx, `SELECT id, branch_id FROM core.warehouses WHERE company_id = $1 AND kind = 'normal' ORDER BY code, id LIMIT 1`, in.CompanyID).Scan(&in.WarehouseID, &branchID)
		} else {
			err = tx.QueryRow(ctx, `SELECT branch_id FROM core.warehouses WHERE id = $1 AND company_id = $2`, in.WarehouseID, in.CompanyID).Scan(&branchID)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Validation("warehouse_not_found", "warehouse not found")
		}
		if err != nil {
			return err
		}
		id := ids.New()
		type line struct {
			PreorderLineInput
			price, total dec.Decimal
		}
		lines := make([]line, 0, len(in.Lines))
		total := dec.Zero
		for i, l := range in.Lines {
			if !l.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "line %d: the quantity must be greater than zero", i+1)
			}
			it, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil || it.CompanyID != in.CompanyID {
				return apperr.Validation("item_not_found", "line %d: item not found", i+1)
			}
			price := it.SalePrice
			if l.UnitPrice != nil {
				if l.UnitPrice.IsNegative() {
					return apperr.Validation("bad_price", "line %d: the price cannot be negative", i+1)
				}
				price = *l.UnitPrice
			}
			price = dec.Cost(price)
			t := dec.Money(price.Mul(l.Qty))
			lines = append(lines, line{l, price, t})
			total = total.Add(t)
		}
		deposit := dec.Money(in.Deposit)
		if deposit.IsNegative() {
			return apperr.Validation("bad_deposit", "the deposit cannot be negative")
		}
		if deposit.GreaterThan(total) {
			return apperr.Validation("deposit_too_big", "the deposit (%s) is more than the order (%s)", deposit, total)
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, SrcPreorder, "PRE")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.preorders (id, tenant_id, company_id, branch_id, warehouse_id, doc_no, customer_id, pickup_at, message, notes, total, deposit, created_by)
			SELECT $1, $2, c.id, $4, $5, $6, $7, ($8::timestamp AT TIME ZONE c.timezone), $9, $10, $11, $12, $13 FROM core.companies c WHERE c.id = $3`,
			id, who.TenantID, in.CompanyID, branchID, in.WarehouseID, docNo, in.CustomerID, pickup.Format("2006-01-02 15:04:05"),
			nullStr(strings.TrimSpace(in.Message)), nullStr(strings.TrimSpace(in.Notes)), total, deposit, userID(ctx)); err != nil {
			return err
		}
		for i, l := range lines {
			if _, err := tx.Exec(ctx, `
				INSERT INTO sales.preorder_lines (id, tenant_id, preorder_id, line_no, item_id, qty, unit_price, line_total, note)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				ids.New(), who.TenantID, id, i+1, l.ItemID, dec.Qty(l.Qty), l.price, l.total, nullStr(strings.TrimSpace(l.Note))); err != nil {
				return err
			}
		}
		if deposit.IsPositive() {
			day, err := parseDate(in.Date)
			if err != nil {
				return err
			}
			pay, err := acct.PostPayment(ctx, tx, acct.PaymentInput{CompanyID: in.CompanyID, Date: docDate(day), Direction: "in", PartyID: in.CustomerID,
				Method: in.DepositMethod, Amount: deposit, Reference: strings.TrimSpace(in.DepositRef), Notes: "Deposit for " + docNo,
				AdvanceOnly: true, SourceType: SrcPreorder, SourceID: id})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE sales.preorders SET deposit_payment_id = $2 WHERE id = $1`, id, pay.ID); err != nil {
				return err
			}
		}
		out, err = getPreorderTx(ctx, tx, in.CompanyID, id)
		return err
	})
	return out, err
}

// lockPreorder loads an open pre-order for a change.
func lockPreorder(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (Preorder, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sales.preorders WHERE id = $1 AND company_id = $2 FOR UPDATE`, id, companyID); err != nil {
		return Preorder{}, err
	}
	p, err := getPreorderTx(ctx, tx, companyID, id)
	if err != nil {
		return p, err
	}
	if p.Status != "open" {
		return p, apperr.Conflict("preorder_closed", "pre-order %s is %s", p.DocNo, p.Status)
	}
	return p, nil
}

// CollectPreorder hands the order over: it is sold to the customer (the deposit, held as an advance, is used
// first) and the rest is paid with the tenders given (left on the customer's account when none are given and
// the customer may buy on credit).
func (s *Service) CollectPreorder(ctx context.Context, companyID, id uuid.UUID, in PreorderCollectInput) (Preorder, error) {
	var out Preorder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		p, err := lockPreorder(ctx, tx, companyID, id)
		if err != nil {
			return err
		}
		lines := make([]SaleLine, 0, len(p.Lines))
		for _, l := range p.Lines {
			price := l.UnitPrice
			lines = append(lines, SaleLine{ItemID: l.ItemID, Qty: l.Qty, UnitPrice: &price, Note: l.Note})
		}
		sale, err := s.CreateSaleTx(ctx, tx, SaleInput{CompanyID: companyID, Kind: "quick", CustomerID: p.CustomerID, WarehouseID: p.WarehouseID,
			DocDate: in.Date, Lines: lines, Payments: in.Payments, Notes: "Pre-order " + p.DocNo})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.preorders SET status = 'collected', invoice_id = $2, collected_at = now(), version = version + 1, updated_at = now()
			WHERE id = $1`, id, sale.ID); err != nil {
			return err
		}
		if err := link(ctx, tx, companyID, SrcPreorder, id, SrcInvoice, sale.ID, "collected"); err != nil {
			return err
		}
		out, err = getPreorderTx(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// CancelPreorder cancels an open pre-order; its deposit stays on the customer's account as an advance.
func (s *Service) CancelPreorder(ctx context.Context, companyID, id uuid.UUID, in PreorderCancelInput) (Preorder, error) {
	var out Preorder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := lockPreorder(ctx, tx, companyID, id); err != nil {
			return err
		}
		reason := strings.TrimSpace(in.Reason)
		if reason == "" {
			return apperr.Validation("reason_required", "say why the order is cancelled")
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.preorders SET status = 'cancelled', cancel_reason = $2, cancelled_at = now(), version = version + 1, updated_at = now()
			WHERE id = $1`, id, reason); err != nil {
			return err
		}
		var err error
		out, err = getPreorderTx(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// GetPreorder returns one pre-order.
func (s *Service) GetPreorder(ctx context.Context, companyID, id uuid.UUID) (Preorder, error) {
	var out Preorder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getPreorderTx(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// ListPreorders lists pre-orders by pickup time: status (open, collected, cancelled or all when blank) and the
// local pickup day.
func (s *Service) ListPreorders(ctx context.Context, companyID uuid.UUID, status, day string, limit int) ([]Preorder, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	d, err := parseDate(day)
	if err != nil {
		return nil, err
	}
	var dayArg *time.Time
	if !d.IsZero() {
		dayArg = &d
	}
	var out []Preorder
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+preorderCols+`
			WHERE p.company_id = $1 AND ($2 = '' OR p.status = $2) AND ($3::date IS NULL OR (p.pickup_at AT TIME ZONE c.timezone)::date = $3::date)
			ORDER BY p.pickup_at, p.id LIMIT $4`, companyID, strings.TrimSpace(status), dayArg, limit)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Preorder, error) { return scanPreorder(r) })
		if err != nil {
			return err
		}
		for i := range list {
			full, err := getPreorderTx(ctx, tx, companyID, list[i].ID)
			if err != nil {
				return err
			}
			list[i].Lines = full.Lines
		}
		out = list
		return nil
	})
	return out, err
}
