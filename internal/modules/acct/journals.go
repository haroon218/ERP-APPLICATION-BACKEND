package acct

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// JournalSummary is one row of the journal list.
type JournalSummary struct {
	ID         uuid.UUID   `json:"id"`
	DocNo      string      `json:"doc_no"`
	Date       Date        `json:"doc_date"`
	Kind       string      `json:"kind"`
	SourceType string      `json:"source_type"`
	SourceID   uuid.UUID   `json:"source_id"`
	Memo       *string     `json:"memo,omitempty"`
	Reverses   *uuid.UUID  `json:"reverses_journal_id,omitempty"`
	Total      dec.Decimal `json:"total"`
}

// JournalCursor is the keyset position of the journal list (newest first).
type JournalCursor struct {
	Date string    `json:"d"`
	ID   uuid.UUID `json:"id"`
}

// JournalFilter narrows the journal list.
type JournalFilter struct {
	CompanyID  uuid.UUID
	From, To   time.Time // inclusive; zero means open-ended
	SourceType string
	Kind       string
	After      *JournalCursor
	Limit      int
}

// journalListSQL is one page of journals, newest first, before a (doc_date, id) position.
const journalListSQL = `
SELECT j.id, j.doc_no, j.doc_date, j.kind, j.source_type, j.source_id, j.memo, j.reverses_journal_id,
       coalesce((SELECT sum(l.debit) FROM acct.journal_lines l
                 WHERE l.tenant_id = j.tenant_id AND l.journal_id = j.id AND l.doc_date = j.doc_date), 0)
FROM acct.journals j
WHERE j.company_id = $1 AND j.doc_date BETWEEN $2 AND $3
  AND ($4 = '' OR j.source_type = $4) AND ($5 = '' OR j.kind = $5)
  AND (j.doc_date, j.id) < ($6, $7)
ORDER BY j.doc_date DESC, j.id DESC
LIMIT $8`

// ListJournals returns journals newest first, keyset on (doc_date, id).
func (s *Service) ListJournals(ctx context.Context, f JournalFilter) ([]JournalSummary, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	from, to := f.From, f.To
	if from.IsZero() {
		from = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if to.IsZero() {
		to = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	}
	afterDate, afterID := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC), uuid.Max
	if f.After != nil {
		d, err := ParseDate(f.After.Date)
		if err != nil {
			return nil, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
		}
		afterDate, afterID = d.Time, f.After.ID
	}
	var out []JournalSummary
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, journalListSQL, f.CompanyID, from, to, f.SourceType, f.Kind, afterDate, afterID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j JournalSummary
			var d time.Time
			if err := rows.Scan(&j.ID, &j.DocNo, &d, &j.Kind, &j.SourceType, &j.SourceID, &j.Memo, &j.Reverses, &j.Total); err != nil {
				return err
			}
			j.Date = DateOf(d)
			out = append(out, j)
		}
		return rows.Err()
	})
	return out, err
}

// JournalLine is a posted line with its account and party.
type JournalLine struct {
	LineNo      int         `json:"line_no"`
	AccountID   uuid.UUID   `json:"account_id"`
	AccountCode string      `json:"account_code"`
	AccountName string      `json:"account_name"`
	Debit       dec.Decimal `json:"debit"`
	Credit      dec.Decimal `json:"credit"`
	PartyID     *uuid.UUID  `json:"party_id,omitempty"`
	PartyName   *string     `json:"party_name,omitempty"`
	ItemID      *uuid.UUID  `json:"item_id,omitempty"`
	Memo        *string     `json:"memo,omitempty"`
}

// JournalDetail is a journal with its lines.
type JournalDetail struct {
	JournalSummary
	ReversedBy *uuid.UUID    `json:"reversed_by,omitempty"`
	CreatedAt  time.Time     `json:"created_at"`
	CreatedBy  *uuid.UUID    `json:"created_by,omitempty"`
	Lines      []JournalLine `json:"lines"`
}

// GetJournal returns a journal with its lines.
func (s *Service) GetJournal(ctx context.Context, companyID, journalID uuid.UUID) (JournalDetail, error) {
	var out JournalDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getJournal(ctx, tx, companyID, journalID)
		return err
	})
	return out, err
}

