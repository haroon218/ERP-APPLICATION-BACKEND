package pos

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Shift is one cashier session on a terminal.
type Shift struct {
	ID                uuid.UUID    `json:"id"`
	CompanyID         uuid.UUID    `json:"company_id"`
	TerminalID        uuid.UUID    `json:"terminal_id"`
	ShiftNo           int          `json:"shift_no"`
	Status            string       `json:"status"`
	BusinessDate      time.Time    `json:"business_date"`
	OpeningFloat      dec.Decimal  `json:"opening_float"`
	OpenedAt          time.Time    `json:"opened_at"`
	OpenedBy          *uuid.UUID   `json:"opened_by"`
	ClosedAt          *time.Time   `json:"closed_at"`
	ClosedBy          *uuid.UUID   `json:"closed_by"`
	ExpectedCash      *dec.Decimal `json:"expected_cash"`
	CountedCash       *dec.Decimal `json:"counted_cash"`
	Variance          *dec.Decimal `json:"variance"`
	VarianceJournalID *uuid.UUID   `json:"variance_journal_id"`
	// PostingMode is the company's posting mode when the shift opened: per_sale, or shift_close
	// (revenue and money summarised in one journal at close, ADR-0020).
	PostingMode string `json:"posting_mode"`
	// JournalID is the summary journal posted at close (shift_close).
	JournalID *uuid.UUID `json:"journal_id"`
	Version   int        `json:"version"`
}

const shiftCols = `id, company_id, terminal_id, shift_no, status, business_date, opening_float, opened_at, opened_by, closed_at, closed_by,
	expected_cash, counted_cash, variance, variance_journal_id, posting_mode, journal_id, version`

func scanShift(row pgx.Row) (Shift, error) {
	var s Shift
	err := row.Scan(&s.ID, &s.CompanyID, &s.TerminalID, &s.ShiftNo, &s.Status, &s.BusinessDate, &s.OpeningFloat, &s.OpenedAt, &s.OpenedBy,
		&s.ClosedAt, &s.ClosedBy, &s.ExpectedCash, &s.CountedCash, &s.Variance, &s.VarianceJournalID, &s.PostingMode, &s.JournalID, &s.Version)
	return s, err
}

// lockShift reads a shift with a lock: "FOR SHARE" for work inside the shift (sales, returns, cash
// movements run side by side but block a close), "FOR UPDATE" to close it.
func lockShift(ctx context.Context, tx pgx.Tx, companyID, shiftID uuid.UUID, lock string) (Shift, error) {
	s, err := scanShift(tx.QueryRow(ctx, `SELECT `+shiftCols+` FROM pos.shifts WHERE id = $1 AND company_id = $2 `+lock, shiftID, companyID))
	if err == pgx.ErrNoRows {
		return s, apperr.NotFound("shift")
	}
	return s, err
}

func requireOpen(s Shift) error {
	if s.Status != "open" {
		return apperr.Conflict("shift_closed", "shift %d is closed; open a new shift", s.ShiftNo)
	}
	return nil
}

// OpenShiftInput opens a shift with the counted opening float.
type OpenShiftInput struct {
	TerminalID   uuid.UUID   `json:"terminal_id"`
	OpeningFloat dec.Decimal `json:"opening_float"`
	// BusinessDate is the date receipts of this shift are posted on (default today).
	BusinessDate string    `json:"business_date"`
	Date         time.Time `json:"-"`
	Notes        string    `json:"notes"`
}

