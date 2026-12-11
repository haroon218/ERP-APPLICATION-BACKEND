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
)

// Bank reconciliation (docs/11-accounting.md §7.3). A book line is a journal line on the bank's GL
// account; its signed amount is debit − credit, so money into the bank is positive on both sides.
// A statement line matches at most one book line and the other way round.

// matchWindowDays is how far apart a statement line and a book line may be dated for auto-match.
const matchWindowDays = 3

// BankStatementLine is one imported statement line and what it is matched to.
type BankStatementLine struct {
	ID               uuid.UUID    `json:"id"`
	BankAccountID    uuid.UUID    `json:"bank_account_id"`
	ImportID         uuid.UUID    `json:"import_id"`
	LineNo           int          `json:"line_no"`
	Date             Date         `json:"txn_date"`
	Description      string       `json:"description"`
	Reference        string       `json:"reference,omitempty"`
	Amount           dec.Decimal  `json:"amount"` // > 0 into the bank
	Balance          *dec.Decimal `json:"balance,omitempty"`
	MatchedLineID    *uuid.UUID   `json:"matched_line_id,omitempty"`
	MatchedLineDate  *Date        `json:"matched_line_date,omitempty"`
	MatchedJournalID *uuid.UUID   `json:"matched_journal_id,omitempty"`
	MatchKind        string       `json:"match_kind,omitempty"` // auto, manual, journal
	MatchedAt        *time.Time   `json:"matched_at,omitempty"`
}

const statementLineCols = `s.id, s.bank_account_id, s.import_id, s.line_no, s.txn_date, s.description, s.reference, s.amount, s.balance,
	s.matched_line_id, s.matched_line_date, s.matched_journal_id, coalesce(s.match_kind, ''), s.matched_at`

func scanStatementLine(row pgx.Row) (BankStatementLine, error) {
	var (
		l       BankStatementLine
		d       time.Time
		matched *time.Time
	)
	err := row.Scan(&l.ID, &l.BankAccountID, &l.ImportID, &l.LineNo, &d, &l.Description, &l.Reference, &l.Amount, &l.Balance,
		&l.MatchedLineID, &matched, &l.MatchedJournalID, &l.MatchKind, &l.MatchedAt)
	l.Date, l.MatchedLineDate = DateOf(d), optDate(matched)
	return l, err
}

// lockReconciliation serializes matching on one bank account (auto-match, manual match, unmatch).
func lockReconciliation(ctx context.Context, tx pgx.Tx, bankAccountID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.bankrec:' || $1::text, 0))`, bankAccountID)
	return err
}

