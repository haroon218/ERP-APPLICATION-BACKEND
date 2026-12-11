package acct

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// SourceYearClose is the source type of closing journals and of their reversals on reopen.
const SourceYearClose = "acct.year_close"

// YearClosing is a fiscal year closed into Retained Earnings (docs/11-accounting.md §10).
type YearClosing struct {
	ID               uuid.UUID   `json:"id"`
	FiscalYearID     *uuid.UUID  `json:"fiscal_year_id,omitempty"`
	StartDate        Date        `json:"start_date"`
	EndDate          Date        `json:"end_date"`
	Status           string      `json:"status"` // closed, reopened
	ClosingJournalID *uuid.UUID  `json:"closing_journal_id,omitempty"`
	ReopenJournalID  *uuid.UUID  `json:"reopen_journal_id,omitempty"`
	NetProfit        dec.Decimal `json:"net_profit"` // moved to Retained Earnings (negative: a loss)
	Memo             string      `json:"memo,omitempty"`
	ClosedAt         time.Time   `json:"closed_at"`
	ClosedBy         *uuid.UUID  `json:"closed_by,omitempty"`
	ReopenedAt       *time.Time  `json:"reopened_at,omitempty"`
	ReopenedBy       *uuid.UUID  `json:"reopened_by,omitempty"`
	ReopenReason     string      `json:"reopen_reason,omitempty"`
	Version          int         `json:"version"`
	// AlreadyClosed is set when the year was closed before this request (closing is idempotent).
	AlreadyClosed bool `json:"already_closed,omitempty"`
}

// CloseYearInput names the fiscal year to close: its core.fiscal_years id, or any date in it.
type CloseYearInput struct {
	CompanyID    uuid.UUID  `json:"-"`
	FiscalYearID *uuid.UUID `json:"fiscal_year_id,omitempty"`
	Date         Date       `json:"date"`
	Memo         string     `json:"memo,omitempty"`
}

// ReopenYearInput reopens a closed year.
type ReopenYearInput struct {
	CompanyID uuid.UUID `json:"-"`
	ID        uuid.UUID `json:"-"`
	Reason    string    `json:"reason"`
}

const yearClosingCols = `id, fiscal_year_id, start_date, end_date, status, closing_journal_id, reopen_journal_id,
	net_profit, coalesce(memo, ''), closed_at, closed_by, reopened_at, reopened_by, coalesce(reopen_reason, ''), version`

func scanYearClosing(row pgx.Row) (YearClosing, error) {
	var y YearClosing
	var start, end time.Time
	err := row.Scan(&y.ID, &y.FiscalYearID, &start, &end, &y.Status, &y.ClosingJournalID, &y.ReopenJournalID,
		&y.NetProfit, &y.Memo, &y.ClosedAt, &y.ClosedBy, &y.ReopenedAt, &y.ReopenedBy, &y.ReopenReason, &y.Version)
	y.StartDate, y.EndDate = DateOf(start), DateOf(end)
	return y, err
}