// OpenShift opens a shift. A terminal has at most one open shift. The float comes from the safe,
// which is part of the same cash account, so opening posts no journal.
func (s *Service) OpenShift(ctx context.Context, in OpenShiftInput) (Shift, error) {
	var out Shift
	if in.OpeningFloat.IsNegative() {
		return out, apperr.Validation("bad_amount", "the opening float cannot be negative")
	}
	date := in.Date
	if date.IsZero() {
		d, err := parseDate(in.BusinessDate)
		if err != nil {
			return out, err
		}
		date = d
	}
	if date.IsZero() {
		date = today()
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var active bool
		err = tx.QueryRow(ctx, `SELECT is_active FROM pos.terminals WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.TerminalID, id.CompanyID).Scan(&active)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("terminal")
		}
		if err != nil {
			return err
		}
		if !active {
			return apperr.Conflict("terminal_inactive", "the terminal is switched off")
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.shifts WHERE terminal_id = $1 AND status = 'open'`, in.TerminalID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return apperr.Conflict("shift_already_open", "this terminal already has an open shift; close it first")
		}
		mode, err := companyPostingMode(ctx, tx, id.CompanyID)
		if err != nil {
			return err
		}
		shiftID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.shifts (id, tenant_id, company_id, terminal_id, shift_no, business_date, opening_float, opened_by, notes, posting_mode)
			VALUES ($1, $2, $3, $4, (SELECT coalesce(max(shift_no), 0) + 1 FROM pos.shifts WHERE terminal_id = $4), $5, $6, $7, $8, $9)`,
			shiftID, id.TenantID, id.CompanyID, in.TerminalID, date, dec.Money(in.OpeningFloat), nullUUID(id.UserID), nullStr(in.Notes), mode); err != nil {
			return err
		}
		if out, err = lockShift(ctx, tx, id.CompanyID, shiftID, ""); err != nil {
			return err
		}
		return record(ctx, tx, SrcShift, shiftID, audit.ActionCreate, EventShiftOpened, map[string]any{
			"shift_id": shiftID, "terminal_id": in.TerminalID, "shift_no": out.ShiftNo, "opening_float": out.OpeningFloat.String(),
		})
	})
	return out, err
}

// GetShift returns a shift.
func (s *Service) GetShift(ctx context.Context, shiftID uuid.UUID) (Shift, error) {
	var out Shift
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = lockShift(ctx, tx, id.CompanyID, shiftID, "")
		return err
	})
	return out, err
}

// ---------------------------------------------------------------------------------------------
// Reports

// TenderTotal is what one payment method brought in.
type TenderTotal struct {
	Method string      `json:"method"`
	Count  int         `json:"count"`
	Amount dec.Decimal `json:"amount"`
}

// CategoryTotal is what one item category sold.
type CategoryTotal struct {
	CategoryID uuid.UUID   `json:"category_id"`
	Name       string      `json:"name"`
	Receipts   int         `json:"receipts"`
	Qty        dec.Decimal `json:"qty"`
	Sales      dec.Decimal `json:"sales"`
}

// Report is an X report (snapshot of an open shift) or a Z report (made once at close).
type Report struct {
	Kind         string     `json:"kind"` // x or z
	ShiftID      uuid.UUID  `json:"shift_id"`
	ShiftNo      int        `json:"shift_no"`
	TerminalID   uuid.UUID  `json:"terminal_id"`
	TerminalCode string     `json:"terminal_code"`
	Status       string     `json:"status"`
	BusinessDate time.Time  `json:"business_date"`
	OpenedAt     time.Time  `json:"opened_at"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	GeneratedAt  time.Time  `json:"generated_at"`

	Receipts     int         `json:"receipts"`
	FirstReceipt string      `json:"first_receipt"`
	LastReceipt  string      `json:"last_receipt"`
	GrossSales   dec.Decimal `json:"gross_sales"` // before discounts
	Discounts    dec.Decimal `json:"discounts"`
	Rounding     dec.Decimal `json:"rounding"`
	Tax          dec.Decimal `json:"tax"`
	NetSales     dec.Decimal `json:"net_sales"`
	CreditSales  dec.Decimal `json:"credit_sales"` // left on customers' accounts
	Voids        int         `json:"voids"`
	VoidTotal    dec.Decimal `json:"void_total"`
	Returns      int         `json:"returns"`
	ReturnsTotal dec.Decimal `json:"returns_total"`
	CashRefunds  dec.Decimal `json:"cash_refunds"`
	OtherRefunds dec.Decimal `json:"other_refunds"`
	// NoReceiptReturns counts returns taken without a receipt (in Returns too).
	NoReceiptReturns int `json:"no_receipt_returns"`
	// Exchanges: returns settled against a new sale in the same cart; the credit beyond the new sale
	// is paid out in cash (in CashRefunds) or as store credit (in OtherRefunds).
	Exchanges int `json:"exchanges"`
	// GiftCardsSold is the value of gift cards sold; GiftCardCash the part paid in cash (in the drawer).
	GiftCardsSold dec.Decimal `json:"gift_cards_sold"`
	GiftCardCash  dec.Decimal `json:"gift_card_cash"`

	Tenders    []TenderTotal   `json:"tenders"`
	Categories []CategoryTotal `json:"categories"`

	OpeningFloat dec.Decimal  `json:"opening_float"`
	CashSales    dec.Decimal  `json:"cash_sales"`
	CashIn       dec.Decimal  `json:"cash_in"`
	CashOut      dec.Decimal  `json:"cash_out"`
	Drops        dec.Decimal  `json:"drops"`
	ExpectedCash dec.Decimal  `json:"expected_cash"`
	CountedCash  *dec.Decimal `json:"counted_cash,omitempty"`
	Variance     *dec.Decimal `json:"variance,omitempty"`
	HeldCarts    int          `json:"held_carts"`
	// DrawerOpens counts no-sale drawer openings.
	DrawerOpens int `json:"drawer_opens"`
	// A Z report reissued after receipts that arrived late through offline sync (docs/10 §8.3).
	Revised      bool `json:"revised,omitempty"`
	Revision     int  `json:"revision,omitempty"`
	LateReceipts int  `json:"late_receipts,omitempty"`
}

// report builds the figures of a shift from the sales ledger. Receipts are sales.invoices rows with
// the shift's id; cancelled ones count as voids and bring in no money.
//
//	expected cash = opening float + cash sales + gift cards sold for cash − cash refunds + cash in − cash out − drops
func report(ctx context.Context, tx pgx.Tx, sh Shift, kind string) (Report, error) {
	r := Report{Kind: kind, ShiftID: sh.ID, ShiftNo: sh.ShiftNo, TerminalID: sh.TerminalID, Status: sh.Status, BusinessDate: sh.BusinessDate,
		OpenedAt: sh.OpenedAt, ClosedAt: sh.ClosedAt, GeneratedAt: time.Now().UTC(), OpeningFloat: sh.OpeningFloat,
		Tenders: []TenderTotal{}, Categories: []CategoryTotal{}}
	if err := tx.QueryRow(ctx, `SELECT code FROM pos.terminals WHERE id = $1`, sh.TerminalID).Scan(&r.TerminalCode); err != nil {
		return r, err
	}
	var first, last *string
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'posted'),
			coalesce(sum(subtotal) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(discount_total) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(rounding) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(tax_total) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(total) FILTER (WHERE status = 'posted'), 0),
			count(*) FILTER (WHERE status = 'cancelled'),
			coalesce(sum(total) FILTER (WHERE status = 'cancelled'), 0),
			(array_agg(doc_no ORDER BY posted_at, id))[1],
			(array_agg(doc_no ORDER BY posted_at DESC, id DESC))[1]
		FROM sales.invoices WHERE company_id = $1 AND shift_id = $2`, sh.CompanyID, sh.ID).
		Scan(&r.Receipts, &r.GrossSales, &r.Discounts, &r.Rounding, &r.Tax, &r.NetSales, &r.Voids, &r.VoidTotal, &first, &last); err != nil {
		return r, err
	}
	if first != nil {
		r.FirstReceipt = *first
	}
	if last != nil {
		r.LastReceipt = *last
	}

	rows, err := tx.Query(ctx, `
		SELECT p.method, count(*), sum(p.amount)
		FROM sales.invoices i JOIN sales.invoice_payments p ON p.invoice_id = i.id
		WHERE i.company_id = $1 AND i.shift_id = $2 AND i.status = 'posted'
		GROUP BY p.method ORDER BY p.method`, sh.CompanyID, sh.ID)
	if err != nil {
		return r, err
	}
	paid := dec.Zero
	for rows.Next() {
		var t TenderTotal
		if err := rows.Scan(&t.Method, &t.Count, &t.Amount); err != nil {
			rows.Close()
			return r, err
		}
		paid = paid.Add(t.Amount)
		if t.Method == "cash" {
			r.CashSales = t.Amount
		}
		r.Tenders = append(r.Tenders, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	r.CreditSales = r.NetSales.Sub(paid)

	rows, err = tx.Query(ctx, `
		SELECT coalesce(c.id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(c.name, 'Uncategorised'),
			count(DISTINCT l.invoice_id), sum(l.qty), sum(l.line_total)
		FROM sales.invoices i
		JOIN sales.invoice_lines l ON l.invoice_id = i.id
		JOIN inventory.items it ON it.id = l.item_id
		LEFT JOIN inventory.item_categories c ON c.id = it.category_id
		WHERE i.company_id = $1 AND i.shift_id = $2 AND i.status = 'posted'
		GROUP BY 1, 2 ORDER BY 2, 1`, sh.CompanyID, sh.ID)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var c CategoryTotal
		if err := rows.Scan(&c.CategoryID, &c.Name, &c.Receipts, &c.Qty, &c.Sales); err != nil {
			rows.Close()
			return r, err
		}
		r.Categories = append(r.Categories, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}

	if err := tx.QueryRow(ctx, `
		SELECT count(*), coalesce(sum(total), 0),
			coalesce(sum(refunded) FILTER (WHERE refund_method = 'cash'), 0)
				+ coalesce((SELECT sum(x.refunded) FROM pos.exchanges x WHERE x.shift_id = $1 AND x.refund_method = 'cash'), 0),
			coalesce(sum(refunded) FILTER (WHERE refund_method NOT IN ('cash', 'exchange')), 0)
				+ coalesce((SELECT sum(x.refunded) FROM pos.exchanges x WHERE x.shift_id = $1 AND x.refund_method <> 'cash'), 0),
			count(*) FILTER (WHERE no_receipt),
			(SELECT count(*) FROM pos.exchanges x WHERE x.shift_id = $1)
		FROM pos.shift_returns WHERE shift_id = $1`, sh.ID).Scan(&r.Returns, &r.ReturnsTotal, &r.CashRefunds, &r.OtherRefunds, &r.NoReceiptReturns, &r.Exchanges); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(amount), 0), coalesce(sum(amount) FILTER (WHERE method = 'cash'), 0)
		FROM pos.gift_card_txns WHERE shift_id = $1 AND kind = 'issue' AND method IS NOT NULL`, sh.ID).Scan(&r.GiftCardsSold, &r.GiftCardCash); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(amount) FILTER (WHERE kind = 'in'), 0), coalesce(sum(amount) FILTER (WHERE kind = 'out'), 0),
			coalesce(sum(amount) FILTER (WHERE kind = 'drop'), 0)
		FROM pos.cash_movements WHERE shift_id = $1`, sh.ID).Scan(&r.CashIn, &r.CashOut, &r.Drops); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.held_carts WHERE terminal_id = $1 AND status = 'held'`, sh.TerminalID).Scan(&r.HeldCarts); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.drawer_opens WHERE shift_id = $1`, sh.ID).Scan(&r.DrawerOpens); err != nil {
		return r, err
	}
	r.ExpectedCash = r.OpeningFloat.Add(r.CashSales).Add(r.GiftCardCash).Sub(r.CashRefunds).Add(r.CashIn).Sub(r.CashOut).Sub(r.Drops)
	return r, nil
}

// XReport is a read-only snapshot of a shift, open or closed.
func (s *Service) XReport(ctx context.Context, shiftID uuid.UUID) (Report, error) {
	var out Report
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, shiftID, "")
		if err != nil {
			return err
		}
		out, err = report(ctx, tx, sh, "x")
		if err == nil && sh.CountedCash != nil {
			out.CountedCash, out.Variance = sh.CountedCash, sh.Variance
		}
		return err
	})
	return out, err
}

// ZReport returns the report stored when the shift was closed.
func (s *Service) ZReport(ctx context.Context, shiftID uuid.UUID) (Report, error) {
	var out Report
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT z_report FROM pos.shifts WHERE id = $1 AND company_id = $2`, shiftID, id.CompanyID).Scan(&raw)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("shift")
		}
		if err != nil {
			return err
		}
		if raw == nil {
			return apperr.Conflict("shift_open", "the Z report is made when the shift is closed")
		}
		return json.Unmarshal(raw, &out)
	})
	return out, err
}