// reconcilableAccount checks that the account is an active, non-group bank account (subtype bank:
// bank accounts and the card and wallet clearing account) and returns its register details.
func reconcilableAccount(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (BankAccount, error) {
	b, err := getBankAccount(ctx, tx, companyID, id)
	if err != nil {
		return b, err
	}
	if b.Kind == "cash" {
		return b, apperr.Validation("not_a_bank_account", "Account %s is a cash account; only bank and wallet accounts are reconciled.", b.Code)
	}
	return b, nil
}

// StatementImportInput is the body of POST /acct/bank-accounts/{id}/statements.
type StatementImportInput struct {
	CompanyID     uuid.UUID `json:"-"`
	BankAccountID uuid.UUID `json:"-"`
	FileName      string    `json:"file_name"`
	CSV           string    `json:"csv"`
	// DateFormat is one of YYYY-MM-DD, DD/MM/YYYY, MM/DD/YYYY, DD-MM-YYYY, DD-MON-YYYY, DD MON YYYY,
	// DD.MM.YYYY, YYYY/MM/DD; empty picks the first that reads every line.
	DateFormat string `json:"date_format"`
	// ClosingBalance is the statement's closing balance, if the file does not carry a balance column.
	ClosingBalance *dec.Decimal `json:"closing_balance"`
	// AutoMatch (default true) matches the new lines to book lines right after the import.
	AutoMatch *bool `json:"auto_match"`
}

// StatementImport is the result of an import.
type StatementImport struct {
	ID             uuid.UUID    `json:"id"`
	BankAccountID  uuid.UUID    `json:"bank_account_id"`
	FileName       string       `json:"file_name,omitempty"`
	DateFormat     string       `json:"date_format"`
	Lines          int          `json:"lines"`      // new lines stored
	Duplicates     int          `json:"duplicates"` // lines already imported before, skipped
	Skipped        int          `json:"skipped"`    // rows without an amount (balance rows)
	DateFrom       Date         `json:"date_from"`
	DateTo         Date         `json:"date_to"`
	ClosingBalance *dec.Decimal `json:"closing_balance,omitempty"`
	Matched        int          `json:"matched"` // lines auto-matched
}

const insertStatementLinesSQL = `
	INSERT INTO acct.bank_statement_lines (id, tenant_id, company_id, bank_account_id, import_id, line_no, txn_date, description, reference, amount, balance, fingerprint)
	SELECT u.id, $1, $2, $3, $4, u.line_no, u.txn_date, u.description, u.reference, u.amount, u.balance, u.fingerprint
	FROM unnest($5::uuid[], $6::int[], $7::date[], $8::text[], $9::text[], $10::numeric[], $11::numeric[], $12::text[])
	     AS u(id, line_no, txn_date, description, reference, amount, balance, fingerprint)
	ON CONFLICT (tenant_id, bank_account_id, fingerprint) DO NOTHING
	RETURNING id`

// ImportStatement parses a CSV bank statement and stores its lines. Lines already imported (same
// date, amount, description, reference and balance, counted per occurrence in the file) are skipped,
// so overlapping statements can be imported. The file is refused whole when any line is bad.
func (s *Service) ImportStatement(ctx context.Context, in StatementImportInput) (StatementImport, error) {
	out := StatementImport{BankAccountID: in.BankAccountID, FileName: in.FileName}
	parsed, err := parseStatementCSV(in.CSV, in.DateFormat)
	if err != nil {
		return out, err
	}
	out.DateFormat, out.Skipped = parsed.Format, parsed.Skipped
	n := len(parsed.Lines)
	out.DateFrom, out.DateTo = DateOf(parsed.Lines[0].Date), DateOf(parsed.Lines[n-1].Date)
	out.ClosingBalance = in.ClosingBalance
	if out.ClosingBalance == nil {
		for i := n - 1; i >= 0; i-- {
			if parsed.Lines[i].Balance != nil {
				out.ClosingBalance = parsed.Lines[i].Balance
				break
			}
		}
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if _, err := reconcilableAccount(ctx, tx, in.CompanyID, in.BankAccountID); err != nil {
			return err
		}
		out.ID = ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.bank_statement_imports (id, tenant_id, company_id, bank_account_id, file_name, line_count, skipped_count, date_from, date_to, closing_balance, imported_by)
			VALUES ($1, $2, $3, $4, $5, 0, $6, $7, $8, $9, $10)`,
			out.ID, who.TenantID, in.CompanyID, in.BankAccountID, nullStr(in.FileName), parsed.Skipped, out.DateFrom.Time, out.DateTo.Time,
			out.ClosingBalance, nullUUID(who.UserID)); err != nil {
			return err
		}
		var (
			lineIDs = make([]uuid.UUID, n)
			nos     = make([]int32, n)
			dates   = make([]time.Time, n)
			descs   = make([]string, n)
			refs    = make([]string, n)
			amounts = make([]string, n)
			bals    = make([]*string, n)
			fps     = make([]string, n)
		)
		for i, l := range parsed.Lines {
			lineIDs[i], nos[i], dates[i], descs[i], refs[i] = ids.New(), int32(l.LineNo), l.Date, l.Description, l.Reference
			amounts[i], fps[i] = l.Amount.String(), l.Fingerprint
			if l.Balance != nil {
				b := l.Balance.String()
				bals[i] = &b
			}
		}
		rows, err := tx.Query(ctx, insertStatementLinesSQL, who.TenantID, in.CompanyID, in.BankAccountID, out.ID,
			lineIDs, nos, dates, descs, refs, amounts, bals, fps)
		if err != nil {
			return err
		}
		for rows.Next() {
			out.Lines++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out.Duplicates = n - out.Lines
		if _, err := tx.Exec(ctx, `UPDATE acct.bank_statement_imports SET line_count = $2, skipped_count = $3 WHERE id = $1`,
			out.ID, out.Lines, out.Skipped+out.Duplicates); err != nil {
			return err
		}
		if in.AutoMatch == nil || *in.AutoMatch {
			if out.Matched, err = autoMatch(ctx, tx, in.CompanyID, in.BankAccountID); err != nil {
				return err
			}
		}
		if err := audit.Write(ctx, tx, "acct.bank_statement_import", out.ID, audit.ActionCreate, nil, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventStatementImported, "acct.bank_account", in.BankAccountID, map[string]any{
			"import_id": out.ID, "bank_account_id": in.BankAccountID, "lines": out.Lines, "duplicates": out.Duplicates, "matched": out.Matched,
			"date_from": out.DateFrom, "date_to": out.DateTo})
	})
	return out, err
}

// StatementLineFilter selects statement lines. Status is "", matched or unmatched.
type StatementLineFilter struct {
	CompanyID     uuid.UUID
	BankAccountID uuid.UUID
	Status        string
	From, To      time.Time
	After         *ChequeCursor // (txn_date, id)
	Limit         int
}

// ListStatementLines returns a bank account's statement lines in date order.
func (s *Service) ListStatementLines(ctx context.Context, f StatementLineFilter) ([]BankStatementLine, error) {
	out := []BankStatementLine{}
	if f.Limit <= 0 {
		f.Limit = 200
	}
	cond := ""
	switch f.Status {
	case "":
	case "matched":
		cond = " AND s.matched_line_id IS NOT NULL"
	case "unmatched":
		cond = " AND s.matched_line_id IS NULL"
	default:
		return out, apperr.Validation("invalid_query", "status must be matched or unmatched")
	}
	from, to := f.From, f.To
	if to.IsZero() {
		to = farFuture
	}
	afterDate, afterID := beginning, uuid.Nil
	if f.After != nil {
		d, err := ParseDate(f.After.Date)
		if err != nil {
			return out, apperr.Validation("invalid_cursor", "The cursor is not valid.")
		}
		afterDate, afterID = d.Time, f.After.ID
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := getBankAccount(ctx, tx, f.CompanyID, f.BankAccountID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+statementLineCols+` FROM acct.bank_statement_lines s
			WHERE s.company_id = $1 AND s.bank_account_id = $2 AND s.txn_date BETWEEN $3 AND $4 AND (s.txn_date, s.id) > ($5, $6)`+cond+`
			ORDER BY s.txn_date, s.id LIMIT $7`,
			f.CompanyID, f.BankAccountID, from, to, afterDate, afterID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanStatementLine(rows)
			if err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	return out, err
}

// bookLine is an unmatched book line considered by auto-match.
type bookLine struct {
	id, journalID uuid.UUID
	date          time.Time
	amount        dec.Decimal
	refs          []string // journal doc_no, payment reference, cheque number (upper case)
}

// AutoMatch matches a bank account's unmatched statement lines to unmatched book lines.
func (s *Service) AutoMatch(ctx context.Context, companyID, bankAccountID uuid.UUID) (int, error) {
	var n int
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := reconcilableAccount(ctx, tx, companyID, bankAccountID); err != nil {
			return err
		}
		var err error
		n, err = autoMatch(ctx, tx, companyID, bankAccountID)
		return err
	})
	return n, err
}

// autoMatch pairs each unmatched statement line, oldest first, with an unmatched book line of the
// same signed amount dated within matchWindowDays: one whose reference (cheque number, payment
// reference, journal number) appears in the statement text first, then the nearest date, then the
// oldest line. Lines before reconcile_from are left alone.
func autoMatch(ctx context.Context, tx pgx.Tx, companyID, bankAccountID uuid.UUID) (int, error) {
	who, _ := tenancy.From(ctx)
	if err := lockReconciliation(ctx, tx, bankAccountID); err != nil {
		return 0, err
	}
	var reconcileFrom *time.Time
	if err := tx.QueryRow(ctx, `SELECT (SELECT reconcile_from FROM acct.bank_accounts WHERE id = $1)`, bankAccountID).Scan(&reconcileFrom); err != nil {
		return 0, err
	}
	floor := beginning
	if reconcileFrom != nil {
		floor = *reconcileFrom
	}
	type stmt struct {
		id     uuid.UUID
		date   time.Time
		amount dec.Decimal
		text   string
	}
	rows, err := tx.Query(ctx, `SELECT id, txn_date, amount, description || ' ' || reference FROM acct.bank_statement_lines
		WHERE company_id = $1 AND bank_account_id = $2 AND matched_line_id IS NULL AND txn_date >= $3
		ORDER BY txn_date, id LIMIT $4`, companyID, bankAccountID, floor, MaxStatementLines)
	if err != nil {
		return 0, err
	}
	var stmts []stmt
	for rows.Next() {
		var x stmt
		if err := rows.Scan(&x.id, &x.date, &x.amount, &x.text); err != nil {
			rows.Close()
			return 0, err
		}
		x.text = strings.ToUpper(x.text)
		stmts = append(stmts, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(stmts) == 0 {
		return 0, err
	}
	lo := stmts[0].date.AddDate(0, 0, -matchWindowDays)
	if lo.Before(floor) {
		lo = floor
	}
	hi := stmts[len(stmts)-1].date.AddDate(0, 0, matchWindowDays)
	rows, err = tx.Query(ctx, `
		SELECT l.id, l.journal_id, l.doc_date, l.debit - l.credit, j.doc_no, coalesce(p.reference, ''),
		       coalesce(c1.cheque_no, c2.cheque_no, '')
		FROM acct.journal_lines l
		JOIN acct.journals j ON j.id = l.journal_id
		LEFT JOIN acct.payments p ON j.source_type = 'acct.payment' AND p.id = j.source_id
		LEFT JOIN acct.cheques c1 ON c1.journal_id = l.journal_id
		LEFT JOIN acct.cheques c2 ON c2.return_journal_id = l.journal_id
		WHERE l.company_id = $1 AND l.account_id = $2 AND l.doc_date BETWEEN $3 AND $4
		  AND NOT EXISTS (SELECT 1 FROM acct.bank_statement_lines s WHERE s.tenant_id = l.tenant_id AND s.matched_line_id = l.id)
		ORDER BY l.doc_date, l.id`, companyID, bankAccountID, lo, hi)
	if err != nil {
		return 0, err
	}
	byAmount := map[string][]*bookLine{}
	for rows.Next() {
		var (
			b                 bookLine
			docNo, ref, chqNo string
		)
		if err := rows.Scan(&b.id, &b.journalID, &b.date, &b.amount, &docNo, &ref, &chqNo); err != nil {
			rows.Close()
			return 0, err
		}
		for _, r := range []string{docNo, strings.TrimPrefix(ref, "Cheque "), chqNo} {
			if r = strings.ToUpper(strings.TrimSpace(r)); len(r) >= 3 {
				b.refs = append(b.refs, r)
			}
		}
		k := dec.Money(b.amount).String()
		byAmount[k] = append(byAmount[k], &b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	used := map[uuid.UUID]bool{}
	var sIDs, lIDs, jIDs []uuid.UUID
	var lDates []time.Time
	for _, st := range stmts {
		var best *bookLine
		bestRef, bestGap := false, 0
		for _, b := range byAmount[dec.Money(st.amount).String()] {
			if used[b.id] {
				continue
			}
			gap := int(st.date.Sub(b.date).Hours() / 24)
			if gap < 0 {
				gap = -gap
			}
			if gap > matchWindowDays {
				continue
			}
			ref := false
			for _, r := range b.refs {
				if strings.Contains(st.text, r) {
					ref = true
					break
				}
			}
			if best == nil || (ref && !bestRef) || (ref == bestRef && gap < bestGap) {
				best, bestRef, bestGap = b, ref, gap
			}
		}
		if best == nil {
			continue
		}
		used[best.id] = true
		sIDs, lIDs, jIDs, lDates = append(sIDs, st.id), append(lIDs, best.id), append(jIDs, best.journalID), append(lDates, best.date)
	}
	if len(sIDs) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE acct.bank_statement_lines s
		SET matched_line_id = u.lid, matched_line_date = u.ldate, matched_journal_id = u.jid, match_kind = 'auto', matched_at = now(), matched_by = $5
		FROM unnest($1::uuid[], $2::uuid[], $3::date[], $4::uuid[]) AS u(sid, lid, ldate, jid)
		WHERE s.id = u.sid AND s.matched_line_id IS NULL`, sIDs, lIDs, lDates, jIDs, nullUUID(who.UserID))
	if err != nil {
		return 0, err
	}
	if err := clearMatchedCheques(ctx, tx, sIDs); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// clearMatchedCheques marks deposited and issued cheques cleared when their journal's bank line is
// matched to a statement line.
func clearMatchedCheques(ctx context.Context, tx pgx.Tx, statementLineIDs []uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE acct.cheques c
		SET status = 'cleared', cleared_date = s.txn_date, cleared_statement_line_id = s.id, updated_at = now(), version = c.version + 1
		FROM acct.bank_statement_lines s
		WHERE s.id = ANY($1) AND c.journal_id = s.matched_journal_id AND c.bank_account_id = s.bank_account_id
		  AND c.status IN ('deposited', 'issued')`, statementLineIDs)
	return err
}

// MatchInput is the body of POST /acct/bank-statement-lines/{id}/match.
type MatchInput struct {
	CompanyID       uuid.UUID `json:"-"`
	StatementLineID uuid.UUID `json:"-"`
	JournalLineID   uuid.UUID `json:"journal_line_id"`
}

func lockedStatementLine(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (BankStatementLine, error) {
	var bankID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT bank_account_id FROM acct.bank_statement_lines WHERE id = $1 AND company_id = $2`, id, companyID).Scan(&bankID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BankStatementLine{}, apperr.NotFound("The statement line")
	}
	if err != nil {
		return BankStatementLine{}, err
	}
	if err := lockReconciliation(ctx, tx, bankID); err != nil {
		return BankStatementLine{}, err
	}
	return scanStatementLine(tx.QueryRow(ctx, `SELECT `+statementLineCols+` FROM acct.bank_statement_lines s WHERE s.id = $1 FOR UPDATE`, id))
}

// MatchStatementLine matches a statement line to a book line by hand. The book line must be on the
// statement's bank account, carry the same signed amount and not be matched yet.
func (s *Service) MatchStatementLine(ctx context.Context, in MatchInput) (BankStatementLine, error) {
	var out BankStatementLine
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := lockedStatementLine(ctx, tx, in.CompanyID, in.StatementLineID)
		if err != nil {
			return err
		}
		if before.MatchedLineID != nil {
			return apperr.Conflict("already_matched", "The statement line is already matched; unmatch it first.")
		}
		var (
			accountID, journalID uuid.UUID
			date                 time.Time
			amount               dec.Decimal
		)
		err = tx.QueryRow(ctx, `SELECT account_id, journal_id, doc_date, debit - credit FROM acct.journal_lines WHERE id = $1 AND company_id = $2`,
			in.JournalLineID, in.CompanyID).Scan(&accountID, &journalID, &date, &amount)
		if errors.Is(err, pgx.ErrNoRows) {
			e := apperr.Validation("journal_line_not_found", "The book line was not found.")
			e.Fields = map[string]string{"journal_line_id": "not found"}
			return e
		}
		if err != nil {
			return err
		}
		if accountID != before.BankAccountID {
			e := apperr.Validation("wrong_account", "The book line is not on this bank account.")
			e.Fields = map[string]string{"journal_line_id": "not on the statement's bank account"}
			return e
		}
		if !dec.Money(amount).Equal(dec.Money(before.Amount)) {
			e := apperr.Validation("amount_mismatch", "The book line is %s and the statement line %s; post the difference from the statement line instead.",
				dec.Money(amount), dec.Money(before.Amount))
			e.Fields = map[string]string{"journal_line_id": "amount differs"}
			return e
		}
		if err := setMatch(ctx, tx, before.ID, in.JournalLineID, date, journalID, "manual", who.UserID); err != nil {
			return err
		}
		if out, err = getStatementLine(ctx, tx, before.ID); err != nil {
			return err
		}
		return auditMatch(ctx, tx, before, out, audit.ActionUpdate)
	})
	return out, err
}

