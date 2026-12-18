package sales

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// ---------- Recurring invoices (X12, ADR-0057) ----------
// A template that makes the same credit invoice every week, month, quarter or year. The daily job (or
// "Run now") makes every invoice that is due; each invoice is an ordinary sales invoice.

// RecurringLine is one line of the template. A nil UnitPrice takes the price list on the day of the invoice.
type RecurringLine struct {
	ItemID    uuid.UUID    `json:"item_id"`
	Qty       dec.Decimal  `json:"qty"`
	UnitPrice *dec.Decimal `json:"unit_price,omitempty"`
}

type RecurringInput struct {
	CompanyID   uuid.UUID       `json:"company_id"`
	Name        string          `json:"name"`
	CustomerID  uuid.UUID       `json:"customer_id"`
	WarehouseID uuid.UUID       `json:"warehouse_id"`
	Frequency   string          `json:"frequency"` // weekly, monthly, quarterly, yearly
	StartDate   string          `json:"start_date"`
	EndDate     string          `json:"end_date"`
	Lines       []RecurringLine `json:"lines"`
}

type Recurring struct {
	ID            uuid.UUID       `json:"id"`
	Name          string          `json:"name"`
	CustomerID    uuid.UUID       `json:"customer_id"`
	CustomerName  string          `json:"customer_name"`
	WarehouseID   uuid.UUID       `json:"warehouse_id"`
	Frequency     string          `json:"frequency"`
	NextDate      string          `json:"next_date"`
	EndDate       string          `json:"end_date,omitempty"`
	IsActive      bool            `json:"is_active"`
	Lines         []RecurringLine `json:"lines"`
	Invoices      int             `json:"invoices"`
	LastInvoiceID *uuid.UUID      `json:"last_invoice_id,omitempty"`
	LastError     string          `json:"last_error,omitempty"`
}

// RecurringRun is one invoice a run made, or the reason it could not make it.
type RecurringRun struct {
	RecurringID uuid.UUID   `json:"recurring_id"`
	Name        string      `json:"name"`
	InvoiceID   *uuid.UUID  `json:"invoice_id,omitempty"`
	DocNo       string      `json:"doc_no,omitempty"`
	Date        string      `json:"doc_date"`
	Total       dec.Decimal `json:"total"`
	Error       string      `json:"error,omitempty"`
}

const dateFmt = "2006-01-02"

// nextRecurring is the date after d for a frequency.
// ponytail: AddDate, so a template that starts on the 29th-31st drifts into the next month once
// (31 Jan -> 3 Mar); keep an anchor day when someone bills on month ends.
func nextRecurring(d time.Time, frequency string) time.Time {
	switch frequency {
	case "weekly":
		return d.AddDate(0, 0, 7)
	case "quarterly":
		return d.AddDate(0, 3, 0)
	case "yearly":
		return d.AddDate(1, 0, 0)
	}
	return d.AddDate(0, 1, 0)
}

const recurringSQL = `
	SELECT r.id, r.name, r.customer_id, p.name, r.warehouse_id, r.frequency, to_char(r.next_date, 'YYYY-MM-DD'),
	       coalesce(to_char(r.end_date, 'YYYY-MM-DD'), ''), r.is_active, r.lines, r.invoices, r.last_invoice_id, coalesce(r.last_error, '')
	FROM sales.recurring_invoices r JOIN core.parties p ON p.id = r.customer_id`

func scanRecurring(row pgx.Row) (Recurring, error) {
	var out Recurring
	var lines []byte
	if err := row.Scan(&out.ID, &out.Name, &out.CustomerID, &out.CustomerName, &out.WarehouseID, &out.Frequency, &out.NextDate,
		&out.EndDate, &out.IsActive, &lines, &out.Invoices, &out.LastInvoiceID, &out.LastError); err != nil {
		return out, err
	}
	return out, json.Unmarshal(lines, &out.Lines)
}

func (s *Service) CreateRecurring(ctx context.Context, in RecurringInput) (Recurring, error) {
	var out Recurring
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return out, apperr.Validation("name_required", "give the recurring invoice a name")
	}
	if in.CustomerID == uuid.Nil {
		return out, apperr.Validation("customer_required", "choose the customer to invoice")
	}
	if in.WarehouseID == uuid.Nil {
		return out, apperr.Validation("warehouse_required", "choose the warehouse")
	}
	switch in.Frequency {
	case "weekly", "monthly", "quarterly", "yearly":
	default:
		return out, apperr.Validation("bad_frequency", "frequency must be weekly, monthly, quarterly or yearly")
	}
	start, err := parseDate(in.StartDate)
	if err != nil {
		return out, err
	}
	start = docDate(start)
	end, err := parseDate(in.EndDate)
	if err != nil {
		return out, err
	}
	if !end.IsZero() && end.Before(start) {
		return out, apperr.Validation("end_before_start", "the end date is before the first invoice")
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "add at least one item to the invoice")
	}
	for _, l := range in.Lines {
		if l.ItemID == uuid.Nil || !l.Qty.IsPositive() || (l.UnitPrice != nil && l.UnitPrice.IsNegative()) {
			return out, apperr.Validation("bad_line", "every line needs an item and a quantity above zero")
		}
	}
	lines, err := json.Marshal(in.Lines)
	if err != nil {
		return out, err
	}
	who, _ := tenancy.From(ctx)
	companyID := s.company(ctx, in.CompanyID)
	id := ids.New()
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var endArg any
		if !end.IsZero() {
			endArg = end
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.recurring_invoices (id, tenant_id, company_id, name, customer_id, warehouse_id, frequency, next_date, end_date, lines, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			id, who.TenantID, companyID, in.Name, in.CustomerID, in.WarehouseID, in.Frequency, start, endArg, lines, who.UserID); err != nil {
			return apperr.Validation("bad_reference", "the customer or the warehouse was not found")
		}
		out, err = scanRecurring(tx.QueryRow(ctx, recurringSQL+` WHERE r.id = $1`, id))
		return err
	})
	return out, err
}