// ---------------------------------------------------------------------------------------------
// Close

// Denomination is a counted note or coin: Count pieces of Value.
type Denomination struct {
	Value dec.Decimal `json:"value"`
	Count int         `json:"count"`
}

// CloseShiftInput is the blind cash count at the end of a shift.
type CloseShiftInput struct {
	ShiftID       uuid.UUID      `json:"-"`
	Denominations []Denomination `json:"denominations"`
	Notes         string         `json:"notes"`
	// OverrideToken is a supervisor's approval of a cash variance over the threshold: action
	// pos.shift.approve_variance, document the shift id, amount the absolute variance.
	OverrideToken string `json:"override_token"`
}

// CloseResult is the closed shift and its Z report.
type CloseResult struct {
	Shift  Shift  `json:"shift"`
	Report Report `json:"z_report"`
}

// CloseShift counts the drawer, posts the variance and stores the Z report, in one transaction.
//
//	short: Dr Cash Over/Short / Cr Cash      over: Dr Cash / Cr Cash Over/Short
//
// A variance above the terminal's threshold needs pos.shift.approve_variance.
func (s *Service) CloseShift(ctx context.Context, in CloseShiftInput) (CloseResult, error) {
	var out CloseResult
	if len(in.Denominations) == 0 {
		return out, apperr.Validation("count_required", "count the cash in the drawer by denomination")
	}
	counted := dec.Zero
	for i, d := range in.Denominations {
		if !d.Value.IsPositive() || d.Count < 0 {
			return out, apperr.Validation("bad_denomination", "denomination %d: value must be positive and count cannot be negative", i+1)
		}
		counted = counted.Add(d.Value.Mul(dec.I(int64(d.Count))))
	}
	counted = dec.Money(counted)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR UPDATE")
		if err != nil {
			return err
		}
		if err := requireOpen(sh); err != nil {
			return err
		}
		var threshold dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT variance_threshold FROM pos.terminals WHERE id = $1`, sh.TerminalID).Scan(&threshold); err != nil {
			return err
		}
		rep, err := report(ctx, tx, sh, "z")
		if err != nil {
			return err
		}
		variance := counted.Sub(rep.ExpectedCash)
		// A variance over the threshold is approved by the closer's own pos.shift.approve_variance
		// or by a supervisor's token for this shift and the variance's size; variance_approved_by
		// names whoever approved it (auth's override audit row names both people).
		var approvedBy *uuid.UUID
		if threshold.IsPositive() && variance.Abs().GreaterThan(threshold) {
			o, err := checkOrOverride(ctx, tx, PermApproveVariance, in.OverrideToken, sh.ID, variance.Abs(), "variance_needs_approval",
				"the cash is off by "+variance.StringFixed(2)+", more than the allowed "+threshold.StringFixed(2)+": a supervisor must approve it")
			if err != nil {
				return err
			}
			approvedBy = nullUUID(id.UserID)
			after := map[string]any{"action": PermApproveVariance, "variance": variance.String(), "threshold": threshold.String(), "approved_by": id.UserID}
			if o != nil {
				approvedBy = &o.SupervisorID
				after["approved_by"], after["supervisor_id"], after["override_id"] = o.SupervisorID, o.SupervisorID, o.ID
			}
			// The approval is audited on the shift either way (auth's token row is keyed core.override).
			if err := audit.Write(ctx, tx, SrcShift, sh.ID, audit.ActionOverride, nil, after); err != nil {
				return err
			}
		}
		var journalID uuid.UUID
		if !variance.IsZero() {
			lines := []acct.Line{acct.Dr(acct.RoleCashOverShort, variance.Neg()), acct.Cr(acct.RoleCash, variance.Neg())}
			if variance.IsPositive() {
				lines = []acct.Line{acct.Dr(acct.RoleCash, variance), acct.Cr(acct.RoleCashOverShort, variance)}
			}
			memo := "Cash short"
			if variance.IsPositive() {
				memo = "Cash over"
			}
			if journalID, err = acct.Post(ctx, tx, acct.Journal{
				CompanyID: id.CompanyID, Date: sh.BusinessDate, SourceType: SrcShift, SourceID: sh.ID,
				Memo: memo + " at close of shift " + rep.TerminalCode + "-" + strconv.Itoa(sh.ShiftNo), Lines: lines,
			}); err != nil {
				return err
			}
		}
		// shift_close: the revenue and counter money of the shift's receipts in one journal.
		var summaryID uuid.UUID
		if sh.PostingMode == PostingShiftClose {
			if summaryID, err = postShiftSummary(ctx, tx, sh, rep.TerminalCode); err != nil {
				return err
			}
		}
		rep.Status = "closed"
		now := time.Now().UTC()
		rep.ClosedAt = &now
		rep.CountedCash, rep.Variance = &counted, &variance
		zjson, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		denoms, err := json.Marshal(in.Denominations)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE pos.shifts SET status = 'closed', closed_at = $2, closed_by = $3, expected_cash = $4, counted_cash = $5, variance = $6,
				denominations = $7, variance_journal_id = $8, variance_approved_by = $9, z_report = $10,
				notes = coalesce($11, notes), journal_id = $12, version = version + 1
			WHERE id = $1`,
			sh.ID, now, nullUUID(id.UserID), rep.ExpectedCash, counted, variance, denoms, nullUUID(journalID), approvedBy, zjson, nullStr(in.Notes),
			nullUUID(summaryID)); err != nil {
			return err
		}
		if out.Shift, err = lockShift(ctx, tx, id.CompanyID, sh.ID, ""); err != nil {
			return err
		}
		out.Report = rep
		payload := map[string]any{
			"shift_id": sh.ID, "terminal_id": sh.TerminalID, "shift_no": sh.ShiftNo, "net_sales": rep.NetSales.String(),
			"expected_cash": rep.ExpectedCash.String(), "counted_cash": counted.String(), "variance": variance.String(),
		}
		if err := audit.Write(ctx, tx, SrcShift, sh.ID, audit.ActionUpdate, map[string]any{"status": "open"}, payload); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventShiftClosed, SrcShift, sh.ID, payload)
	})
	return out, err
}