func setMatch(ctx context.Context, tx pgx.Tx, statementLineID, lineID uuid.UUID, lineDate time.Time, journalID uuid.UUID, kind string, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE acct.bank_statement_lines
		SET matched_line_id = $2, matched_line_date = $3, matched_journal_id = $4, match_kind = $5, matched_at = now(), matched_by = $6
		WHERE id = $1`, statementLineID, lineID, lineDate, journalID, kind, nullUUID(userID))
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		e := apperr.Conflict("already_matched", "The book line is already matched to another statement line.")
		e.Fields = map[string]string{"journal_line_id": "already matched"}
		return e
	}
	if err != nil {
		return err
	}
	return clearMatchedCheques(ctx, tx, []uuid.UUID{statementLineID})
}

func getStatementLine(ctx context.Context, tx pgx.Tx, id uuid.UUID) (BankStatementLine, error) {
	return scanStatementLine(tx.QueryRow(ctx, `SELECT `+statementLineCols+` FROM acct.bank_statement_lines s WHERE s.id = $1`, id))
}

func auditMatch(ctx context.Context, tx pgx.Tx, before, after BankStatementLine, action string) error {
	if err := audit.Write(ctx, tx, "acct.bank_statement_line", after.ID, action, before, after); err != nil {
		return err
	}
	return events.Emit(ctx, tx, EventStatementMatched, "acct.bank_account", after.BankAccountID, map[string]any{
		"statement_line_id": after.ID, "matched_line_id": after.MatchedLineID, "match_kind": after.MatchKind})
}

// UnmatchStatementLine removes a match. A cheque the match had cleared goes back to deposited or
// issued. A journal posted from the line stays: reverse it from the journal if it was wrong.
func (s *Service) UnmatchStatementLine(ctx context.Context, companyID, id uuid.UUID) (BankStatementLine, error) {
	var out BankStatementLine
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		before, err := lockedStatementLine(ctx, tx, companyID, id)
		if err != nil {
			return err
		}
		if before.MatchedLineID == nil {
			return apperr.Conflict("not_matched", "The statement line is not matched.")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.cheques SET status = CASE direction WHEN 'in' THEN 'deposited' ELSE 'issued' END,
			       cleared_date = NULL, cleared_statement_line_id = NULL, updated_at = now(), version = version + 1
			WHERE company_id = $1 AND cleared_statement_line_id = $2 AND status = 'cleared'`, companyID, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.bank_statement_lines
			SET matched_line_id = NULL, matched_line_date = NULL, matched_journal_id = NULL, match_kind = NULL, matched_at = NULL, matched_by = NULL
			WHERE id = $1`, id); err != nil {
			return err
		}
		if out, err = getStatementLine(ctx, tx, id); err != nil {
			return err
		}
		return auditMatch(ctx, tx, before, out, audit.ActionCancel)
	})
	return out, err
}

// StatementJournalInput posts a statement line the books do not have yet (bank charges, profit,
// a transfer) against another account, and matches it.
type StatementJournalInput struct {
	CompanyID       uuid.UUID `json:"-"`
	StatementLineID uuid.UUID `json:"-"`
	AccountID       uuid.UUID `json:"account_id"`
	AccountCode     string    `json:"account_code"`
	Memo            string    `json:"memo"`
}

// PostStatementLine posts a manual journal for a statement line, dated the line's date (money in:
// Dr Bank / Cr account; money out: Dr account / Cr Bank), and matches the line to its bank line. The
// other account may not be a control or system account. It is reversed like any manual journal.
func (s *Service) PostStatementLine(ctx context.Context, in StatementJournalInput) (BankStatementLine, error) {
	var out BankStatementLine
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := lockedStatementLine(ctx, tx, in.CompanyID, in.StatementLineID)
		if err != nil {
			return err
		}
		if before.MatchedLineID != nil {
			return apperr.Conflict("already_matched", "The statement line is already matched; unmatch it first.")
		}
		accs, err := manualAccounts(ctx, tx, in.CompanyID, []ManualLine{{AccountID: in.AccountID, AccountCode: in.AccountCode}})
		if err != nil {
			return err
		}
		other := accs[0]
		if other.control {
			e := apperr.Validation("system_account", "Account %s keeps a party ledger; record the receipt or payment from the party instead.", other.code)
			e.Fields = map[string]string{"account_id": "control account"}
			return e
		}
		if other.id == before.BankAccountID {
			e := apperr.Validation("same_account", "Choose the account on the other side of the bank line.")
			e.Fields = map[string]string{"account_id": "is the bank account"}
			return e
		}
		memo := memoOr(in.Memo, strings.TrimSpace(before.Description+" "+before.Reference), "Bank statement line")
		amt := dec.Money(before.Amount)
		bankLine := Line{AccountID: before.BankAccountID, Memo: memo}
		otherLine := Line{AccountID: other.id, Memo: memo}
		if amt.IsPositive() {
			bankLine.Debit, otherLine.Credit = amt, amt
		} else {
			bankLine.Credit, otherLine.Debit = amt.Neg(), amt.Neg()
		}
		journalID, err := Post(ctx, tx, Journal{CompanyID: in.CompanyID, Date: before.Date.Time, Kind: "manual", SourceType: SourceManualJournal,
			SourceID: before.ID, Memo: memo, Lines: []Line{bankLine, otherLine}})
		if err != nil {
			return err
		}
		var lineID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM acct.journal_lines WHERE journal_id = $1 AND doc_date = $2 AND account_id = $3`,
			journalID, before.Date.Time, before.BankAccountID).Scan(&lineID); err != nil {
			return err
		}
		if err := setMatch(ctx, tx, before.ID, lineID, before.Date.Time, journalID, "journal", who.UserID); err != nil {
			return err
		}
		if out, err = getStatementLine(ctx, tx, before.ID); err != nil {
			return err
		}
		if err := auditMatch(ctx, tx, before, out, audit.ActionPost); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventJournalPosted, "acct.journal", journalID, map[string]any{"journal_id": journalID, "source": "acct.bank_statement_line"})
	})
	return out, err
}