func (s *Service) ListRecurring(ctx context.Context, companyID uuid.UUID) ([]Recurring, error) {
	companyID = s.company(ctx, companyID)
	out := []Recurring{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		// ponytail: no paging, a company has a handful of these; keyset on (next_date, id) when it has thousands
		rows, err := tx.Query(ctx, recurringSQL+` WHERE r.company_id = $1 ORDER BY r.is_active DESC, r.next_date, r.id LIMIT 500`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRecurring(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// SetRecurringActive pauses or resumes a template.
func (s *Service) SetRecurringActive(ctx context.Context, id uuid.UUID, active bool) (Recurring, error) {
	var out Recurring
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE sales.recurring_invoices SET is_active = $2, updated_at = now(), version = version + 1 WHERE id = $1`, id, active)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("recurring invoice")
		}
		out, err = scanRecurring(tx.QueryRow(ctx, recurringSQL+` WHERE r.id = $1`, id))
		return err
	})
	return out, err
}

// maxRecurringCatchUp is how many missed invoices of one template a single run makes.
const maxRecurringCatchUp = 12

// RunRecurring makes every invoice that is due on or before asOf. An invoice that cannot be made (no price,
// credit limit, closed period) is rolled back on its own, its reason is kept on the template and the run goes on.
func (s *Service) RunRecurring(ctx context.Context, companyID uuid.UUID, asOf time.Time) ([]RecurringRun, error) {
	companyID = s.company(ctx, companyID)
	asOf = docDate(asOf)
	out := []RecurringRun{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, recurringSQL+`
			WHERE r.company_id = $1 AND r.is_active AND r.next_date <= $2 AND (r.end_date IS NULL OR r.next_date <= r.end_date)
			ORDER BY r.next_date, r.id FOR UPDATE OF r`, companyID, asOf)
		if err != nil {
			return err
		}
		due, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Recurring, error) { return scanRecurring(row) })
		if err != nil {
			return err
		}
		for _, r := range due {
			next, _ := time.Parse(dateFmt, r.NextDate)
			var end time.Time
			if r.EndDate != "" {
				end, _ = time.Parse(dateFmt, r.EndDate)
			}
			for n := 0; n < maxRecurringCatchUp && !next.After(asOf) && (end.IsZero() || !next.After(end)); n++ {
				run := RecurringRun{RecurringID: r.ID, Name: r.Name, Date: next.Format(dateFmt)}
				in := SaleInput{CompanyID: companyID, Kind: "invoice", CustomerID: r.CustomerID, WarehouseID: r.WarehouseID, Date: next}
				for _, l := range r.Lines {
					in.Lines = append(in.Lines, SaleLine{ItemID: l.ItemID, Qty: l.Qty, UnitPrice: l.UnitPrice})
				}
				sp, err := tx.Begin(ctx) // savepoint: one invoice that fails does not undo the others
				if err != nil {
					return err
				}
				sale, err := s.CreateSaleTx(ctx, sp, in)
				if err != nil {
					_ = sp.Rollback(ctx)
					var ae *apperr.Error
					if !errors.As(err, &ae) {
						return err
					}
					run.Error = err.Error()
					if _, err := tx.Exec(ctx, `UPDATE sales.recurring_invoices SET last_error = $2, updated_at = now() WHERE id = $1`, r.ID, run.Error); err != nil {
						return err
					}
					out = append(out, run)
					break
				}
				if err := sp.Commit(ctx); err != nil {
					return err
				}
				next = nextRecurring(next, r.Frequency)
				if _, err := tx.Exec(ctx, `
					UPDATE sales.recurring_invoices SET next_date = $2, invoices = invoices + 1, last_invoice_id = $3, last_error = NULL,
					       updated_at = now(), version = version + 1 WHERE id = $1`, r.ID, next, sale.ID); err != nil {
					return err
				}
				run.InvoiceID, run.DocNo, run.Total = &sale.ID, sale.DocNo, sale.Total
				out = append(out, run)
			}
		}
		return nil
	})
	return out, err
}