// ---------------------------------------------------------------------------------------------
// Cash movements

// CashMovementInput moves cash in or out of the drawer.
//
//	in:   float top-up. From the safe: no journal. From another account (account_id): Dr Cash / Cr account.
//	out:  petty payout: Dr expense account (account_id or account_code, default 6900) / Cr Cash.
//	drop: cash taken to the safe: no journal. Deposited to another account (account_id): Dr account / Cr Cash.
type CashMovementInput struct {
	ShiftID     uuid.UUID   `json:"-"`
	Kind        string      `json:"kind"`
	Amount      dec.Decimal `json:"amount"`
	AccountID   uuid.UUID   `json:"account_id"`
	AccountCode string      `json:"account_code"`
	Reason      string      `json:"reason"`
}

// CashMovement is a stored cash movement.
type CashMovement struct {
	ID        uuid.UUID   `json:"id"`
	ShiftID   uuid.UUID   `json:"shift_id"`
	Kind      string      `json:"kind"`
	Amount    dec.Decimal `json:"amount"`
	AccountID *uuid.UUID  `json:"account_id"`
	Reason    string      `json:"reason"`
	JournalID *uuid.UUID  `json:"journal_id"`
	// DrawerCash is the expected cash in the drawer after the movement.
	DrawerCash dec.Decimal `json:"drawer_cash"`
}