// fiscalYearBounds resolves the fiscal year: the core.fiscal_years row by id or containing the date,
// else the twelve months from the company's fiscal year start month.
func fiscalYearBounds(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, fyID *uuid.UUID, date time.Time) (*uuid.UUID, time.Time, time.Time, error) {
	var start, end time.Time
	if fyID != nil {
		err := tx.QueryRow(ctx, `SELECT start_date, end_date FROM core.fiscal_years WHERE id = $1 AND company_id = $2`, *fyID, companyID).Scan(&start, &end)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, start, end, apperr.NotFound("The fiscal year")
		}
		return fyID, start, end, err
	}
	if date.IsZero() {
		e := apperr.Validation("date_required", "Give the fiscal year (fiscal_year_id) or a date in it.")
		e.Fields = map[string]string{"date": "required"}
		return nil, start, end, e
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id, start_date, end_date FROM core.fiscal_years
		WHERE company_id = $1 AND $2::date BETWEEN start_date AND end_date
		ORDER BY start_date DESC LIMIT 1`, companyID, date).Scan(&id, &start, &end)
	if err == nil {
		return &id, start, end, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, start, end, err
	}
	if start, err = FiscalYearStart(ctx, tx, companyID, date); err != nil {
		return nil, start, end, err
	}
	return nil, start, start.AddDate(1, 0, -1), nil
}

// CloseYear posts the closing journal of a fiscal year, dated its last day: every income and expense
// account's balance up to that day is zeroed and the net goes to Retained Earnings (credit for a
// profit, debit for a loss). Balances are cumulative, so profit of earlier years that were never
// closed is swept too. Closing is idempotent: a year already closed returns its closing unchanged
// (created = false).
//
// The close takes the company's posting lock exclusively: it waits for postings in flight and holds
// new ones until it commits, after which acct.Post refuses dates in the year (year_closed).
func (s *Service) CloseYear(ctx context.Context, in CloseYearInput) (out YearClosing, created bool, err error) {
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		fyID, start, end, err := fiscalYearBounds(ctx, tx, in.CompanyID, in.FiscalYearID, in.Date.Time)
		if err != nil {
			return err
		}
		if err := lockPosting(ctx, tx, in.CompanyID); err != nil {
			return err
		}
		out, err = scanYearClosing(tx.QueryRow(ctx, `SELECT `+yearClosingCols+` FROM acct.year_closings
			WHERE company_id = $1 AND start_date = $2 AND status = 'closed'`, in.CompanyID, start))
		if err == nil {
			out.AlreadyClosed = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if today := DateOf(time.Now()).Time; end.After(today) {
			return apperr.Validation("year_not_ended", "The fiscal year ends on %s; it can be closed from that day.", end.Format(dateLayout))
		}
		var laterClosed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.year_closings WHERE company_id = $1 AND status = 'closed' AND start_date > $2)`,
			in.CompanyID, start).Scan(&laterClosed); err != nil {
			return err
		}
		if laterClosed {
			return apperr.Conflict("later_year_closed", "A later fiscal year is closed. Reopen it first.")
		}

		lines, profit, err := closingLines(ctx, tx, in.CompanyID, end)
		if err != nil {
			return err
		}
		closingID := ids.New()
		memo := memoOr(in.Memo, "Year-end close "+start.Format(dateLayout)+" – "+end.Format(dateLayout))
		journalID, err := Post(ctx, tx, Journal{CompanyID: in.CompanyID, Date: end, Kind: "closing", SourceType: SourceYearClose,
			SourceID: closingID, Memo: memo, Lines: lines})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.year_closings (id, tenant_id, company_id, fiscal_year_id, start_date, end_date, status, closing_journal_id, net_profit, memo, closed_by)
			VALUES ($1, $2, $3, $4, $5, $6, 'closed', $7, $8, $9, $10)`,
			closingID, who.TenantID, in.CompanyID, fyID, start, end, nullUUID(journalID), profit, memo, nullUUID(who.UserID)); err != nil {
			return err
		}
		if fyID != nil {
			// Keep the fiscal year's own status in step (the period screens show it).
			if _, err := tx.Exec(ctx, `UPDATE core.fiscal_years SET status = 'closed' WHERE id = $1`, *fyID); err != nil {
				return err
			}
		}
		if out, err = getYearClosing(ctx, tx, in.CompanyID, closingID); err != nil {
			return err
		}
		created = true
		if err := audit.Write(ctx, tx, "acct.year_closing", closingID, audit.ActionPost, nil, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventYearClosed, "acct.year_closing", closingID, map[string]any{
			"year_closing_id": closingID, "start_date": out.StartDate, "end_date": out.EndDate, "net_profit": profit, "journal_id": out.ClosingJournalID})
	})
	return out, created, err
}

// closingLines zeroes every income and expense account with a balance up to end, in code order,
// and balances the journal on Retained Earnings. profit is credits − debits of those accounts.
func closingLines(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, end time.Time) ([]Line, dec.Decimal, error) {
	rows, err := tx.Query(ctx, `SELECT id, code FROM acct.accounts WHERE company_id = $1 AND type IN ('income', 'expense') AND NOT is_group`, companyID)
	if err != nil {
		return nil, dec.Zero, err
	}
	codes := map[uuid.UUID]string{}
	var accIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var code string
		if err := rows.Scan(&id, &code); err != nil {
			rows.Close()
			return nil, dec.Zero, err
		}
		codes[id] = code
		accIDs = append(accIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, dec.Zero, err
	}
	if len(accIDs) == 0 {
		return nil, dec.Zero, nil
	}
	totals, err := rangeTotals(ctx, tx, companyID, beginning, end, accIDs)
	if err != nil {
		return nil, dec.Zero, err
	}
	sort.Slice(accIDs, func(a, b int) bool { return codes[accIDs[a]] < codes[accIDs[b]] })
	var lines []Line
	profit := dec.Zero
	for _, id := range accIDs {
		net := dec.Money(totals[id].net()) // debit − credit
		switch {
		case net.IsPositive():
			lines = append(lines, Line{AccountID: id, Credit: net, Memo: "Close " + codes[id]})
		case net.IsNegative():
			lines = append(lines, Line{AccountID: id, Debit: net.Neg(), Memo: "Close " + codes[id]})
		default:
			continue
		}
		profit = profit.Sub(net)
	}
	if profit.IsPositive() {
		lines = append(lines, Line{Role: RoleRetainedEarnings, Credit: profit, Memo: "Profit for the year"})
	} else if profit.IsNegative() {
		lines = append(lines, Line{Role: RoleRetainedEarnings, Debit: profit.Neg(), Memo: "Loss for the year"})
	}
	return lines, profit, nil
}

// ReopenYear reverses a year's closing journal (same date, debits and credits swapped) so the year
// takes postings again. A later closed year must be reopened first.
func (s *Service) ReopenYear(ctx context.Context, in ReopenYearInput) (YearClosing, error) {
	var out YearClosing
	if in.Reason == "" {
		e := apperr.Validation("reason_required", "Say why the year is reopened.")
		e.Fields = map[string]string{"reason": "required"}
		return out, e
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := lockPosting(ctx, tx, in.CompanyID); err != nil {
			return err
		}
		before, err := scanYearClosing(tx.QueryRow(ctx, `SELECT `+yearClosingCols+` FROM acct.year_closings
			WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.ID, in.CompanyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The year closing")
		}
		if err != nil {
			return err
		}
		if before.Status != "closed" {
			return apperr.Conflict("not_closed", "This closing was already reopened.")
		}
		var laterClosed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.year_closings WHERE company_id = $1 AND status = 'closed' AND start_date > $2)`,
			in.CompanyID, before.StartDate.Time).Scan(&laterClosed); err != nil {
			return err
		}
		if laterClosed {
			return apperr.Conflict("later_year_closed", "A later fiscal year is closed. Reopen it first.")
		}
		// Reopen first: acct.Post refuses dates inside a closed year, the reversal included.
		if _, err := tx.Exec(ctx, `
			UPDATE acct.year_closings SET status = 'reopened', reopened_at = now(), reopened_by = $2, reopen_reason = $3, version = version + 1
			WHERE id = $1`, in.ID, nullUUID(who.UserID), in.Reason); err != nil {
			return err
		}
		if before.FiscalYearID != nil {
			if _, err := tx.Exec(ctx, `UPDATE core.fiscal_years SET status = 'open' WHERE id = $1`, *before.FiscalYearID); err != nil {
				return err
			}
		}
		if before.ClosingJournalID != nil {
			rows, err := tx.Query(ctx, `SELECT account_id, debit, credit, coalesce(memo, '') FROM acct.journal_lines
				WHERE journal_id = $1 AND doc_date = $2 ORDER BY line_no`, *before.ClosingJournalID, before.EndDate.Time)
			if err != nil {
				return err
			}
			var lines []Line
			for rows.Next() {
				var l Line
				var dr, cr dec.Decimal
				if err := rows.Scan(&l.AccountID, &dr, &cr, &l.Memo); err != nil {
					rows.Close()
					return err
				}
				l.Debit, l.Credit = cr, dr
				lines = append(lines, l)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			reversalID, err := Post(ctx, tx, Journal{CompanyID: in.CompanyID, Date: before.EndDate.Time, Kind: "reversal", SourceType: SourceYearClose,
				SourceID: in.ID, Reverses: *before.ClosingJournalID, Memo: "Reopen year: " + in.Reason, Lines: lines})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE acct.year_closings SET reopen_journal_id = $2 WHERE id = $1`, in.ID, nullUUID(reversalID)); err != nil {
				return err
			}
		}
		if out, err = getYearClosing(ctx, tx, in.CompanyID, in.ID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.year_closing", in.ID, audit.ActionCancel, before, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventYearReopened, "acct.year_closing", in.ID, map[string]any{
			"year_closing_id": in.ID, "start_date": out.StartDate, "end_date": out.EndDate, "journal_id": out.ReopenJournalID, "reason": in.Reason})
	})
	return out, err
}