func getJournal(ctx context.Context, tx pgx.Tx, companyID, journalID uuid.UUID) (JournalDetail, error) {
	var j JournalDetail
	var d time.Time
	err := tx.QueryRow(ctx, `
		SELECT j.id, j.doc_no, j.doc_date, j.kind, j.source_type, j.source_id, j.memo, j.reverses_journal_id, j.created_at, j.created_by,
		       (SELECT r.id FROM acct.journals r WHERE r.tenant_id = j.tenant_id AND r.reverses_journal_id = j.id ORDER BY r.id LIMIT 1)
		FROM acct.journals j WHERE j.id = $1 AND j.company_id = $2`, journalID, companyID).
		Scan(&j.ID, &j.DocNo, &d, &j.Kind, &j.SourceType, &j.SourceID, &j.Memo, &j.Reverses, &j.CreatedAt, &j.CreatedBy, &j.ReversedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return j, apperr.NotFound("The journal")
	}
	if err != nil {
		return j, err
	}
	j.Date = DateOf(d)
	rows, err := tx.Query(ctx, `
		SELECT l.line_no, a.id, a.code, a.name, l.debit, l.credit, l.party_id, p.name, l.item_id, l.memo
		FROM acct.journal_lines l
		JOIN acct.accounts a ON a.id = l.account_id
		LEFT JOIN core.parties p ON p.id = l.party_id
		WHERE l.tenant_id = (SELECT tenant_id FROM acct.journals WHERE id = $1) AND l.journal_id = $1 AND l.doc_date = $2
		ORDER BY l.line_no`, journalID, d)
	if err != nil {
		return j, err
	}
	defer rows.Close()
	for rows.Next() {
		var l JournalLine
		if err := rows.Scan(&l.LineNo, &l.AccountID, &l.AccountCode, &l.AccountName, &l.Debit, &l.Credit, &l.PartyID, &l.PartyName, &l.ItemID, &l.Memo); err != nil {
			return j, err
		}
		j.Total = j.Total.Add(l.Debit)
		j.Lines = append(j.Lines, l)
	}
	return j, rows.Err()
}

// ReverseInput reverses a manual journal.
type ReverseInput struct {
	CompanyID uuid.UUID `json:"-"`
	JournalID uuid.UUID `json:"-"`
	// DocDate is the date of the reversal; when empty the original date is used.
	DocDate Date   `json:"doc_date"`
	Memo    string `json:"memo"`
}