// postableAccount checks that an account belongs to the company and can take postings.
func postableAccount(ctx context.Context, tx pgx.Tx, companyID, accountID uuid.UUID, code string) (uuid.UUID, error) {
	var acc uuid.UUID
	var err error
	if accountID != uuid.Nil {
		err = tx.QueryRow(ctx, `SELECT id FROM acct.accounts WHERE id = $1 AND company_id = $2 AND is_active AND NOT is_group`, accountID, companyID).Scan(&acc)
	} else {
		err = tx.QueryRow(ctx, `SELECT id FROM acct.accounts WHERE code = $1 AND company_id = $2 AND is_active AND NOT is_group`, code, companyID).Scan(&acc)
	}
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.Validation("account_not_found", "the account does not exist or cannot take postings")
	}
	return acc, err
}

// MoveCash records a cash movement in an open shift. Cash out and drops cannot take more than the
// drawer is expected to hold.
func (s *Service) MoveCash(ctx context.Context, in CashMovementInput) (CashMovement, error) {
	var out CashMovement
	switch in.Kind {
	case "in", "out", "drop":
	default:
		return out, apperr.Validation("bad_kind", "kind must be in, out or drop")
	}
	amount := dec.Money(in.Amount)
	if !amount.IsPositive() {
		return out, apperr.Validation("bad_amount", "the amount must be greater than zero")
	}
	if in.Kind == "out" && in.Reason == "" {
		return out, apperr.Validation("reason_required", "say what the cash was paid out for")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = moveCashTx(ctx, tx, in, amount, SrcCashMovement, uuid.Nil)
		return err
	})
	return out, err
}