func getYearClosing(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (YearClosing, error) {
	y, err := scanYearClosing(tx.QueryRow(ctx, `SELECT `+yearClosingCols+` FROM acct.year_closings WHERE id = $1 AND company_id = $2`, id, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return y, apperr.NotFound("The year closing")
	}
	return y, err
}

// GetYearClosing returns one closing.
func (s *Service) GetYearClosing(ctx context.Context, companyID, id uuid.UUID) (YearClosing, error) {
	var out YearClosing
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getYearClosing(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// ListYearClosings returns every closing of the company, newest year first (one or two per year).
func (s *Service) ListYearClosings(ctx context.Context, companyID uuid.UUID) ([]YearClosing, error) {
	out := []YearClosing{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+yearClosingCols+` FROM acct.year_closings WHERE company_id = $1 ORDER BY start_date DESC, closed_at DESC`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			y, err := scanYearClosing(rows)
			if err != nil {
				return err
			}
			out = append(out, y)
		}
		return rows.Err()
	})
	return out, err
}

// closingTotals sums the lines of closing journals, and of their reversals on reopen, dated inside
// [from, to]. The P&L leaves them out, so a closed year still shows its profit.
func closingTotals(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, from, to time.Time) (map[uuid.UUID]drcr, error) {
	rows, err := tx.Query(ctx, `
		SELECT l.account_id, coalesce(sum(l.debit), 0), coalesce(sum(l.credit), 0)
		FROM acct.year_closings c
		JOIN acct.journal_lines l ON l.doc_date = c.end_date AND l.journal_id IN (c.closing_journal_id, c.reopen_journal_id)
		WHERE c.company_id = $1 AND c.end_date BETWEEN $2 AND $3
		GROUP BY l.account_id`, companyID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]drcr{}
	for rows.Next() {
		var id uuid.UUID
		var x drcr
		if err := rows.Scan(&id, &x.debit, &x.credit); err != nil {
			return nil, err
		}
		out[id] = x
	}
	return out, rows.Err()
}