// RecBookLine is a book line in the reconciliation report.
type RecBookLine struct {
	LineID    uuid.UUID   `json:"line_id"`
	JournalID uuid.UUID   `json:"journal_id"`
	DocNo     string      `json:"doc_no"`
	Date      Date        `json:"date"`
	Memo      string      `json:"memo"`
	Amount    dec.Decimal `json:"amount"` // > 0 into the bank
}

// Reconciliation compares the bank's statement with the books as of a date:
//
//	adjusted bank balance = statement balance + uncleared book lines (deposits in transit − outstanding payments)
//	adjusted book balance = book balance + unmatched statement lines (receipts − payments the books do not have)
//
// The difference is zero when every line is accounted for.
type Reconciliation struct {
	BankAccount   BankAccount `json:"bank_account"`
	AsOf          Date        `json:"as_of"`
	ReconcileFrom *Date       `json:"reconcile_from,omitempty"`
	// StatementOpening is the bank's balance the day before reconcile_from. OpeningFromBook is set
	// when the account has no statement opening balance and the book balance was used instead.
	StatementOpening dec.Decimal `json:"statement_opening"`
	OpeningFromBook  bool        `json:"opening_from_book"`
	StatementBalance dec.Decimal `json:"statement_balance"`
	// StatementReported is the last balance printed on the imported statement up to as_of, to check
	// StatementBalance against.
	StatementReported   *dec.Decimal        `json:"statement_reported_balance,omitempty"`
	DepositsInTransit   dec.Decimal         `json:"deposits_in_transit"`
	OutstandingPayments dec.Decimal         `json:"outstanding_payments"`
	AdjustedBank        dec.Decimal         `json:"adjusted_bank_balance"`
	BookBalance         dec.Decimal         `json:"book_balance"`
	UnrecordedReceipts  dec.Decimal         `json:"unrecorded_receipts"`
	UnrecordedPayments  dec.Decimal         `json:"unrecorded_payments"`
	AdjustedBook        dec.Decimal         `json:"adjusted_book_balance"`
	Difference          dec.Decimal         `json:"difference"`
	Reconciled          bool                `json:"reconciled"`
	UnclearedBook       []RecBookLine       `json:"uncleared_book_lines"`
	UnmatchedStatement  []BankStatementLine `json:"unmatched_statement_lines"`
	Truncated           bool                `json:"truncated,omitempty"` // the lists stop at 500 lines each; the totals are complete
}