// moveCashTx records a cash movement inside the caller's transaction; sourceType/sourceID name what
// caused it when that is not the cashier (a rider handing in cash on delivery).
func moveCashTx(ctx context.Context, tx pgx.Tx, in CashMovementInput, amount dec.Decimal, sourceType string, sourceID uuid.UUID) (CashMovement, error) {
	var out CashMovement
	err := func() error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := requireOpen(sh); err != nil {
			return err
		}
		rep, err := report(ctx, tx, sh, "x")
		if err != nil {
			return err
		}
		if in.Kind != "in" && amount.GreaterThan(rep.ExpectedCash) {
			return apperr.Conflict("insufficient_cash", "the drawer should hold %s; %s cannot be taken out", rep.ExpectedCash.StringFixed(2), amount.StringFixed(2))
		}
		cashAcc, err := acct.AccountForRole(ctx, tx, id.CompanyID, acct.RoleCash)
		if err != nil {
			return err
		}
		var other uuid.UUID
		switch {
		case in.AccountID != uuid.Nil || in.AccountCode != "":
			if other, err = postableAccount(ctx, tx, id.CompanyID, in.AccountID, in.AccountCode); err != nil {
				return err
			}
		case in.Kind == "out":
			if other, err = postableAccount(ctx, tx, id.CompanyID, uuid.Nil, "6900"); err != nil {
				return apperr.Validation("account_required", "choose the expense account the cash was paid out for")
			}
		}
		moveID := ids.New()
		var journalID uuid.UUID
		if other != uuid.Nil && other != cashAcc {
			var lines []acct.Line
			if in.Kind == "in" {
				lines = []acct.Line{{AccountID: cashAcc, Debit: amount}, {AccountID: other, Credit: amount}}
			} else {
				lines = []acct.Line{{AccountID: other, Debit: amount}, {AccountID: cashAcc, Credit: amount}}
			}
			memo := map[string]string{"in": "Cash in", "out": "Cash paid out", "drop": "Cash drop"}[in.Kind]
			if in.Reason != "" {
				memo += ": " + in.Reason
			}
			if journalID, err = acct.Post(ctx, tx, acct.Journal{
				CompanyID: id.CompanyID, Date: sh.BusinessDate, SourceType: SrcCashMovement, SourceID: moveID, Memo: memo, Lines: lines,
			}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.cash_movements (id, tenant_id, company_id, shift_id, kind, amount, account_id, reason, journal_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			moveID, id.TenantID, id.CompanyID, sh.ID, in.Kind, amount, nullUUID(other), nullStr(in.Reason), nullUUID(journalID), nullUUID(id.UserID)); err != nil {
			return err
		}
		drawer := rep.ExpectedCash.Add(amount)
		if in.Kind != "in" {
			drawer = rep.ExpectedCash.Sub(amount)
		}
		out = CashMovement{ID: moveID, ShiftID: sh.ID, Kind: in.Kind, Amount: amount, AccountID: nullUUID(other), Reason: in.Reason,
			JournalID: nullUUID(journalID), DrawerCash: drawer}
		payload := map[string]any{"cash_movement_id": moveID, "shift_id": sh.ID, "kind": in.Kind, "amount": amount.String()}
		if sourceID != uuid.Nil {
			payload["source_type"], payload["source_id"] = sourceType, sourceID
		}
		return record(ctx, tx, SrcCashMovement, moveID, audit.ActionPost, EventCashMoved, payload)
	}()
	return out, err
}