// ReverseJournal posts a reversal of a manual or opening journal: the same lines with debit and
// credit swapped, kind reversal, reverses_journal_id set. Party lines get their own counter rows in
// the party ledger and their open items are reduced (or a counter open item is added when the
// original was already settled). Journals posted by documents are reversed by cancelling the
// document, never here. A journal is reversed at most once.
func (s *Service) ReverseJournal(ctx context.Context, in ReverseInput) (JournalDetail, error) {
	var out JournalDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		// Two requests reversing the same journal queue here; the second sees the first reversal.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.reverse:' || $1::text, 0))`, in.JournalID); err != nil {
			return err
		}
		orig, err := getJournal(ctx, tx, in.CompanyID, in.JournalID)
		if err != nil {
			return err
		}
		if orig.SourceType != SourceManualJournal || (orig.Kind != "manual" && orig.Kind != "opening") {
			return apperr.Conflict("source_document", "Journal %s was posted by %s; cancel that document instead.", orig.DocNo, orig.SourceType)
		}
		if orig.ReversedBy != nil {
			return apperr.Conflict("already_reversed", "Journal %s is already reversed.", orig.DocNo)
		}
		var onStatement bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.bank_statement_lines WHERE matched_journal_id = $1)`, orig.ID).Scan(&onStatement); err != nil {
			return err
		}
		if onStatement {
			return apperr.Conflict("matched_to_statement", "Journal %s is matched to a bank statement line; unmatch the line first.", orig.DocNo)
		}
		date := in.DocDate.Time
		if date.IsZero() {
			date = orig.Date.Time
		}
		if date.Before(orig.Date.Time) {
			return apperr.Validation("bad_date", "a reversal cannot be dated before the journal it reverses")
		}
		sides := map[uuid.UUID]string{}
		lines := make([]Line, 0, len(orig.Lines))
		for _, l := range orig.Lines {
			lines = append(lines, Line{AccountID: l.AccountID, Debit: l.Credit, Credit: l.Debit, PartyID: derefUUID(l.PartyID), ItemID: derefUUID(l.ItemID), Memo: derefStr(l.Memo)})
			if l.PartyID != nil {
				if _, seen := sides[l.AccountID]; !seen {
					accs, err := controlSide(ctx, tx, l.AccountID)
					if err != nil {
						return err
					}
					sides[l.AccountID] = accs
				}
			}
		}
		memo := memoOr(in.Memo, "Reversal of "+orig.DocNo)
		revID, err := Post(ctx, tx, Journal{
			CompanyID: in.CompanyID, Date: date, Kind: "reversal", SourceType: SourceManualJournal, SourceID: orig.SourceID,
			Memo: memo, Reverses: orig.ID, Lines: lines,
		})
		if err != nil {
			return err
		}
		var revDocNo string
		if err := tx.QueryRow(ctx, `SELECT doc_no FROM acct.journals WHERE id = $1`, revID).Scan(&revDocNo); err != nil {
			return err
		}
		for _, l := range orig.Lines {
			side := sides[l.AccountID]
			if l.PartyID == nil || side == "" {
				continue
			}
			if err := reverseSubledger(ctx, tx, in.CompanyID, *l.PartyID, side, date, orig.SourceID, revDocNo, memo, l.Credit, l.Debit, revID); err != nil {
				return err
			}
		}
		if out, err = getJournal(ctx, tx, in.CompanyID, revID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.journal", orig.ID, audit.ActionCancel, map[string]any{"doc_no": orig.DocNo},
			map[string]any{"reversed_by": revID, "reversal_doc_no": revDocNo, "date": date.Format(dateLayout)}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventJournalReversed, "acct.journal", orig.ID, map[string]any{
			"journal_id": orig.ID, "reversal_id": revID, "company_id": in.CompanyID, "doc_no": orig.DocNo,
		})
	})
	return out, err
}

// controlSide returns the party-ledger side of a control account, or "" for any other account.
func controlSide(ctx context.Context, tx pgx.Tx, accountID uuid.UUID) (string, error) {
	var control bool
	var roles []string
	if err := tx.QueryRow(ctx, `
		SELECT a.is_control, coalesce((SELECT array_agg(r.role) FROM acct.account_roles r WHERE r.account_id = a.id), '{}')
		FROM acct.accounts a WHERE a.id = $1`, accountID).Scan(&control, &roles); err != nil {
		return "", err
	}
	if !control {
		return "", nil
	}
	for _, r := range roles {
		if side, ok := controlSides[r]; ok {
			return side, nil
		}
	}
	return "", nil
}

// reverseSubledger writes the counter party-ledger row of a reversed line and takes the amount off
// the original open items; whatever they no longer hold becomes a counter open item.
func reverseSubledger(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string, date time.Time, sourceID uuid.UUID, docNo, desc string, debit, credit dec.Decimal, journalID uuid.UUID) error {
	if err := AddPartyEntry(ctx, tx, PartyEntry{
		CompanyID: companyID, PartyID: partyID, Side: side, Date: date, DueDate: &date, SourceType: SourceManualJournal, SourceID: sourceID,
		DocNo: docNo, Description: desc, Debit: debit, Credit: credit, JournalID: journalID,
	}); err != nil {
		return err
	}
	// The open-item amount of the reversal line, signed like the side's open items.
	amount := debit.Sub(credit)
	if side == SideAP {
		amount = amount.Neg()
	}
	if amount.IsZero() {
		return nil
	}
	// Original open items of this journal and party have the opposite sign.
	rows, err := tx.Query(ctx, `
		SELECT id, open_amount FROM acct.open_items
		WHERE company_id = $1 AND party_id = $2 AND side = $3 AND source_type = $4 AND source_id = $5 AND open_amount <> 0
		ORDER BY id FOR UPDATE`, companyID, partyID, side, SourceManualJournal, sourceID)
	if err != nil {
		return err
	}
	type oi struct {
		id   uuid.UUID
		open dec.Decimal
	}
	var items []oi
	for rows.Next() {
		var o oi
		if err := rows.Scan(&o.id, &o.open); err != nil {
			rows.Close()
			return err
		}
		items = append(items, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	left := amount // e.g. −500 against an original +500 item
	for _, o := range items {
		if left.IsZero() || o.open.Sign() == left.Sign() {
			continue
		}
		take := decimalMin(o.open.Abs(), left.Abs())
		if o.open.IsNegative() {
			take = take.Neg()
		}
		if err := ReduceOpenItem(ctx, tx, o.id, take); err != nil {
			return err
		}
		left = left.Add(take)
	}
	if left.IsZero() {
		return nil
	}
	_, err = AddOpenItem(ctx, tx, OpenItem{
		CompanyID: companyID, PartyID: partyID, Side: side, SourceType: SourceManualJournal, SourceID: sourceID,
		DocNo: docNo, Date: date, DueDate: date, Amount: left,
	})
	return err
}

func derefUUID(p *uuid.UUID) uuid.UUID {
	if p == nil {
		return uuid.Nil
	}
	return *p
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