const recListLimit = 500

// BankReconciliation returns the reconciliation of a bank account as of a date.
func (s *Service) BankReconciliation(ctx context.Context, companyID, bankAccountID uuid.UUID, asOf time.Time) (Reconciliation, error) {
	asOf = orToday(asOf)
	out := Reconciliation{AsOf: DateOf(asOf), UnclearedBook: []RecBookLine{}, UnmatchedStatement: []BankStatementLine{}}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		ba, err := reconcilableAccount(ctx, tx, companyID, bankAccountID)
		if err != nil {
			return err
		}
		out.BankAccount, out.ReconcileFrom = ba, ba.ReconcileFrom
		floor := beginning
		if ba.ReconcileFrom != nil {
			floor = ba.ReconcileFrom.Time
		}
		accIDs := []uuid.UUID{bankAccountID}
		book, err := rangeTotals(ctx, tx, companyID, beginning, asOf, accIDs)
		if err != nil {
			return err
		}
		out.BookBalance = book[bankAccountID].net()
		if ba.StatementOpeningBalance != nil {
			out.StatementOpening = *ba.StatementOpeningBalance
		} else {
			out.OpeningFromBook = true
			before, err := rangeTotals(ctx, tx, companyID, beginning, floor.AddDate(0, 0, -1), accIDs)
			if err != nil {
				return err
			}
			out.StatementOpening = before[bankAccountID].net()
		}

		// Statement side: lines up to as_of, and those not matched to a book line up to as_of.
		var stmtSum, inSum, outSum dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(amount), 0),
			       coalesce(sum(amount) FILTER (WHERE amount > 0 AND (matched_line_id IS NULL OR matched_line_date > $4)), 0),
			       coalesce(sum(amount) FILTER (WHERE amount < 0 AND (matched_line_id IS NULL OR matched_line_date > $4)), 0)
			FROM acct.bank_statement_lines
			WHERE company_id = $1 AND bank_account_id = $2 AND txn_date BETWEEN $3 AND $4`,
			companyID, bankAccountID, floor, asOf).Scan(&stmtSum, &inSum, &outSum); err != nil {
			return err
		}
		out.StatementBalance = out.StatementOpening.Add(stmtSum)
		out.UnrecordedReceipts, out.UnrecordedPayments = inSum, outSum.Neg()
		var reported *dec.Decimal
		err = tx.QueryRow(ctx, `SELECT balance FROM acct.bank_statement_lines
			WHERE company_id = $1 AND bank_account_id = $2 AND txn_date <= $3 AND balance IS NOT NULL
			ORDER BY txn_date DESC, line_no DESC LIMIT 1`, companyID, bankAccountID, asOf).Scan(&reported)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out.StatementReported = reported

		// Book side: lines from reconcile_from to as_of not matched to a statement line up to as_of.
		const unclearedWhere = `
			FROM acct.journal_lines l
			WHERE l.company_id = $1 AND l.account_id = $2 AND l.doc_date BETWEEN $3 AND $4
			  AND NOT EXISTS (SELECT 1 FROM acct.bank_statement_lines s
			                  WHERE s.tenant_id = l.tenant_id AND s.matched_line_id = l.id AND s.txn_date <= $4)`
		var depIn, payOut dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(l.debit - l.credit) FILTER (WHERE l.debit > l.credit), 0),
			       coalesce(sum(l.credit - l.debit) FILTER (WHERE l.credit > l.debit), 0)`+unclearedWhere,
			companyID, bankAccountID, floor, asOf).Scan(&depIn, &payOut); err != nil {
			return err
		}
		out.DepositsInTransit, out.OutstandingPayments = depIn, payOut
		out.AdjustedBank = out.StatementBalance.Add(depIn).Sub(payOut)
		out.AdjustedBook = out.BookBalance.Add(out.UnrecordedReceipts).Sub(out.UnrecordedPayments)
		out.Difference = out.AdjustedBank.Sub(out.AdjustedBook)
		out.Reconciled = out.Difference.IsZero()

		rows, err := tx.Query(ctx, `
			SELECT l.id, l.journal_id, j.doc_no, l.doc_date, coalesce(l.memo, j.memo, ''), l.debit - l.credit`+
			strings.Replace(unclearedWhere, "FROM acct.journal_lines l", "FROM acct.journal_lines l JOIN acct.journals j ON j.id = l.journal_id", 1)+`
			ORDER BY l.doc_date, l.id LIMIT $5`, companyID, bankAccountID, floor, asOf, recListLimit+1)
		if err != nil {
			return err
		}
		for rows.Next() {
			var b RecBookLine
			var d time.Time
			if err := rows.Scan(&b.LineID, &b.JournalID, &b.DocNo, &d, &b.Memo, &b.Amount); err != nil {
				rows.Close()
				return err
			}
			b.Date = DateOf(d)
			out.UnclearedBook = append(out.UnclearedBook, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT `+statementLineCols+` FROM acct.bank_statement_lines s
			WHERE s.company_id = $1 AND s.bank_account_id = $2 AND s.txn_date BETWEEN $3 AND $4
			  AND (s.matched_line_id IS NULL OR s.matched_line_date > $4)
			ORDER BY s.txn_date, s.id LIMIT $5`, companyID, bankAccountID, floor, asOf, recListLimit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanStatementLine(rows)
			if err != nil {
				return err
			}
			out.UnmatchedStatement = append(out.UnmatchedStatement, l)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out.UnclearedBook) > recListLimit {
			out.UnclearedBook, out.Truncated = out.UnclearedBook[:recListLimit], true
		}
		if len(out.UnmatchedStatement) > recListLimit {
			out.UnmatchedStatement, out.Truncated = out.UnmatchedStatement[:recListLimit], true
		}
		return nil
	})
	return out, err
}
